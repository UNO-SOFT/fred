// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package agent drives the conversation: it sends the session context and
// tool specs to the provider, executes the tool calls the model requests
// (through the human approval gate and the sandbox), and feeds the results
// back until the model produces a final answer.
//
// The agent is the only component that talks to the provider and the only
// component that runs tools. The TUI and the one-shot CLI are thin shells
// over it.
package agent

import (
	"context"
	"fmt"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// maxRounds caps the tool-calling loop per turn: each round is one provider
// request plus the execution of the tool calls it requested. Twenty is
// generous for real work and bounds runaway loops.
const maxRounds = 200

// Event is one observable step of a turn, for progress display.
type Event struct {
	Tool   string // the requested tool name (may be unknown)
	Kind   string // "call" | "denied" | "error" | "unknown"
	Detail string // the args, the denial note or the error text
}

// Decision is a human's answer to an approval request.
type Decision struct {
	// Approve lets the tool run. The zero value refuses: an approver that
	// forgets to set it denies, so a bug fails closed.
	Approve bool
	// Note, when non-empty, is forwarded to the model as guidance
	// (<tool_call_denied_with_instructions>). It is only meaningful when
	// Approve is false.
	Note string
}

// Approver asks a human whether a gated tool call may run. detail is the
// model's arguments; the same text is passed to the Event sink.
type Approver func(ctx context.Context, tool, detail string) (Decision, error)

// Agent is one fred conversation against one provider.
type Agent struct {
	prov     provider.Provider
	reg      *tools.Registry
	se       *session.Session
	res      *config.Resolved
	events   func(Event)
	approver Approver
}

// New wires an agent over the provider, tool registry and session. The
// agent starts with no approver, so every gated call is denied until
// SetApprover supplies one (fail-closed).
func New(prov provider.Provider, reg *tools.Registry, se *session.Session, res *config.Resolved) *Agent {
	return &Agent{prov: prov, reg: reg, se: se, res: res}
}

// SetApprover sets the human approval sink consulted for gated tools. A nil
// approver denies every gated call.
func (a *Agent) SetApprover(fn Approver) { a.approver = fn }

// OnEvents sets the progress sink (nil = quiet).
func (a *Agent) OnEvents(fn func(Event)) { a.events = fn }

// Tools returns the registered tools in order (for /tools).
func (a *Agent) Tools() []tools.Tool { return a.reg.List() }

// Session returns the backing session.
func (a *Agent) Session() *session.Session { return a.se }

// SetSession switches the backing session (resume).
func (a *Agent) SetSession(se *session.Session) { a.se = se }

// SetProvider switches the endpoint used for subsequent completion calls.
// The same session and tools are kept: the conversation continues against
// the newly selected model.
func (a *Agent) SetProvider(prov provider.Provider) { a.prov = prov }

// Model reports the active model name.
func (a *Agent) Model() string { return a.res.Provider.Model }

// Models asks the active endpoint which models it serves. It is used by the
// /model command to list available models and to validate names.
func (a *Agent) Models(ctx context.Context) ([]provider.ModelInfo, error) {
	return a.prov.Models(ctx)
}

// Run executes one user turn: it appends the user message, loops
// provider-completes and tool executions until the model stops calling
// tools, and returns the final answer.
//
// Tool-level problems (unknown tool, denial, tool error) never abort the
// turn: they are reported to the model as <tool_call_error> /
// <tool_call_denied> results and the model gets to adapt. Only provider
// failures, context cancellation and session write failures propagate.
func (a *Agent) Run(ctx context.Context, input string) (string, error) {
	if err := a.se.Append(provider.Message{Role: provider.RoleUser, Content: input}); err != nil {
		return "", err
	}
	for round := 0; round < maxRounds; round++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		resp, err := a.prov.Complete(ctx, a.se.ID, provider.Request{
			Model:     a.res.Provider.Model,
			Messages:  a.messages(),
			Tools:     a.reg.Specs(),
			MaxTokens: a.res.Provider.MaxTokens,
		})
		if err != nil {
			return "", fmt.Errorf("provider: %v", err)
		}
		if len(resp.ToolCalls) == 0 {
			if err := a.se.Append(provider.Message{Role: provider.RoleAssistant, Content: resp.Content}); err != nil {
				return "", err
			}
			return resp.Content, nil
		}
		if err := a.se.Append(provider.Message{
			Role:      provider.RoleAssistant,
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		}); err != nil {
			return "", err
		}
		for _, tc := range resp.ToolCalls {
			if err := a.runTool(ctx, tc); err != nil {
				return "", err
			}
		}
	}
	return "", fmt.Errorf("fred stopped: reached %d tool-calling rounds without a final answer", maxRounds)
}

// messages returns the request context: the system prompt first (never
// persisted; regenerated so config changes are always reflected), then the
// session's persisted messages.
func (a *Agent) messages() []provider.Message {
	out := make([]provider.Message, 0, len(a.se.Messages())+1)
	out = append(out, provider.Message{Role: provider.RoleSystem, Content: SystemPrompt(a.res)})
	out = append(out, a.se.Messages()...)
	return out
}

// runTool executes one requested tool call, and appends
// the resulting tool message to the session under the call's original id.
func (a *Agent) runTool(ctx context.Context, tc provider.ToolCall) error {
	text := a.execute(ctx, tc)
	return a.se.Append(provider.Message{Role: provider.RoleTool, ToolCallID: tc.ID, Content: text})
}

// execute runs the tool, returning the result text the
// agent feeds back to the model.
func (a *Agent) execute(ctx context.Context, tc provider.ToolCall) string {
	t, ok := a.reg.Get(tc.Name)
	if !ok {
		a.emit(Event{Tool: tc.Name, Kind: "unknown", Detail: tc.Arguments})
		return fmt.Sprintf("<tool_call_error>unknown tool %q</tool_call_error>", tc.Name)
	}
	var note string
	if tools.IsGated(t) {
		var err error
		var ok bool
		ok, note, err = a.approve(ctx, tc)
		if err != nil {
			a.emit(Event{Tool: tc.Name, Kind: "error", Detail: err.Error()})
			return fmt.Sprintf("<tool_call_error>approval: %s</tool_call_error>", err.Error())
		}
		if !ok {
			a.emit(Event{Tool: tc.Name, Kind: "denied", Detail: note})
			if note != "" {
				return fmt.Sprintf("<tool_call_denied_with_instructions>%s</tool_call_denied_with_instructions>", note)
			}
			return "<tool_call_denied>"
		}
	}
	a.emit(Event{Tool: tc.Name, Kind: "call", Detail: tc.Arguments})
	out, err := t.Run(ctx, tc.Arguments)
	if err != nil {
		a.emit(Event{Tool: tc.Name, Kind: "error", Detail: err.Error()})
		return fmt.Sprintf("<tool_call_error>%s</tool_call_error>", err.Error())
	}
	return out
}

// approve asks the human about a gated call. With no approver installed the
// call is denied, so an unwired agent can never run a gated tool.
func (a *Agent) approve(ctx context.Context, tc provider.ToolCall) (bool, string, error) {
	if a.approver == nil {
		return false, "", nil
	}
	d, err := a.approver(ctx, tc.Name, tc.Arguments)
	if err != nil {
		return false, "", err
	}
	return d.Approve, d.Note, nil
}

func (a *Agent) emit(e Event) {
	if a.events != nil {
		a.events(e)
	}
}
