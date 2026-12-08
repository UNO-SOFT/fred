// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package config

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeUserCfg writes a user-level config under a fresh XDG_CONFIG_HOME.
func writeUserCfg(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if body != "" {
		if err := os.MkdirAll(filepath.Join(dir, "fred"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fred", "config.toml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeProjectCfg(t *testing.T, cwd, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cwd, ".fred.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// resolve loads the user/project configuration and resolves it, exactly as
// the program does. Load returns the merged *Config; Resolve returns the
// runtime *Resolved view whose fields (Provider, ProviderName, APIKey,
// ProviderLocal, ProviderSource) these tests assert on.
func resolveCfg(t *testing.T, explicit, cwd, providerName string) *Resolved {
	t.Helper()
	cfg, err := Load(context.Background(), explicit, cwd)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	res, err := cfg.Resolve(context.Background(), cwd, providerName)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return res
}

func TestLoad_TOMLOnlyAndMerge(t *testing.T) {
	writeUserCfg(t, `
[provider]
kind = "openai"
model = "gpt-4o-mini"
base_url = "https://api.openai.com/v1"
`)
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[provider]
model = "local-model"
`)
	res := resolveCfg(t, "", cwd, "")
	if res.Provider.Kind != "openai" {
		t.Errorf("kind = %q, want openai (inherited from user)", res.Provider.Kind)
	}
	if res.Provider.Model != "local-model" {
		t.Errorf("model = %q, want local-model (project override)", res.Provider.Model)
	}
	if res.Provider.BaseURL != "https://api.openai.com/v1" {
		t.Errorf("base_url = %q, want inherited", res.Provider.BaseURL)
	}
	if res.ProviderSource != "project .fred.toml" {
		t.Errorf("provider source = %q, want project .fred.toml", res.ProviderSource)
	}
}

func TestLoad_YAMLIgnored(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	// A YAML project file must NOT be picked up (fred is TOML-only).
	if err := os.WriteFile(filepath.Join(cwd, ".fred.yaml"),
		[]byte("provider:\n  model: should-not-load\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := resolveCfg(t, "", cwd, "")
	if res.Provider.Model != "gpt-4o-mini" {
		t.Errorf("model = %q, want default (yaml ignored)", res.Provider.Model)
	}
}

func TestLocalOnly_FailClosed(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[provider]
kind = "openai"
model = "gpt-4o-mini"
base_url = "https://api.openai.com/v1"
local_only = true
`)
	if _, err := Load(context.Background(), "", cwd); err == nil {
		t.Fatal("expected fail-closed error for local_only + cloud base_url, got nil")
	}
}

func TestLocalOnly_LocalOK(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[provider]
kind = "openai"
model = "llama3"
base_url = "http://127.0.0.1:11434/v1"
local_only = true
`)
	res := resolveCfg(t, "", cwd, "")
	if !res.ProviderLocal {
		t.Error("ProviderLocal = false, want true for loopback base_url")
	}
}

func TestLocalOnly_RequiresBaseURL(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[provider]
local_only = true
`)
	if _, err := Load(context.Background(), "", cwd); err == nil {
		t.Fatal("expected error: local_only without base_url must fail closed")
	}
}

func TestProviderPinning_InlineKeyWins(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	t.Setenv("OPENAI_API_KEY", "from-env")
	writeProjectCfg(t, cwd, `
[provider]
kind = "openai"
model = "llama3"
base_url = "http://localhost:8080/v1"
api_key = "inline-key"
`)
	res := resolveCfg(t, "", cwd, "")
	if res.APIKey != "inline-key" {
		t.Errorf("APIKey = %q, want inline-key (inline wins over env)", res.APIKey)
	}
	if !res.ProviderLocal {
		t.Error("localhost base_url should be local")
	}
}

func TestRootValidation_FailClosed(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[sandbox]
read_roots = ["/"]
`)
	if _, err := Load(context.Background(), "", cwd); err == nil {
		t.Fatal("expected error: root \"/\" must be rejected")
	}
}

func TestMCPValidation(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[[mcp_servers]]
name = "Bad Name"
command = "x"
`)
	if _, err := Load(context.Background(), "", cwd); err == nil {
		t.Fatal("expected error: invalid mcp server name")
	}

	cwd2 := t.TempDir()
	writeProjectCfg(t, cwd2, `
[[mcp_servers]]
name = "good"
command = "x"
tcp_ports = [99999]
`)
	if _, err := Load(context.Background(), "", cwd2); err == nil {
		t.Fatal("expected error: invalid mcp tcp port")
	}
}

// TestNamedProviders covers selection of configured [providers.<name>] tables.
func TestNamedProviders(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[providers.local]
kind = "openai"
model = "llama3"
base_url = "http://localhost:11434/v1"
api_key = "local-key"
[providers.cloud]
kind = "openai"
model = "gpt-4o-mini"
base_url = "https://api.openai.com/v1"
api_key = "cloud-key"
default = true
`)

	res := resolveCfg(t, "", cwd, "")
	if res.ProviderName != "cloud" || res.Provider.Model != "gpt-4o-mini" {
		t.Fatalf("default provider = %s/%s, want cloud/gpt-4o-mini", res.ProviderName, res.Provider.Model)
	}
	if got := strings.Join(res.ProviderNames(), ","); got != "cloud,local" {
		t.Errorf("ProviderNames = %q, want cloud,local", got)
	}

	res, err := LoadWithProvider(context.Background(), "", cwd, "local")
	if err != nil {
		t.Fatalf("LoadWithProvider: %v", err)
	}
	if res.ProviderName != "local" || res.Provider.Model != "llama3" || !res.ProviderLocal {
		t.Fatalf("selected provider = %s/%s, local=%v", res.ProviderName, res.Provider.Model, res.ProviderLocal)
	}
	if res.APIKey != "local-key" {
		t.Errorf("APIKey = %q, want local-key", res.APIKey)
	}
	_, err = res.SelectProvider("cloud")
	if err != nil {
		t.Fatalf("SelectProvider: %v", err)
	}
	if res.ProviderName != "cloud" || res.Provider.Model != "gpt-4o-mini" || res.APIKey != "cloud-key" {
		t.Fatalf("after switch = %s/%s, key=%s", res.ProviderName, res.Provider.Model, res.APIKey)
	}
	// Switching must not modify Cfg.Providers: a later switch back works.
	_, err = res.SelectProvider("local")
	if err != nil || res.APIKey != "local-key" {
		t.Fatalf("switch back: %v, key=%s", err, res.APIKey)
	}
}

func TestSelectModel(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[providers.local]
kind = "openai"
model = "llama3"
base_url = "http://localhost:11434/v1"
api_key = "local-key"
`)
	res := resolveCfg(t, "", cwd, "")
	if res.ProviderName != "local" || res.Provider.Model != "llama3" {
		t.Fatalf("initial = %s/%s, want local/llama3", res.ProviderName, res.Provider.Model)
	}

	pc, err := res.SelectModel("llama4")
	if err != nil {
		t.Fatalf("SelectModel: %v", err)
	}
	// The active view and the named table both carry the new model.
	if res.Provider.Model != "llama4" || pc.Model != "llama4" {
		t.Errorf("after switch = %s/%s, want llama4", res.Provider.Model, pc.Model)
	}
	if got := res.Cfg.Providers["local"].Model; got != "llama4" {
		t.Errorf("named table model = %q, want llama4 (so /provider listings agree)", got)
	}
	// Everything else is untouched.
	if res.Provider.Kind != "openai" || res.Provider.BaseURL != "http://localhost:11434/v1" ||
		res.APIKey != "local-key" || !res.ProviderLocal {
		t.Errorf("endpoint changed on a model switch: %+v", res.Provider)
	}

	// Whitespace is trimmed; an empty or blank model is rejected.
	if _, err := res.SelectModel("  llama5  "); err != nil || res.Provider.Model != "llama5" {
		t.Errorf("SelectModel(whitespace): %v, model=%s", err, res.Provider.Model)
	}
	for _, bad := range []string{"", "   "} {
		if _, err := res.SelectModel(bad); err == nil {
			t.Errorf("SelectModel(%q) should reject an empty model", bad)
		}
	}
	if res.Provider.Model != "llama5" {
		t.Errorf("rejected switch changed the model: %s", res.Provider.Model)
	}
}

func TestLoadWithProvider_Unknown(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, "[providers.a]\nmodel = \"m\"\n")
	if _, err := LoadWithProvider(context.Background(), "", cwd, "bogus"); err == nil ||
		!strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("LoadWithProvider(bogus) error = %v, want unknown provider", err)
	}
}

// context_window defaults to 128000 and can be set (a negative value
// disables automatic compaction).
func TestContextWindow(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	if got := resolveCfg(t, "", cwd, "").Provider.ContextWindow; got != 128000 {
		t.Errorf("default context window = %d, want 128000", got)
	}

	writeProjectCfg(t, cwd, "[provider]\ncontext_window = 200000\n")
	if got := resolveCfg(t, "", cwd, "").Provider.ContextWindow; got != 200000 {
		t.Errorf("context window = %d, want 200000", got)
	}

	writeProjectCfg(t, cwd, "[provider]\ncontext_window = -1\n")
	if got := resolveCfg(t, "", cwd, "").Provider.ContextWindow; got != -1 {
		t.Errorf("context window = %d, want -1 (disabled)", got)
	}
}

// The autorouter needs a model when enabled and a threshold in 1..5; the
// threshold defaults to 3.
func TestAutorouter(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()

	if got := resolveCfg(t, "", cwd, "").Cfg.Autorouter; got.Enabled || got.Threshold != 3 {
		t.Errorf("autorouter = %+v, want disabled with threshold 3", got)
	}

	writeProjectCfg(t, cwd, "[autorouter]\nenabled = true\nmodel = \"small\"\n")
	got := resolveCfg(t, "", cwd, "").Cfg.Autorouter
	if !got.Enabled || got.Model != "small" || got.Threshold != 3 {
		t.Errorf("autorouter = %+v, want enabled/small/3", got)
	}

	writeProjectCfg(t, cwd, "[autorouter]\nenabled = true\nmodel = \"small\"\nthreshold = 5\n")
	if got := resolveCfg(t, "", cwd, "").Cfg.Autorouter.Threshold; got != 5 {
		t.Errorf("threshold = %d, want 5", got)
	}

	writeProjectCfg(t, cwd, "[autorouter]\nenabled = true\n")
	if _, err := Load(context.Background(), "", cwd); err == nil {
		t.Error("enabled autorouter without a model was accepted")
	}

	writeProjectCfg(t, cwd, "[autorouter]\nenabled = true\nmodel = \"small\"\nthreshold = 6\n")
	if _, err := Load(context.Background(), "", cwd); err == nil {
		t.Error("threshold 6 was accepted")
	}

	writeProjectCfg(t, cwd, "[autorouter]\nmodel = \"small\"\n")
	if _, err := Load(context.Background(), "", cwd); err != nil {
		t.Errorf("disabled autorouter with a model should load: %v", err)
	}
}

func TestExplicitConfig(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	exp := filepath.Join(t.TempDir(), "custom.toml")
	if err := os.WriteFile(exp, []byte("[provider]\nmodel = \"explicit-model\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := resolveCfg(t, exp, cwd, "")
	if res.Provider.Model != "explicit-model" {
		t.Errorf("model = %q, want explicit-model", res.Provider.Model)
	}
	if res.ProviderSource != "explicit --config" {
		t.Errorf("source = %q, want explicit --config", res.ProviderSource)
	}
}

// TestResolve_GitWorktreeIndexWritable is the regression test for git
// commands failing in a session worktree: the worktree's .git is a gitfile
// pointing into the main checkout's .git/worktrees/<name> directory, which
// holds the index. Without granting that directory, git stash / add / commit
// fail with "index lock: Permission denied" under Landlock.
func TestResolve_GitWorktreeIndexWritable(t *testing.T) {
	writeUserCfg(t, "")

	// Build a repo with a linked worktree, like fred does. GIT_DIR and
	// friends must be cleared: the test may run inside a fred session
	// worktree, whose environment points git at that worktree, and
	// t.Setenv("") would export GIT_DIR="" which breaks git.
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR"} {
		t.Setenv(k, " ")
		os.Unsetenv(k)
	}
	main := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run(main, "init", "-b", "main")
	run(main, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	branch := "fred/gittest-" + filepath.Base(t.TempDir())
	run(main, "worktree", "add", "-b", branch, wt, "HEAD")

	gitDir := filepath.Join(main, ".git", "worktrees", "wt")
	if _, err := os.Stat(filepath.Join(gitDir, "index")); err != nil {
		t.Fatalf("worktree git dir has no index: %v", err)
	}

	res := resolveCfg(t, "", wt, "")
	has := func(list []string, p string) bool {
		for _, d := range list {
			if d == p {
				return true
			}
		}
		return false
	}
	if !has(res.WriteRoots, gitDir) {
		t.Errorf("WriteRoots = %v, want it to contain the worktree git dir %q (index lock)", res.WriteRoots, gitDir)
	}

	// ResolveGitDir itself: gitfile pointer, plain checkout, non-repo.
	if got := ResolveGitDir(wt); got != gitDir {
		t.Errorf("ResolveGitDir(worktree) = %q, want %q", got, gitDir)
	}
	if got := ResolveGitDir(main); got != filepath.Join(main, ".git") {
		t.Errorf("ResolveGitDir(main) = %q, want %q", got, filepath.Join(main, ".git"))
	}
	if got := ResolveGitDir(t.TempDir()); got != "" {
		t.Errorf("ResolveGitDir(non-repo) = %q, want empty", got)
	}

	// A plain checkout needs no extra root (its .git is inside the cwd).
	plain := resolveCfg(t, "", main, "")
	if has(plain.WriteRoots, filepath.Join(main, ".git")) {
		t.Errorf("WriteRoots = %v, want no extra .git root for a plain checkout", plain.WriteRoots)
	}
}

// TestResolve_GoDirsDoNotShadowDefaultRoots is the regression test for the
// File tool being unable to write in the session worktree: RunMaster fills
// GoCacheDirs before Resolve runs, and when those dirs decided whether the
// default root applies, the working directory (the worktree in a worktree
// session) silently lost its read and write grant.
func TestResolve_GoDirsDoNotShadowDefaultRoots(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[providers.local]
kind = "openai"
model = "llama3"
base_url = "http://localhost:11434/v1"
api_key = "local-key"
`)

	origCache, origRuntime := GoCacheDirs, GoRuntimeDirs
	GoCacheDirs = []string{filepath.Join(t.TempDir(), "gocache")}
	GoRuntimeDirs = []string{filepath.Join(t.TempDir(), "goroot")}
	defer func() { GoCacheDirs, GoRuntimeDirs = origCache, origRuntime }()

	res := resolveCfg(t, "", cwd, "")
	has := func(list []string, p string) bool {
		for _, d := range list {
			if d == p {
				return true
			}
		}
		return false
	}
	if !has(res.WriteRoots, cwd) {
		t.Errorf("WriteRoots = %v, want it to contain the working directory %q", res.WriteRoots, cwd)
	}
	if !has(res.ReadRoots, cwd) {
		t.Errorf("ReadRoots = %v, want it to contain the working directory %q", res.ReadRoots, cwd)
	}
	if !has(res.WriteRoots, GoCacheDirs[0]) {
		t.Errorf("WriteRoots = %v, want the Go cache dirs granted on top", res.WriteRoots)
	}
	if !has(res.ReadRoots, GoRuntimeDirs[0]) {
		t.Errorf("ReadRoots = %v, want the Go runtime dirs granted on top", res.ReadRoots)
	}
}
