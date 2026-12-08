// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package sandbox runs every fred tool call inside a freshly spawned,
// Landlock-sandboxed child process.
//
// The TUI (parent) stays unrestricted. Each child is the same fred binary
// invoked with the hidden subcommand "fred __sandbox-run"; it applies
// Landlock to itself (all threads) before acting, so every tool call
// literally passes a Landlock entry point and the parent is never
// constrained.
//
// Enforcement is fail-closed: if Landlock is unavailable or the policy
// cannot be honored, the child refuses to run. File tools are additionally contained by
// os.Root, which rejects absolute paths, ".." traversal and symlink
// escape at the syscall level.
package sandbox

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/UNO-SOFT/fred/internal/config"
)

// sandboxErrMarker prefixes every sandbox-level error message the child
// writes to stderr. The parent uses it (together with the exit code) to
// tell a sandbox failure apart from the normal non-zero exit of a command.
const sandboxErrMarker = "FRED_SANDBOX_ERR:"

// Policy is a Landlock access policy for one tool call.
type Policy struct {
	RODirs []string `json:"ro_dirs"` // read + execute + read_dir directories
	RWDirs []string `json:"rw_dirs"` // read + write directories
	// ROFiles and RWFiles are file-level grants. They cover the file itself,
	// not its parent directory, so an optional file can be granted without
	// making its siblings writable. RWFiles also permits reading and
	// executing the file; the directory is not granted.
	ROFiles []string `json:"ro_files,omitempty"`
	RWFiles []string `json:"rw_files,omitempty"`
	TCP     []uint16 `json:"tcp"` // TCP ports the child may connect() to
}

// Action is what the sandboxed child does.
type Action struct {
	Kind string `json:"kind"` // "file" | "exec" | "http"
	File FileOp `json:"file,omitempty"`
	Exec ExecOp `json:"exec,omitempty"`
	HTTP HTTPOp `json:"http,omitempty"`
}

// FileOp is a rooted file operation performed via os.Root in the child.
// Path must be relative to Root (no leading "/", no "..").
type FileOp struct {
	Op      string `json:"op"` // read | write | edit | list | grep | glob
	Root    string `json:"root"`
	Path    string `json:"path,omitempty"`
	Data    string `json:"data,omitempty"`    // write: new content (carried via stdin)
	Old     string `json:"old,omitempty"`     // edit: old string
	New     string `json:"new,omitempty"`     // edit: replacement
	Pattern string `json:"pattern,omitempty"` // grep: line regex, glob: glob pattern
	Max     int    `json:"max,omitempty"`     // cap on result entries / output bytes
	ReplAll bool   `json:"replace_all,omitempty"`
}

// ExecOp is a command execution inside the sandbox.
type ExecOp struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	Dir     string   `json:"dir,omitempty"`
	Env     []string `json:"env,omitempty"` // "KEY=VALUE" overrides for the command
}

// HTTPOp is a single HTTP(S) request performed inside the sandbox.
//
// DNS is pre-resolved by the parent, which is unrestricted: the child's
// Landlock policy grants only the TCP connect ports, and Go's default DNS
// resolver (UDP/53) is not available under Landlock ABI < 10. The child
// therefore dials only the pre-resolved IPs. Redirects are not followed:
// a 3xx is returned to the caller as data.
type HTTPOp struct {
	Header   map[string]string `json:"header,omitempty"`
	Method   string            `json:"method"` // GET | POST | PUT | DELETE
	URL      string            `json:"url"`
	Body     string            `json:"body,omitempty"`
	Timeout  string            `json:"timeout,omitempty"`
	IPs      []string          `json:"ips,omitempty"` // pre-resolved by the parent
	MaxBytes int               `json:"max_bytes,omitempty"`
}

// spec is the JSON passed to the child via the FRED_SANDBOX_SPEC env var.
type spec struct {
	Policy Policy `json:"policy"`
	Action Action `json:"action"`
}

// Result is the outcome of a sandboxed tool call.
type Result struct {
	Err      error  // non-nil only for a sandbox-level failure
	Output   string // file-op result, or exec stdout
	Stderr   string // exec stderr
	ExitCode int    // exec: the command's exit code; file-op: 0 on success
}

// Runner executes Actions in fresh sandboxed children.
type Runner struct {
	res  *config.Resolved
	self string
}

// New returns a Runner that uses the running fred binary as its child.
func New(res *config.Resolved) (*Runner, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("sandbox: cannot locate fred binary: %v", err)
	}
	return &Runner{self: self, res: res}, nil
}

// NewWithBinary returns a Runner that uses the given binary as its child.
// It exists for tests, which need the real fred binary rather than the
// test binary.
func NewWithBinary(res *config.Resolved, self string) *Runner {
	return &Runner{self: self, res: res}
}

// specJSON serializes a spec for the child.
func (r *Runner) specJSON(pol Policy, act Action) (string, error) {
	b, err := json.Marshal(spec{Policy: pol, Action: act})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// newCmd builds the child command with the spec in the environment.
func (r *Runner) newCmd(ctx context.Context, specStr string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.self, "__sandbox-run")
	cmd.Env = append(os.Environ(), "FRED_SANDBOX_SPEC="+specStr)
	return cmd
}

// execOutCap bounds the captured stdout/stderr of an exec action. A chatty
// command must not exhaust the parent's memory: each stream captures at most
// this many bytes and silently discards the rest (the command keeps
// running), and a marker is appended to the truncated stream.
const execOutCap = 16 << 20

// cappedWriter captures at most cap bytes and discards the rest. It never
// fails, so a blocked read can never stall a command writing to it.
type cappedWriter struct {
	buf  *bytes.Buffer
	cap  int
	full bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if w.full {
		return len(p), nil
	}
	if room := w.cap - w.buf.Len(); len(p) < room {
		w.buf.Write(p)
	} else {
		w.buf.Write(p[:room])
		w.full = true
	}
	return len(p), nil
}

// Execute runs a file or exec Action in a fresh sandboxed child and returns
// the result. For exec, the command's exit code is reported in
// Result.ExitCode and is NOT an error: the agent sees it as data. A
// sandbox-level failure (Landlock could not be applied, the command could
// not be started, a file op failed) is reported in Result.Err.
func (r *Runner) Execute(ctx context.Context, pol Policy, act Action) (Result, error) {
	specStr, err := r.specJSON(pol, act)
	if err != nil {
		return Result{}, err
	}
	cmd := r.newCmd(ctx, specStr)

	if act.Kind == "file" && act.File.Op == "write" {
		cmd.Stdin = strings.NewReader(act.File.Data)
	}
	if act.Kind == "exec" && act.Exec.Dir != "" {
		cmd.Dir = act.Exec.Dir
	}

	var out, errb bytes.Buffer
	var stdoutCap, stderrCap *cappedWriter
	if act.Kind == "exec" {
		stdoutCap = &cappedWriter{buf: &out, cap: execOutCap}
		stderrCap = &cappedWriter{buf: &errb, cap: execOutCap}
		cmd.Stdout = stdoutCap
		cmd.Stderr = stderrCap
	} else {
		cmd.Stdout = &out
		cmd.Stderr = &errb
	}

	runErr := cmd.Run() // blocks until the child exits

	res := Result{
		Output: out.String(),
		Stderr: errb.String(),
	}
	if stdoutCap != nil && stdoutCap.full {
		res.Output += fmt.Sprintf("\n[fred: stdout truncated at %d bytes]", execOutCap)
	}
	if stderrCap != nil && stderrCap.full {
		res.Stderr += fmt.Sprintf("\n[fred: stderr truncated at %d bytes]", execOutCap)
	}

	// A fired context (timeout or cancel) killed the child; report the abort
	// as an error, not as a data exit code.
	if ctx.Err() != nil {
		res.Err = fmt.Errorf("sandbox: command aborted before completion: %v", ctx.Err())
		return res, res.Err
	}

	if act.Kind == "exec" {
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			res.ExitCode = exitErr.ExitCode()
			if strings.Contains(res.Stderr, sandboxErrMarker) {
				// The child itself failed before (or instead of) execing.
				res.Err = fmt.Errorf("sandbox: %s", strings.TrimSpace(res.Stderr))
				return res, res.Err
			}
			return res, nil // the command ran; its exit code is data
		}
		if runErr != nil {
			res.Err = fmt.Errorf("sandbox: cannot start child: %v", runErr)
			return res, res.Err
		}
		return res, nil
	}

	// file-op: the child exits 0 on success, non-zero on failure.
	if runErr != nil {
		code := 1
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		}
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Output)
		}
		if msg == "" {
			msg = fmt.Sprintf("child exited with code %d", code)
		}
		res.Err = fmt.Errorf("%s", msg)
		return res, res.Err
	}
	return res, nil
}

// SpawnCmd builds a ready-to-Start command for a long-running sandboxed
// child (an MCP stdio server). The child applies the policy and execs the
// server; stdin/stdout are inherited by the server, so the caller pipes
// them (the MCP SDK's CommandTransport does). Stderr is captured into the
// returned buffer for error context, including the sandboxErrMarker
// message if the policy could not be applied. The caller starts the
// command and reaps it (cmd.Run / cmd.Wait).
//
// ctx governs the child's lifetime: when it is done, the child is killed
// (exec.CommandContext), so a cancelled MCP call cannot leak the server.
//
// Note: because the SDK pipes stdin/stdout itself, Stdin and Stdout must
// be left unset on the returned command.
func (r *Runner) SpawnCmd(ctx context.Context, pol Policy, act Action) (*exec.Cmd, *bytes.Buffer, error) {
	specStr, err := r.specJSON(pol, act)
	if err != nil {
		return nil, nil, err
	}
	cmd := r.newCmd(ctx, specStr)
	if act.Exec.Dir != "" {
		cmd.Dir = act.Exec.Dir
	}
	errb := &bytes.Buffer{}
	cmd.Stderr = errb
	return cmd, errb, nil
}

// --- Policy builders -------------------------------------------------------

// FilePolicy is the policy for a file tool (read/write/edit/list/grep/glob)
// anchored at the working directory. The os.Root containment is the primary
// boundary for file tools; these Landlock grants only cover what the child
// runtime may need.
func (r *Runner) FilePolicy(write bool) Policy {
	if write {
		// The file tool is os.Root-anchored at the working directory, so it
		// physically cannot touch anything outside it: the anchor is always
		// part of the writable surface, whatever write_roots says. Without
		// this the tool would be dead on arrival under an explicit
		// write_roots that does not list the working directory.
		rw := append([]string{}, r.res.WriteRoots...)
		rw = append(rw, r.res.Cwd)
		return Policy{
			RODirs: append([]string{}, r.res.RuntimeRead...),
			RWDirs: rw,
		}
	}
	ro := append([]string{}, r.res.RuntimeRead...)
	ro = append(ro, r.res.ReadRoots...)
	ro = append(ro, r.res.Cwd)
	return Policy{RODirs: ro}
}

// BashPolicy is the policy for the bash tool: exec roots (exec+read), read
// roots, and write roots. No network. The write surface is the write roots
// (the project) plus the working directory; Widen it via
// sandbox.write_roots if a tool genuinely needs more.
// The child also grants /dev/null as a file-level exception, so ordinary
// tools that redirect to it keep working without granting all of /dev.
func (r *Runner) BashPolicy() Policy {
	ro := append([]string{}, r.res.RuntimeRead...)
	ro = append(ro, r.res.ReadRoots...)
	ro = append(ro, r.res.ExecRoots...)
	// The working directory is always part of the writable surface, like
	// for the file tools (FilePolicy): without this, a bash command could
	// not create or modify anything in the project the user is working on
	// whenever write_roots is set explicitly without listing the working
	// directory. The duplicate case (write_roots = ["."]) is harmless:
	// Policy.Apply compacts the sorted list.
	rw := append([]string{}, r.res.WriteRoots...)
	rw = append(rw, r.res.Cwd)
	// /dev is read-only, but programs (including git and Go tools) need to
	// open /dev/null for writing. The child grants only that file, not the
	// whole device directory.
	return Policy{RODirs: ro, RWDirs: rw}
}

// MCPPolicy is the policy for an MCP server: exec + read roots, the server's
// own read/write roots, and its allowed TCP ports.
func (r *Runner) MCPPolicy(read, write []string, tcp []uint16) Policy {
	ro := append([]string{}, r.res.RuntimeRead...)
	ro = append(ro, r.res.ExecRoots...)
	ro = append(ro, r.res.ReadRoots...)
	ro = append(ro, read...)
	rw := append([]string{}, write...)
	return Policy{RODirs: ro, RWDirs: rw, TCP: tcp}
}

// WebPolicy is the policy for the web_search and http_fetch tools. The
// child performs a network read only: the runtime read roots (which include
// the system certificate directories, e.g. /etc/ssl or the Nix store on
// NixOS) plus the TCP ports the caller resolved. No file write surface, no
// exec.
func (r *Runner) WebPolicy(ports []uint16) Policy {
	return Policy{
		RODirs: append([]string{}, r.res.RuntimeRead...),
		TCP:    ports,
	}
}

// SkillPolicy is the policy for the skill tools (list_skills / load_skill):
// read access to the skill directories and the runtime read roots only.
func (r *Runner) SkillPolicy() Policy {
	ro := append([]string{}, r.res.RuntimeRead...)
	ro = append(ro, r.res.SkillDirs...)
	return Policy{RODirs: ro}
}
