// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package tui is fred's plain-ANSI chat UI. It is deliberately simple: a
// line-at-a-time prompt, a banner, and a few /commands. No screen
// management. On a terminal the input line is edited with readline-style
// bindings (cursor movement, history recall, Ctrl-A/E/U/K/W, ...) and the
// history is persisted between runs.
//
// Every user line (that is not a /command) is one agent turn: the model may
// answer directly or run tool calls.
package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/chzyer/readline"

	"github.com/UNO-SOFT/fred/internal/agent"
	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/markdown"
	"github.com/UNO-SOFT/fred/internal/memory"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
)

// version is shown in the banner. Keep it in sync with the MCP client's
// advertised version.
const version = "0.1.0"

// UI is one interactive session.
type UI struct {
	out   io.Writer
	agent *agent.Agent
	store *session.Store
	res   *config.Resolved
	in    *bufio.Scanner
	// rl is the readline instance used on a terminal. It is nil when the
	// input is not a terminal (or readline could not be initialized); the
	// scanner path is used then.
	rl *readline.Instance
	// shell runs a "!command" escape line. It defaults to the real shell
	// wired to os.Stdin/Stdout/Stderr; tests may replace it.
	shell func(cmd string) error
	// setProvider applies a named provider to the running agent. It is
	// injected by main; tests may replace it.
	setProvider func(name string) error
	// listModels asks the active provider for the available models. Like
	// setProvider it is injected from main and replaceable in tests.
	listModels func(context.Context) ([]provider.ModelInfo, error)
	// compact summarizes and replaces the current conversation context.
	// It is injected from main and replaceable in tests.
	compact  func(context.Context, string) (string, error)
	warnings []string
	tty      bool
	// turnMu guards turnCancel, the cancel function of the turn in flight.
	// Ctrl-C (routed by watchInterrupt) cancels only that turn, never the
	// session: the next prompt starts a fresh one.
	turnMu     sync.Mutex
	turnCancel context.CancelFunc
}

// New returns a UI reading from stdin and writing to out. warnings (e.g. an
// unreachable MCP server) are shown in the banner. The agent is injected
// with SetAgent before Run.
func New(store *session.Store, res *config.Resolved, out io.Writer, tty bool, warnings ...string) *UI {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024) // tolerate long pasted lines
	u := &UI{
		store:    store,
		res:      res,
		in:       sc,
		out:      out,
		tty:      tty,
		warnings: warnings,
		shell:    defaultShell,
	}
	if tty {
		// A readline instance gives cursor movement, history recall and
		// the usual emacs bindings. If it cannot initialize (e.g. a
		// strange terminal), keep the plain scanner instead of failing.
		if rl, err := newReadline(os.Stdin, out); err == nil {
			u.rl = rl
		}
	}
	return u
}

// historyFile is the persistent readline history path: $XDG_STATE_HOME/fred/
// history, or ~/.local/state/fred/history. An empty string disables the
// persistent history (the in-memory history still works).
func historyFile() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "fred", "history")
}

// newReadline builds the readline instance for the interactive prompt. The
// history directory is created best-effort; readline silently keeps only an
// in-memory history when the file cannot be opened.
func newReadline(stdin io.ReadCloser, out io.Writer) (*readline.Instance, error) {
	hist := historyFile()
	if hist != "" {
		_ = os.MkdirAll(filepath.Dir(hist), 0o700)
	}
	return readline.NewEx(&readline.Config{
		Prompt:            "fred> ",
		HistoryFile:       hist,
		HistoryLimit:      2000,
		HistorySearchFold: true,
		InterruptPrompt:   "^C",
		EOFPrompt:         "",
		Stdin:             stdin,
		Stdout:            out,
		Stderr:            out,
	})
}

// SetAgent injects the agent.
func (u *UI) SetAgent(a *agent.Agent) { u.agent = a }

// SetProviderSwitch injects the callback used by /provider. It applies the
// named provider to the config and to the running agent.
func (u *UI) SetProviderSwitch(fn func(string) error) { u.setProvider = fn }

// SetModelLister injects the callback used by /model to list the models
// offered by the active provider.
func (u *UI) SetModelLister(fn func(context.Context) ([]provider.ModelInfo, error)) {
	u.listModels = fn
}

// SetCompactor injects the callback used by /compact to summarize and
// replace the current context.
func (u *UI) SetCompactor(fn func(context.Context, string) (string, error)) {
	u.compact = fn
}

// Run starts the interactive loop under ctx; it returns on /exit, /quit or
// EOF (piped stdin). Ctrl-C cancels the turn in flight only — the loop keeps
// accepting prompts and every new prompt starts a fresh turn.
func (u *UI) Run(ctx context.Context) {
	if u.rl != nil {
		defer u.rl.Close()
	}
	stopInterrupt := u.watchInterrupt()
	defer stopInterrupt()
	u.banner()
	for {
		line, ok := u.read()
		if !ok {
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if u.runLine(ctx, line) {
			return
		}
	}
}

// watchInterrupt routes SIGINT to the running turn for as long as the loop
// runs, and returns the stop function. Registering a handler matters even
// when no turn is running: without one the default action of SIGINT would
// kill fred, while with one a stray Ctrl-C at the prompt is dropped with a
// notice instead.
func (u *UI) watchInterrupt() func() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-sig:
				u.interrupt()
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(sig)
		close(done)
	}
}

// interrupt cancels the turn in flight, if any. It is the route for Ctrl-C
// (and for tests, which call it directly instead of raising a signal). A
// stray Ctrl-C at the prompt would otherwise be dropped in silence, which
// reads like a hung terminal, so the dropped keystroke is acknowledged.
func (u *UI) interrupt() {
	u.turnMu.Lock()
	cancel := u.turnCancel
	u.turnMu.Unlock()
	if cancel == nil {
		fmt.Fprintln(u.out, "  (no turn in flight)")
		return
	}
	cancel()
}

// read reads one input line. On a terminal it uses readline (which prints
// the prompt itself); otherwise it reads from the scanner. ok is false on
// EOF or /exit-worthy terminal state.
func (u *UI) read() (line string, ok bool) {
	if u.rl != nil {
		s, err := u.rl.Readline()
		if err != nil {
			if errors.Is(err, readline.ErrInterrupt) {
				// Ctrl-C at the prompt aborts the current line, not the
				// session: print a newline and prompt again.
				fmt.Fprintln(u.out)
				return "", true
			}
			fmt.Fprintln(u.out) // clean break on EOF
			return "", false
		}
		return s, true
	}
	if u.tty {
		fmt.Fprint(u.out, "fred> ")
	}
	if !u.in.Scan() {
		fmt.Fprintln(u.out) // clean break on EOF
		return "", false
	}
	return u.in.Text(), true
}

// runLine dispatches one non-empty line and reports whether the loop should
// end (an explicit /exit or /quit). A "!" line is a shell escape, a "/" line
// is a command, anything else is an agent turn.
func (u *UI) runLine(ctx context.Context, line string) bool {
	switch {
	case strings.HasPrefix(line, "!"):
		u.escape(line)
	case strings.HasPrefix(line, "/"):
		return u.command(ctx, line)
	default:
		u.turn(ctx, line)
	}
	return false
}

// escape runs a "!command" line in the user's shell, wired directly to the
// terminal (os.Stdin, os.Stdout and os.Stderr). This is a deliberate escape
// hatch: the command does NOT pass the agent or the sandbox, and is not
// recorded in the session. It is the user's own shell,
// run in their own terminal — exactly what they would get if they had typed
// it directly. A non-zero exit is the command's status, not a fred error.
func (u *UI) escape(line string) {
	cmd := strings.TrimSpace(line[1:])
	if cmd == "" {
		return
	}
	if u.shell == nil {
		u.shell = defaultShell
	}
	if err := u.shell(cmd); err != nil {
		fmt.Fprintf(u.out, "  shell error: %v\n", err)
	}
}

// defaultShell runs cmd in the user's shell ($SHELL, else /bin/sh), with
// stdin/stdout/stderr passed straight through to the terminal. It returns an
// error only for a spawn failure (no shell found, etc.); a non-zero exit is
// returned as nil.
func defaultShell(cmd string) error {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	c := exec.Command(shell, "-c", cmd)
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	err := c.Run()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil
		}
		return err
	}
	return nil
}

// turn runs one agent turn and prints progress and the answer. The turn gets
// its own cancellable context: Ctrl-C cancels this turn only (the sandboxed
// children are killed with it), and the next prompt starts a fresh one.
func (u *UI) turn(ctx context.Context, input string) {
	turnCtx, cancel := context.WithCancel(ctx)
	u.turnMu.Lock()
	u.turnCancel = cancel
	u.turnMu.Unlock()
	defer func() {
		u.turnMu.Lock()
		u.turnCancel = nil
		u.turnMu.Unlock()
		cancel()
	}()

	u.agent.OnEvents(u.eventLine)
	out, err := u.agent.Run(turnCtx, input)
	u.agent.OnEvents(nil)
	if err != nil {
		if turnCtx.Err() != nil {
			fmt.Fprintln(u.out, "  (interrupted)")
		} else {
			fmt.Fprintf(u.out, "  error: %v\n", err)
		}
		return
	}
	if out != "" {
		u.printMarkdown(out)
	}
}

// printMarkdown writes an agent answer. On a color terminal it is rendered as
// styled Markdown; otherwise the source is printed verbatim, so piped output
// and redirects stay plain.
func (u *UI) printMarkdown(s string) {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return
	}
	r := markdown.Renderer{Color: u.tty && markdown.ColorEnabled(u.out)}
	fmt.Fprintln(u.out, r.Render(s))
}

// eventLine prints one tool-call progress line. Tool arguments are
// summarized (a file path, a command, a query) rather than dumped; the
// model's reasoning and narration are shown as [thinking]/[model] lines.
func (u *UI) eventLine(e agent.Event) {
	switch e.Kind {
	case "call":
		if s := shortDetail(e.Tool, e.Detail); s != "" {
			fmt.Fprintf(u.out, "  -> %s %s\n", e.Tool, s)
		} else {
			fmt.Fprintf(u.out, "  -> %s\n", e.Tool)
		}
	case "thinking":
		fmt.Fprintf(u.out, "  [thinking] %s\n", oneLine(e.Detail))
	case "message":
		fmt.Fprintf(u.out, "  [model] %s\n", oneLine(e.Detail))
	case "compact":
		fmt.Fprintf(u.out, "  [compact] %s\n", oneLine(e.Detail))
	case "compacted":
		fmt.Fprintf(u.out, "  [compact] %s\n", oneLine(e.Detail))
	case "route":
		fmt.Fprintf(u.out, "  [route] %s\n", oneLine(e.Detail))
	case "stats":
		fmt.Fprintf(u.out, "  [stats] %s\n", oneLine(e.Detail))
	case "error":
		fmt.Fprintf(u.out, "  [error] %s: %s\n", e.Tool, oneLine(e.Detail))
	case "unknown":
		fmt.Fprintf(u.out, "  [error] unknown tool %q\n", e.Tool)
	}
}

// shortDetail extracts the salient argument of a tool call for the progress
// line: a path, a command, a query. Write/edit contents are never printed.
func shortDetail(tool, args string) string {
	args = strings.TrimSpace(args)
	if args == "" || args == "{}" {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		return oneLine(args)
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			raw, ok := m[k]
			if !ok {
				continue
			}
			var s string
			if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	switch tool {
	case "bash":
		return oneLine(get("command"))
	case "read", "write", "edit", "list":
		return oneLine(get("path"))
	case "glob":
		return oneLine(get("pattern", "path"))
	case "grep":
		pat, path := get("pattern"), get("path")
		if path != "" {
			return oneLine(pat + " " + path)
		}
		return oneLine(pat)
	case "web_search":
		return oneLine(get("query"))
	case "http_fetch":
		return oneLine(get("url"))
	case "list_skills":
		return ""
	case "load_skill":
		return oneLine(get("name"))
	case "task":
		role, desc := get("subagent"), get("description")
		if role == "" {
			role = "worker"
		}
		if desc != "" {
			return oneLine(role + ": " + desc)
		}
		return role
	case "todo_write":
		var in struct {
			Items []json.RawMessage `json:"items"`
		}
		if json.Unmarshal([]byte(args), &in) == nil {
			return fmt.Sprintf("%d items", len(in.Items))
		}
		return ""
	case "memory_save":
		return oneLine(get("title"))
	case "memory_search":
		return oneLine(get("query"))
	case "memory_read", "memory_delete", "memory_practice":
		return oneLine(get("id"))
	case "memory_link":
		return oneLine(get("from") + " --" + get("relation") + "--> " + get("to"))
	default:
		return oneLine(args)
	}
}

// command handles a /command. It reports whether the loop should end.
func (u *UI) command(ctx context.Context, line string) bool {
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
	case "/compact":
		u.compactContext(ctx, rest)
	case "/context":
		u.context()
	case "/todo":
		u.todo()
	case "/memory":
		u.memory(rest)
	case "/md":
		u.showMarkdown(rest)
	case "/worktree":
		u.worktree()
	case "/tools":
		u.tools()
	case "/model":
		u.model(ctx, rest)
	case "/provider":
		u.provider(rest)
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
	fmt.Fprintf(u.out, "  provider    : %s / %s%s\n", res.ProviderName, prov.Kind, local)
	if prov.BaseURL != "" {
		fmt.Fprintf(u.out, "               %s[%s] [source: %s]\n",
			prov.BaseURL, fmt.Sprintf("***%d***", len(prov.APIKey)), res.ProviderSource)
	}
	fmt.Fprintf(u.out, "  model       : %s\n", prov.Model)
	fmt.Fprintf(u.out, "  session     : %s\n", u.agent.Session().ID)
	fmt.Fprintf(u.out, "  sandbox     : Landlock enforced per tool call; file tools contained by os.Root\n")
	for _, w := range u.warnings {
		fmt.Fprintf(u.out, "  warning     : %s\n", w)
	}
	fmt.Fprintf(u.out, "  commands    : /help /tools /model [name] /provider [name] /sessions /resume <id> /clear /compact /context /todo /memory [query] /md <file> /worktree /exit\n")
}

func (u *UI) help() {
	fmt.Fprint(u.out, `Type a message to send it to the model.
Lines starting with "/" are commands; lines starting with "!" run a command
directly in your shell (not sent to the model, not sandboxed — your own
terminal, your own responsibility).
  /help            this help
  /tools           list the available tools
  /model           list models from the provider; /model <name> switches
  /provider        list configured providers; /provider <name> switches
  /sessions        list recent sessions
  /resume <id>     switch to an existing session
  /clear           clear the conversation context (same session id)
  /compact [note]  summarize the conversation to shrink the context
  /context         show the estimated context size and compact threshold
  /todo            show the mission's task checklist
  /memory [query]  list or search durable memory fragments
  /md <file>       render a Markdown file in the terminal
  /worktree        show the session's git worktree and merge instructions
  /exit            leave (alias: /quit)
!command           run command in the shell (bypasses the agent and sandbox)
`)
}

func (u *UI) tools() {
	type info struct {
		desc string
	}
	byName := map[string]info{}
	names := []string{}
	for _, t := range u.agent.Tools() {
		s := t.Spec()
		byName[s.Name] = info{desc: firstLine(s.Description)}
		names = append(names, s.Name)
	}
	sort.Strings(names)
	for _, name := range names {
		i := byName[name]
		fmt.Fprintf(u.out, "  %-16s%s\n", name, i.desc)
	}
}

// model lists the models available from the active endpoint, or switches to
// the named model. Switching is process-local: no config file is rewritten.
func (u *UI) model(ctx context.Context, arg string) {
	res := u.res
	if arg == "" {
		u.listCurrentModels(ctx)
		return
	}
	name := strings.Fields(arg)[0]
	old := res.Provider.Model
	if name == old {
		fmt.Fprintf(u.out, "  already using %s\n", name)
		return
	}
	if _, err := res.SelectModel(name); err != nil {
		fmt.Fprintf(u.out, "  error: %v\n", err)
		return
	}
	fmt.Fprintf(u.out, "  model: %s → %s (%s, %s)\n", old, name, res.Provider.Kind, res.ProviderName)
}

// listCurrentModels queries the endpoint for its model list. When the
// endpoint cannot answer (no /models route, no auth, offline, …) the active
// model and its endpoint details are still shown, with the query error.
func (u *UI) listCurrentModels(ctx context.Context) {
	res := u.res
	showCurrent := func() {
		fmt.Fprintf(u.out, "  model   : %s (active)\n", res.Provider.Model)
		fmt.Fprintf(u.out, "  kind    : %s\n", res.Provider.Kind)
		if res.Provider.BaseURL != "" {
			fmt.Fprintf(u.out, "  base url: %s (%s)\n", res.Provider.BaseURL, res.ProviderSource)
		}
		if res.APIKeyPresent {
			fmt.Fprintln(u.out, "  api key : present")
		}
		fmt.Fprintln(u.out, "  switch:   /model <name>")
	}
	if u.listModels == nil {
		showCurrent()
		return
	}
	models, err := u.listModels(ctx)
	if err != nil {
		fmt.Fprintf(u.out, "  error listing models from provider: %v\n", err)
		showCurrent()
		return
	}
	fmt.Fprintf(u.out, "  models from %s (%s, active: %s):\n", res.ProviderName, res.Provider.Kind, res.Provider.Model)
	current := res.Provider.Model
	found := false
	for _, m := range models {
		mark := "  "
		if m.ID == current {
			mark = "* "
			found = true
		}
		owner := ""
		if m.OwnedBy != "" {
			owner = "  (" + oneLine(m.OwnedBy) + ")"
		}
		fmt.Fprintf(u.out, "  %s%-40s%s\n", mark, m.ID, owner)
	}
	if !found {
		fmt.Fprintf(u.out, "    (active model %s is not listed by the endpoint)\n", current)
	}
	if len(models) == 0 {
		fmt.Fprintln(u.out, "    (no models reported)")
	}
	fmt.Fprintln(u.out, "  switch:   /model <name>")
}

// provider lists the configured providers, or switches to the named one.
// Switching is process-local: it changes the agent and the resolved config,
// but never rewrites the user's config file.
func (u *UI) provider(arg string) {
	names := u.res.ProviderNames()
	if arg == "" {
		fmt.Fprintln(u.out, "  providers (use /provider <name> to switch):")
		for _, name := range names {
			p, _ := u.res.NamedProvider(name)
			mark := "  "
			if name == u.res.ProviderName {
				mark = "* "
			}
			def := ""
			if u.res.IsDefaultProvider(name) {
				def = " [default]"
			}
			loc := ""
			if p.BaseURL != "" {
				loc = " @ " + p.BaseURL
			}
			active := ""
			if name == u.res.ProviderName {
				active = " (active)"
			}
			fmt.Fprintf(u.out, "  %s%-20s%s  %s%s%s%s\n", mark, name, p.Kind, p.Model, def, loc, active)
		}
		return
	}
	if u.setProvider == nil {
		fmt.Fprintln(u.out, "  error: provider switching is not available")
		return
	}
	name := strings.Fields(arg)[0]
	if _, ok := u.res.NamedProvider(name); !ok {
		fmt.Fprintf(u.out, "  unknown provider %q (try /provider)\n", name)
		return
	}
	if name == u.res.ProviderName {
		fmt.Fprintf(u.out, "  already using %s\n", name)
		return
	}
	if err := u.setProvider(name); err != nil {
		fmt.Fprintf(u.out, "  error: %v\n", err)
		return
	}
	p, _ := u.res.NamedProvider(name)
	fmt.Fprintf(u.out, "  provider: %s (%s, %s)\n", name, p.Kind, p.Model)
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

// compactContext summarizes the conversation and replaces the context with
// the summary, shrinking it. Optional words after /compact guide the summary.
func (u *UI) compactContext(ctx context.Context, note string) {
	if u.compact == nil {
		fmt.Fprintln(u.out, "  error: compaction is not available")
		return
	}
	before := len(u.agent.Session().Messages())
	summary, err := u.compact(ctx, note)
	if err != nil {
		fmt.Fprintf(u.out, "  error: %v\n", err)
		return
	}
	if summary == "" {
		fmt.Fprintln(u.out, "  nothing to compact (context is empty)")
		return
	}
	fmt.Fprintf(u.out, "  context compacted: %d messages → summary (%d chars, %d messages now)\n",
		before, len(summary), len(u.agent.Session().Messages()))
}

// context shows the estimated context size and the automatic-compaction
// threshold. The estimate is approximate: fred has no provider tokenizer.
func (u *UI) context() {
	tokens, window := u.agent.ContextStats()
	if window <= 0 {
		fmt.Fprintf(u.out, "  context: ~%d tokens (automatic compaction disabled)\n", tokens)
		return
	}
	threshold := window * 80 / 100
	fmt.Fprintf(u.out, "  context: ~%d tokens of %d (auto-compact at ~%d, %d%%)\n",
		tokens, window, threshold, tokens*100/window)
	if tokens > threshold {
		fmt.Fprintln(u.out, "  over the threshold; the next turn will compact automatically (or use /compact)")
	}
}

// todo shows the mission's task checklist.
func (u *UI) todo() {
	items := u.agent.Session().Todo()
	if len(items) == 0 {
		fmt.Fprintln(u.out, "  (no todo items)")
		return
	}
	fmt.Fprint(u.out, session.FormatTodo(items))
}

// memory shows stored memory fragments, optionally filtered by a query.
func (u *UI) memory(query string) {
	m := u.agent.Memory()
	if m == nil {
		fmt.Fprintln(u.out, "  error: memory is not available")
		return
	}
	frags, err := m.Search(memory.All, query, 20)
	if err != nil {
		fmt.Fprintf(u.out, "  error: %v\n", err)
		return
	}
	fmt.Fprint(u.out, memory.FormatList(frags))
}

// showMarkdown renders a Markdown file (relative to the working directory) in
// the terminal. It is a convenience viewer for the user, not a tool call, and
// is not sent to the model.
func (u *UI) showMarkdown(arg string) {
	path := strings.TrimSpace(arg)
	if path == "" {
		fmt.Fprintln(u.out, "  usage: /md <file>")
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(u.out, "  error: %v\n", err)
		return
	}
	u.printMarkdown(string(b))
}

// worktree shows the session's git worktree and how to merge or remove it.
func (u *UI) worktree() {
	w := u.res.Worktree
	if w == nil {
		fmt.Fprintln(u.out, "  not running in a git worktree (start with --worktree or set [worktree] enabled = true)")
		return
	}
	fmt.Fprintf(u.out, "  worktree : %s\n", w.Path)
	fmt.Fprintf(u.out, "  branch   : %s\n", w.Branch)
	fmt.Fprintf(u.out, "  main     : %s\n", w.Main)
	fmt.Fprintf(u.out, "  merge    : git -C %q merge %s\n", w.Main, w.Branch)
	fmt.Fprintf(u.out, "  remove   : git -C %q worktree remove %q\n", w.Main, w.Path)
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
