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
	"strings"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// maxRounds caps the tool-calling loop per turn: each round is one provider
// request plus the execution of the tool calls it requested. Twenty is
// generous for real work and bounds runaway loops.
const maxRounds = 20

// Approver decides whether a gated tool call may run. It returns the
// decision and, on denial, an optional note the agent forwards to the model
// as <tool_call_denied_with_instructions>. A nil Approver denies
// everything: the gate fails closed.
type Approver func(ctx context.Context, tc provider.ToolCall) (approved bool, note string)

// Event is one observable step of a turn, for progress display.
type Event struct {
	Tool   string // the requested tool name (may be unknown)
	Kind   string // "call" | "denied" | "error" | "unknown"
	Detail string // the args, the denial note or the error text
}

// Agent is one fred conversation against one provider.
type Agent struct {
	prov     provider.Provider
	reg      *tools.Registry
	se       *session.Session
	res      *config.Resolved
	approver Approver
	events   func(Event)
}

// New wires an agent over the provider, tool registry and session.
// approver may be nil; gated tools are then always denied.
func New(prov provider.Provider, reg *tools.Registry, se *session.Session, res *config.Resolved, approver Approver) *Agent {
	if approver == nil {
		approver = func(context.Context, provider.ToolCall) (bool, string) {
			return false, "no approver is available; gated tools are denied"
		}
	}
	return &Agent{prov: prov, reg: reg, se: se, res: res, approver: approver}
}

// OnEvents sets the progress sink (nil = quiet).
func (a *Agent) OnEvents(fn func(Event)) { a.events = fn }

// ApproveAll approves every gated call (the --approve-all flag, or a
// non-interactive run with approval.noninteractive = "approve").
func ApproveAll() Approver {
	return func(context.Context, provider.ToolCall) (bool, string) { return true, "" }
}

// DenyAll denies every gated call (the --deny-all flag, or a
// non-interactive run without an approver).
func DenyAll() Approver {
	return func(context.Context, provider.ToolCall) (bool, string) {
		return false, "no approver is available for this run; gated tools are denied"
	}
}

// Tools returns the registered tools in order (for /tools).
func (a *Agent) Tools() []tools.Tool { return a.reg.List() }

// Session returns the backing session.
func (a *Agent) Session() *session.Session { return a.se }

// SetSession switches the backing session (resume).
func (a *Agent) SetSession(se *session.Session) { a.se = se }

// Model reports the active model name.
func (a *Agent) Model() string { return a.res.Provider.Model }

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
		resp, err := a.prov.Complete(ctx, provider.Request{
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

// runTool executes one requested tool call, enforcing the gate, and appends
// the resulting tool message to the session under the call's original id.
func (a *Agent) runTool(ctx context.Context, tc provider.ToolCall) error {
	text := a.execute(ctx, tc)
	return a.se.Append(provider.Message{Role: provider.RoleTool, ToolCallID: tc.ID, Content: text})
}

// execute applies the gate and runs the tool, returning the result text the
// agent feeds back to the model.
func (a *Agent) execute(ctx context.Context, tc provider.ToolCall) string {
	t, ok := a.reg.Get(tc.Name)
	if !ok {
		a.emit(Event{Tool: tc.Name, Kind: "unknown", Detail: tc.Arguments})
		return fmt.Sprintf("<tool_call_error>unknown tool %q</tool_call_error>", tc.Name)
	}
	if t.Gate() {
		approved, note := a.approver(ctx, tc)
		if !approved {
			a.emit(Event{Tool: tc.Name, Kind: "denied", Detail: note})
			note = strings.TrimSpace(note)
			if note != "" {
				return "<tool_call_denied_with_instructions>" + note + "</tool_call_denied_with_instructions>"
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

func (a *Agent) emit(e Event) {
	if a.events != nil {
		a.events(e)
	}
}
