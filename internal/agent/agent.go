// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package agent drives the conversation: it sends the session context and
// tool specs to the provider, executes the tool calls the model requests
// (through the sandbox), and feeds the results back until the model produces
// a final answer.
//
// The agent is the only component that talks to the provider and the only
// component that runs tools. The TUI and the one-shot CLI are thin shells
// over it.
package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/memory"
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
	Kind   string // "call" | "error" | "unknown" | "thinking" | ... | "stats"
	Detail string // the args or the error text
	// Stats carries the telemetry of a "stats" event (nil otherwise): the
	// context size and the speed of the completion that requested the tool
	// call(s) just executed.
	Stats *Stats
}

// Stats is one telemetry sample, emitted after a round of tool calls: how
// large the context is and how fast the completion that asked for those
// calls ran. Counting is non-streaming, so the speed is the average over the
// whole call, not a live rate.
type Stats struct {
	// ContextTokens estimates the size of the next request in tokens (the
	// same figure /context shows).
	ContextTokens int
	// PromptTokens is the request size the endpoint reported for the call
	// that just finished; 0 when the endpoint does not report usage. It
	// slightly trails ContextTokens because the tool results are not in it.
	PromptTokens int
	// CompletionTokens is the generated token count: the endpoint's own
	// count when reported, else an estimate (see Estimated).
	CompletionTokens int
	// Estimated reports that CompletionTokens is fred's estimate.
	Estimated bool
	// Duration is the wall time of the completion call.
	Duration time.Duration
	// Window is the configured context window (0 = unknown/disabled).
	Window int
}

// TokensPerSecond reports the generation speed, or 0 when it is unknown.
func (s Stats) TokensPerSecond() float64 {
	if s.Duration <= 0 || s.CompletionTokens <= 0 {
		return 0
	}
	return float64(s.CompletionTokens) / s.Duration.Seconds()
}

// String renders the telemetry as one compact line, e.g.
//
//	context ~12.3k/128k (9%) · 212 tok in 4.9s = 43.3 tok/s
//
// Missing pieces are omitted rather than printed as zeros.
func (s Stats) String() string {
	parts := make([]string, 0, 3)
	ctx := "~" + formatTokens(s.ContextTokens)
	if s.Window > 0 {
		parts = append(parts, fmt.Sprintf("context %s/%s (%d%%)",
			ctx, formatTokens(s.Window), s.ContextTokens*100/s.Window))
	} else {
		parts = append(parts, "context "+ctx+" tokens")
	}
	if s.PromptTokens > 0 && !nearlyEqual(s.PromptTokens, s.ContextTokens) {
		// The endpoint counted this request itself; show its figure when
		// it disagrees with the estimate, so drift is visible.
		parts = append(parts, "reported "+formatTokens(s.PromptTokens))
	}
	speed := ""
	if s.CompletionTokens > 0 {
		approx := ""
		if s.Estimated {
			approx = "~"
		}
		speed = fmt.Sprintf("%s%d tok", approx, s.CompletionTokens)
	}
	if s.Duration > 0 {
		if speed != "" {
			speed += " in "
		}
		speed += formatDuration(s.Duration)
	}
	if tps := s.TokensPerSecond(); tps > 0 {
		speed += " = " + formatSpeed(tps) + " tok/s"
	}
	if speed != "" {
		parts = append(parts, speed)
	}
	return strings.Join(parts, " · ")
}

// formatTokens renders a token count compactly: 950, 12.3k, 1.5M.
func formatTokens(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n)
	case n < 1_000_000:
		return trimZero(float64(n)/1000) + "k"
	default:
		return trimZero(float64(n)/1_000_000) + "M"
	}
}

// formatSpeed renders a rate with one decimal below 100 tok/s.
func formatSpeed(tps float64) string {
	if tps >= 100 {
		return strconv.Itoa(int(tps + 0.5))
	}
	return trimZero(tps)
}

// formatDuration renders a call duration: 0.8s, 4.9s, 1m12s.
func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return trimZero(d.Seconds()) + "s"
	}
	d = d.Round(time.Second)
	return fmt.Sprintf("%dm%02ds", int(d/time.Minute), int(d%time.Minute/time.Second))
}

// trimZero formats v with one decimal, dropping a trailing ".0".
func trimZero(v float64) string {
	s := strconv.FormatFloat(v, 'f', 1, 64)
	return strings.TrimSuffix(s, ".0")
}

// nearlyEqual reports whether two token counts agree closely enough that
// showing both would be noise: within 5%. ContextTokens deliberately trails
// the request the endpoint saw (the tool results were appended after it), so
// that gap alone must not produce a "reported" note.
func nearlyEqual(a, b int) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d*20 <= a+b
}

// RouteFunc chooses the model for one turn. detail is a short human-readable
// explanation shown to the user. Returning an empty model keeps the default.
type RouteFunc func(ctx context.Context, input string) (model, detail string, err error)

// Agent is one fred conversation against one provider.
type Agent struct {
	prov      provider.Provider
	reg       *tools.Registry
	se        *session.Session
	res       *config.Resolved
	events    func(Event)
	route     RouteFunc
	memory    *memory.Store
	sysPrompt string // overrides SystemPrompt when non-empty (subagents)
	turnModel string // model chosen for the current turn
}

// New wires an agent over the provider, tool registry and session.
func New(prov provider.Provider, reg *tools.Registry, se *session.Session, res *config.Resolved) *Agent {
	return &Agent{prov: prov, reg: reg, se: se, res: res}
}

// NewWithSystemPrompt is New with an explicit system prompt. Subagents use
// it to get a role-specific instruction on top of the base prompt.
func NewWithSystemPrompt(prov provider.Provider, reg *tools.Registry, se *session.Session, res *config.Resolved, prompt string) *Agent {
	a := New(prov, reg, se, res)
	a.sysPrompt = prompt
	return a
}

// SetRouter installs the per-turn model chooser (nil disables routing).
func (a *Agent) SetRouter(fn RouteFunc) { a.route = fn }

// OnEvents sets the progress sink (nil = quiet).
func (a *Agent) OnEvents(fn func(Event)) { a.events = fn }

// Tools returns the registered tools in order (for /tools).
func (a *Agent) Tools() []tools.Tool { return a.reg.List() }

// Session returns the backing session.
func (a *Agent) Session() *session.Session { return a.se }

// SetMemory wires the durable memory store (nil disables /memory). It also
// applies the configured decay model, so ageing follows the user's config.
func (a *Agent) SetMemory(m *memory.Store) {
	a.memory = m
	if m != nil {
		m.SetDecayModel(memory.DecayModel(a.res.Cfg.Memory.Decay))
	}
}

// Memory reports the durable memory store, or nil.
func (a *Agent) Memory() *memory.Store { return a.memory }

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
// Tool-level problems (unknown tool, tool error) never abort the turn: they
// are reported to the model as <tool_call_error> results and the model gets
// to adapt. Only provider
// failures, context cancellation and session write failures propagate.
func (a *Agent) Run(ctx context.Context, input string) (string, error) {
	a.maybeCompact(ctx)
	a.turnModel = a.res.Provider.Model
	if a.route != nil {
		model, detail, err := a.route(ctx, input)
		switch {
		case err != nil:
			a.emit(Event{Tool: "autorouter", Kind: "error", Detail: err.Error()})
		case model != "":
			a.turnModel = model
			a.emit(Event{Tool: "autorouter", Kind: "route", Detail: detail})
		}
	}
	if err := a.se.Append(provider.Message{Role: provider.RoleUser, Content: input}); err != nil {
		return "", err
	}
	for round := 0; round < maxRounds; round++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		start := time.Now()
		resp, err := a.prov.Complete(ctx, a.se.ID, provider.Request{
			Model:     a.turnModel,
			Messages:  a.messages(),
			Tools:     a.reg.Specs(),
			MaxTokens: a.res.Provider.MaxTokens,
		})
		elapsed := time.Since(start)
		if err != nil {
			return "", fmt.Errorf("provider: %v", err)
		}
		if s := strings.TrimSpace(resp.Reasoning); s != "" {
			a.emit(Event{Tool: "model", Kind: "thinking", Detail: s})
		}
		if len(resp.ToolCalls) > 0 {
			if s := strings.TrimSpace(resp.Content); s != "" {
				a.emit(Event{Tool: "model", Kind: "message", Detail: s})
			}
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
			// Right after each tool call: the context size (the result
			// was just appended) and the speed of the completion that
			// requested the call.
			a.emitStats(resp, elapsed)
		}
	}
	return "", fmt.Errorf("fred stopped: reached %d tool-calling rounds without a final answer", maxRounds)
}

// emitStats reports the telemetry of a completed round of tool calls: the
// context size after the results were appended, and the speed of the
// completion that requested them. The endpoint's own token counts are used
// when it reports them; otherwise the numbers are fred's estimates (which is
// also what makes the speed comparable across endpoints without a tokenizer).
func (a *Agent) emitStats(resp provider.Response, elapsed time.Duration) {
	st := Stats{
		ContextTokens:    a.contextTokens(),
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
		Duration:         elapsed,
		Window:           a.res.Provider.ContextWindow,
	}
	if st.CompletionTokens <= 0 {
		st.CompletionTokens = responseTokens(resp)
		st.Estimated = true
	}
	a.emit(Event{Tool: "stats", Kind: "stats", Detail: st.String(), Stats: &st})
}

// responseTokens estimates the generated tokens of a response: the answer
// text, the reasoning text and the arguments of the requested tool calls.
func responseTokens(resp provider.Response) int {
	n := estimateTokens(resp.Content) + estimateTokens(resp.Reasoning)
	for _, tc := range resp.ToolCalls {
		n += estimateTokens(tc.Name) + estimateTokens(tc.Arguments)
	}
	return n
}

// compactPrompt instructs the model how to summarize a conversation that
// is about to replace its own context.
const compactPrompt = `Summarize the conversation below so it can replace the original context.
Keep, in compact form:
- the user's goals, requirements and decisions;
- facts established about the codebase, files and commands;
- the current state of the work: what is done, what failed and why;
- concrete identifiers (file paths, functions, commands, error texts).
Do not invent anything. Reply with the summary only.

Conversation:
`

// compactTranscriptCap bounds the transcript sent for summarization (in
// runes), so a huge conversation cannot exceed the endpoint's context by
// itself. The beginning and the end are kept; the middle is elided.
const compactTranscriptCap = 200_000

// Compact asks the model to summarize the current conversation, then
// replaces the session context with that summary. instructions (optional)
// are appended to the summarization request, e.g. "focus on the failing
// tests". It returns the summary; a nil summary with a nil error means the
// context was already empty. The session is left untouched if the provider
// fails or returns an empty summary.
func (a *Agent) Compact(ctx context.Context, instructions string) (string, error) {
	msgs := a.se.Messages()
	if len(msgs) == 0 {
		return "", nil
	}
	prompt := compactPrompt + transcript(msgs)
	if s := strings.TrimSpace(instructions); s != "" {
		prompt += "\n\nAdditional instructions: " + s
	}
	resp, err := a.prov.Complete(ctx, a.se.ID, provider.Request{
		Model:     a.res.Provider.Model,
		Messages:  []provider.Message{{Role: provider.RoleUser, Content: prompt}},
		MaxTokens: a.res.Provider.MaxTokens,
	})
	if err != nil {
		return "", fmt.Errorf("compact: %v", err)
	}
	summary := strings.TrimSpace(resp.Content)
	if summary == "" {
		return "", fmt.Errorf("compact: provider returned an empty summary")
	}
	if err := a.se.Replace([]provider.Message{{
		Role:    provider.RoleUser,
		Content: "[conversation summary from compaction]\n" + summary,
	}}); err != nil {
		return "", err
	}
	return summary, nil
}

// transcript renders messages for a summarization prompt, eliding the
// middle when the result is too large.
func transcript(msgs []provider.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		fmt.Fprintf(&b, "\n[%s]\n%s\n", m.Role, m.Content)
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "[tool call %s] %s\n", tc.Name, tc.Arguments)
		}
	}
	s := b.String()
	r := []rune(s)
	if len(r) <= compactTranscriptCap {
		return s
	}
	const marker = "\n[... middle of the conversation omitted ...]\n"
	head := compactTranscriptCap / 4
	tail := compactTranscriptCap - head - len([]rune(marker))
	return string(r[:head]) + marker + string(r[len(r)-tail:])
}

// autoCompactPercent is the percentage of the context window at which Run
// compacts automatically.
const autoCompactPercent = 80

// ContextStats reports the estimated size of the next request in tokens and
// the configured context window. A window <= 0 means automatic compaction is
// disabled. The estimate is deliberately approximate (about four ASCII
// characters or one non-ASCII rune per token, plus small per-message
// overhead); fred has no provider tokenizer.
func (a *Agent) ContextStats() (tokens, window int) {
	return a.contextTokens(), a.res.Provider.ContextWindow
}

// contextTokens estimates the tokens of the system prompt, the persisted
// messages and the tool specs sent with every request.
func (a *Agent) contextTokens() int {
	n := estimateTokens(a.prompt())
	for _, m := range a.se.Messages() {
		n += messageTokens(m)
	}
	for _, s := range a.reg.Specs() {
		n += 4 + estimateTokens(s.Name) + estimateTokens(s.Description) + estimateTokens(s.Parameters)
	}
	return n
}

// maybeCompact summarizes the conversation when the estimated context has
// grown past autoCompactPercent of the configured window. It runs before a
// new user turn is appended, so the new request itself is always sent
// verbatim. Failures are reported as an event but do not abort the turn: the
// provider request that follows will report a real context overflow.
func (a *Agent) maybeCompact(ctx context.Context) {
	window := a.res.Provider.ContextWindow
	if window <= 0 {
		return
	}
	threshold := window * autoCompactPercent / 100
	tokens := a.contextTokens()
	if tokens <= threshold {
		return
	}
	a.emit(Event{Tool: "context", Kind: "compact",
		Detail: fmt.Sprintf("estimated %d tokens > %d (window %d); summarizing", tokens, threshold, window)})
	if _, err := a.Compact(ctx, ""); err != nil {
		a.emit(Event{Tool: "compaction", Kind: "error", Detail: err.Error()})
		return
	}
	a.emit(Event{Tool: "context", Kind: "compacted",
		Detail: fmt.Sprintf("estimated %d → %d tokens", tokens, a.contextTokens())})
}

// estimateTokens approximates a text's token count: one token per four
// ASCII characters, and one per non-ASCII rune (CJK, Cyrillic, emoji, ...).
func estimateTokens(s string) int {
	n := 0
	for _, r := range s {
		if r < 0x80 {
			n++
		} else {
			n += 4
		}
	}
	return (n + 3) / 4
}

// messageTokens estimates one message, including role and tool-call overhead.
func messageTokens(m provider.Message) int {
	n := 4 + estimateTokens(m.Content)
	for _, tc := range m.ToolCalls {
		n += 8 + estimateTokens(tc.Name) + estimateTokens(tc.Arguments)
	}
	return n
}

// prompt is the system message for this turn: an explicit override when one
// was given (a subagent role), otherwise the config prompt plus the durable
// memory block.
func (a *Agent) prompt() string {
	if a.sysPrompt != "" {
		return a.sysPrompt
	}
	return SystemPromptWithMemory(a.res, a.memory)
}

// messages returns the request context: the system prompt first (never
// persisted; regenerated so config changes and newly saved memory are always
// reflected), then the session's persisted messages.
func (a *Agent) messages() []provider.Message {
	prompt := a.prompt()
	out := make([]provider.Message, 0, len(a.se.Messages())+1)
	out = append(out, provider.Message{Role: provider.RoleSystem, Content: prompt})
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
