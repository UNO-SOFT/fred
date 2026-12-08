// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// openaiProvider implements Provider for OpenAI-compatible /chat/completions
// endpoints (OpenAI, and OpenAI-compatible local servers such as Ollama or
// LM Studio when pointed at their /v1).
type openaiProvider struct {
	ep *endpoint
}

// --- wire types (OpenAI) ---

type oaMessage struct {
	Role       string       `json:"role"`
	Content    string       `json:"content"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
}

type oaToolCall struct {
	ID       string     `json:"id"`
	Type     string     `json:"type"`
	Function oaFunction `json:"function"`
}

type oaFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaTool struct {
	Type     string     `json:"type"`
	Function oaToolFunc `json:"function"`
}

type oaToolFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type oaRequest struct {
	Model     string      `json:"model"`
	Messages  []oaMessage `json:"messages"`
	Tools     []oaTool    `json:"tools,omitempty"`
	MaxTokens int         `json:"max_tokens,omitempty"`
}

type oaResponse struct {
	Choices []struct {
		Message struct {
			Content          string       `json:"content"`
			ReasoningContent string       `json:"reasoning_content"`
			Reasoning        string       `json:"reasoning"`
			ToolCalls        []oaToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *oaUsage `json:"usage"`
}

// oaUsage is the OpenAI-compatible token accounting block.
type oaUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// toUsage maps the wire block into the normalized Usage. A nil block (some
// endpoints omit it) yields a zero Usage, meaning "not reported".
func (u *oaUsage) toUsage() Usage {
	if u == nil {
		return Usage{}
	}
	return Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens}
}

// Complete performs an OpenAI /chat/completions call.
func (p *openaiProvider) Name() string { return "openai" }

func (p *openaiProvider) Complete(ctx context.Context, sessionID string, req Request) (Response, error) {
	messages := make([]oaMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem, RoleUser, RoleAssistant:
			om := oaMessage{Role: string(m.Role), Content: m.Content}
			for _, tc := range m.ToolCalls {
				om.ToolCalls = append(om.ToolCalls, oaToolCall{
					ID:       tc.ID,
					Type:     "function",
					Function: oaFunction{Name: tc.Name, Arguments: tc.Arguments},
				})
			}
			messages = append(messages, om)
		case RoleTool:
			messages = append(messages, oaMessage{Role: "tool", ToolCallID: m.ToolCallID, Content: m.Content})
		}
	}
	tools := make([]oaTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, oaTool{
			Type: "function",
			Function: oaToolFunc{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  rawOrEmpty(t.Parameters),
			},
		})
	}

	body, err := json.Marshal(oaRequest{
		Model:     req.Model,
		Messages:  messages,
		Tools:     tools,
		MaxTokens: req.MaxTokens,
	})
	if err != nil {
		return Response{}, fmt.Errorf("provider: encode request: %v", err)
	}
	data, err := p.ep.postJSON(ctx, sessionID, "/chat/completions", body)
	if err != nil {
		return Response{}, err
	}
	var resp oaResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return Response{}, fmt.Errorf("provider: decode response: %v (body: %s)", err, snippet(data))
	}
	if len(resp.Choices) == 0 {
		return Response{}, fmt.Errorf("provider: empty choices in response")
	}
	ch := resp.Choices[0]
	out := Response{Content: ch.Message.Content, FinishReason: ch.FinishReason, Usage: resp.Usage.toUsage()}
	out.Reasoning = strings.TrimSpace(ch.Message.ReasoningContent)
	if out.Reasoning == "" {
		out.Reasoning = strings.TrimSpace(ch.Message.Reasoning)
	}
	for _, tc := range ch.Message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	return out, nil
}

type oaModel struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by,omitempty"`
}

type oaModels struct {
	Data []oaModel `json:"data"`
}

// Models lists the models exposed by GET /models (OpenAI-compatible).
func (p *openaiProvider) Models(ctx context.Context) ([]ModelInfo, error) {
	data, err := p.ep.getJSON(ctx, "/models")
	if err != nil {
		return nil, err
	}
	var resp oaModels
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("provider: decode models response: %v (body: %s)", err, snippet(data))
	}
	out := make([]ModelInfo, 0, len(resp.Data))
	for _, m := range resp.Data {
		if m.ID == "" {
			continue
		}
		out = append(out, ModelInfo{ID: m.ID, OwnedBy: m.OwnedBy})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// rawOrEmpty returns the JSON schema as a raw message, defaulting to an empty
// object when the schema is blank (some tools take no arguments).
func rawOrEmpty(s string) json.RawMessage {
	if s == "" {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}
