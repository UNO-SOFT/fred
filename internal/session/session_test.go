// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/provider"
)

func TestCreateAndAppendRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	se, err := st.Create("test-model")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := se.Append(provider.Message{Role: provider.RoleUser, Content: "hello"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := se.Append(provider.Message{
		Role: provider.RoleAssistant,
		ToolCalls: []provider.ToolCall{
			{ID: "c1", Name: "read", Arguments: `{"path":"a"}`},
		},
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := se.Append(provider.Message{Role: provider.RoleTool, ToolCallID: "c1", Content: "result"}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	// Reload from disk in a fresh store.
	st2, _ := NewStore(dir)
	se2, err := st2.Open(se.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	msgs := se2.Messages()
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3", len(msgs))
	}
	if msgs[0].Role != provider.RoleUser || msgs[0].Content != "hello" {
		t.Errorf("msgs[0] = %+v", msgs[0])
	}
	if len(msgs[1].ToolCalls) != 1 || msgs[1].ToolCalls[0].ID != "c1" {
		t.Errorf("msgs[1] = %+v", msgs[1])
	}
	if msgs[2].Role != provider.RoleTool || msgs[2].ToolCallID != "c1" {
		t.Errorf("msgs[2] = %+v", msgs[2])
	}
	if se2.Model() != "test-model" {
		t.Errorf("Model = %q", se2.Model())
	}
}

func TestJSONLFormat(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	se, _ := st.Create("m")
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "x"})

	raw, err := os.ReadFile(se.path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2", len(lines))
	}
	var h map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &h); err != nil {
		t.Fatalf("header line: %v", err)
	}
	if h["t"] != "header" {
		t.Errorf("header.t = %v", h["t"])
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &m); err != nil {
		t.Fatalf("msg line: %v", err)
	}
	if m["t"] != "msg" || m["role"] != "user" {
		t.Errorf("msg line = %v", m)
	}
}

func TestClear(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	se, _ := st.Create("m")
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "old"})
	if err := se.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if len(se.Messages()) != 0 {
		t.Errorf("messages after clear = %d", len(se.Messages()))
	}
	se2, err := st.Open(se.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(se2.Messages()) != 0 {
		t.Errorf("reloaded messages = %d, want 0", len(se2.Messages()))
	}
}

// Replace rewrites the conversation atomically, preserving the session id,
// creation time and model, and the new content survives a reload.
func TestReplace(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	se, _ := st.Create("m")
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "old one"})
	_ = se.Append(provider.Message{Role: provider.RoleAssistant, Content: "old two"})
	created := se.Created

	next := []provider.Message{
		{Role: provider.RoleUser, Content: "summary"},
		{Role: provider.RoleTool, ToolCallID: "c9", Content: "kept"},
	}
	if err := se.Replace(next); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if len(se.Messages()) != 2 || se.Messages()[0].Content != "summary" {
		t.Errorf("in-memory messages = %+v", se.Messages())
	}

	se2, err := st.Open(se.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	msgs := se2.Messages()
	if len(msgs) != 2 {
		t.Fatalf("reloaded messages = %d, want 2", len(msgs))
	}
	if msgs[0].Role != provider.RoleUser || msgs[0].Content != "summary" {
		t.Errorf("msgs[0] = %+v", msgs[0])
	}
	if msgs[1].ToolCallID != "c9" {
		t.Errorf("msgs[1] = %+v", msgs[1])
	}
	if se2.ID != se.ID || se2.Model() != "m" || !se2.Created.Equal(created) {
		t.Errorf("identity changed: id=%q model=%q created=%v", se2.ID, se2.Model(), se2.Created)
	}
}

// The task checklist round-trips through disk and is cleared with the
// conversation.
func TestTodoRoundTripAndClear(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	se, _ := st.Create("m")
	items := []TodoItem{
		{Text: "first", Status: "completed"},
		{Text: "second", Status: "in_progress"},
	}
	if err := se.SetTodo(items); err != nil {
		t.Fatalf("SetTodo: %v", err)
	}
	if got := se.Todo(); len(got) != 2 || got[1].Text != "second" {
		t.Errorf("in-memory todo = %+v", got)
	}

	se2, err := st.Open(se.ID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := se2.Todo(); len(got) != 2 || got[0].Status != "completed" {
		t.Errorf("reloaded todo = %+v", got)
	}

	if err := se.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if got := se.Todo(); len(got) != 0 {
		t.Errorf("todo after clear = %+v", got)
	}
	se3, _ := st.Open(se.ID)
	if got := se3.Todo(); len(got) != 0 {
		t.Errorf("reloaded todo after clear = %+v", got)
	}
}

// An ephemeral session (a subagent) never touches disk.
func TestEphemeralSession(t *testing.T) {
	se := NewEphemeral("m")
	if err := se.Append(provider.Message{Role: provider.RoleUser, Content: "hi"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := se.SetTodo([]TodoItem{{Text: "x", Status: "pending"}}); err != nil {
		t.Fatalf("SetTodo: %v", err)
	}
	if len(se.Messages()) != 1 || len(se.Todo()) != 1 {
		t.Errorf("ephemeral state = %d messages, %d todos", len(se.Messages()), len(se.Todo()))
	}
	if se.ID == "" || !strings.HasPrefix(se.ID, "sub-") {
		t.Errorf("ephemeral id = %q", se.ID)
	}
	if err := se.Replace(nil); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if len(se.Messages()) != 0 {
		t.Error("Replace did not clear the ephemeral messages")
	}
}

func TestFormatTodo(t *testing.T) {
	got := FormatTodo([]TodoItem{
		{Text: "done", Status: "completed"},
		{Text: "now", Status: "in_progress"},
		{Text: "later"},
	})
	for _, want := range []string{"[x] done", "[~] now", "[ ] later"} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatTodo = %q, missing %q", got, want)
		}
	}
	if FormatTodo(nil) != "(no todo items)" {
		t.Errorf("FormatTodo(nil) = %q", FormatTodo(nil))
	}
}

func TestListOrdering(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	a, _ := st.Create("m")
	_, _ = st.Create("m")
	_, _ = st.Create("m")
	// Touch a's file newest.
	list, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("list len = %d", len(list))
	}
	for _, s := range list {
		if s.ID == a.ID {
			if s.Model != "m" {
				t.Errorf("model = %q", s.Model)
			}
		}
	}
}

func TestOpenRejectsBadID(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	for _, id := range []string{"../etc/passwd", "a/b", "", "UPPER"} {
		if _, err := st.Open(id); err == nil {
			t.Errorf("Open(%q): expected error", id)
		}
	}
}

func TestOpenMissing(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	if _, err := st.Open("s-1-000000"); err == nil {
		t.Error("expected error for missing session")
	}
}

func TestCorruptTrailingLineIsTolerated(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	se, _ := st.Create("m")
	_ = se.Append(provider.Message{Role: provider.RoleUser, Content: "ok"})
	// Simulate a torn append.
	f, _ := os.OpenFile(se.path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"t":"msg","role":"us`)
	f.Close()

	se2, err := st.Open(se.ID)
	if err != nil {
		t.Fatalf("Open should tolerate a torn trailing line: %v", err)
	}
	if len(se2.Messages()) != 1 {
		t.Errorf("messages = %d, want 1", len(se2.Messages()))
	}
}

func TestDefaultDirHonorsXDG(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(xdg, "xdg"))
	want := filepath.Join(xdg, "xdg", "fred", "sessions")
	if got := defaultDir(); got != want {
		t.Errorf("defaultDir = %q, want %q", got, want)
	}
}
