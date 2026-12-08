// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package provider talks to LLM endpoints and normalizes the two supported
// APIs (OpenAI-compatible and Anthropic) into one internal chat model.
//
// fred is non-streaming: each turn is a single request/response. The agent
// drives a tool loop by re-issuing requests that carry the assistant's tool
// calls and the results it collected.
package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/UNO-SOFT/fred/internal/config"
)

// defaultTimeout bounds a single completion call. Generations can be slow,
// so this is generous; the agent's round budget, not the timeout, caps work.
const defaultTimeout = 5 * time.Minute

// Role is a chat message role.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall is a tool invocation requested by the model. Arguments is the
// JSON-encoded arguments object (e.g. {"path":"foo.txt"}), or "{}" when the
// model called the tool with no arguments.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Message is one chat message in the normalized model.
type Message struct {
	Role Role
	// Content is the text body. For RoleTool it is the tool result text.
	Content string
	// ToolCallID links a RoleTool message to the ToolCall it answers.
	ToolCallID string
	// ToolCalls holds the assistant's requested tool invocations (RoleAssistant).
	ToolCalls []ToolCall
}

// ToolSpec describes a tool the model may call. Parameters is a JSON Schema
// object describing the arguments.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  string
}

// Request is a normalized completion request.
type Request struct {
	Model     string
	Messages  []Message
	Tools     []ToolSpec
	MaxTokens int
}

// Usage reports the token counts of one completion, when the endpoint
// reports them. A zero field means "not reported": callers estimate then.
type Usage struct {
	// PromptTokens is the size of the request context the endpoint saw,
	// including the system prompt, the messages and the tool specs.
	PromptTokens int
	// CompletionTokens is the size of the generated answer, including
	// reasoning, if any.
	CompletionTokens int
}

// Response is a normalized completion response.
type Response struct {
	Content      string
	Reasoning    string // provider-specific thinking/reasoning text, if any
	FinishReason string
	ToolCalls    []ToolCall
	Usage        Usage
}

// ModelInfo describes one model offered by an endpoint.
type ModelInfo struct {
	ID      string
	OwnedBy string // optional (OpenAI-compatible endpoints report this)
}

// Provider is a normalized LLM endpoint.
type Provider interface {
	// Complete performs one (possibly retried) non-streaming completion.
	Complete(ctx context.Context, sessionID string, req Request) (Response, error)
	// Models lists the models available at this endpoint. Endpoints without
	// a model-listing API return an error; callers should show it to the user.
	Models(ctx context.Context) ([]ModelInfo, error)
	// Name reports the provider kind ("openai" or "anthropic").
	Name() string
}

// New builds a Provider from configuration. The base URL, key and model come
// from cfg; a sensible default endpoint is used when BaseURL is empty.
func New(cfg config.ProviderConfig) (Provider, error) {
	ep := &endpoint{
		hc: &http.Client{Timeout: defaultTimeout},
	}
	if key := strings.TrimSpace(cfg.APIKey); key != "" {
		ep.apiKey = key
	}
	switch cfg.Kind {
	case "openai":
		base := cfg.BaseURL
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		ep.baseURL = strings.TrimRight(base, "/")
		ep.authHeader = "Authorization"
		ep.authPrefix = "Bearer "
		return &openaiProvider{ep: ep}, nil
	case "anthropic":
		base := cfg.BaseURL
		if base == "" {
			base = "https://api.anthropic.com"
		}
		ep.baseURL = strings.TrimRight(base, "/")
		ep.authHeader = "x-api-key"
		ep.authPrefix = ""
		return &anthropicProvider{ep: ep}, nil
	default:
		return nil, fmt.Errorf("provider: unsupported kind %q", cfg.Kind)
	}
}
