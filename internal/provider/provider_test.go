// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/UNO-SOFT/fred/internal/config"
)

func TestMain(m *testing.M) {
	strategy.Delay = time.Millisecond // keep retry-path tests fast
	strategy.MaxDelay = time.Millisecond
	m.Run()
}

func newTestProvider(t *testing.T, kind, base string) Provider {
	t.Helper()
	cfg := config.ProviderConfig{Kind: kind, Model: "test-model", APIKey: "sk-test", BaseURL: base}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New(%s): %v", kind, err)
	}
	return p
}

// readJSON fully decodes a request body into a generic map.
func readJSON(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return m
}

func TestOpenAIRequestAndResponse(t *testing.T) {
	var gotAuth, gotCT string
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		got = readJSON(t, r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "",
					"tool_calls": []map[string]any{{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "read",
							"arguments": `{"path":"a.txt"}`,
						},
					}},
				},
				"finish_reason": "tool_calls",
			}},
		})
	}))
	defer srv.Close()

	p := newTestProvider(t, "openai", srv.URL)
	resp, err := p.Complete(context.Background(), "test-session", Request{
		Model: "test-model",
		Messages: []Message{
			{Role: RoleSystem, Content: "you are fred"},
			{Role: RoleUser, Content: "read a.txt"},
		},
		Tools:     []ToolSpec{{Name: "read", Description: "read a file", Parameters: `{"type":"object"}`}},
		MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization = %q, want Bearer sk-test", gotAuth)
	}
	if !strings.Contains(gotCT, "application/json") {
		t.Errorf("Content-Type = %q", gotCT)
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages len = %d", len(msgs))
	}
	if m0 := msgs[0].(map[string]any); m0["role"] != "system" {
		t.Errorf("messages[0].role = %v", m0["role"])
	}
	tools, _ := got["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools len = %d", len(tools))
	}
	if fn := tools[0].(map[string]any)["function"].(map[string]any); fn["name"] != "read" {
		t.Errorf("tools[0].function.name = %v", fn["name"])
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("ToolCalls len = %d", len(resp.ToolCalls))
	}
	tc := resp.ToolCalls[0]
	if tc.ID != "call_1" || tc.Name != "read" || tc.Arguments != `{"path":"a.txt"}` {
		t.Errorf("tool call = %+v", tc)
	}
	if resp.FinishReason != "tool_calls" {
		t.Errorf("FinishReason = %q", resp.FinishReason)
	}
}

func TestOpenAIToolResultRoundTrip(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = readJSON(t, r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "done"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p := newTestProvider(t, "openai", srv.URL)
	if _, err := p.Complete(context.Background(), "test-session", Request{
		Model: "test-model",
		Messages: []Message{
			{Role: RoleUser, Content: "read a.txt"},
			{Role: RoleAssistant, Content: "", ToolCalls: []ToolCall{{ID: "c1", Name: "read", Arguments: `{"path":"a.txt"}`}}},
			{Role: RoleTool, ToolCallID: "c1", Content: "file contents"},
		},
		MaxTokens: 50,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	msgs := got["messages"].([]any)
	asst := msgs[1].(map[string]any)
	if asst["role"] != "assistant" {
		t.Errorf("assistant role = %v", asst["role"])
	}
	if tcs := asst["tool_calls"].([]any); tcs[0].(map[string]any)["id"] != "c1" {
		t.Errorf("assistant tool_call id = %v", tcs[0])
	}
	tool := msgs[2].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "c1" {
		t.Errorf("tool message = %v", tool)
	}
}

func TestAnthropicRequestAndResponse(t *testing.T) {
	var gotKey string
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %q", r.URL.Path)
		}
		gotKey = r.Header.Get("x-api-key")
		got = readJSON(t, r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "Here you go."},
				{"type": "tool_use", "id": "tu_1", "name": "read", "input": map[string]any{"path": "a.txt"}},
			},
			"stop_reason": "tool_use",
		})
	}))
	defer srv.Close()

	p := newTestProvider(t, "anthropic", srv.URL)
	resp, err := p.Complete(context.Background(), "test-session", Request{
		Model: "test-model",
		Messages: []Message{
			{Role: RoleSystem, Content: "you are fred"},
			{Role: RoleUser, Content: "read a.txt"},
		},
		Tools:     []ToolSpec{{Name: "read", Description: "read a file", Parameters: `{"type":"object"}`}},
		MaxTokens: 100,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if gotKey != "sk-test" {
		t.Errorf("x-api-key = %q, want sk-test", gotKey)
	}
	if got["system"] != "you are fred" {
		t.Errorf("system = %v", got["system"])
	}
	if _, hasAuth := got["auth"]; hasAuth {
		t.Error("should not send an auth field")
	}
	// tools use input_schema
	tools := got["tools"].([]any)
	if sch := tools[0].(map[string]any)["input_schema"].(map[string]any); sch["type"] != "object" {
		t.Errorf("input_schema = %v", sch)
	}
	// response: text + tool_use
	if resp.Content != "Here you go." {
		t.Errorf("Content = %q", resp.Content)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "tu_1" || resp.ToolCalls[0].Name != "read" {
		t.Errorf("ToolCalls = %+v", resp.ToolCalls)
	}
	if !strings.HasPrefix(resp.ToolCalls[0].Arguments, `{"path"`) {
		t.Errorf("Arguments = %q", resp.ToolCalls[0].Arguments)
	}
}

func TestAnthropicToolResultMergedIntoUserTurn(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = readJSON(t, r)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content":     []map[string]any{{"type": "text", "text": "ok"}},
			"stop_reason": "end_turn",
		})
	}))
	defer srv.Close()

	p := newTestProvider(t, "anthropic", srv.URL)
	if _, err := p.Complete(context.Background(), "test-session", Request{
		Model: "test-model",
		Messages: []Message{
			{Role: RoleUser, Content: "list then read"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{
				{ID: "a", Name: "list", Arguments: "{}"},
				{ID: "b", Name: "read", Arguments: `{"path":"x"}`},
			}},
			{Role: RoleTool, ToolCallID: "a", Content: "result-a"},
			{Role: RoleTool, ToolCallID: "b", Content: "result-b"},
		},
		MaxTokens: 50,
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	msgs := got["messages"].([]any)
	// Expect: user, assistant(tool_use x2), user(tool_result x2 merged)
	if len(msgs) != 3 {
		t.Fatalf("messages len = %d, want 3", len(msgs))
	}
	if msgs[2].(map[string]any)["role"] != "user" {
		t.Errorf("messages[2].role = %v", msgs[2])
	}
	content := msgs[2].(map[string]any)["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("merged tool_results len = %d, want 2", len(content))
	}
	if content[0].(map[string]any)["tool_use_id"] != "a" {
		t.Errorf("tool_use_id[0] = %v", content[0])
	}
}

// Provider-native thinking is exposed as Response.Reasoning: OpenAI-style
// reasoning_content/reasoning fields and Anthropic thinking blocks.
func TestReasoningPassthrough(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":              "assistant",
						"content":           "answer",
						"reasoning_content": "step one",
					},
					"finish_reason": "stop",
				}},
			})
		}))
		defer srv.Close()
		p := newTestProvider(t, "openai", srv.URL)
		resp, err := p.Complete(context.Background(), "s", Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if resp.Reasoning != "step one" {
			t.Errorf("Reasoning = %q", resp.Reasoning)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]any{
					{"type": "thinking", "thinking": "step one"},
					{"type": "thinking", "thinking": "step two"},
					{"type": "text", "text": "answer"},
				},
				"stop_reason": "end_turn",
			})
		}))
		defer srv.Close()
		p := newTestProvider(t, "anthropic", srv.URL)
		resp, err := p.Complete(context.Background(), "s", Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if resp.Reasoning != "step one\n\nstep two" {
			t.Errorf("Reasoning = %q", resp.Reasoning)
		}
		if resp.Content != "answer" {
			t.Errorf("Content = %q", resp.Content)
		}
	})
}

func TestRetryOn500ThenSuccess(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "boom")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()

	p := newTestProvider(t, "openai", srv.URL)
	resp, err := p.Complete(context.Background(), "test-session", Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if n != 3 {
		t.Errorf("attempts = %d, want 3", n)
	}
	if resp.Content != "ok" {
		t.Errorf("Content = %q", resp.Content)
	}
}

func TestRetryOn429(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()

	p := newTestProvider(t, "openai", srv.URL)
	if _, err := p.Complete(context.Background(), "test-session", Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if n != 2 {
		t.Errorf("attempts = %d, want 2", n)
	}
}

func TestNoRetryOn400(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "bad model")
	}))
	defer srv.Close()

	p := newTestProvider(t, "openai", srv.URL)
	_, err := p.Complete(context.Background(), "test-session", Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err == nil {
		t.Fatal("expected error on 400")
	}
	if n != 1 {
		t.Errorf("attempts = %d, want 1 (no retry on 400)", n)
	}
	if !strings.Contains(err.Error(), "400") {
		t.Errorf("error = %v, want it to mention the status", err)
	}
}

func TestContextCancelledStopsRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "502")
	}))
	defer srv.Close()

	p := newTestProvider(t, "openai", srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled
	start := time.Now()
	_, err := p.Complete(ctx, "test-session", Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err == nil {
		t.Fatal("expected error")
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Errorf("took too long; context should short-circuit retries (%v)", time.Since(start))
	}
	_ = fmt.Sprintf // keep fmt import used if assertions change
}

// Both wire formats report token usage; it is normalized into Response.Usage.
// An endpoint that omits the block leaves the zero Usage ("not reported").
func TestUsageMapping(t *testing.T) {
	var oa oaResponse
	if err := json.Unmarshal([]byte(`{"choices":[],"usage":{"prompt_tokens":1200,"completion_tokens":34}}`), &oa); err != nil {
		t.Fatalf("decode openai usage: %v", err)
	}
	if got, want := oa.Usage.toUsage(), (Usage{PromptTokens: 1200, CompletionTokens: 34}); got != want {
		t.Errorf("openai usage = %+v, want %+v", got, want)
	}
	if got := (*oaUsage)(nil).toUsage(); got != (Usage{}) {
		t.Errorf("missing openai usage = %+v, want zero", got)
	}

	var an anResponse
	if err := json.Unmarshal([]byte(`{"content":[],"usage":{"input_tokens":900,"output_tokens":12}}`), &an); err != nil {
		t.Fatalf("decode anthropic usage: %v", err)
	}
	if got, want := an.Usage.toUsage(), (Usage{PromptTokens: 900, CompletionTokens: 12}); got != want {
		t.Errorf("anthropic usage = %+v, want %+v", got, want)
	}
	if got := (*anUsage)(nil).toUsage(); got != (Usage{}) {
		t.Errorf("missing anthropic usage = %+v, want zero", got)
	}
}
