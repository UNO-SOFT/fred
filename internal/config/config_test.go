// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package config

import (
	"os"
	"path/filepath"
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
[approval]
noninteractive = "approve"
`)
	res, err := Load("", cwd)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if res.Provider.Kind != "openai" {
		t.Errorf("kind = %q, want openai (inherited from user)", res.Provider.Kind)
	}
	if res.Provider.Model != "local-model" {
		t.Errorf("model = %q, want local-model (project override)", res.Provider.Model)
	}
	if res.Provider.BaseURL != "https://api.openai.com/v1" {
		t.Errorf("base_url = %q, want inherited", res.Provider.BaseURL)
	}
	if res.Cfg.Approval.Noninteractive != "approve" {
		t.Errorf("noninteractive = %q, want approve (project)", res.Cfg.Approval.Noninteractive)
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
	res, err := Load("", cwd)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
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
	if _, err := Load("", cwd); err == nil {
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
	res, err := Load("", cwd)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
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
	if _, err := Load("", cwd); err == nil {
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
	res, err := Load("", cwd)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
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
	if _, err := Load("", cwd); err == nil {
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
	if _, err := Load("", cwd); err == nil {
		t.Fatal("expected error: invalid mcp server name")
	}

	cwd2 := t.TempDir()
	writeProjectCfg(t, cwd2, `
[[mcp_servers]]
name = "good"
command = "x"
tcp_ports = [99999]
`)
	if _, err := Load("", cwd2); err == nil {
		t.Fatal("expected error: invalid mcp tcp port")
	}
}

func TestMCPGateDefault(t *testing.T) {
	writeUserCfg(t, "")

	// Unset gate: gated by default (fail-safe).
	cwd := t.TempDir()
	writeProjectCfg(t, cwd, `
[[mcp_servers]]
name = "a"
command = "x"
`)
	res, err := Load("", cwd)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !res.Cfg.MCPServers[0].GateEnabled() {
		t.Error("unset gate should be gated by default")
	}

	// Explicit gate = false: ungated.
	cwd2 := t.TempDir()
	writeProjectCfg(t, cwd2, `
[[mcp_servers]]
name = "b"
command = "x"
gate = false
`)
	res2, err := Load("", cwd2)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if res2.Cfg.MCPServers[0].GateEnabled() {
		t.Error("gate = false should disable the gate")
	}

	// Explicit gate = true: gated.
	cwd3 := t.TempDir()
	writeProjectCfg(t, cwd3, `
[[mcp_servers]]
name = "c"
command = "x"
gate = true
`)
	res3, err := Load("", cwd3)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !res3.Cfg.MCPServers[0].GateEnabled() {
		t.Error("gate = true should be gated")
	}
}

func TestExplicitConfig(t *testing.T) {
	writeUserCfg(t, "")
	cwd := t.TempDir()
	exp := filepath.Join(t.TempDir(), "custom.toml")
	if err := os.WriteFile(exp, []byte("[provider]\nmodel = \"explicit-model\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Load(exp, cwd)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if res.Provider.Model != "explicit-model" {
		t.Errorf("model = %q, want explicit-model", res.Provider.Model)
	}
	if res.ProviderSource != "explicit --config" {
		t.Errorf("source = %q, want explicit --config", res.ProviderSource)
	}
}
