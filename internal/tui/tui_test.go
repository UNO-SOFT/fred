// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/agent"
	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// newTestUI builds a UI with a real agent backed by a fake provider that
// returns "ok" for any request. Only used so that runLine can route an agent
// turn without touching the network.
func newTestUI(t *testing.T) (*UI, *fakeProv) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	res, err := config.Load(context.Background(), "", t.TempDir())
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	se, err := store.Create("test-model")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	prov := &fakeProv{resps: []provider.Response{{Content: "ok"}}}
	a := agent.New(prov, tools.NewRegistry(), se, res)
	u := New(store, res, &strings.Builder{}, false)
	u.SetAgent(a)
	return u, prov
}

// fakeProv is a scripted provider: it returns queued responses in order.
type fakeProv struct {
	resps []provider.Response
}

func (f *fakeProv) Complete(ctx context.Context, sessionID string, req provider.Request) (provider.Response, error) {
	if len(f.resps) == 0 {
		return provider.Response{}, errors.New("fakeProv: no scripted response left")
	}
	r := f.resps[0]
	f.resps = f.resps[1:]
	return r, nil
}

func (f *fakeProv) Name() string { return "fake" }

// A "!" line must invoke the shell with the command after the "!", trimmed.
func TestEscape_RunsShellCommand(t *testing.T) {
	var got string
	u := &UI{shell: func(cmd string) error { got = cmd; return nil }}
	u.escape("!echo hello")
	if got != "echo hello" {
		t.Errorf("shell got %q, want %q", got, "echo hello")
	}
}

// Extra spaces after "!" are trimmed; internal spacing is preserved.
func TestEscape_TrimsLeadingSpaces(t *testing.T) {
	var got string
	u := &UI{shell: func(cmd string) error { got = cmd; return nil }}
	u.escape("!   ls -la  ")
	if got != "ls -la" {
		t.Errorf("shell got %q, want %q", got, "ls -la")
	}
}

// A bare "!" (no command) is a no-op: the shell is not invoked.
func TestEscape_EmptyIsNoop(t *testing.T) {
	called := false
	u := &UI{shell: func(cmd string) error { called = true; return nil }}
	u.escape("!")
	u.escape("!   ")
	if called {
		t.Error("shell invoked for an empty escape line")
	}
}

// A shell error (spawn failure, not a non-zero exit) is surfaced on the UI's
// output writer, not as a fatal error.
func TestEscape_ShellErrorSurfaced(t *testing.T) {
	var out strings.Builder
	u := &UI{
		out:   &out,
		shell: func(cmd string) error { return errors.New("no such shell") },
	}
	u.escape("!cmd")
	if !strings.Contains(out.String(), "no such shell") {
		t.Errorf("output = %q, want the shell error reported", out.String())
	}
}

// runLine must route a "!" line to the shell and a normal line to the agent;
// neither should end the loop.
func TestRunLoopLine_RoutesEscapeAndTurn(t *testing.T) {
	u, prov := newTestUI(t)
	shell := false
	u.shell = func(cmd string) error { shell = true; return nil }

	if u.runLine(context.Background(), "!ls") {
		t.Error("escape line should not end the loop")
	}
	if !shell {
		t.Error("escape line did not reach the shell")
	}

	if u.runLine(context.Background(), "hello") {
		t.Error("agent line should not end the loop")
	}
	// The agent turn consumed the one scripted response.
	if len(prov.resps) != 0 {
		t.Errorf("agent turn did not run; %d responses left", len(prov.resps))
	}
}

// A provider list shows the active/default markers and all configured names.
func TestProvider_List(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Cfg.Providers = map[string]config.ProviderConfig{
		"local": {Kind: "openai", Model: "llama3", BaseURL: "http://localhost:11434/v1"},
		"cloud": {Kind: "openai", Model: "gpt-4o", BaseURL: "https://api.openai.com/v1", Default: true},
	}
	u.res.Provider = u.res.Cfg.Providers["cloud"]
	u.res.ProviderName = "cloud"
	u.provider("")
	got := out.String()
	for _, want := range []string{"cloud", "local", "[default]", "llama3", "gpt-4o"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

// Selecting a named provider calls the injected switcher; the current name
// stays unchanged if the switcher fails and the error is reported.
func TestProvider_Select(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Cfg.Providers["local"] = config.ProviderConfig{Kind: "openai", Model: "llama3"}
	var got string
	u.SetProviderSwitch(func(name string) error { got = name; return nil })
	u.provider("local")
	if strings.Contains(out.String(), "not available") {
		t.Fatalf("provider switch failed: %s", out.String())
	}
	out.Reset()
	u.provider("  local  ")
	if got != "local" {
		t.Errorf("switcher got %q, want local", got)
	}
	if !strings.Contains(out.String(), "provider: local") {
		t.Errorf("output = %q, want confirmation", out.String())
	}
	got = ""
	u.SetProviderSwitch(func(string) error { return errors.New("boom") })
	out.Reset()
	u.provider("local")
	if !strings.Contains(out.String(), "boom") {
		t.Errorf("output = %q, want error", out.String())
	}
}

func TestProvider_Unknown(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.SetProviderSwitch(func(string) error { t.Fatal("switcher called"); return nil })
	u.provider("nope")
	if !strings.Contains(out.String(), "unknown provider") {
		t.Errorf("output = %q, want unknown provider", out.String())
	}
}

// /provider with no argument must not end the loop.
func TestRunLoopLine_Provider(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	if u.runLine(context.Background(), "/provider") {
		t.Error("/provider should not end the loop")
	}
	if !strings.Contains(out.String(), "providers") {
		t.Errorf("output = %q, want provider list", out.String())
	}
}

// Switching must replace the agent's provider, not just the label: the next
// turn goes to the newly selected endpoint.
func TestProvider_SwitchChangesAgentProvider(t *testing.T) {
	u, first := newTestUI(t)
	var out strings.Builder
	u.out = &out

	// A second provider table with a distinct fake provider.
	second := &fakeProv{resps: []provider.Response{{Content: "from-second"}}}
	u.res.Cfg.Providers["second"] = config.ProviderConfig{Kind: "openai", Model: "second-model"}
	u.SetProviderSwitch(func(name string) error {
		if _, err := u.res.SelectProvider(name); err != nil {
			return err
		}
		u.agent.SetProvider(second)
		return nil
	})
	u.provider("second")
	if u.res.ProviderName != "second" {
		t.Fatalf("ProviderName = %q, want second", u.res.ProviderName)
	}
	res, err := u.agent.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res != "from-second" {
		t.Errorf("response = %q, want from-second", res)
	}
	if len(second.resps) != 0 {
		t.Error("new provider did not serve the turn")
	}
	if len(first.resps) != 1 {
		t.Error("old provider was called after switching")
	}
}

// runLine must end the loop on /exit and must not invoke the shell.
func TestRunLoopLine_Exit(t *testing.T) {
	u, _ := newTestUI(t)
	shellCalled := false
	u.shell = func(cmd string) error { shellCalled = true; return nil }
	if !u.runLine(context.Background(), "/exit") {
		t.Error("/exit should end the loop")
	}
	if shellCalled {
		t.Error("shell ran for /exit")
	}
}
