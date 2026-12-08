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
//
// Several named providers can be configured in [providers.<name>] tables;
// one is marked default (or selected with --provider / /provider). The
// interactive "/provider" command switches between them at runtime.
package config

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/UNO-SOFT/fred/internal/memory"
	"github.com/pelletier/go-toml/v2"
)

var (
	GoCacheDirs, GoRuntimeDirs, GoRuntimeFiles []string

	RuntimeDirs = []string{
		"/etc", "/dev", "/proc", "/sys",
		"/lib", "/lib64", "/usr/lib", "/usr/lib64",
		"/usr/share",
		"/etc/profiles",
		"/bin", "/usr/bin", "/usr/sbin", "/sbin", "/usr/local/bin",
		"/nix/store", "/nix/var",
	}
	ExecDirs = []string{"/bin", "/usr/bin", "/usr/sbin", "/sbin", "/usr/local/bin"}
)

// Config is the fully merged fred configuration.
type Config struct {
	Providers      map[string]ProviderConfig `json:"providers"`
	providerSource string
	Sandbox        SandboxConfig     `json:"sandbox"`
	Bash           BashConfig        `json:"bash"`
	Skills         SkillsConfig      `json:"skills"`
	Memory         MemoryConfig      `json:"memory"`
	MCPServers     []MCPServerConfig `json:"mcp_servers"`
	Worktree       WorktreeConfig    `json:"worktree"`
	Web            WebConfig         `json:"web"`
	Autorouter     AutorouterConfig  `json:"autorouter"`
	Provider       ProviderConfig    `json:"provider"` // legacy single [provider] table
}

// WorktreeConfig controls per-session git worktrees. When enabled, a new or
// resumed session runs in its own worktree under Dir (default:
// .fred/worktrees in the repository); merging the branch back is left to
// the user.
type WorktreeConfig struct {
	Dir     string `json:"dir"`
	Enabled bool   `json:"enabled"`
}

// AutorouterConfig makes every turn first ask a small model how hard the
// request is. Easy requests (difficulty below Threshold) are answered by the
// small model; hard ones by the configured provider model.
type AutorouterConfig struct {
	Model     string `json:"model"`
	Threshold int    `json:"threshold"` // difficulty 1..5; default 3
	Enabled   bool   `json:"enabled"`
}

// ProviderConfig selects and pins the LLM endpoint.
//
// A project .fred.toml may set all of these to force one codebase onto a
// specific (local) provider, overriding the user-level default.
type ProviderConfig struct {
	Kind          string   `json:"kind"` // "openai" or "anthropic"
	Model         string   `json:"model"`
	BaseURL       string   `json:"base_url"`    // endpoint; set to a local address for local models
	APIKey        string   `json:"api_key"`     // inline key (optional; preferred over api_key_env when set)
	APIKeyEnv     string   `json:"api_key_env"` // env var holding the key (default per kind)
	APIKeyCommand []string `json:"api_key_command"`
	MaxTokens     int      `json:"max_tokens"`
	// ContextWindow is the model's context size in tokens, used to decide
	// when to compact automatically. Defaults to 128000; a negative value
	// disables automatic compaction.
	ContextWindow int  `json:"context_window"`
	LocalOnly     bool `json:"local_only"` // fail-closed: base_url must resolve to a local address
	Default       bool `json:"default"`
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
}

type BashConfig struct {
	Timeout   string `json:"timeout"`
	MaxOutput int    `json:"max_output"`
}

type WebConfig struct {
	FetchTimeout     string `json:"fetch_timeout"`
	FetchMaxBytes    int    `json:"fetch_max_bytes"`
	SearchMaxResults int    `json:"search_max_results"`
}

// MemoryConfig controls durable memory: how much of it is injected into the
// system prompt and how unaccessed fragments age.
type MemoryConfig struct {
	// Enabled injects the memory block into the system prompt (default true).
	Enabled bool `json:"enabled"`
	// Decay is "linear" (default) or "ebbinghaus" (per-type half-life).
	Decay string `json:"decay"`
	// Token budgets per injection layer: the most valuable fragments in
	// full, a one-line index of the next tier, and the guides.
	FullTokens    int `json:"full_tokens"`
	SummaryTokens int `json:"summary_tokens"`
	GuideTokens   int `json:"guide_tokens"`
	// Entry caps per layer, independent of the token budgets.
	FullCount    int `json:"full_count"`
	SummaryCount int `json:"summary_count"`
	GuideCount   int `json:"guide_count"`
}

type SkillsConfig struct {
	// Dirs, when set, replaces the default skill directories (the project
	// .fred/skills and the user config skills dir).
	Dirs []string `json:"dirs"`
}

// MCPServerConfig describes one stdio MCP server.
type MCPServerConfig struct {
	Env        map[string]string `json:"env"`
	Name       string            `json:"name"`
	Command    string            `json:"command"`
	Args       []string          `json:"args"`
	ReadRoots  []string          `json:"read_roots"`
	WriteRoots []string          `json:"write_roots"`
	TCP        []uint16          `json:"tcp_ports"`
}

// Resolved is the validated, absolute-path form of Config used at runtime.
type Resolved struct {
	// Worktree is set when this session runs in its own git worktree.
	Worktree *WorktreeInfo
	Cwd      string
	APIKey   string

	// Provider banner / locality (for the startup banner and fail-closed).
	ProviderURL    string
	ProviderSource string // "explicit --config", "project .fred.toml", "user config", or "default"

	// ProviderName is the name of the selected provider in Cfg.Providers
	// ("default" when no named table was used).
	ProviderName string

	ReadRoots   []string // absolute, deduped
	WriteRoots  []string // absolute, deduped
	ExecRoots   []string // absolute, deduped (execute+read)
	RuntimeRead []string // absolute, deduped (read-only system dirs)
	SkillDirs   []string // absolute, deduped

	Cfg      Config
	Provider ProviderConfig

	BashTimeout   time.Duration
	WebTimeout    time.Duration
	APIKeyPresent bool

	ProviderLocal bool
}

// WorktreeInfo describes the git worktree backing a session.
type WorktreeInfo struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	Main    string `json:"main"`
	Session string `json:"session"`
	// GitDir is the per-worktree git directory in the main checkout
	// (resolved from the worktree's .git gitfile). The worktree's index,
	// refs and logs live there; config.Resolve grants it write access so
	// git (stash, commit, …) works inside the sandbox. It may be empty
	// when it could not be determined at setup time.
	GitDir string `json:"git_dir,omitempty"`
}

// ResolveGitDir reads the .git entry of dir and returns the git directory
// it points at: the absolute path named in a "gitdir: …" gitfile (a linked
// worktree), or the real .git directory of a plain checkout. It returns an
// empty string when dir is not a git repository or the entry cannot be
// determined; callers treat that as "no extra grant needed".
func ResolveGitDir(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err == nil {
		s := strings.TrimSpace(string(data))
		rest, ok := strings.CutPrefix(s, "gitdir:")
		if !ok {
			return "" // not a gitfile pointer
		}
		target := strings.TrimSpace(rest)
		if target == "" {
			return ""
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		return filepath.Clean(target)
	}
	if fi, err := os.Stat(filepath.Join(dir, ".git")); err == nil && fi.IsDir() {
		return filepath.Join(dir, ".git")
	}
	return ""
}

// Load reads and merges configuration from the given sources.
//
// The order of sources is lowest to highest precedence:
// user file, project file, explicit file.
func Load(ctx context.Context, explicit string, cwd string) (*Config, error) {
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

	buf, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}
	var cfg Config
	if err = json.Unmarshal(buf, &cfg); err != nil {
		return nil, fmt.Errorf("config: %v", err)
	}

	// Support the legacy single [provider] table as an alias for
	// [providers.default], so old configs keep working alongside named ones.
	if legacy, ok := merged["provider"].(map[string]any); ok && len(legacy) > 0 {
		if _, named := merged["providers"]; named {
			return nil, fmt.Errorf("config: cannot use both [provider] and [providers.<name>] tables")
		}
		if cfg.Providers == nil {
			cfg.Providers = map[string]ProviderConfig{}
		}
		cfg.Providers["default"] = cfg.Provider
	}

	// A config with no provider tables uses a single implicit default
	// provider (the legacy [provider] table is mapped to the same name).
	if len(cfg.Providers) == 0 {
		cfg.Providers = map[string]ProviderConfig{"default": {}}
	}

	applyDefaults(&cfg)
	if err := validate(&cfg); err != nil {
		return nil, err
	}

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
	cfg.providerSource = providerSource
	return &cfg, nil
}

func (cfg *Config) Resolve(ctx context.Context, cwd, providerName string) (*Resolved, error) {
	if providerName == "" {
		providerName = defaultProviderName(cfg)
	}
	if _, ok := cfg.Providers[providerName]; !ok {
		return nil, fmt.Errorf("config: unknown provider %q (available: %s)", providerName, strings.Join(providerNames(cfg), ", "))
	}
	res, err := resolve(ctx, cfg, cwd, providerName)
	if err != nil {
		return nil, err
	}
	res.ProviderSource = cfg.providerSource
	return res, nil
}

// LoadWithProvider is like Load but starts with a named provider selected.
// An unknown name is an error rather than silently falling back, so a typo
// in --provider cannot send a sensitive prompt to a different endpoint.
func LoadWithProvider(ctx context.Context, explicit, cwd, providerName string) (*Resolved, error) {
	cfg, err := Load(ctx, explicit, cwd)
	if err != nil {
		return nil, err
	}
	return cfg.Resolve(ctx, cwd, providerName)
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

func (p *ProviderConfig) applyDefaults() {
	if p.Kind == "" {
		p.Kind = "openai"
	}
	if p.APIKeyEnv == "" {
		if p.Kind == "anthropic" {
			p.APIKeyEnv = "ANTHROPIC_API_KEY"
		} else {
			p.APIKeyEnv = "OPENAI_API_KEY"
		}
	}
	if p.Model == "" {
		if p.Kind == "anthropic" {
			p.Model = "claude-sonnet-4-20250514"
		} else {
			p.Model = "gpt-4o-mini"
		}
	}
	if p.MaxTokens <= 0 {
		p.MaxTokens = 8192
	}
	if p.ContextWindow == 0 {
		p.ContextWindow = 128000
	}
}

// DefaultContextWindow is the assumed context size (in tokens) when the
// config does not set provider.context_window. Compaction triggers at 80%.
const DefaultContextWindow = 128000

func applyDefaults(cfg *Config) {
	for k, p := range cfg.Providers {
		p.applyDefaults()
		cfg.Providers[k] = p
	}
	if cfg.Autorouter.Threshold == 0 {
		cfg.Autorouter.Threshold = 3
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
	if cfg.Memory.Decay == "" {
		cfg.Memory.Decay = string(memory.DecayLinear)
	}
	d := memory.InjectDefaults()
	if cfg.Memory.FullTokens == 0 {
		cfg.Memory.FullTokens = d.FullTokens
	}
	if cfg.Memory.SummaryTokens == 0 {
		cfg.Memory.SummaryTokens = d.SummaryTokens
	}
	if cfg.Memory.GuideTokens == 0 {
		cfg.Memory.GuideTokens = d.GuideTokens
	}
	if cfg.Memory.FullCount == 0 {
		cfg.Memory.FullCount = d.FullCount
	}
	if cfg.Memory.SummaryCount == 0 {
		cfg.Memory.SummaryCount = d.SummaryCount
	}
	if cfg.Memory.GuideCount == 0 {
		cfg.Memory.GuideCount = d.GuideCount
	}
}

func (p ProviderConfig) validate() error {
	switch p.Kind {
	case "openai", "anthropic":
	default:
		return fmt.Errorf("config: provider.kind must be \"openai\" or \"anthropic\", got %q", p.Kind)
	}
	if p.Model == "" {
		return fmt.Errorf("config: provider.model is required")
	}
	if p.LocalOnly {
		if p.BaseURL == "" {
			return fmt.Errorf("config: provider.local_only = true requires provider.base_url to be set to a local address")
		}
		if !isLocalURL(p.BaseURL) {
			return fmt.Errorf("config: provider.local_only = true but base_url %q is not a local address; refusing to run", p.BaseURL)
		}
	}
	return nil
}

func validate(cfg *Config) error {
	if len(cfg.Providers) == 0 {
		return fmt.Errorf("config: at least one provider is required")
	}
	for k, p := range cfg.Providers {
		if err := p.validate(); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	if cfg.Autorouter.Enabled {
		if strings.TrimSpace(cfg.Autorouter.Model) == "" {
			return fmt.Errorf("config: autorouter.model is required when autorouter.enabled = true")
		}
		if cfg.Autorouter.Threshold < 1 || cfg.Autorouter.Threshold > 5 {
			return fmt.Errorf("config: autorouter.threshold must be between 1 and 5, got %d", cfg.Autorouter.Threshold)
		}
	}

	for _, r := range append(append([]string{}, cfg.Sandbox.ReadRoots...), cfg.Sandbox.WriteRoots...) {
		if r == "/" {
			return fmt.Errorf("config: root %q is not allowed (refusing to grant whole-filesystem access)", r)
		}
		if strings.Contains(r, "..") {
			return fmt.Errorf("config: root %q must not contain \"..\"", r)
		}
	}
	switch memory.DecayModel(cfg.Memory.Decay) {
	case memory.DecayLinear, memory.DecayEbbinghaus:
	default:
		return fmt.Errorf("config: memory.decay must be \"linear\" or \"ebbinghaus\", got %q", cfg.Memory.Decay)
	}
	for _, b := range []struct {
		v    int
		name string
	}{
		{cfg.Memory.FullTokens, "memory.full_tokens"},
		{cfg.Memory.SummaryTokens, "memory.summary_tokens"},
		{cfg.Memory.GuideTokens, "memory.guide_tokens"},
		{cfg.Memory.FullCount, "memory.full_count"},
		{cfg.Memory.SummaryCount, "memory.summary_count"},
		{cfg.Memory.GuideCount, "memory.guide_count"},
	} {
		if b.v < 0 {
			return fmt.Errorf("config: %s must not be negative, got %d", b.name, b.v)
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
			return fmt.Errorf("config: mcp server %q: invalid tcp port %d", s.Name, p)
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

func (p *ProviderConfig) resolve(ctx context.Context) {
	if p.APIKey != "" {
		return
	}
	// API key: inline key wins, else the named environment variable.
	if p.APIKey = os.Getenv(p.APIKeyEnv); p.APIKey != "" {
		slog.Info("APIKey by", "env", p.APIKeyEnv)
		return
	}
	if len(p.APIKeyCommand) == 0 {
		if !p.LocalOnly {
			slog.Warn("no APIKeyCommand")
		}
		return
	}
	if b, err := exec.CommandContext(ctx, p.APIKeyCommand[0], p.APIKeyCommand[1:]...).Output(); err != nil {
		slog.Error("run", "cmd", p.APIKeyCommand, "error", err)
	} else if b = bytes.TrimSpace(b); len(b) == 0 {
		slog.Debug("empty")
	} else {
		p.APIKey = string(bytes.TrimSpace(b))
	}
}

// resolve turns relative paths into absolute ones (relative to cwd) and
// parses durations.
func resolve(ctx context.Context, cfg *Config, cwd, providerName string) (*Resolved, error) {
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
	// The default root ("." = the working directory, which in a worktree
	// session is the worktree) applies when the user configured none. The
	// Go toolchain dirs are always granted on top, so they must not decide
	// whether the default kicks in: RunMaster fills them before Resolve
	// runs, and letting them shadow the default would leave the working
	// directory without any read/write grant.
	read := append([]string(nil), cfg.Sandbox.ReadRoots...)
	if len(read) == 0 {
		read = []string{"."}
	}
	read = append(read, GoRuntimeDirs...)
	write := append([]string(nil), cfg.Sandbox.WriteRoots...)
	if len(write) == 0 {
		write = []string{"."}
	}
	write = append(write, GoCacheDirs...)

	// A session running in its own git worktree keeps its git metadata
	// (index, per-worktree refs, logs, HEAD) in the main checkout's
	// .git/worktrees/<name> directory, not in the worktree itself. Without
	// that directory in the write roots, git commands that write the index
	// (git stash, git add, git commit, …) fail with "index lock …:
	// Permission denied" under Landlock. Grant it here so it lands in both
	// the config-derived WriteRoots and the master policy. For a plain
	// checkout the git directory is <cwd>/.git, already covered by the
	// working-directory grant, so no extra root is added.
	if gitDir := ResolveGitDir(cwd); gitDir != "" && gitDir != filepath.Join(cwd, ".git") {
		write = append(write, gitDir)
	}

	// Runtime directories that any sandboxed child needs to read.
	runtime := append(append([]string(nil), RuntimeDirs...), GoRuntimeDirs...)
	if home != "" {
		runtime = append(runtime, home) // dotfiles, .gitconfig etc.
	}
	runtime = append(runtime, cfg.Sandbox.RuntimeReadRoots...)

	// Exec roots: runtime exec directories plus everything on $PATH
	// (resolved, because Landlock matches resolved paths).
	exec := append([]string(nil), ExecDirs...)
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
		*dst = append(*dst, a)
		return nil
	}
	// addAbsResolved adds the absolute path plus its symlink-resolved form,
	// like the exec roots below. Landlock matches resolved paths, so a root
	// reached through a symlink (a linked project dir, /tmp on macOS) would
	// not be granted without the resolved form.
	addAbsResolved := func(dst *[]string, p string) error {
		if err := addAbs(dst, p); err != nil {
			return err
		}
		if r, err := filepath.EvalSymlinks((*dst)[len(*dst)-1]); err == nil {
			*dst = append(*dst, r)
		}
		return nil
	}

	for _, p := range read {
		if err := addAbsResolved(&readRoots, p); err != nil {
			return nil, fmt.Errorf("config: read_roots: %v", err)
		}
	}
	for _, p := range write {
		if err := addAbsResolved(&writeRoots, p); err != nil {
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

	bt, err := ParseDuration(cfg.Bash.Timeout)
	if err != nil {
		return nil, fmt.Errorf("config: bash.timeout: %w", err)
	}
	wt, err := ParseDuration(cfg.Web.FetchTimeout)
	if err != nil {
		return nil, fmt.Errorf("config: web.fetch_timeout: %v", err)
	}

	for k, p := range cfg.Providers {
		p.resolve(ctx)
		cfg.Providers[k] = p
	}
	p := cfg.Providers[providerName]
	res := &Resolved{
		Cfg:           *cfg,
		Cwd:           cwd,
		Provider:      p,
		ProviderName:  providerName,
		ReadRoots:     readRoots,
		WriteRoots:    writeRoots,
		ExecRoots:     execRoots,
		RuntimeRead:   runtimeRoots,
		SkillDirs:     skillRoots,
		BashTimeout:   bt,
		WebTimeout:    wt,
		APIKey:        p.APIKey,
		APIKeyPresent: p.APIKey != "",
		ProviderURL:   p.BaseURL,
		ProviderLocal: p.BaseURL != "" && isLocalURL(p.BaseURL),
	}
	return res, nil
}

// ProviderNames returns the configured provider names in display order:
// the default provider first, then the rest sorted by name.
func (r *Resolved) ProviderNames() []string { return providerNames(&r.Cfg) }

// NamedProvider returns the named provider config, with the same API key
// resolution applied at load time (inline/env/command).
func (r *Resolved) NamedProvider(name string) (ProviderConfig, bool) {
	p, ok := r.Cfg.Providers[name]
	return p, ok
}

// SelectProvider makes name the active provider. Only the in-memory
// configuration is changed: /provider does not rewrite the user's config file.
func (r *Resolved) SelectProvider(name string) (ProviderConfig, error) {
	p, ok := r.Cfg.Providers[name]
	if !ok {
		return ProviderConfig{}, fmt.Errorf("config: unknown provider %q", name)
	}
	// API keys were already resolved for every provider at load time.
	r.ProviderName = name
	r.Provider = p
	r.APIKey = p.APIKey
	r.APIKeyPresent = p.APIKey != ""
	r.ProviderURL = p.BaseURL
	r.ProviderLocal = p.BaseURL != "" && isLocalURL(p.BaseURL)
	return p, nil
}

// SelectModel switches the active provider's model name. Only the in-memory
// configuration is changed: /model does not rewrite the user's config file.
// The endpoint (kind, base URL, API key) is untouched — only the model sent
// in each request changes.
func (r *Resolved) SelectModel(model string) (ProviderConfig, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return ProviderConfig{}, fmt.Errorf("config: model name must not be empty")
	}
	// Update the named table so /provider round-trips and listings show the
	// new model, then refresh the active view.
	cur, ok := r.Cfg.Providers[r.ProviderName]
	if !ok {
		return ProviderConfig{}, fmt.Errorf("config: unknown provider %q", r.ProviderName)
	}
	cur.Model = model
	r.Cfg.Providers[r.ProviderName] = cur
	r.Provider = cur
	return r.Provider, nil
}

// IsDefaultProvider reports whether name is the configured default provider.
func (r *Resolved) IsDefaultProvider(name string) bool {
	return name == defaultProviderName(&r.Cfg)
}

func providerNames(cfg *Config) []string {
	def := defaultProviderName(cfg)
	names := make([]string, 0, len(cfg.Providers))
	for k := range cfg.Providers {
		if k != def {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	if def != "" {
		names = append([]string{def}, names...)
	}
	return names
}

// DefaultProviderModel returns the model of the default provider. It labels
// a session before the active provider is resolved.
func (cfg *Config) DefaultProviderModel() string {
	return cfg.Providers[defaultProviderName(cfg)].Model
}

func defaultProviderName(cfg *Config) string {
	for k, p := range cfg.Providers {
		if p.Default {
			return k
		}
	}
	for k, p := range cfg.Providers {
		if p.BaseURL != "" && isLocalURL(p.BaseURL) {
			return k
		}
	}
	for k := range cfg.Providers {
		return k
	}
	return ""
}

// masterTCPPorts returns the TCP ports the master must be allowed to
// connect to: 443 for HTTPS defaults (a provider kind with no base URL),
// every configured model endpoint's port (including providers selectable
// later with /provider), and the MCP servers' tcp_ports.
func (cfg *Config) TCPPorts() []uint16 {
	ports := map[uint16]bool{443: true} // HTTPS fallback for provider kinds.
	for _, pc := range cfg.Providers {
		if port, ok := providerPort(pc.BaseURL); ok {
			ports[port] = true
		}
	}
	for _, s := range cfg.MCPServers {
		for _, port := range s.TCP {
			if port > 0 && port <= 65535 {
				ports[uint16(port)] = true
			}
		}
	}
	out := make([]uint16, 0, len(ports))
	for port := range ports {
		out = append(out, port)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// providerPort returns the TCP port of an explicit provider base URL. URLs
// without an explicit port use the scheme default (443 for https, 80 for
// http); an empty URL is reported as not set, so the caller keeps its own
// default for that provider kind. Non-HTTP(S) schemes (e.g. unix sockets)
// need no TCP grant.
func providerPort(base string) (uint16, bool) {
	if base == "" {
		return 0, false
	}
	u, err := url.Parse(base)
	if err != nil {
		return 0, false
	}
	_, portStr, _ := net.SplitHostPort(u.Host)
	if portStr == "" {
		switch u.Scheme {
		case "http", "https":
			portStr = u.Port()
			if portStr == "" {
				if u.Scheme == "https" {
					portStr = "443"
				} else {
					portStr = "80"
				}
			}
		default:
			return 0, false
		}
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return 0, false
	}
	return uint16(port), true
}

func ParseDuration(s string) (time.Duration, error) {
	if bt, err := time.ParseDuration(s); err == nil {
		return bt, nil
	}
	if u, err := strconv.ParseUint(s, 10, 32); err != nil {
		return 0, fmt.Errorf("parse %s as duration: %w", s, err)
	} else {
		return time.Duration(u) * time.Second, nil
	}
}
