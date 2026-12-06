// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package tui is fred's plain-ANSI chat UI. It is deliberately simple: a
// line-at-a-time prompt, a banner, and a few /commands. No screen
// management, no dependencies beyond the standard library.
//
// Every user line (that is not a /command) is one agent turn: the model may
// answer directly or run tool calls; gated tools pause the loop and ask the
// human for approval.
package tui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/UNO-SOFT/fred/internal/agent"
	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
)

// version is shown in the banner. Keep it in sync with the MCP client's
// advertised version.
const version = "0.1.0"

// UI is one interactive session.
type UI struct {
	agent    *agent.Agent
	store    *session.Store
	res      *config.Resolved
	in       *bufio.Scanner
	out      io.Writer
	tty      bool
	warnings []string
}

// New returns a UI reading from stdin and writing to out. warnings (e.g. an
// unreachable MCP server) are shown in the banner. The agent is injected
// with SetAgent before Run (it needs the UI's approver, so it is built
// after this UI).
func New(store *session.Store, res *config.Resolved, out io.Writer, tty bool, warnings ...string) *UI {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024) // tolerate long pasted lines
	return &UI{
		store:    store,
		res:      res,
		in:       sc,
		out:      out,
		tty:      tty,
		warnings: warnings,
	}
}

// SetAgent injects the agent (after it has been built with the UI's
// Approver).
func (u *UI) SetAgent(a *agent.Agent) { u.agent = a }

// Approver is the interactive approval gate: it pauses the agent and asks
// the human. Only "y"/"yes" approves (fail-closed on any other answer,
// including an empty line). On denial the human may add a note, which the
// agent forwards to the model as <tool_call_denied_with_instructions>.
func (u *UI) Approver() agent.Approver {
	return func(ctx context.Context, tc provider.ToolCall) (bool, string) {
		fmt.Fprintf(u.out, "  [gate] %s %s\n", tc.Name, oneLine(tc.Arguments))
		fmt.Fprint(u.out, "  approve? (y/n): ")
		line := u.nextLine()
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, ""
		}
		fmt.Fprint(u.out, "  note for the model (blank to skip): ")
		return false, strings.TrimSpace(u.nextLine())
	}
}

// Run starts the interactive loop under ctx; it returns on /exit, /quit or
// EOF (piped stdin).
func (u *UI) Run(ctx context.Context) {
	u.banner()
	for {
		if u.tty {
			fmt.Fprint(u.out, "fred> ")
		}
		if !u.in.Scan() {
			fmt.Fprintln(u.out) // clean break on EOF
			return
		}
		line := strings.TrimSpace(u.in.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			if u.command(line) {
				return // /exit
			}
			continue
		}
		u.turn(ctx, line)
	}
}

// turn runs one agent turn and prints progress and the answer.
func (u *UI) turn(ctx context.Context, input string) {
	u.agent.OnEvents(u.eventLine)
	out, err := u.agent.Run(ctx, input)
	u.agent.OnEvents(nil)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(u.out, "  (interrupted)")
		} else {
			fmt.Fprintf(u.out, "  error: %v\n", err)
		}
		return
	}
	if out != "" {
		fmt.Fprintln(u.out, out)
	}
}

// eventLine prints one tool-call progress line.
func (u *UI) eventLine(e agent.Event) {
	switch e.Kind {
	case "call":
		fmt.Fprintf(u.out, "  -> %s %s\n", e.Tool, oneLine(e.Detail))
	case "denied":
		if e.Detail != "" {
			fmt.Fprintf(u.out, "  [denied] %s — note: %s\n", e.Tool, oneLine(e.Detail))
		} else {
			fmt.Fprintf(u.out, "  [denied] %s\n", e.Tool)
		}
	case "error":
		fmt.Fprintf(u.out, "  [error] %s: %s\n", e.Tool, oneLine(e.Detail))
	case "unknown":
		fmt.Fprintf(u.out, "  [error] unknown tool %q\n", e.Tool)
	}
}

// command handles a /command. It reports whether the loop should end.
func (u *UI) command(line string) bool {
	name := line
	rest := ""
	if i := strings.IndexByte(line, ' '); i >= 0 {
		name, rest = line[:i], strings.TrimSpace(line[i+1:])
	}
	switch name {
	case "/exit", "/quit":
		return true
	case "/help":
		u.help()
	case "/clear":
		if err := u.agent.Session().Clear(); err != nil {
			fmt.Fprintf(u.out, "  error: %v\n", err)
		} else {
			fmt.Fprintln(u.out, "  context cleared (session id kept)")
		}
	case "/tools":
		u.tools()
	case "/model":
		u.model()
	case "/sessions":
		u.sessions()
	case "/resume":
		u.resume(rest)
	default:
		fmt.Fprintf(u.out, "  unknown command %q (try /help)\n", name)
	}
	return false
}

func (u *UI) banner() {
	res := u.res
	fmt.Fprintf(u.out, "fred v%s — sandboxed terminal coding agent\n", version)
	fmt.Fprintf(u.out, "  working dir : %s\n", res.Cwd)
	prov := res.Provider
	local := ""
	if res.ProviderLocal {
		local = " (local)"
	}
	fmt.Fprintf(u.out, "  provider    : %s%s\n", prov.Kind, local)
	if prov.BaseURL != "" {
		fmt.Fprintf(u.out, "               %s [source: %s]\n", prov.BaseURL, res.ProviderSource)
	}
	fmt.Fprintf(u.out, "  model       : %s\n", prov.Model)
	fmt.Fprintf(u.out, "  session     : %s\n", u.agent.Session().ID)
	if res.Cfg.Sandbox.Insecure {
		fmt.Fprintf(u.out, "  sandbox     : INSECURE — Landlock enforcement is disabled; nothing is contained\n")
	} else {
		fmt.Fprintf(u.out, "  sandbox     : Landlock enforced per tool call; file tools contained by os.Root\n")
	}
	for _, w := range u.warnings {
		fmt.Fprintf(u.out, "  warning     : %s\n", w)
	}
	fmt.Fprintf(u.out, "  commands    : /help /tools /model /sessions /resume <id> /clear /exit\n")
}

func (u *UI) help() {
	fmt.Fprintln(u.out, `Type a message to send it to the model; lines starting with "/" are commands.
  /help            this help
  /tools           list the available tools (and which are gated)
  /model           show the active provider and model
  /sessions        list recent sessions
  /resume <id>     switch to an existing session
  /clear           clear the conversation context (same session id)
  /exit            leave (alias: /quit)
Gated tools (write, edit, bash, web_search, http_fetch, MCP tools) pause and
ask for approval before they run.`)
}

func (u *UI) tools() {
	type info struct {
		gate bool
		desc string
	}
	byName := map[string]info{}
	names := []string{}
	for _, t := range u.agent.Tools() {
		s := t.Spec()
		byName[s.Name] = info{gate: t.Gate(), desc: firstLine(s.Description)}
		names = append(names, s.Name)
	}
	sort.Strings(names)
	for _, name := range names {
		i := byName[name]
		gate := ""
		if i.gate {
			gate = " [gated] "
		}
		fmt.Fprintf(u.out, "  %-16s%s%s\n", name, gate, i.desc)
	}
}

func (u *UI) model() {
	res := u.res
	fmt.Fprintf(u.out, "  model  : %s\n", res.Provider.Model)
	fmt.Fprintf(u.out, "  kind   : %s\n", res.Provider.Kind)
	if res.Provider.BaseURL != "" {
		fmt.Fprintf(u.out, "  base url: %s (%s)\n", res.Provider.BaseURL, res.ProviderSource)
	}
	if res.APIKeyPresent {
		fmt.Fprintln(u.out, "  api key: present")
	}
}

func (u *UI) sessions() {
	list, err := u.store.List()
	if err != nil {
		fmt.Fprintf(u.out, "  error: %v\n", err)
		return
	}
	if len(list) == 0 {
		fmt.Fprintln(u.out, "  (no sessions)")
		return
	}
	cur := u.agent.Session().ID
	for i := range list {
		if i >= 10 {
			break
		}
		s := &list[i]
		mark := " "
		if s.ID == cur {
			mark = "*"
		}
		fmt.Fprintf(u.out, "  %s %s  %s  %s\n", mark, s.ID, s.Created.Format("2006-01-02 15:04"), s.Model)
	}
	fmt.Fprintln(u.out, "  (* = current) — switch with: /resume <id>")
}

func (u *UI) resume(id string) {
	if id == "" {
		fmt.Fprintln(u.out, "  usage: /resume <id>   (see /sessions)")
		return
	}
	se, err := u.store.Open(id)
	if err != nil {
		fmt.Fprintf(u.out, "  error: %v\n", err)
		return
	}
	u.agent.SetSession(se)
	fmt.Fprintf(u.out, "  resumed %s (%d messages, model %s)\n", se.ID, len(se.Messages()), se.Model())
}

// nextLine reads one line of input, or "" on EOF.
func (u *UI) nextLine() string {
	if !u.in.Scan() {
		return ""
	}
	return u.in.Text()
}

// oneLine renders a possibly multiline value as a short single line.
func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\n", " ")
	const max = 120
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// firstLine returns the first line of a multi-line string.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
