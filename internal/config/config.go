// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package config loads and validates fred configuration.
//
// fred is TOML-only. Precedence (highest wins): an explicit --config file,
// then the project file (.fred.toml in the working directory), then the user
// file (~/.config/fred/config.toml or $XDG_CONFIG_HOME/fred/config.toml).
// Files are deep-merged before validation, so a project file only needs to
// set the fields it overrides.
//
// A project .fred.toml can pin the LLM provider for one codebase. That is the
// mechanism for keeping confidential or legacy code on a local model: put a
// .fred.toml in the repo that points provider.base_url at a local endpoint
// and set provider.local_only = true. fred then refuses to run for that
// directory against any non-local provider (fail-closed).
package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Config is the fully merged fred configuration.
type Config struct {
	Provider   ProviderConfig    `json:"provider"`
	Approval   ApprovalConfig    `json:"approval"`
	Sandbox    SandboxConfig     `json:"sandbox"`
	Bash       BashConfig        `json:"bash"`
	Web        WebConfig         `json:"web"`
	Skills     SkillsConfig      `json:"skills"`
	MCPServers []MCPServerConfig `json:"mcp_servers"`
}

// ProviderConfig selects and pins the LLM endpoint.
//
// A project .fred.toml may set all of these to force one codebase onto a
// specific (local) provider, overriding the user-level default.
type ProviderConfig struct {
	Kind      string `json:"kind"` // "openai" or "anthropic"
	Model     string `json:"model"`
	BaseURL   string `json:"base_url"`    // endpoint; set to a local address for local models
	APIKey    string `json:"api_key"`     // inline key (optional; preferred over api_key_env when set)
	APIKeyEnv string `json:"api_key_env"` // env var holding the key (default per kind)
	LocalOnly bool   `json:"local_only"`  // fail-closed: base_url must resolve to a local address
	MaxTokens int    `json:"max_tokens"`
}

type ApprovalConfig struct {
	// Noninteractive decides how gated tools are handled when there is no
	// human to ask ("deny" or "approve"). It applies to -p one-shot mode and
	// to non-TTY stdin.
	Noninteractive string `json:"noninteractive"`
}

type SandboxConfig struct {
	ReadRoots  []string `json:"read_roots"`
	WriteRoots []string `json:"write_roots"`
	// ExecRoots is extra directories from which binaries may be executed by
	// the bash tool. Directories on $PATH are always added.
	ExecRoots []string `json:"exec_roots"`
	// RuntimeReadRoots is extra read-only runtime directories for sandboxed
	// children (e.g. locale or certificate directories).
	RuntimeReadRoots []string `json:"runtime_read_roots"`
	// Insecure disables Landlock enforcement. It is a development-only
	// escape hatch and must never be used for real work.
	Insecure bool `json:"insecure"`
}

type BashConfig struct {
	Timeout   string `json:"timeout"`
	MaxOutput int    `json:"max_output"`
}

type WebConfig struct {
	FetchMaxBytes    int    `json:"fetch_max_bytes"`
	FetchTimeout     string `json:"fetch_timeout"`
	SearchMaxResults int    `json:"search_max_results"`
}

type SkillsConfig struct {
	// Dirs, when set, replaces the default skill directories (the project
	// .fred/skills and the user config skills dir).
	Dirs []string `json:"dirs"`
}

// MCPServerConfig describes one stdio MCP server.
type MCPServerConfig struct {
	Name       string            `json:"name"`
	Command    string            `json:"command"`
	Args       []string          `json:"args"`
	Env        map[string]string `json:"env"`
	ReadRoots  []string          `json:"read_roots"`
	WriteRoots []string          `json:"write_roots"`
	TCP        []int             `json:"tcp_ports"`
	Gate       *bool             `json:"gate,omitempty"` // unset = gated (see GateEnabled)
}

// GateEnabled reports whether the server's tools are gated (require a human
// approval before they run). The default is GATED: an unset gate means the
// human decides. Set gate = false explicitly to let the server's tools run
// without asking; gate = true is the explicit form of the default.
func (m MCPServerConfig) GateEnabled() bool {
	return m.Gate == nil || *m.Gate
}

// Resolved is the validated, absolute-path form of Config used at runtime.
type Resolved struct {
	Cfg      Config
	Cwd      string
	Provider ProviderConfig

	ReadRoots   []string // absolute, deduped
	WriteRoots  []string // absolute, deduped
	ExecRoots   []string // absolute, deduped (execute+read)
	RuntimeRead []string // absolute, deduped (read-only system dirs)
	SkillDirs   []string // absolute, deduped

	BashTimeout   time.Duration
	WebTimeout    time.Duration
	APIKey        string
	APIKeyPresent bool

	// Provider banner / locality (for the startup banner and fail-closed).
	ProviderURL    string
	ProviderLocal  bool
	ProviderSource string // "explicit --config", "project .fred.toml", "user config", or "default"
}

// Load reads and merges configuration from the given sources.
//
// The order of sources is lowest to highest precedence:
// user file, project file, explicit file.
func Load(explicit string, cwd string) (*Resolved, error) {
	userDir := userConfigDir()

	userMap := map[string]any{}
	if userDir != "" {
		userMap, _ = loadTOML(filepath.Join(userDir, "config.toml"))
	}
	projectMap, _ := loadTOML(filepath.Join(cwd, ".fred.toml"))
	explicitMap, expErr := loadTOML(explicit)
	if explicit != "" && expErr != nil {
		return nil, fmt.Errorf("config: %v", expErr)
	}

	merged := map[string]any{}
	merged = deepMerge(merged, userMap)
	merged = deepMerge(merged, projectMap)
	merged = deepMerge(merged, explicitMap)

	// The highest-precedence source that named a provider table wins the banner.
	providerSource := "default"
	if hasProvider(userMap) {
		providerSource = "user config"
	}
	if hasProvider(projectMap) {
		providerSource = "project .fred.toml"
	}
	if explicit != "" && hasProvider(explicitMap) {
		providerSource = "explicit --config"
	}

	var cfg Config
	buf, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}
	if err := json.Unmarshal(buf, &cfg); err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}

	applyDefaults(&cfg)
	if err := validate(&cfg); err != nil {
		return nil, err
	}
	res, err := resolve(&cfg, cwd)
	if err != nil {
		return nil, err
	}
	res.ProviderSource = providerSource
	return res, nil
}

func userConfigDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "fred")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".config", "fred")
	}
	return ""
}

func hasProvider(m map[string]any) bool {
	if m == nil {
		return false
	}
	_, ok := m["provider"]
	return ok
}

// loadTOML parses one TOML file into a generic map. A missing file is not an
// error (it simply contributes nothing to the merge).
func loadTOML(path string) (map[string]any, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string]any
	if err := toml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// deepMerge merges b over a. Maps are merged recursively; every other value
// (scalars, slices, nulls) in b replaces the value in a.
func deepMerge(a, b map[string]any) map[string]any {
	if b == nil {
		return a
	}
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		if bm, ok := v.(map[string]any); ok {
			if am, ok := out[k].(map[string]any); ok {
				out[k] = deepMerge(am, bm)
				continue
			}
		}
		out[k] = v
	}
	return out
}

func applyDefaults(cfg *Config) {
	if cfg.Provider.Kind == "" {
		cfg.Provider.Kind = "openai"
	}
	if cfg.Provider.APIKeyEnv == "" {
		if cfg.Provider.Kind == "anthropic" {
			cfg.Provider.APIKeyEnv = "ANTHROPIC_API_KEY"
		} else {
			cfg.Provider.APIKeyEnv = "OPENAI_API_KEY"
		}
	}
	if cfg.Provider.Model == "" {
		if cfg.Provider.Kind == "anthropic" {
			cfg.Provider.Model = "claude-sonnet-4-20250514"
		} else {
			cfg.Provider.Model = "gpt-4o-mini"
		}
	}
	if cfg.Provider.MaxTokens <= 0 {
		cfg.Provider.MaxTokens = 8192
	}
	if cfg.Approval.Noninteractive == "" {
		cfg.Approval.Noninteractive = "deny"
	}
	if cfg.Bash.Timeout == "" {
		cfg.Bash.Timeout = "120s"
	}
	if cfg.Bash.MaxOutput <= 0 {
		cfg.Bash.MaxOutput = 1 << 20
	}
	if cfg.Web.FetchMaxBytes <= 0 {
		cfg.Web.FetchMaxBytes = 1 << 20
	}
	if cfg.Web.FetchTimeout == "" {
		cfg.Web.FetchTimeout = "30s"
	}
	if cfg.Web.SearchMaxResults <= 0 {
		cfg.Web.SearchMaxResults = 5
	}
}

func validate(cfg *Config) error {
	switch cfg.Provider.Kind {
	case "openai", "anthropic":
	default:
		return fmt.Errorf("config: provider.kind must be \"openai\" or \"anthropic\", got %q", cfg.Provider.Kind)
	}
	if cfg.Provider.Model == "" {
		return fmt.Errorf("config: provider.model is required")
	}
	if cfg.Provider.LocalOnly {
		if cfg.Provider.BaseURL == "" {
			return fmt.Errorf("config: provider.local_only = true requires provider.base_url to be set to a local address")
		}
		if !isLocalURL(cfg.Provider.BaseURL) {
			return fmt.Errorf("config: provider.local_only = true but base_url %q is not a local address; refusing to run", cfg.Provider.BaseURL)
		}
	}
	switch cfg.Approval.Noninteractive {
	case "deny", "approve":
	default:
		return fmt.Errorf("config: approval.noninteractive must be \"deny\" or \"approve\"")
	}
	for _, r := range append(append([]string{}, cfg.Sandbox.ReadRoots...), cfg.Sandbox.WriteRoots...) {
		if r == "/" {
			return fmt.Errorf("config: root %q is not allowed (refusing to grant whole-filesystem access)", r)
		}
		if strings.Contains(r, "..") {
			return fmt.Errorf("config: root %q must not contain \"..\"", r)
		}
	}
	for _, s := range cfg.MCPServers {
		if s.Name == "" || !nameOK(s.Name) {
			return fmt.Errorf("config: mcp server name %q must be a safe identifier ([a-z0-9_-]+)", s.Name)
		}
		if s.Command == "" {
			return fmt.Errorf("config: mcp server %q: command is required", s.Name)
		}
		for _, p := range s.TCP {
			if p < 1 || p > 65535 {
				return fmt.Errorf("config: mcp server %q: invalid tcp port %d", s.Name, p)
			}
		}
	}
	return nil
}

func nameOK(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// isLocalURL reports whether the base URL points at a local address: a unix
// socket, loopback, or a private (RFC1918) LAN host. This is the "local
// provider" notion used by provider.local_only.
func isLocalURL(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "http", "https":
	case "unix":
		return true
	default:
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return false
}

// resolve turns relative paths into absolute ones (relative to cwd) and
// parses durations.
func resolve(cfg *Config, cwd string) (*Resolved, error) {
	abs := func(p string) (string, error) {
		if p == "" {
			return "", fmt.Errorf("empty path")
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		p = filepath.Clean(p)
		if p == "/" {
			return "", fmt.Errorf("path %q resolves to the filesystem root", p)
		}
		return p, nil
	}

	home, _ := os.UserHomeDir()
	read := cfg.Sandbox.ReadRoots
	if len(read) == 0 {
		read = []string{"."}
	}
	write := cfg.Sandbox.WriteRoots
	if len(write) == 0 {
		write = []string{"."}
	}

	// Runtime directories that any sandboxed child needs to read.
	runtime := []string{
		"/etc", "/dev", "/proc", "/sys",
		"/lib", "/lib64", "/usr/lib", "/usr/lib64",
		"/usr/share",
	}
	if home != "" {
		runtime = append(runtime, home) // dotfiles, .gitconfig etc.
	}
	runtime = append(runtime, cfg.Sandbox.RuntimeReadRoots...)

	// Exec roots: runtime exec directories plus everything on $PATH
	// (resolved, because Landlock matches resolved paths).
	exec := []string{"/bin", "/usr/bin", "/usr/sbin", "/sbin", "/usr/local/bin"}
	exec = append(exec, cfg.Sandbox.ExecRoots...)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		exec = append(exec, dir)
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			exec = append(exec, r)
		}
	}

	// NixOS (and nix-based systems) keep every package binary and library
	// under /nix/store, reached through symlinks from the PATH directories.
	// Landlock resolves a path to its target inode before the permission
	// check, so granting the symlink-source directory alone is not enough:
	// the store root itself must be granted. Read covers the dynamic linker
	// and shared libraries; exec covers the binaries. This is a no-op on
	// systems without a Nix store.
	if fi, err := os.Stat("/nix/store"); err == nil && fi.IsDir() {
		exec = append(exec, "/nix/store")
		runtime = append(runtime, "/nix/store")
	}

	// Skill directories: explicit dirs win; otherwise the project and user dirs.
	skillDirs := cfg.Skills.Dirs
	if len(skillDirs) == 0 {
		skillDirs = []string{
			filepath.Join(cwd, ".fred", "skills"),
			filepath.Join(userConfigDir(), "skills"),
		}
	}

	var readRoots, writeRoots, execRoots, runtimeRoots, skillRoots []string
	addAbs := func(dst *[]string, p string) error {
		a, err := abs(p)
		if err != nil {
			return err
		}
		for _, e := range *dst {
			if e == a {
				return nil
			}
		}
		*dst = append(*dst, a)
		return nil
	}

	for _, p := range read {
		if err := addAbs(&readRoots, p); err != nil {
			return nil, fmt.Errorf("config: read_roots: %v", err)
		}
	}
	for _, p := range write {
		if err := addAbs(&writeRoots, p); err != nil {
			return nil, fmt.Errorf("config: write_roots: %v", err)
		}
	}
	for _, p := range exec {
		if err := addAbs(&execRoots, p); err != nil {
			return nil, fmt.Errorf("config: exec_roots: %v", err)
		}
	}
	for _, p := range runtime {
		if err := addAbs(&runtimeRoots, p); err != nil {
			return nil, fmt.Errorf("config: runtime_read_roots: %v", err)
		}
	}
	for _, p := range skillDirs {
		if err := addAbs(&skillRoots, p); err != nil {
			return nil, fmt.Errorf("config: skills.dirs: %v", err)
		}
	}

	bt, err := time.ParseDuration(cfg.Bash.Timeout)
	if err != nil {
		return nil, fmt.Errorf("config: bash.timeout: %v", err)
	}
	wt, err := time.ParseDuration(cfg.Web.FetchTimeout)
	if err != nil {
		return nil, fmt.Errorf("config: web.fetch_timeout: %v", err)
	}

	// API key: inline key wins, else the named environment variable.
	key := cfg.Provider.APIKey
	if key == "" {
		key = os.Getenv(cfg.Provider.APIKeyEnv)
	}
	res := &Resolved{
		Cfg:           *cfg,
		Cwd:           cwd,
		Provider:      cfg.Provider,
		ReadRoots:     readRoots,
		WriteRoots:    writeRoots,
		ExecRoots:     execRoots,
		RuntimeRead:   runtimeRoots,
		SkillDirs:     skillRoots,
		BashTimeout:   bt,
		WebTimeout:    wt,
		APIKey:        key,
		APIKeyPresent: key != "",
		ProviderURL:   cfg.Provider.BaseURL,
		ProviderLocal: cfg.Provider.BaseURL != "" && isLocalURL(cfg.Provider.BaseURL),
	}
	return res, nil
}
