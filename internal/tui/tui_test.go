// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/UNO-SOFT/fred/internal/agent"
	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/memory"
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

// /compact passes the optional note to the injected compactor and reports
// the result; the loop keeps running.
func TestCompact_Command(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	var gotNote string
	u.SetCompactor(func(_ context.Context, note string) (string, error) {
		gotNote = note
		_ = u.agent.Session().Replace(nil)
		return "the summary", nil
	})
	if u.runLine(context.Background(), "/compact focus on the failing test") {
		t.Error("/compact should not end the loop")
	}
	if gotNote != "focus on the failing test" {
		t.Errorf("note = %q", gotNote)
	}
	if !strings.Contains(out.String(), "context compacted") {
		t.Errorf("output = %q, want confirmation", out.String())
	}
}

// An empty context is reported, not an error.
func TestCompact_EmptyContext(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.SetCompactor(func(context.Context, string) (string, error) { return "", nil })
	u.runLine(context.Background(), "/compact")
	if !strings.Contains(out.String(), "nothing to compact") {
		t.Errorf("output = %q, want nothing-to-compact notice", out.String())
	}
}

// A compactor error is surfaced and the loop continues.
func TestCompact_ErrorSurfaced(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.SetCompactor(func(context.Context, string) (string, error) { return "", errors.New("boom") })
	u.runLine(context.Background(), "/compact")
	if !strings.Contains(out.String(), "boom") {
		t.Errorf("output = %q, want the error", out.String())
	}
}

// /context reports the estimated context size against the configured window.
func TestContext_Command(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Provider.ContextWindow = 1000
	if u.runLine(context.Background(), "/context") {
		t.Error("/context should not end the loop")
	}
	got := out.String()
	for _, want := range []string{"context: ~", "1000", "auto-compact at"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

// A disabled window is reported as such.
func TestContext_Disabled(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.res.Provider.ContextWindow = -1
	u.runLine(context.Background(), "/context")
	if !strings.Contains(out.String(), "automatic compaction disabled") {
		t.Errorf("output = %q, want disabled notice", out.String())
	}
}

// /todo prints the session checklist with status marks.
func TestTodo_Command(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	if err := u.agent.Session().SetTodo([]session.TodoItem{
		{Text: "done step", Status: "completed"},
		{Text: "next step", Status: "in_progress"},
	}); err != nil {
		t.Fatal(err)
	}
	if u.runLine(context.Background(), "/todo") {
		t.Error("/todo should not end the loop")
	}
	got := out.String()
	for _, want := range []string{"[x] done step", "[~] next step"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

// /memory lists or searches the durable memory fragments.
func TestMemory_Command(t *testing.T) {
	u, _ := newTestUI(t)
	mem := memory.NewStoreFiles(
		filepath.Join(t.TempDir(), "global.json"),
		filepath.Join(t.TempDir(), "project.json"),
	)
	if _, err := mem.Add(memory.Project, memory.Fragment{
		Type: "fact", Title: "build command", Content: "run make check",
	}); err != nil {
		t.Fatal(err)
	}
	u.agent.SetMemory(mem)
	var out strings.Builder
	u.out = &out
	if u.runLine(context.Background(), "/memory make") {
		t.Error("/memory should not end the loop")
	}
	if got := out.String(); !strings.Contains(got, "[fact] build command (project)") {
		t.Errorf("output %q does not contain the fragment", got)
	}
}

// Tool call lines show a short summary, never the full write/edit payload.
func TestShortDetail(t *testing.T) {
	for _, tc := range []struct {
		tool, args, want string
	}{
		{"read", `{"path":"internal/foo.go"}`, "internal/foo.go"},
		{"write", `{"path":"a.go","content":"SECRET CONTENT"}`, "a.go"},
		{"edit", `{"path":"a.go","old":"x","new":"y"}`, "a.go"},
		{"bash", `{"command":"go test ./..."}`, "go test ./..."},
		{"grep", `{"pattern":"TODO","path":"internal"}`, "TODO internal"},
		{"task", `{"subagent":"worker","description":"fix tests","prompt":"SECRET"}`, "worker: fix tests"},
		{"memory_save", `{"title":"build cmd","content":"SECRET"}`, "build cmd"},
		{"todo_write", `{"items":[{"text":"a"},{"text":"b"}]}`, "2 items"},
		{"unknown_tool", `{"a":1}`, `{"a":1}`},
	} {
		if got := shortDetail(tc.tool, tc.args); got != tc.want {
			t.Errorf("shortDetail(%s, %s) = %q, want %q", tc.tool, tc.args, got, tc.want)
		}
	}
	if got := shortDetail("read", "not json"); got != "not json" {
		t.Errorf("malformed args fallback = %q", got)
	}
	if got := shortDetail("read", `{}`); got != "" {
		t.Errorf("empty args = %q, want empty", got)
	}
}

// Thinking and pre-tool narration get their own labelled progress lines.
func TestEventLine_Thinking(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	u.eventLine(agent.Event{Kind: "thinking", Detail: "weighing\noptions"})
	u.eventLine(agent.Event{Kind: "message", Detail: "I will read the file."})
	u.eventLine(agent.Event{Kind: "call", Tool: "bash", Detail: `{"command":"make check"}`})
	got := out.String()
	for _, want := range []string{
		"[thinking] weighing options",
		"[model] I will read the file.",
		"-> bash make check",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}

// SetAgent wires the agent into the UI.
func TestSetAgent_WiresAgent(t *testing.T) {
	u, _ := newTestUI(t)
	if u.agent == nil {
		t.Fatal("SetAgent did not wire the agent")
	}
}

// The readline history lives under $XDG_STATE_HOME (or ~/.local/state).
func TestHistoryFile_HonorsXDGStateHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	want := filepath.Join(dir, "fred", "history")
	if got := historyFile(); got != want {
		t.Errorf("historyFile() = %q, want %q", got, want)
	}
}

// newReadline configures a persistent history and the fred prompt.
func TestNewReadline_Config(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	var out strings.Builder
	rl, err := newReadline(io.NopCloser(strings.NewReader("")), &out)
	if err != nil {
		t.Fatalf("newReadline: %v", err)
	}
	// Deliberately not closing: readline's ioloop goroutine reads the
	// instance config, and Close from the test would race with that startup
	// (a library issue; in the real UI Close happens after the loop ends).
	if got, want := rl.Config.Prompt, "fred> "; got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
	if got, want := rl.Config.HistoryFile, filepath.Join(dir, "fred", "history"); got != want {
		t.Errorf("history file = %q, want %q", got, want)
	}
	if rl.Config.HistoryLimit <= 0 {
		t.Errorf("history limit = %d, want > 0", rl.Config.HistoryLimit)
	}
}

// Without a terminal the UI keeps the scanner and never touches readline.
func TestNew_NonTTYUsesScanner(t *testing.T) {
	u, _ := newTestUI(t)
	if u.rl != nil {
		t.Error("non-TTY UI created a readline instance")
	}
	if u.in == nil {
		t.Error("non-TTY UI has no scanner")
	}
}

// /md renders a Markdown file; without color support the source is printed
// verbatim, so the same command works when stdout is redirected.
func TestMarkdown_Command(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.md")
	src := "# Notes\n\n- one\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	u := &UI{out: &out}
	u.command(context.Background(), "/md "+path)
	if got := out.String(); !strings.Contains(got, "# Notes") || !strings.Contains(got, "- one") {
		t.Errorf("output = %q, want the file source", got)
	}
}

func TestMarkdown_CommandUsage(t *testing.T) {
	var out strings.Builder
	u := &UI{out: &out}
	u.command(context.Background(), "/md")
	if !strings.Contains(out.String(), "usage") {
		t.Errorf("output = %q, want usage", out.String())
	}
}

// blockProv blocks in Complete until the turn context is done: it stands in
// for a long-running model call that the user interrupts with Ctrl-C.
type blockProv struct {
	started chan struct{}
	once    sync.Once
}

func (p *blockProv) Complete(ctx context.Context, _ string, _ provider.Request) (provider.Response, error) {
	p.once.Do(func() { close(p.started) })
	<-ctx.Done()
	return provider.Response{}, ctx.Err()
}

func (p *blockProv) Models(context.Context) ([]provider.ModelInfo, error) {
	return nil, errors.New("blockProv: no models")
}

func (p *blockProv) Name() string { return "block" }

// TestTurn_InterruptCancelsOnlyTheTurn verifies the fix for Ctrl-C killing
// the whole session: an interrupted turn reports "(interrupted)", the
// session context stays alive, and a subsequent turn runs normally.
func TestTurn_InterruptCancelsOnlyTheTurn(t *testing.T) {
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

	var out strings.Builder
	u := New(store, res, &out, false)
	bp := &blockProv{started: make(chan struct{})}
	a := agent.New(bp, tools.NewRegistry(), se, res)
	u.SetAgent(a)

	ctx := context.Background()
	done := make(chan struct{})
	go func() {
		defer close(done)
		u.turn(ctx, "hang please")
	}()

	<-bp.started  // the turn is in flight
	u.interrupt() // Ctrl-C: cancels the turn in flight, not the session
	<-done

	if got := out.String(); !strings.Contains(got, "(interrupted)") {
		t.Errorf("output = %q, want the interrupt notice", got)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("session context canceled by the interrupt: %v", err)
	}

	// A new prompt after the interrupted turn must start a fresh turn.
	a.SetProvider(&fakeProv{resps: []provider.Response{{Content: "ok"}}})
	u.turn(ctx, "try again")
	if got := out.String(); !strings.Contains(got, "ok") {
		t.Errorf("second turn output = %q, want a fresh answer", got)
	}
}

// A Ctrl-C at the prompt, with no turn running, must acknowledge the
// keystroke instead of dropping it silently — and must not cancel anything.
func TestInterrupt_NoTurnInFlight(t *testing.T) {
	var out strings.Builder
	u := &UI{out: &out}
	u.interrupt()
	if got := out.String(); !strings.Contains(got, "(no turn in flight)") {
		t.Errorf("output = %q, want the idle-prompt notice", got)
	}

	// The idle interrupt must not poison the session: a following turn
	// still runs to completion.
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
	u = New(store, res, &out, false)
	u.SetAgent(agent.New(&fakeProv{resps: []provider.Response{{Content: "ok"}}}, tools.NewRegistry(), se, res))

	ctx := context.Background()
	u.interrupt() // stray Ctrl-C between turns
	u.turn(ctx, "hi")
	if got := out.String(); !strings.Contains(got, "ok") {
		t.Errorf("output = %q, want the turn to run normally", got)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("session context canceled by the interrupt: %v", err)
	}
}

// A stats event prints as a [stats] progress line with the context size and
// the generation speed.
func TestEventLine_Stats(t *testing.T) {
	u, _ := newTestUI(t)
	var out strings.Builder
	u.out = &out
	st := agent.Stats{
		ContextTokens: 12345, Window: 128000,
		CompletionTokens: 212, Duration: 4 * time.Second,
	}
	u.eventLine(agent.Event{Kind: "stats", Detail: st.String(), Stats: &st})
	got := out.String()
	if !strings.HasPrefix(got, "  [stats] context ~12.3k/128k (9%)") {
		t.Errorf("output = %q, want a [stats] line with the context size", got)
	}
	if !strings.Contains(got, "212 tok in 4s = 53 tok/s") {
		t.Errorf("output = %q, want the token speed", got)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Errorf("output = %q, want a trailing newline", got)
	}
}
