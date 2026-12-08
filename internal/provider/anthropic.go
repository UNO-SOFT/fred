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

// anthropicProvider implements Provider for the Anthropic /v1/messages API.
//
// Two structural differences from OpenAI are handled here:
//   - the system prompt is a top-level "system" field, not a message;
//   - tool calls are "tool_use" content blocks and tool results are
//     "tool_result" blocks inside user messages.
type anthropicProvider struct {
	ep *endpoint
}

// --- wire types (Anthropic) ---

// anBlock is one content block; the populated fields depend on Type.
type anBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`        // type=text
	Thinking  string          `json:"thinking,omitempty"`    // type=thinking
	ID        string          `json:"id,omitempty"`          // type=tool_use
	Name      string          `json:"name,omitempty"`        // type=tool_use
	ToolUseID string          `json:"tool_use_id,omitempty"` // type=tool_result
	Content   string          `json:"content,omitempty"`     // type=tool_result
	Input     json.RawMessage `json:"input,omitempty"`       // type=tool_use
}

type anMessage struct {
	Content any    `json:"content"` // string or []anBlock
	Role    string `json:"role"`
}

type anTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anRequest struct {
	Model     string      `json:"model"`
	System    string      `json:"system,omitempty"`
	Messages  []anMessage `json:"messages"`
	Tools     []anTool    `json:"tools,omitempty"`
	MaxTokens int         `json:"max_tokens"`
}

type anResponse struct {
	StopReason string    `json:"stop_reason"`
	Content    []anBlock `json:"content"`
	Usage      *anUsage  `json:"usage"`
}

// anUsage is the Anthropic token accounting block.
type anUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// toUsage maps the wire block into the normalized Usage. A nil block yields
// a zero Usage, meaning "not reported".
func (u *anUsage) toUsage() Usage {
	if u == nil {
		return Usage{}
	}
	return Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens}
}

type anModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
}

type anModels struct {
	Data    []anModel `json:"data"`
	HasMore bool      `json:"has_more"`
}

// Models lists the models exposed by GET /v1/models (Anthropic). The first
// page is enough for an interactive listing; the API returns all models when
// no limit parameter is given.
func (p *anthropicProvider) Models(ctx context.Context) ([]ModelInfo, error) {
	data, err := p.ep.getJSON(ctx, "/v1/models")
	if err != nil {
		return nil, err
	}
	var resp anModels
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("provider: decode models response: %v (body: %s)", err, snippet(data))
	}
	out := make([]ModelInfo, 0, len(resp.Data))
	for _, m := range resp.Data {
		if m.ID == "" {
			continue
		}
		out = append(out, ModelInfo{ID: m.ID, OwnedBy: m.DisplayName})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Name reports the provider kind.
func (p *anthropicProvider) Name() string { return "anthropic" }

func (p *anthropicProvider) Complete(ctx context.Context, sessionID string, req Request) (Response, error) {
	var system strings.Builder
	var messages []anMessage
	var pendingTool []anBlock // consecutive RoleTool messages merge into one user turn

	flushTool := func() {
		if len(pendingTool) > 0 {
			messages = append(messages, anMessage{Role: "user", Content: pendingTool})
			pendingTool = nil
		}
	}

	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if system.Len() > 0 {
				system.WriteString("\n")
			}
			system.WriteString(m.Content)
		case RoleUser:
			flushTool()
			messages = append(messages, anMessage{Role: "user", Content: m.Content})
		case RoleAssistant:
			flushTool()
			var blocks []anBlock
			if m.Content != "" {
				blocks = append(blocks, anBlock{Type: "text", Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				blocks = append(blocks, anBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Name,
					Input: rawOrEmpty(tc.Arguments),
				})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anBlock{Type: "text", Text: ""})
			}
			messages = append(messages, anMessage{Role: "assistant", Content: blocks})
		case RoleTool:
			pendingTool = append(pendingTool, anBlock{
				Type:      "tool_result",
				ToolUseID: m.ToolCallID,
				Content:   m.Content,
			})
		}
	}
	flushTool()

	tools := make([]anTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, anTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: rawOrEmpty(t.Parameters),
		})
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	body, err := json.Marshal(anRequest{
		Model:     req.Model,
		MaxTokens: maxTokens,
		System:    system.String(),
		Messages:  messages,
		Tools:     tools,
	})
	if err != nil {
		return Response{}, fmt.Errorf("provider: encode request: %v", err)
	}

	// Anthropic authenticates via the x-api-key header (configured on the
	// endpoint in New), not the Authorization Bearer header.
	data, err := p.ep.postJSON(ctx, sessionID, "/v1/messages", body)
	if err != nil {
		return Response{}, err
	}
	var resp anResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return Response{}, fmt.Errorf("provider: decode response: %v (body: %s)", err, snippet(data))
	}
	out := Response{FinishReason: resp.StopReason, Usage: resp.Usage.toUsage()}
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			out.Content += b.Text
		case "thinking":
			if s := strings.TrimSpace(b.Thinking); s != "" {
				if out.Reasoning != "" {
					out.Reasoning += "\n\n"
				}
				out.Reasoning += s
			}
		case "tool_use":
			args := string(b.Input)
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Arguments: args})
		}
	}
	return out, nil
}
