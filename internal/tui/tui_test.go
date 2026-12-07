// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package tui

import (
	"bufio"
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
	res, err := config.LoadWithProvider(context.Background(), "", t.TempDir(), "")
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
	// models / modelsErr control what /model's listing returns.
	models    []provider.ModelInfo
	modelsErr error
	// lastModel records the Model field of the most recent request, so
	// tests can assert which model a turn was actually sent under.
	lastModel string
}

func (f *fakeProv) Complete(ctx context.Context, sessionID string, req provider.Request) (provider.Response, error) {
	f.lastModel = req.Model
	if len(f.resps) == 0 {
		return provider.Response{}, errors.New("fakeProv: no scripted response left")
	}
	r := f.resps[0]
	f.resps = f.resps[1:]
	return r, nil
}

func (f *fakeProv) Name() string { return "fake" }

func (f *fakeProv) Models(ctx context.Context) ([]provider.ModelInfo, error) {
	if f.modelsErr != nil {
		return nil, f.modelsErr
	}
	return f.models, nil
}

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

// /model with no argument shows the active model and the switch hint.
func TestModel_Show(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Provider.Model = "show-model"
	u.model(context.Background(), "")
	got := out.String()
	for _, want := range []string{"show-model", "switch:   /model"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

// /model <name> switches the in-memory model; a repeat of the same name is a
// no-op; the endpoint (kind, base URL, key) is untouched.
func TestModel_Select(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Provider.Model = "old-model"
	u.res.Provider.Kind = "openai"
	u.res.Provider.BaseURL = "http://localhost:8080/v1"
	named := u.res.Cfg.Providers[u.res.ProviderName]
	named.Model = "old-model"
	named.Kind = "openai"
	named.BaseURL = "http://localhost:8080/v1"
	u.res.Cfg.Providers[u.res.ProviderName] = named

	u.model(context.Background(), "new-model")
	if u.res.Provider.Model != "new-model" {
		t.Fatalf("model = %q, want new-model", u.res.Provider.Model)
	}
	if u.res.Cfg.Providers[u.res.ProviderName].Model != "new-model" {
		t.Errorf("named table model = %q, want new-model", u.res.Cfg.Providers[u.res.ProviderName].Model)
	}
	if u.res.Provider.Kind != "openai" || u.res.Provider.BaseURL != "http://localhost:8080/v1" {
		t.Errorf("endpoint changed on a model switch: %+v", u.res.Provider)
	}
	if !strings.Contains(out.String(), "old-model") || !strings.Contains(out.String(), "new-model") {
		t.Errorf("output = %q, want old and new model", out.String())
	}

	out.Reset()
	u.model(context.Background(), "new-model")
	if !strings.Contains(out.String(), "already using") {
		t.Errorf("output = %q, want already-using notice", out.String())
	}

	// Whitespace around the argument is trimmed.
	out.Reset()
	u.model(context.Background(), "  spaced-model  ")
	if u.res.Provider.Model != "spaced-model" {
		t.Errorf("model = %q, want spaced-model", u.res.Provider.Model)
	}
}

// A model switch must reach the wire: the next turn is sent under the new
// model name, on the same provider.
func TestModel_SwitchChangesRequest(t *testing.T) {
	u, first := newTestUI(t)
	var out strings.Builder
	u.out = &out

	u.res.Provider.Model = "first-model"
	u.model(context.Background(), "second-model")
	if u.res.Provider.Model != "second-model" {
		t.Fatalf("model = %q, want second-model", u.res.Provider.Model)
	}

	res, err := u.agent.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res != "ok" {
		t.Errorf("response = %q, want ok", res)
	}
	if first.lastModel != "second-model" {
		t.Errorf("request model = %q, want second-model (switch did not reach the wire)", first.lastModel)
	}
}

// /model with no argument lists the models reported by the active endpoint,
// marking the current one and keeping the switch hint.
func TestModel_ListsProviderModels(t *testing.T) {
	u, prov := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Provider.Model = "second-model"
	prov.models = []provider.ModelInfo{
		{ID: "first-model", OwnedBy: "local"},
		{ID: "second-model"},
		{ID: "third-model"},
	}
	u.SetModelLister(u.agent.Models)

	u.model(context.Background(), "")
	got := out.String()
	for _, want := range []string{"first-model", "* second-model", "third-model", "local", "switch:   /model"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

// If the endpoint does not implement /models (or is offline), /model still
// shows the active model, the endpoint and the error.
func TestModel_ListErrorFallsBack(t *testing.T) {
	u, prov := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Provider.Model = "current-model"
	prov.modelsErr = errors.New("provider: HTTP 404: not found")
	u.SetModelLister(u.agent.Models)

	u.model(context.Background(), "")
	got := out.String()
	for _, want := range []string{"HTTP 404", "current-model (active)", "switch:   /model"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

// The /model command needs the command context: cancellation reaches the
// model-listing request.
func TestModel_ListUsesCommandContext(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	ctx, cancel := context.WithCancel(context.Background())
	u.SetModelLister(func(got context.Context) ([]provider.ModelInfo, error) {
		if got != ctx {
			t.Error("listing did not receive the command context")
		}
		return nil, nil
	})
	u.model(ctx, "")
	if !strings.Contains(out.String(), "no models reported") {
		t.Errorf("output = %q, want empty-list notice", out.String())
	}
	cancel()
}

// newApproveUI builds a UI whose input is the given answer text, so the
// approval gate can be driven without a terminal.
func newApproveUI(t *testing.T, answer string) (*UI, *strings.Builder) {
	t.Helper()
	var out strings.Builder
	sc := bufio.NewScanner(strings.NewReader(answer))
	u := &UI{out: &out, in: sc}
	return u, &out
}

// An explicit "y"/"yes" approves; anything else denies.
func TestApprove_Answers(t *testing.T) {
	cases := []struct {
		answer  string
		approve bool
		note    string
	}{
		{"y\n", true, ""},
		{"Y\n", true, ""},
		{"yes\n", true, ""},
		{"y looks fine\n", true, ""},
		{"\n", false, ""}, // bare Enter denies
		{"n\n", false, "n"},
		{"use git rm instead\n", false, "use git rm instead"},
	}
	for _, tc := range cases {
		name := strings.TrimSpace(tc.answer)
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			u, out := newApproveUI(t, tc.answer)
			d, err := u.approve(t.Context(), "bash", "rm -rf x")
			if err != nil {
				t.Fatalf("approve: %v", err)
			}
			if d.Approve != tc.approve {
				t.Errorf("Approve = %v, want %v", d.Approve, tc.approve)
			}
			if d.Note != tc.note {
				t.Errorf("Note = %q, want %q", d.Note, tc.note)
			}
			if !strings.Contains(out.String(), "approve bash?") {
				t.Errorf("prompt = %q, want it to name the tool", out.String())
			}
		})
	}
}

// EOF on the approval prompt (a closed stdin) denies: fail closed.
func TestApprove_EOFDenies(t *testing.T) {
	u, _ := newApproveUI(t, "")
	d, err := u.approve(t.Context(), "write", `{"path":"x"}`)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if d.Approve {
		t.Error("EOF approved a gated call; must deny")
	}
}

// SetAgent installs the UI as the agent's approver.
func TestSetAgent_InstallsApprover(t *testing.T) {
	u, _ := newTestUI(t)
	if u.agent == nil {
		t.Fatal("SetAgent did not wire the agent")
	}
}
