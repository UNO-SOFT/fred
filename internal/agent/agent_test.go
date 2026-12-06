// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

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

func (f *fakeProv) Complete(ctx context.Context, req provider.Request) (provider.Response, error) {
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

// fakeTool is a scriptable tool.
type fakeTool struct {
	name string
	gate bool
	out  string
	err  error
	runs int
}

func (f *fakeTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{Name: f.name, Description: "fake", Parameters: `{"type":"object"}`}
}

func (f *fakeTool) Gate() bool { return f.gate }

func (f *fakeTool) Run(ctx context.Context, args string) (string, error) {
	f.runs++
	return f.out, f.err
}

func testRes(t *testing.T) *config.Resolved {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	res, err := config.Load("", t.TempDir())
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
	a := New(prov, tools.NewRegistry(), se, testRes(t), nil)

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
	a := New(prov, reg, se, testRes(t), nil)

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
	a := New(prov, tools.NewRegistry(), se, testRes(t), nil)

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

func TestRun_Denied(t *testing.T) {
	tool := &fakeTool{name: "rm", gate: true, out: "gone"}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: []provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "rm", Arguments: "all"}}},
		{Content: "fine"},
	}}
	se := newSession(t)
	var asked int
	approver := func(ctx context.Context, tc provider.ToolCall) (bool, string) {
		asked++
		return false, ""
	}
	a := New(prov, reg, se, testRes(t), approver)

	if _, err := a.Run(context.Background(), "rm"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asked != 1 {
		t.Errorf("approver asked %d times, want 1", asked)
	}
	if tool.runs != 0 {
		t.Errorf("gated tool ran %d times after denial, want 0", tool.runs)
	}
	var toolMsg *provider.Message
	for i := range prov.last.Messages {
		if prov.last.Messages[i].Role == provider.RoleTool {
			toolMsg = &prov.last.Messages[i]
		}
	}
	if toolMsg == nil || toolMsg.Content != "<tool_call_denied>" {
		t.Errorf("tool content = %+v, want <tool_call_denied>", toolMsg)
	}
}

func TestRun_DeniedWithNote(t *testing.T) {
	tool := &fakeTool{name: "rm", gate: true}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: []provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "rm", Arguments: "x"}}},
		{Content: "ok"},
	}}
	se := newSession(t)
	approver := func(ctx context.Context, tc provider.ToolCall) (bool, string) {
		return false, "use git rm instead"
	}
	a := New(prov, reg, se, testRes(t), approver)

	if _, err := a.Run(context.Background(), "rm x"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var toolMsg *provider.Message
	for i := range prov.last.Messages {
		if prov.last.Messages[i].Role == provider.RoleTool {
			toolMsg = &prov.last.Messages[i]
		}
	}
	want := "<tool_call_denied_with_instructions>use git rm instead</tool_call_denied_with_instructions>"
	if toolMsg == nil || toolMsg.Content != want {
		t.Errorf("tool content = %+v, want %q", toolMsg, want)
	}
}

func TestRun_NilApproverFailsClosed(t *testing.T) {
	tool := &fakeTool{name: "bash", gate: true, out: "ran"}
	reg := tools.NewRegistry()
	if err := reg.Add(tool); err != nil {
		t.Fatal(err)
	}
	prov := &fakeProv{resps: []provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "bash", Arguments: "ls"}}},
		{Content: "ok"},
	}}
	se := newSession(t)
	a := New(prov, reg, se, testRes(t), nil) // nil approver

	if _, err := a.Run(context.Background(), "ls"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if tool.runs != 0 {
		t.Errorf("gated tool ran %d times with nil approver, want 0", tool.runs)
	}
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
	a := New(prov, reg, se, testRes(t), func(ctx context.Context, tc provider.ToolCall) (bool, string) {
		return true, ""
	})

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
	a := New(prov, reg, se, testRes(t), func(ctx context.Context, tc provider.ToolCall) (bool, string) {
		return true, ""
	})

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
	a := New(prov, tools.NewRegistry(), se, testRes(t), nil)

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
	a := New(prov, tools.NewRegistry(), se, testRes(t), nil)

	_, err := a.Run(ctx, "hi")
	if err == nil {
		t.Fatal("Run should fail on a canceled context")
	}
}

func TestSystemPrompt(t *testing.T) {
	res := testRes(t)
	p := SystemPrompt(res)
	for _, want := range []string{
		res.Cwd,
		"<tool_call_error>",
		"<tool_call_denied>",
		"<tool_call_denied_with_instructions>",
		"Landlock",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
}

func TestBuildRegistry_BuiltinOnly(t *testing.T) {
	res := testRes(t)
	reg, warnings, err := BuildRegistry(context.Background(), res, nil)
	if err != nil {
		t.Fatalf("BuildRegistry: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	tools_ := reg.List()
	if len(tools_) != 11 {
		t.Errorf("registry has %d tools, want 11", len(tools_))
	}
	seen := map[string]bool{}
	for _, tl := range tools_ {
		seen[tl.Spec().Name] = true
	}
	for _, name := range []string{
		"read", "write", "edit", "list", "grep", "glob",
		"bash", "web_search", "http_fetch", "list_skills", "load_skill",
	} {
		if !seen[name] {
			t.Errorf("registry missing built-in tool %q", name)
		}
	}
}
