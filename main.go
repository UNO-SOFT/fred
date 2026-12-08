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
//	fred git merge <id>     merge a session worktree branch into HEAD
//	fred git prune          remove merged or empty session worktrees
//
// The hidden subcommand "fred __sandbox-run" is the sandboxed child entry
// point; it is not for humans.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/UNO-SOFT/cli"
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

// Typed flag names for cli.State.GetFlag.
var (
	flagNameConfig   = cli.FlagName[string]("config")
	flagNameProvider = cli.FlagName[string]("provider")
	flagNameOneShot  = cli.FlagName[bool]("p")
	flagNamePrint    = cli.FlagName[bool]("print")
	flagNameResume   = cli.FlagName[string]("resume")
	flagNameWorktree = cli.FlagName[bool]("worktree")
	flagNameVersion  = cli.FlagName[bool]("version")
)

func main() {
	// The sandboxed child dispatch happens first and alone: the child is
	// the Landlock entry point for tool calls and must not touch config,
	// provider or UI code.
	if len(os.Args) > 1 && os.Args[1] == "__sandbox-run" {
		os.Exit(sandbox.RunChild())
	}
	root := newCommand()
	if err := cli.ParseAndRun(context.Background(), root, os.Args[1:], nil); err != nil {
		fmt.Fprintf(os.Stderr, "fred: %+v\n", err)
		os.Exit(1)
	}
}

// newCommand builds the fred root command with its flags and exec
// function. It is split out of Main so the parsing setup stays small.
func newCommand() *cli.Command {
	return &cli.Command{
		Name:    "fred",
		Usage:   "fred [flags] [prompt...]",
		Summary: "Sandboxed terminal coding agent",
		Description: "fred " + version + " — sandboxed terminal coding agent.\n" +
			"Run a one-shot prompt with: fred -p \"prompt\" or: echo prompt | fred -p.\n\n" +
			"Config precedence: --config file > ./.fred.toml > ~/.config/fred/config.toml (TOML only).\n" +
			"Sessions are stored under ~/.local/share/fred/sessions (or $XDG_DATA_HOME).",
		Flags: cli.FlagsFunc(func(f *flag.FlagSet) {
			f.String("config", "", "explicit TOML config file (highest precedence)")
			f.String("provider", "", "name of the provider to use (default: [providers.X] with default=true)")
			f.Bool("p", false, "one-shot: run the prompt (args or stdin) and exit")
			f.Bool("print", false, "same as -p")
			f.String("resume", "", "resume the session with this id")
			f.Bool("worktree", false, "run this session in its own git worktree")
			f.Bool("version", false, "print the version and exit")
		}),
		// -p is a single-letter flag, registered as a short alias.
		FlagConfigs: []cli.FlagConfig{
			{Name: "p", Short: "p"},
		},
		SubCommands: []*cli.Command{gitCommand()},
		Exec:        Main,
	}
}

// gitCommand builds "fred git" and its sub-subcommands. Like the root it
// keeps an Exec that handles the bare "fred git" case (the cli package only
// runs Exec when no subcommand was given).
func gitCommand() *cli.Command {
	return &cli.Command{
		Name:    "git",
		Usage:   "fred git <command>",
		Summary: "Manage session worktrees",
		Description: "fred git manages the per-session git worktrees and their\n" +
			"fred/<session-id> branches.",
		SubCommands: []*cli.Command{
			{
				Name:    "merge",
				Usage:   "fred git merge <session-id>",
				Summary: "Merge a session's branch into the current branch",
				Description: "Merge the fred/<session-id> branch of the session\n" +
					"(or the branch fred/<session-id> itself) into the branch\n" +
					"currently checked out in the main worktree. The session id\n" +
					"may be given with or without the fred/ prefix.",
				Flags: cli.FlagsFunc(func(f *flag.FlagSet) {
					f.Bool("dry-run", false, "print the git command and exit")
				}),
				Exec: gitMerge,
			},
			{
				Name:    "prune",
				Usage:   "fred git prune",
				Summary: "Remove merged or empty session worktrees and branches",
				Description: "Remove session worktrees and their fred/<session-id>\n" +
					"branches that are fully merged into the current branch or\n" +
					"carry no commits of their own. Worktrees with unmerged work\n" +
					"or uncommitted changes are kept.",
				Flags: cli.FlagsFunc(func(f *flag.FlagSet) {
					f.Bool("dry-run", false, "print what would be removed and exit")
				}),
				Exec: gitPrune,
			},
		},
		Exec: func(ctx context.Context, s *cli.State) error {
			if len(s.Args) == 0 {
				return cli.UsageErrorf("subcommand required")
			}
			return cli.UsageErrorf("unknown command %q", s.Args[0])
		},
	}
}

// Main runs one fred session: it parses the already-parsed flags from the
// cli state, loads the config, sets up the session and provider, then runs
// either the interactive TUI or a single one-shot turn.
func Main(ctx context.Context, s *cli.State) error {
	// The session context is deliberately NOT wired to Ctrl-C: an
	// interrupted turn must not poison the rest of the session. The TUI
	// cancels individual turns on SIGINT and keeps prompting; the one-shot
	// run below installs its own SIGINT handling.
	//
	// The flags are parsed by cli before this runs; the config loads before
	// the sandbox lock, because the model and MCP endpoint ports must be
	// known before Landlock becomes sticky.
	if s.GetFlag(flagNameVersion) {
		fmt.Fprintln(s.Stdout, "fred", version)
		return nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("determine working directory: %w", err)
	}
	cfg, err := config.Load(ctx, s.GetFlag(flagNameConfig), cwd)
	if err != nil {
		return err
	}
	store, err := session.NewStore("")
	if err != nil {
		return err
	}
	se, err := openSession(store, cfg.DefaultProviderModel(), s.GetFlag(flagNameResume))
	if err != nil {
		return err
	}

	// A session may run in its own git worktree. It is created before the
	// sandbox lock (git runs unsandboxed) and becomes the working directory,
	// so every tool and the system prompt see the isolated checkout.
	projectRoot := cwd // project memory stays with the main checkout
	useWorktree := s.GetFlag(flagNameWorktree) || cfg.Worktree.Enabled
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
	// Project state (.fred: memory.json, skills) lives in the main checkout
	// and must stay writable from a worktree session: the memory store and
	// the skill directories are anchored there, not in the worktree.
	if projectRoot != cwd {
		fredDir := filepath.Join(projectRoot, ".fred")
		if isDir(fredDir) {
			masterRW = append(masterRW, fredDir)
		}
	}

	if err := sandbox.RunMaster(ctx, sandbox.Policy{
		RWDirs: masterRW,
		TCP:    cfg.TCPPorts(),
	}); err != nil {
		return fmt.Errorf("lock master process: %w", err)
	}

	res, err := cfg.Resolve(ctx, cwd, s.GetFlag(flagNameProvider))
	if err != nil {
		return fmt.Errorf("resolve: %w", err)
	}
	res.Worktree = wt
	// The config resolves the write roots against the session cwd (the
	// worktree); the main checkout's .fred is project state that belongs
	// to the session too, so grant it to the sandboxed children as well.
	if projectRoot != cwd {
		fredDir := filepath.Join(projectRoot, ".fred")
		if isDir(fredDir) {
			res.WriteRoots = append(res.WriteRoots, fredDir)
		}
	}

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
	oneShotMode := s.GetFlag(flagNameOneShot) || s.GetFlag(flagNamePrint) || len(s.Args) > 0 || !tty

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
	return oneShotRun(runCtx, a, s.Args)
}

// gitMerge implements "fred git merge <session-id>": it merges the
// fred/<session-id> branch into the branch checked out in the main worktree.
func gitMerge(ctx context.Context, s *cli.State) error {
	if len(s.Args) != 1 {
		return cli.UsageErrorf("usage: fred git merge <session-id>")
	}
	branch := sessionBranch(s.Args[0])
	root, err := gitMainWorktree(ctx, s)
	if err != nil {
		return err
	}
	if _, err := gitRun(ctx, s, root, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("branch %s not found (is the session id right?): %v", branch, err)
	}
	args := []string{"merge", branch}
	if s.GetFlag[bool]("dry-run") {
		fmt.Fprintln(s.Stdout, strings.Join(args, " "))
		return nil
	}
	if out, err := gitRun(ctx, s, root, args...); err != nil {
		if out != "" {
			fmt.Fprint(s.Stderr, out)
		}
		return fmt.Errorf("merge %s into the current branch: %v", branch, err)
	}
	fmt.Fprintf(s.Stdout, "merged %s into %s\n", branch, gitHeadName(ctx, root))
	return nil
}

// gitPrune implements "fred git prune": it removes session worktrees and
// their fred/<session-id> branches that are fully merged into the current
// branch or carry no commits of their own.
func gitPrune(ctx context.Context, s *cli.State) error {
	if len(s.Args) != 0 {
		return cli.UsageErrorf("usage: fred git prune")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("determine working directory: %w", err)
	}
	cfg, err := config.Load(ctx, s.GetFlag(flagNameConfig), cwd)
	if err != nil {
		return err
	}
	root, err := gitMainWorktree(ctx, s)
	if err != nil {
		return err
	}
	dryRun := s.GetFlag[bool]("dry-run")

	// The sidecar records live in the configured worktree directory (the
	// same one fred's --worktree sessions use).
	baseDir := cfg.Worktree.Dir
	if baseDir == "" {
		baseDir = worktree.DefaultDir()
	} else {
		if baseDir, err = filepath.Abs(baseDir); err != nil {
			return fmt.Errorf("worktree dir: %w", err)
		}
	}
	paths, err := worktree.List(ctx, baseDir)
	if err != nil {
		return err
	}
	head := gitHeadName(ctx, root)
	var removed int
	for _, p := range paths {
		branch := worktree.BranchPrefix + p.Session
		if _, err := gitRun(ctx, s, root, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
			continue // branch already gone; nothing to prune here
		}
		empty, err := gitBranchEmpty(ctx, s, root, branch)
		if err != nil {
			fmt.Fprintf(s.Stderr, "fred: %s: %v\n", p.Session, err)
			continue
		}
		// A worktree with uncommitted changes is never pruned; git would
		// refuse the removal anyway, but skipping keeps the report honest.
		dirty, err := worktree.Dirty(ctx, p.Path)
		if err != nil {
			fmt.Fprintf(s.Stderr, "fred: %s: %v\n", p.Session, err)
			continue
		}
		if dirty {
			continue
		}
		merged, err := gitBranchMerged(ctx, s, root, branch)
		if err != nil {
			fmt.Fprintf(s.Stderr, "fred: %s: %v\n", p.Session, err)
			continue
		}
		if !merged && !empty {
			continue // unmerged work: keep it
		}
		reason := ""
		if merged {
			reason = "merged into " + head
		} else if empty {
			reason = "no commits of its own"
		}
		if dryRun {
			fmt.Fprintf(s.Stdout, "would remove worktree %s and branch %s (%s)\n", p.Path, branch, reason)
			removed++
			continue
		}
		if _, err := gitRun(ctx, s, root, "worktree", "remove", p.Path); err != nil {
			fmt.Fprintf(s.Stderr, "fred: remove worktree %s: %v\n", p.Session, err)
			continue
		}
		if _, err := gitRun(ctx, s, root, "branch", "-D", branch); err != nil {
			fmt.Fprintf(s.Stderr, "fred: delete branch %s: %v\n", branch, err)
			continue
		}
		// The session record is stale now that the worktree and branch are
		// gone; drop it so a later List does not trip over it.
		if err := os.Remove(filepath.Join(baseDir, p.Session+".json")); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(s.Stderr, "fred: remove record %s.json: %v\n", p.Session, err)
		}
		fmt.Fprintf(s.Stdout, "removed worktree %s and branch %s (%s)\n", p.Session, branch, reason)
		removed++
	}
	if removed == 0 {
		fmt.Fprintln(s.Stdout, "nothing to prune")
	}
	return nil
}

// gitMainWorktree returns the top level of the repository fred runs in. The
// git subcommands work on the repository's main worktree, not on a session
// worktree.
func gitMainWorktree(ctx context.Context, s *cli.State) (string, error) {
	root, err := gitRun(ctx, s, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("fred git: not in a git repository: %v", err)
	}
	return root, nil
}

// gitRun runs git in dir with the given arguments and returns its trimmed
// stdout. A nil state uses os.Stderr for git's own output on failure.
func gitRun(ctx context.Context, s *cli.State, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr io.Writer = io.Discard
	if s != nil {
		stderr = s.Stderr
	}
	cmd.Stderr = stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// sessionBranch maps a session id (with or without the fred/ prefix) to its
// branch name.
func sessionBranch(id string) string {
	id = strings.TrimPrefix(strings.TrimSpace(id), worktree.BranchPrefix)
	return worktree.BranchPrefix + id
}

// gitHeadName returns the branch checked out at dir, or HEAD when detached.
func gitHeadName(ctx context.Context, dir string) string {
	name, err := gitRun(ctx, nil, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || name == "" {
		return "HEAD"
	}
	return name
}

// gitBranchMerged reports whether branch is an ancestor of HEAD, i.e. all of
// its commits are already in the current branch.
func gitBranchMerged(ctx context.Context, s *cli.State, dir, branch string) (bool, error) {
	_, err := gitRun(ctx, s, dir, "merge-base", "--is-ancestor", branch, "HEAD")
	if err == nil {
		return true, nil
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base: %v", err)
}

// gitBranchEmpty reports whether branch has no commits that are not already
// in HEAD (a fresh worktree that never committed).
func gitBranchEmpty(ctx context.Context, s *cli.State, dir, branch string) (bool, error) {
	out, err := gitRun(ctx, s, dir, "rev-list", "--count", "HEAD.."+branch)
	if err != nil {
		return false, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return false, fmt.Errorf("git rev-list: %v", err)
	}
	return n == 0, nil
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

// isTTY reports whether f is a character device (an interactive terminal).
func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// isDir reports whether path exists and is a directory.
func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
