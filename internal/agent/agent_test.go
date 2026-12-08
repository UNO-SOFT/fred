// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// fakeProv is a scripted provider: it returns queued responses in order.
type fakeProv struct {
	resps []provider.Response
	err   error
	calls int
	last  provider.Request
}

func (f *fakeProv) Complete(ctx context.Context, sessionID string, req provider.Request) (provider.Response, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return provider.Response{}, f.err
	}
	if len(f.resps) == 0 {
		return provider.Response{}, errors.New("fakeProv: no scripted response left")
	}
	r := f.resps[0]
	f.resps = f.resps[1:]
	return r, nil
}

func (f *fakeProv) Name() string { return "fake" }

func (f *fakeProv) Models(ctx context.Context) ([]provider.ModelInfo, error) {
	return []provider.ModelInfo{{ID: "fake-model"}}, nil
}

// fakeTool is a scriptable tool.
type fakeTool struct {
	name string
	out  string
	err  error
	runs int
}

func (f *fakeTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{Name: f.name, Description: "fake", Parameters: `{"type":"object"}`}
}

func (f *fakeTool) Run(ctx context.Context, args string) (string, error) {
	f.runs++
	return f.out, f.err
}

func testRes(t *testing.T) *config.Resolved {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	res, err := config.LoadWithProvider(context.Background(), "", t.TempDir(), "")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return res
}

func newSession(t *testing.T) *session.Session {
	t.Helper()
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	se, err := store.Create("test-model")
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	return se
}

func TestRun_FinalAnswerOnly(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "hello"}}}
	se := newSession(t)
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	out, err := a.Run(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != "hello" {
		t.Errorf("out = %q, want hello", out)
	}
	ms := se.Messages()
	if len(ms) != 2 {
		t.Fatalf("session has %d messages, want 2", len(ms))
	}
	if ms[0].Role != provider.RoleUser || ms[0].Content != "hi" {
		t.Errorf("first message = %+v, want user/hi", ms[0])
	}
	if ms[1].Role != provider.RoleAssistant || ms[1].Content != "hello" {
		t.Errorf("second message = %+v, want assistant/hello", ms[1])
	}
}

func TestRun_ToolLoop(t *testing.T) {
	tool := &fakeTool{name: "calc", out: "4"}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: []provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "calc", Arguments: `{"x":2}`}}},
		{Content: "done"},
	}}
	se := newSession(t)
	a := New(prov, reg, se, testRes(t))

	out, err := a.Run(context.Background(), "2+2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != "done" {
		t.Errorf("out = %q, want done", out)
	}
	if tool.runs != 1 {
		t.Errorf("tool ran %d times, want 1", tool.runs)
	}
	// The second request must carry the tool result under its original id.
	var toolMsg *provider.Message
	for i := range prov.last.Messages {
		if prov.last.Messages[i].Role == provider.RoleTool {
			toolMsg = &prov.last.Messages[i]
		}
	}
	if toolMsg == nil {
		t.Fatal("no tool message in second request")
	}
	if toolMsg.ToolCallID != "c1" {
		t.Errorf("tool_call_id = %q, want c1", toolMsg.ToolCallID)
	}
	if toolMsg.Content != "4" {
		t.Errorf("tool content = %q, want 4", toolMsg.Content)
	}
	// Session: user, assistant(toolcall), tool, assistant.
	ms := se.Messages()
	if len(ms) != 4 {
		t.Fatalf("session has %d messages, want 4", len(ms))
	}
	if ms[1].Role != provider.RoleAssistant || len(ms[1].ToolCalls) != 1 {
		t.Errorf("message 1 = %+v, want assistant with tool call", ms[1])
	}
}

func TestRun_UnknownTool(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c9", Name: "nope", Arguments: "{}"}}},
		{Content: "ok"},
	}}
	se := newSession(t)
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	if _, err := a.Run(context.Background(), "try nope"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var toolMsg *provider.Message
	for i := range prov.last.Messages {
		if prov.last.Messages[i].Role == provider.RoleTool {
			toolMsg = &prov.last.Messages[i]
		}
	}
	if toolMsg == nil {
		t.Fatal("no tool message in second request")
	}
	want := `<tool_call_error>unknown tool "nope"</tool_call_error>`
	if toolMsg.Content != want {
		t.Errorf("tool content = %q, want %q", toolMsg.Content, want)
	}
	if toolMsg.ToolCallID != "c9" {
		t.Errorf("tool_call_id = %q, want c9 (original id preserved)", toolMsg.ToolCallID)
	}
}

// lastToolMessage returns the final tool message in the request, or nil.
func lastToolMessage(ms []provider.Message) *provider.Message {
	var out *provider.Message
	for i := range ms {
		if ms[i].Role == provider.RoleTool {
			out = &ms[i]
		}
	}
	return out
}

func TestRun_ToolErrorIsData(t *testing.T) {
	tool := &fakeTool{name: "bash", err: errors.New("exit code: 127\ncommand not found")}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: []provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "bash", Arguments: "frobnicate"}}},
		{Content: "recovered"},
	}}
	se := newSession(t)
	a := New(prov, reg, se, testRes(t))

	out, err := a.Run(context.Background(), "frobnicate")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != "recovered" {
		t.Errorf("out = %q, want recovered", out)
	}
	var toolMsg *provider.Message
	for i := range prov.last.Messages {
		if prov.last.Messages[i].Role == provider.RoleTool {
			toolMsg = &prov.last.Messages[i]
		}
	}
	if toolMsg == nil || !strings.Contains(toolMsg.Content, "<tool_call_error>") ||
		!strings.Contains(toolMsg.Content, "exit code: 127") || !strings.Contains(toolMsg.Content, "</tool_call_error>") {
		t.Errorf("tool content = %+v, want <tool_call_error> with the error text", toolMsg)
	}
}

func TestRun_RoundLimit(t *testing.T) {
	tool := &fakeTool{name: "loop", out: "again"}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: make([]provider.Response, 0, maxRounds+2)}
	for i := 0; i < maxRounds+2; i++ {
		prov.resps = append(prov.resps, provider.Response{
			ToolCalls: []provider.ToolCall{{ID: "c", Name: "loop", Arguments: "{}"}},
		})
	}
	se := newSession(t)
	a := New(prov, reg, se, testRes(t))

	_, err := a.Run(context.Background(), "loop forever")
	if err == nil {
		t.Fatal("Run should fail at the round limit")
	}
	if !strings.Contains(err.Error(), "rounds") {
		t.Errorf("error = %v, want a round-limit message", err)
	}
	if prov.calls != maxRounds {
		t.Errorf("provider called %d times, want %d", prov.calls, maxRounds)
	}
}

func TestRun_ProviderErrorPropagates(t *testing.T) {
	prov := &fakeProv{err: errors.New("connection refused")}
	se := newSession(t)
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	_, err := a.Run(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "provider") {
		t.Fatalf("error = %v, want a provider error", err)
	}
}

func TestRun_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prov := &fakeProv{}
	se := newSession(t)
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	_, err := a.Run(ctx, "hi")
	if err == nil {
		t.Fatal("Run should fail on a canceled context")
	}
}

// Compact sends the transcript for summarization and replaces the session
// context with the summary.
func TestCompact_ReplacesContext(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "  the summary  "}}}
	se := newSession(t)
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "first request"})
	_ = se.Append(provider.Message{Role: provider.RoleAssistant, Content: "first answer"})
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	summary, err := a.Compact(context.Background(), "focus on tests")
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if summary != "the summary" {
		t.Errorf("summary = %q, want trimmed", summary)
	}
	msgs := se.Messages()
	if len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1 summary", len(msgs))
	}
	if msgs[0].Role != provider.RoleUser || !strings.Contains(msgs[0].Content, "the summary") {
		t.Errorf("summary message = %+v", msgs[0])
	}
	req := prov.last
	if len(req.Tools) != 0 {
		t.Errorf("compaction request carried tools: %d", len(req.Tools))
	}
	if len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Content, "first request") {
		t.Errorf("transcript not sent for summarization: %+v", req.Messages)
	}
	if !strings.Contains(req.Messages[0].Content, "focus on tests") {
		t.Errorf("extra instructions not sent: %q", req.Messages[0].Content)
	}
}

// A failed summarization call must leave the context untouched.
func TestCompact_ProviderErrorLeavesContext(t *testing.T) {
	prov := &fakeProv{err: errors.New("boom")}
	se := newSession(t)
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "keep me"})
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	if _, err := a.Compact(context.Background(), ""); err == nil {
		t.Fatal("Compact should fail when the provider fails")
	}
	if ms := se.Messages(); len(ms) != 1 || ms[0].Content != "keep me" {
		t.Errorf("context changed on failure: %+v", ms)
	}
}

// An empty context needs no summarization call.
func TestCompact_EmptyContext(t *testing.T) {
	prov := &fakeProv{}
	se := newSession(t)
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	summary, err := a.Compact(context.Background(), "")
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if summary != "" {
		t.Errorf("summary = %q, want empty", summary)
	}
	if prov.calls != 0 {
		t.Errorf("provider called %d times, want 0", prov.calls)
	}
}

// When the estimated context exceeds 80% of the window, Run summarizes the
// history before appending the new user message; the new message stays
// verbatim.
func TestAutoCompact_Triggers(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{
		{Content: "summary of earlier work"},
		{Content: "answer"},
	}}
	se := newSession(t)
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "old request"})
	_ = se.Append(provider.Message{Role: provider.RoleAssistant, Content: "old answer"})
	res := testRes(t)
	res.Provider.ContextWindow = 1 // threshold 0: any context triggers
	a := New(prov, tools.NewRegistry(), se, res)
	var events []Event
	a.OnEvents(func(e Event) { events = append(events, e) })

	out, err := a.Run(context.Background(), "new request")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out != "answer" {
		t.Errorf("out = %q, want answer", out)
	}
	msgs := se.Messages()
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want summary + new request + answer", len(msgs))
	}
	if !strings.Contains(msgs[0].Content, "summary of earlier work") {
		t.Errorf("first message is not the summary: %+v", msgs[0])
	}
	if msgs[1].Role != provider.RoleUser || msgs[1].Content != "new request" {
		t.Errorf("new request not preserved verbatim: %+v", msgs[1])
	}
	if msgs[2].Role != provider.RoleAssistant || msgs[2].Content != "answer" {
		t.Errorf("final answer = %+v", msgs[2])
	}
	if len(prov.last.Messages) != 3 ||
		!strings.Contains(prov.last.Messages[1].Content, "summary of earlier work") ||
		prov.last.Messages[2].Content != "new request" {
		t.Errorf("request context = %+v, want system + summary + new request", prov.last.Messages)
	}
	var sawCompact bool
	for _, e := range events {
		if e.Kind == "compact" {
			sawCompact = true
		}
	}
	if !sawCompact {
		t.Errorf("no compact event: %+v", events)
	}
}

// Below the threshold Run must not spend an extra provider call.
func TestAutoCompact_BelowThreshold(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "ok"}}}
	se := newSession(t)
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "small"})
	a := New(prov, tools.NewRegistry(), se, testRes(t))

	if _, err := a.Run(context.Background(), "hi"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if prov.calls != 1 {
		t.Errorf("provider calls = %d, want 1 (no compaction)", prov.calls)
	}
}

// A negative context_window disables automatic compaction.
func TestAutoCompact_Disabled(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "ok"}}}
	se := newSession(t)
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: strings.Repeat("x", 10000)})
	res := testRes(t)
	res.Provider.ContextWindow = -1
	a := New(prov, tools.NewRegistry(), se, res)

	if _, err := a.Run(context.Background(), "hi"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if prov.calls != 1 {
		t.Errorf("provider calls = %d, want 1 (compaction disabled)", prov.calls)
	}
}

// ContextStats reports a positive estimate and the configured window.
func TestContextStats(t *testing.T) {
	se := newSession(t)
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: strings.Repeat("x", 400)})
	res := testRes(t)
	res.Provider.ContextWindow = 1000
	a := New(&fakeProv{}, tools.NewRegistry(), se, res)

	tokens, window := a.ContextStats()
	if window != 1000 {
		t.Errorf("window = %d, want 1000", window)
	}
	if tokens < 100 {
		t.Errorf("tokens = %d, want at least the 400-char message's estimate", tokens)
	}
}

// A huge transcript is elided in the middle, keeping head and tail.
func TestTranscript_ElidesMiddle(t *testing.T) {
	big := strings.Repeat("a", compactTranscriptCap)
	tail := strings.Repeat("z", 100)
	s := transcript([]provider.Message{
		{Role: provider.RoleUser, Content: big},
		{Role: provider.RoleAssistant, Content: tail},
	})
	if !strings.Contains(s, "middle of the conversation omitted") {
		t.Error("large transcript was not elided")
	}
	if !strings.Contains(s, tail) {
		t.Error("tail of the transcript was lost")
	}
	if len([]rune(s)) > compactTranscriptCap+len([]rune("middle of the conversation omitted"))+16 {
		t.Errorf("elided transcript is still %d runes", len([]rune(s)))
	}
}

// The task tool runs a worker subagent with a role prompt and without the
// delegation or todo tools.
func TestTaskTool_Worker(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "work done"}}}
	reg := tools.NewRegistry()
	if err := reg.Add(&fakeTool{name: "calc", out: "4"}); err != nil {
		t.Fatal(err)
	}
	res := testRes(t)
	if err := reg.Add(NewTaskTool(prov, reg, res)); err != nil {
		t.Fatal(err)
	}
	tl, _ := reg.Get("task")

	out, err := tl.Run(context.Background(), `{"subagent":"worker","description":"step one","prompt":"do the work"}`)
	if err != nil {
		t.Fatalf("task: %v", err)
	}
	if !strings.Contains(out, `<subagent role="worker" description="step one">`) ||
		!strings.Contains(out, "work done") {
		t.Errorf("out = %q", out)
	}
	if got := prov.last.Messages[0].Content; !strings.Contains(got, "Subagent role: worker") {
		t.Errorf("system prompt missing the worker role: %q", got)
	}
	for _, s := range prov.last.Tools {
		switch s.Name {
		case "task", "todo_write", "todo_read":
			t.Errorf("subagent was offered %q", s.Name)
		}
	}
	// The subagent's user message is the job, not the parent conversation.
	last := prov.last.Messages[len(prov.last.Messages)-1]
	if last.Role != provider.RoleUser || last.Content != "do the work" {
		t.Errorf("subagent first input = %+v", last)
	}
}

// Unknown roles and empty prompts are rejected.
func TestTaskTool_Invalid(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Add(NewTaskTool(&fakeProv{}, reg, testRes(t))); err != nil {
		t.Fatal(err)
	}
	tl, _ := reg.Get("task")
	if _, err := tl.Run(context.Background(), `{"subagent":"bogus","prompt":"x"}`); err == nil {
		t.Error("unknown subagent accepted")
	}
	if _, err := tl.Run(context.Background(), `{"prompt":"  "}`); err == nil {
		t.Error("empty prompt accepted")
	}
}

// A subagent cannot delegate further: the task tool is not in its registry,
// so a task call comes back as an unknown-tool error.
func TestTaskTool_NoRecursiveDelegation(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "task", Arguments: `{"prompt":"nested"}`}}},
		{Content: "done"},
	}}
	reg := tools.NewRegistry()
	if err := reg.Add(NewTaskTool(prov, reg, testRes(t))); err != nil {
		t.Fatal(err)
	}
	tl, _ := reg.Get("task")
	if _, err := tl.Run(context.Background(), `{"prompt":"delegate"}`); err != nil {
		t.Fatalf("task: %v", err)
	}
	var sawErr bool
	for _, m := range prov.last.Messages {
		if strings.Contains(m.Content, `unknown tool "task"`) {
			sawErr = true
		}
	}
	if !sawErr {
		t.Error("nested task call did not fail as an unknown tool")
	}
}

// The planner role gets its own instruction and returns the plan.
func TestTaskTool_Planner(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "1. do a\n2. do b"}}}
	reg := tools.NewRegistry()
	if err := reg.Add(NewTaskTool(prov, reg, testRes(t))); err != nil {
		t.Fatal(err)
	}
	tl, _ := reg.Get("task")
	out, err := tl.Run(context.Background(), `{"subagent":"planner","prompt":"plan it"}`)
	if err != nil {
		t.Fatalf("task: %v", err)
	}
	if !strings.Contains(out, "1. do a") {
		t.Errorf("out = %q", out)
	}
	if !strings.Contains(prov.last.Messages[0].Content, "Subagent role: planner") {
		t.Error("planner role prompt missing")
	}
	if !strings.Contains(prov.last.Messages[0].Content, "Do not implement anything") {
		t.Error("planner instruction missing")
	}
}

// The autorouter chooses the model for the turn, and a routing failure
// falls back to the configured model instead of aborting.
func TestRun_Router(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "hi"}}}
	res := testRes(t)
	a := New(prov, tools.NewRegistry(), newSession(t), res)
	var events []Event
	a.OnEvents(func(e Event) { events = append(events, e) })
	a.SetRouter(func(ctx context.Context, input string) (string, string, error) {
		return "cheap-model", "difficulty 1/5 → cheap-model", nil
	})
	if _, err := a.Run(context.Background(), "hello"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if prov.last.Model != "cheap-model" {
		t.Errorf("request model = %q, want cheap-model", prov.last.Model)
	}
	var sawRoute bool
	for _, e := range events {
		if e.Kind == "route" && strings.Contains(e.Detail, "cheap-model") {
			sawRoute = true
		}
	}
	if !sawRoute {
		t.Errorf("no route event in %+v", events)
	}
}

func TestRun_RouterErrorFallsBack(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "hi"}}}
	res := testRes(t)
	a := New(prov, tools.NewRegistry(), newSession(t), res)
	var events []Event
	a.OnEvents(func(e Event) { events = append(events, e) })
	a.SetRouter(func(ctx context.Context, input string) (string, string, error) {
		return "", "", errors.New("ranker down")
	})
	if _, err := a.Run(context.Background(), "hello"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if prov.last.Model != res.Provider.Model {
		t.Errorf("request model = %q, want the configured %q", prov.last.Model, res.Provider.Model)
	}
	var sawErr bool
	for _, e := range events {
		if e.Kind == "error" && e.Tool == "autorouter" {
			sawErr = true
		}
	}
	if !sawErr {
		t.Errorf("no autorouter error event in %+v", events)
	}
}

// The agent surfaces provider reasoning and the model's narration before a
// tool call as thinking/message events.
func TestRun_ThinkingEvents(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{
		{
			Reasoning: "let me inspect the file",
			Content:   "I will read it now.",
			ToolCalls: []provider.ToolCall{{ID: "c1", Name: "calc", Arguments: `{}`}},
		},
		{Content: "done"},
	}}
	reg := tools.NewRegistry()
	if err := reg.Add(&fakeTool{name: "calc", out: "4"}); err != nil {
		t.Fatal(err)
	}
	a := New(prov, reg, newSession(t), testRes(t))
	var events []Event
	a.OnEvents(func(e Event) { events = append(events, e) })
	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var thinking, message bool
	for _, e := range events {
		if e.Kind == "thinking" && strings.Contains(e.Detail, "inspect") {
			thinking = true
		}
		if e.Kind == "message" && strings.Contains(e.Detail, "read it") {
			message = true
		}
	}
	if !thinking || !message {
		t.Errorf("events = %+v, want thinking and message events", events)
	}
}

func TestSystemPrompt(t *testing.T) {
	res := testRes(t)
	p := SystemPrompt(res)
	for _, want := range []string{
		res.Cwd,
		"<tool_call_error>",
		"Landlock",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
}

func TestBuildRegistry_BuiltinOnly(t *testing.T) {
	res := testRes(t)
	reg, warnings, err := BuildRegistry(context.Background(), res, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	tools_ := reg.List()
	if len(tools_) != 20 {
		t.Errorf("registry has %d tools, want 20", len(tools_))
	}
	seen := map[string]bool{}
	for _, tl := range tools_ {
		seen[tl.Spec().Name] = true
	}
	for _, name := range []string{
		"read", "write", "edit", "list", "grep", "glob",
		"bash", "web_search", "http_fetch", "list_skills", "load_skill",
		"todo_write", "todo_read",
		"memory_save", "memory_search", "memory_read", "memory_delete",
		"memory_link", "memory_practice", "memory_feedback",
	} {
		if !seen[name] {
			t.Errorf("registry missing built-in tool %q", name)
		}
	}
}

// statsEvents filters the stats events out of an event log.
func statsEvents(events []Event) []Event {
	var out []Event
	for _, e := range events {
		if e.Kind == "stats" {
			out = append(out, e)
		}
	}
	return out
}

// Every tool call is followed by a stats event carrying the context size,
// the token counts and the completion call's wall time.
func TestRun_StatsAfterEachToolCall(t *testing.T) {
	tool := &fakeTool{name: "calc", out: "4"}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: []provider.Response{
		{
			Reasoning: "let me add",
			ToolCalls: []provider.ToolCall{{ID: "c1", Name: "calc", Arguments: `{"x":2}`}},
			Usage:     provider.Usage{PromptTokens: 500, CompletionTokens: 40},
		},
		{
			// Two calls in one round: each gets its own stats event, and
			// the context grows between them as the results are appended.
			ToolCalls: []provider.ToolCall{
				{ID: "c2", Name: "calc", Arguments: `{"x":3}`},
				{ID: "c3", Name: "calc", Arguments: `{"x":4}`},
			},
			Usage: provider.Usage{PromptTokens: 700, CompletionTokens: 20},
		},
		{Content: "done"},
	}}
	se := newSession(t)
	res := testRes(t)
	res.Provider.ContextWindow = 128000
	a := New(prov, reg, se, res)
	var events []Event
	a.OnEvents(func(e Event) { events = append(events, e) })

	if _, err := a.Run(context.Background(), "2+2"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	stats := statsEvents(events)
	if len(stats) != 3 {
		t.Fatalf("stats events = %d, want one per tool call (3): %+v", len(stats), events)
	}
	first := stats[0].Stats
	if first == nil {
		t.Fatal("stats event carries no Stats payload")
	}
	if first.PromptTokens != 500 || first.CompletionTokens != 40 {
		t.Errorf("token counts = %d/%d, want the endpoint's 500/40",
			first.PromptTokens, first.CompletionTokens)
	}
	if first.Estimated {
		t.Error("endpoint-reported counts must not be marked estimated")
	}
	if first.Window != 128000 {
		t.Errorf("window = %d, want 128000", first.Window)
	}
	if first.ContextTokens <= 0 {
		t.Errorf("context tokens = %d, want a positive estimate", first.ContextTokens)
	}
	// The context includes the tool result appended by this round, so it is
	// larger than when the call was made.
	if first.ContextTokens < first.PromptTokens {
		t.Errorf("context %d smaller than the request %d", first.ContextTokens, first.PromptTokens)
	}
	if got := stats[1].Stats.PromptTokens; got != 700 {
		t.Errorf("second completion's prompt tokens = %d, want 700", got)
	}
	// Both calls of that round report the same completion ...
	if stats[2].Stats.PromptTokens != 700 {
		t.Errorf("third stats prompt tokens = %d, want 700", stats[2].Stats.PromptTokens)
	}
	// ... but the context estimate grows once the first result is in.
	if stats[2].Stats.ContextTokens <= stats[1].Stats.ContextTokens {
		t.Errorf("context did not grow between calls: %d then %d",
			stats[1].Stats.ContextTokens, stats[2].Stats.ContextTokens)
	}
	if d := stats[0].Detail; d == "" || d != stats[0].Stats.String() {
		t.Errorf("stats detail = %q, want the rendered Stats", d)
	}
}

// Without reported usage the completion size is estimated, and the event
// says so.
func TestRun_StatsEstimatesWithoutUsage(t *testing.T) {
	tool := &fakeTool{name: "calc", out: "4"}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: []provider.Response{
		{Content: strings.Repeat("x", 400), ToolCalls: []provider.ToolCall{{ID: "c1", Name: "calc", Arguments: "{}"}}},
		{Content: "done"},
	}}
	se := newSession(t)
	a := New(prov, reg, se, testRes(t))
	var events []Event
	a.OnEvents(func(e Event) { events = append(events, e) })

	if _, err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	stats := statsEvents(events)
	if len(stats) != 1 {
		t.Fatalf("stats events = %d, want 1", len(stats))
	}
	st := stats[0].Stats
	if !st.Estimated {
		t.Error("estimate not marked estimated")
	}
	if st.PromptTokens != 0 {
		t.Errorf("prompt tokens = %d, want 0 (not reported)", st.PromptTokens)
	}
	if st.CompletionTokens < 100 {
		t.Errorf("completion tokens = %d, want the ~100-token estimate of 400 chars", st.CompletionTokens)
	}
}

// A turn that never calls a tool emits no stats event: there is nothing
// between the user and the answer to report on.
func TestRun_NoStatsWithoutToolCalls(t *testing.T) {
	prov := &fakeProv{resps: []provider.Response{{Content: "hi"}}}
	a := New(prov, tools.NewRegistry(), newSession(t), testRes(t))
	var events []Event
	a.OnEvents(func(e Event) { events = append(events, e) })

	if _, err := a.Run(context.Background(), "hello"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := len(statsEvents(events)); n != 0 {
		t.Errorf("stats events = %d, want 0", n)
	}
}

func TestStats_TokensPerSecond(t *testing.T) {
	st := Stats{CompletionTokens: 100, Duration: 4 * time.Second}
	if got := st.TokensPerSecond(); got != 25 {
		t.Errorf("TokensPerSecond = %v, want 25", got)
	}
	for _, zero := range []Stats{
		{CompletionTokens: 100},                         // no duration
		{Duration: time.Second},                         // no tokens
		{CompletionTokens: 100, Duration: -time.Second}, // nonsense duration
	} {
		if got := zero.TokensPerSecond(); got != 0 {
			t.Errorf("TokensPerSecond(%+v) = %v, want 0", zero, got)
		}
	}
}

// The stats line is compact and omits what it does not know.
func TestStats_String(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   Stats
		want string
	}{
		{
			name: "full",
			st: Stats{
				ContextTokens: 12345, Window: 128000,
				PromptTokens: 12000, CompletionTokens: 212, Duration: 4900 * time.Millisecond,
			},
			want: "context ~12.3k/128k (9%) · 212 tok in 4.9s = 43.3 tok/s",
		},
		{
			name: "endpoint count far from the estimate",
			st: Stats{
				ContextTokens: 4000, Window: 128000, PromptTokens: 9000, CompletionTokens: 10,
			},
			want: "context ~4k/128k (3%) · reported 9k · 10 tok",
		},
		{
			name: "estimated",
			st: Stats{
				ContextTokens: 1000, Window: 8000, Estimated: true,
				CompletionTokens: 50, Duration: 2 * time.Second,
			},
			want: "context ~1k/8k (12%) · ~50 tok in 2s = 25 tok/s",
		},
		{
			name: "no window",
			st:   Stats{ContextTokens: 950, CompletionTokens: 10, Duration: time.Second},
			want: "context ~950 tokens · 10 tok in 1s = 10 tok/s",
		},
		{
			name: "context only",
			st:   Stats{ContextTokens: 400},
			want: "context ~400 tokens",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.st.String(); got != tc.want {
				t.Errorf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatHelpers(t *testing.T) {
	for _, tc := range []struct {
		got, want string
	}{
		{formatTokens(999), "999"},
		{formatTokens(1500), "1.5k"},
		{formatTokens(2_000_000), "2M"},
		{formatDuration(72 * time.Second), "1m12s"},
		{formatDuration(800 * time.Millisecond), "0.8s"},
		{formatSpeed(123.4), "123"},
		{formatSpeed(43.27), "43.3"},
	} {
		if tc.got != tc.want {
			t.Errorf("format helper = %q, want %q", tc.got, tc.want)
		}
	}
}
