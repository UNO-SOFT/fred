// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// fred is a sandboxed terminal coding agent: a chat loop over an LLM
// endpoint where every tool call passes a Landlock entry point (a freshly
// spawned sandboxed child of the same binary), file access is contained by
// os.Root, and tools that change state or leave the machine require a human
// approval. There is no plugin system: the capability surface is the
// built-in tools, markdown skills and MCP stdio servers, all through the
// same gates.
//
// Usage:
//
//	fred                    interactive TUI
//	fred "prompt"           one-shot: run the prompt and exit
//	fred -p "prompt"        one-shot (explicit)
//	echo prompt | fred -p   one-shot, prompt from stdin
//
// The hidden subcommand "fred __sandbox-run" is the sandboxed child entry
// point; it is not for humans.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/UNO-SOFT/fred/internal/agent"
	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tui"
)

// version is the fred version (kept in sync with the tui banner and the MCP
// client's advertised version).
const version = "0.1.0"

func main() {
	// The sandboxed child dispatch happens first and alone: the child is
	// the Landlock entry point for tool calls and must not touch config,
	// provider or UI code.
	if len(os.Args) > 1 && os.Args[1] == "__sandbox-run" {
		os.Exit(sandbox.RunChild())
	}
	os.Exit(run())
}

func run() int {
	fs := flag.NewFlagSet("fred", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "explicit TOML config file (highest precedence)")
	oneShot := fs.Bool("p", false, "one-shot: run the prompt (args or stdin) and exit")
	oneShotAlias := fs.Bool("print", false, "same as -p")
	approveAll := fs.Bool("approve-all", false, "auto-approve every gated tool call")
	denyAll := fs.Bool("deny-all", false, "auto-deny every gated tool call")
	insecure := fs.Bool("insecure", false, "disable Landlock enforcement (DANGEROUS, development only)")
	resumeID := fs.String("resume", "", "resume the session with this id")
	showVersion := fs.Bool("version", false, "print the version and exit")
	fs.Usage = usage
	if err := fs.Parse(os.Args[1:]); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Println("fred", version)
		return 0
	}

	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fred: cannot determine working directory: %v\n", err)
		return 1
	}
	res, err := config.Load(*configPath, cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fred: %v\n", err)
		return 1
	}

	prov, err := provider.New(providerConfig(res))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fred: %v\n", err)
		return 1
	}
	runner, err := sandbox.New(res, *insecure || res.Cfg.Sandbox.Insecure)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fred: %v\n", err)
		return 1
	}
	store, err := session.NewStore("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "fred: %v\n", err)
		return 1
	}
	se, err := openSession(store, res, *resumeID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fred: %v\n", err)
		return 1
	}

	// Ctrl-C cancels the current turn (the sandboxed child is killed with
	// it); the loop then exits.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	reg, warnings, err := agent.BuildRegistry(ctx, res, runner)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fred: %v\n", err)
		return 1
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "fred: %s\n", w)
	}

	tty := isTTY(os.Stdin)
	oneShotMode := *oneShot || *oneShotAlias || len(fs.Args()) > 0 || !tty

	if !oneShotMode {
		ui := tui.New(store, res, os.Stdout, true, warnings...)
		a := agent.New(prov, reg, se, res, ui.Approver())
		ui.SetAgent(a)
		ui.Run(ctx)
		return 0
	}

	// One-shot: no human is present for approvals unless a flag says so, so
	// gated tools follow the --approve-all / --deny-all flags or
	// approval.noninteractive (default deny — fail-closed).
	a := agent.New(prov, reg, se, res, chooseApprover(*approveAll, *denyAll, res))
	return oneShotRun(ctx, a, fs.Args())
}

// oneShotRun executes a single turn and exits: the prompt comes from the
// argument words, or from all of stdin when no words were given.
func oneShotRun(ctx context.Context, a *agent.Agent, args []string) int {
	input := strings.Join(args, " ")
	if strings.TrimSpace(input) == "" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fred: read stdin: %v\n", err)
			return 1
		}
		input = strings.TrimSpace(string(b))
	}
	if input == "" {
		fmt.Fprintln(os.Stderr, "fred: no prompt (pass one as arguments or on stdin)")
		return 2
	}
	a.OnEvents(func(e agent.Event) {
		fmt.Fprintf(os.Stderr, "fred: tool %s (%s): %s\n", e.Tool, e.Kind, oneShotDetail(e))
	})
	out, err := a.Run(ctx, input)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "fred: interrupted")
		} else {
			fmt.Fprintf(os.Stderr, "fred: %v\n", err)
		}
		return 1
	}
	if out != "" {
		fmt.Println(out)
	}
	return 0
}

func oneShotDetail(e agent.Event) string {
	s := strings.ReplaceAll(e.Detail, "\n", " ")
	const max = 200
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// openSession opens the resumed session or creates a fresh one.
func openSession(store *session.Store, res *config.Resolved, id string) (*session.Session, error) {
	if id != "" {
		return store.Open(id)
	}
	return store.Create(res.Provider.Model)
}

// providerConfig returns the provider config with the resolved API key
// (inline key or the configured environment variable) applied.
func providerConfig(res *config.Resolved) config.ProviderConfig {
	pc := res.Provider
	if res.APIKeyPresent {
		pc.APIKey = res.APIKey
	}
	return pc
}

// chooseApprover selects the approval gate for a one-shot run (no human
// present). The flags win; otherwise approval.noninteractive decides
// (default "deny" — fail-closed).
func chooseApprover(approveAll, denyAll bool, res *config.Resolved) agent.Approver {
	switch {
	case approveAll:
		return agent.ApproveAll()
	case denyAll:
		return agent.DenyAll()
	default:
		if res.Cfg.Approval.Noninteractive == "approve" {
			return agent.ApproveAll()
		}
		return agent.DenyAll()
	}
}

// usage prints the help text.
func usage() {
	fmt.Fprint(os.Stderr, `fred `+version+` — sandboxed terminal coding agent

Usage:
  fred [flags] [prompt...]
  echo prompt | fred -p

Flags:
`+"  "+flagDefaultLine("config", "TOML config file (highest precedence)")+"\n"+
		"  "+flagDefaultLine("p, -print", "one-shot: run the prompt (args or stdin) and exit")+"\n"+
		"  "+flagDefaultLine("approve-all", "auto-approve every gated tool call")+"\n"+
		"  "+flagDefaultLine("deny-all", "auto-deny every gated tool call")+"\n"+
		"  "+flagDefaultLine("insecure", "disable Landlock enforcement (DANGEROUS)")+"\n"+
		"  "+flagDefaultLine("resume", "resume the session with this id")+"\n"+
		"  "+flagDefaultLine("version", "print the version and exit")+"\n\n"+
		`Config precedence: --config file > ./.fred.toml > ~/.config/fred/config.toml (TOML only).
Sessions are stored under ~/.local/share/fred/sessions (or $XDG_DATA_HOME).`)
}

func flagDefaultLine(name, desc string) string {
	return fmt.Sprintf("%-14s %s", name, desc)
}

// isTTY reports whether f is a character device (an interactive terminal).
func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
