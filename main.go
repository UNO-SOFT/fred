// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// fred is a sandboxed terminal coding agent: a chat loop over an LLM
// endpoint where every tool call passes a Landlock entry point (a freshly
// spawned sandboxed child of the same binary) and file access is contained
// by os.Root. There is no plugin system: the capability surface is the
// built-in tools, markdown skills and MCP stdio servers, all through the
// same sandbox.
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
	"path/filepath"
	"strings"

	"github.com/UNO-SOFT/fred/internal/agent"
	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/markdown"
	"github.com/UNO-SOFT/fred/internal/memory"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/router"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tui"
	"github.com/UNO-SOFT/fred/internal/worktree"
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
	if err := Main(); err != nil {
		fmt.Fprintf(os.Stderr, "fred: %+v\n", err)
		os.Exit(1)
	}
}

func Main() error {
	// The session context is deliberately NOT wired to Ctrl-C: an
	// interrupted turn must not poison the rest of the session. The TUI
	// cancels individual turns on SIGINT and keeps prompting; the one-shot
	// run below installs its own SIGINT handling.
	ctx := context.Background()

	// Parse flags and load the config before restricting: the model and MCP
	// endpoint ports must be known before Landlock becomes sticky.
	flags := flag.NewFlagSet("fred", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	configPath := flags.String("config", "", "explicit TOML config file (highest precedence)")
	providerName := flags.String("provider", "", "name of the provider to use (see [providers.<name>] in the config)")
	oneShot := flags.Bool("p", false, "one-shot: run the prompt (args or stdin) and exit")
	oneShotAlias := flags.Bool("print", false, "same as -p")
	resumeID := flags.String("resume", "", "resume the session with this id")
	worktreeFlag := flags.Bool("worktree", false, "run this session in its own git worktree")
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.Usage = usage
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println("fred", version)
		return nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("determine working directory: %w", err)
	}
	cfg, err := config.Load(ctx, *configPath, cwd)
	if err != nil {
		return err
	}
	store, err := session.NewStore("")
	if err != nil {
		return err
	}
	se, err := openSession(store, cfg.DefaultProviderModel(), *resumeID)
	if err != nil {
		return err
	}

	// A session may run in its own git worktree. It is created before the
	// sandbox lock (git runs unsandboxed) and becomes the working directory,
	// so every tool and the system prompt see the isolated checkout.
	projectRoot := cwd // project memory stays with the main checkout
	useWorktree := *worktreeFlag || cfg.Worktree.Enabled
	var wt *config.WorktreeInfo
	if useWorktree {
		wt, err = worktree.Setup(ctx, cwd, se.ID, cfg.Worktree.Dir)
		if err != nil {
			return err
		}
		if err := os.Chdir(wt.Path); err != nil {
			return fmt.Errorf("enter worktree %s: %w", wt.Path, err)
		}
		cwd = wt.Path
	}

	// The master must be able to run git in the worktree too: a worktree's
	// git metadata (index, per-worktree refs) lives in the main checkout's
	// .git/worktrees/<name> directory, outside the granted worktree. Grant
	// it here (belt) alongside the config-derived WriteRoots grant
	// (suspenders) so master-side git commands cannot hit the index lock.
	masterRW := []string{cwd}
	if gitDir := config.ResolveGitDir(cwd); gitDir != "" && gitDir != filepath.Join(cwd, ".git") {
		masterRW = append(masterRW, gitDir)
	}

	if err := sandbox.RunMaster(ctx, sandbox.Policy{
		RWDirs: masterRW,
		TCP:    cfg.TCPPorts(),
	}); err != nil {
		return fmt.Errorf("lock master process: %w", err)
	}

	res, err := cfg.Resolve(ctx, cwd, *providerName)
	if err != nil {
		return fmt.Errorf("resolve: %w", err)
	}
	res.Worktree = wt

	prov, err := provider.New(providerConfig(res))
	if err != nil {
		return err
	}
	runner, err := sandbox.New(res)
	if err != nil {
		return err
	}
	mem, err := memory.NewStore(projectRoot)
	if err != nil {
		return err
	}

	reg, warnings, err := agent.BuildRegistry(ctx, res, runner, se, mem)
	if err != nil {
		return err
	}
	if err := reg.Add(agent.NewTaskTool(prov, reg, res)); err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "fred: %s\n", w)
	}

	tty := isTTY(os.Stdin)
	oneShotMode := *oneShot || *oneShotAlias || len(flags.Args()) > 0 || !tty

	if !oneShotMode {
		ui := tui.New(store, res, os.Stdout, true, warnings...)
		a := agent.New(prov, reg, se, res)
		a.SetMemory(mem)
		if cfg.Autorouter.Enabled {
			a.SetRouter(autoRoute(res, cfg.Autorouter))
		}
		ui.SetAgent(a)
		ui.SetProviderSwitch(func(name string) error {
			pc, err := res.SelectProvider(name)
			if err != nil {
				return err
			}
			pr, err := provider.New(pc)
			if err != nil {
				return err
			}
			a.SetProvider(pr)
			return nil
		})
		ui.SetModelLister(a.Models)
		ui.SetCompactor(a.Compact)
		ui.Run(ctx)
		return nil
	}

	// One-shot: run the single turn and exit. Here Ctrl-C cancels the run
	// (the sandboxed child is killed with it) and fred exits.
	a := agent.New(prov, reg, se, res)
	a.SetMemory(mem)
	if cfg.Autorouter.Enabled {
		a.SetRouter(autoRoute(res, cfg.Autorouter))
	}
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	return oneShotRun(runCtx, a, flags.Args())
}

// autoRoute builds the per-turn model chooser for the autorouter. The
// classification call (and easy tasks) use ar.Model on the active endpoint;
// hard tasks use the configured provider model. The endpoint is read at call
// time, so /provider keeps working.
func autoRoute(res *config.Resolved, ar config.AutorouterConfig) agent.RouteFunc {
	return func(ctx context.Context, input string) (string, string, error) {
		pc := providerConfig(res)
		pc.Model = ar.Model
		ranker, err := provider.New(pc)
		if err != nil {
			return "", "", err
		}
		score, err := router.New(ranker, ar.Model).Classify(ctx, input)
		if err != nil {
			return "", "", err
		}
		if score >= ar.Threshold {
			return res.Provider.Model,
				fmt.Sprintf("difficulty %d/5 (≥%d) → %s", score, ar.Threshold, res.Provider.Model), nil
		}
		return ar.Model,
			fmt.Sprintf("difficulty %d/5 (<%d) → %s", score, ar.Threshold, ar.Model), nil
	}
}

// oneShotRun executes a single turn and exits: the prompt comes from the
// argument words, or from all of stdin when no words were given.
func oneShotRun(ctx context.Context, a *agent.Agent, args []string) error {
	input := strings.Join(args, " ")
	if strings.TrimSpace(input) == "" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
		input = strings.TrimSpace(string(b))
	}
	if input == "" {
		return fmt.Errorf("no prompt (pass one as arguments or on stdin)")
	}
	a.OnEvents(func(e agent.Event) {
		if e.Kind == "stats" {
			fmt.Fprintf(os.Stderr, "fred: %s\n", oneShotDetail(e))
			return
		}
		fmt.Fprintf(os.Stderr, "fred: tool %s (%s): %s\n", e.Tool, e.Kind, oneShotDetail(e))
	})
	out, err := a.Run(ctx, input)
	if err != nil {
		return err
	}
	if out != "" {
		r := markdown.Renderer{Color: markdown.ColorEnabled(os.Stdout)}
		fmt.Fprintln(os.Stdout, r.Render(strings.TrimRight(out, "\n")))
	}
	return nil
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
func openSession(store *session.Store, model, id string) (*session.Session, error) {
	if id != "" {
		return store.Open(id)
	}
	return store.Create(model)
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

// usage prints the help text.
func usage() {
	fmt.Fprint(os.Stderr, `fred `+version+` — sandboxed terminal coding agent

Usage:
  fred [flags] [prompt...]
  echo prompt | fred -p

Flags:
`+"  "+flagDefaultLine("config", "TOML config file (highest precedence)")+"\n"+
		"  "+flagDefaultLine("provider", "name of the provider to use (default: [providers.X] with default=true)")+"\n"+
		"  "+flagDefaultLine("p, -print", "one-shot: run the prompt (args or stdin) and exit")+"\n"+
		"  "+flagDefaultLine("resume", "resume the session with this id")+"\n"+
		"  "+flagDefaultLine("worktree", "run this session in its own git worktree")+"\n"+
		"  "+flagDefaultLine("version", "print the version and exit")+"\n\n"+
		"Config precedence: --config file > ./.fred.toml > ~/.config/fred/config.toml (TOML only).\nSessions are stored under ~/.local/share/fred/sessions (or $XDG_DATA_HOME).")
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
