// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package sandbox

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/config"
)

// childBinary is the test helper binary (the "__sandbox-run" side), built
// once in TestMain.
var childBinary string

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "fred-sandbox-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmp)
	childBinary = filepath.Join(tmp, "child")

	// The test runs from internal/sandbox; the repo root is two up.
	root := filepath.Join("..", "..")
	build := exec.Command("go", "build", "-o", childBinary,
		"github.com/UNO-SOFT/fred/internal/sandbox/testdata/childmain")
	build.Dir = root
	out, err := build.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox test: cannot build child helper: %v\n%s\n", err, out)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// newTestRunner builds a Runner over the given working directory using the
// default (unpinned) configuration.
func newTestRunner(t *testing.T, cwd string) *Runner {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // hermetic: no user config
	res, err := config.LoadWithProvider(t.Context(), "", cwd, "")
	if err != nil {
		t.Fatalf("config.LoadWithProvider: %v", err)
	}
	return NewWithBinary(res, childBinary)
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestFileRead checks the happy path of a sandboxed rooted read.
func TestFileRead(t *testing.T) {
	cwd := t.TempDir()
	mustWriteFile(t, filepath.Join(cwd, "hello.txt"), "hello world\n")
	r := newTestRunner(t, cwd)

	res, err := r.Execute(context.Background(), r.FilePolicy(false), Action{
		Kind: "file",
		File: FileOp{Op: "read", Root: cwd, Path: "hello.txt"},
	})
	if err != nil {
		t.Fatalf("Execute: %v (stderr: %s)", err, res.Stderr)
	}
	if res.Output != "hello world\n" {
		t.Errorf("output = %q, want %q", res.Output, "hello world\n")
	}
}

// TestFileReadRejectsEscape checks that os.Root containment denies absolute
// paths, ".." traversal and symlink escape even though Landlock grants the
// cwd.
func TestFileReadRejectsEscape(t *testing.T) {
	cwd := t.TempDir()
	sib := t.TempDir()
	mustWriteFile(t, filepath.Join(cwd, "in.txt"), "in\n")
	mustWriteFile(t, filepath.Join(sib, "secret.txt"), "secret\n")
	link := filepath.Join(cwd, "escape-link")
	if err := os.Symlink(filepath.Join(sib, "secret.txt"), link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	r := newTestRunner(t, cwd)

	cases := []string{"../secret.txt", sib + "/secret.txt", "/etc/hostname", "escape-link"}
	for _, p := range cases {
		res, err := r.Execute(context.Background(), r.FilePolicy(false), Action{
			Kind: "file",
			File: FileOp{Op: "read", Root: cwd, Path: p},
		})
		if err == nil {
			t.Errorf("path %q: expected error, got output %q", p, res.Output)
		}
	}
}

// TestFileWriteAndEdit checks write (with parent-dir creation) and both edit
// modes.
func TestFileWriteAndEdit(t *testing.T) {
	cwd := t.TempDir()
	r := newTestRunner(t, cwd)

	// write
	res, err := r.Execute(context.Background(), r.FilePolicy(true), Action{
		Kind: "file",
		File: FileOp{Op: "write", Root: cwd, Path: "sub/new.txt", Data: "one\n"},
	})
	if err != nil {
		t.Fatalf("write: %v (stderr: %s)", err, res.Stderr)
	}
	if got, _ := os.ReadFile(filepath.Join(cwd, "sub", "new.txt")); string(got) != "one\n" {
		t.Errorf("file content = %q", got)
	}

	// edit: unique replacement
	mustWriteFile(t, filepath.Join(cwd, "e.txt"), "alpha beta gamma\n")
	res, err = r.Execute(context.Background(), r.FilePolicy(true), Action{
		Kind: "file",
		File: FileOp{Op: "edit", Root: cwd, Path: "e.txt", Old: "beta", New: "BETA"},
	})
	if err != nil {
		t.Fatalf("edit: %v (stderr: %s)", err, res.Stderr)
	}
	if got, _ := os.ReadFile(filepath.Join(cwd, "e.txt")); string(got) != "alpha BETA gamma\n" {
		t.Errorf("after edit = %q", got)
	}

	// edit: non-unique without replace_all must fail
	mustWriteFile(t, filepath.Join(cwd, "u.txt"), "x y x\n")
	if _, err := r.Execute(context.Background(), r.FilePolicy(true), Action{
		Kind: "file",
		File: FileOp{Op: "edit", Root: cwd, Path: "u.txt", Old: "x", New: "z"},
	}); err == nil {
		t.Error("non-unique edit: expected error")
	}

	// edit: replace_all succeeds
	if _, err := r.Execute(context.Background(), r.FilePolicy(true), Action{
		Kind: "file",
		File: FileOp{Op: "edit", Root: cwd, Path: "u.txt", Old: "x", New: "z", ReplAll: true},
	}); err != nil {
		t.Errorf("replace_all edit: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(cwd, "u.txt")); string(got) != "z y z\n" {
		t.Errorf("after replace_all = %q", got)
	}

	// edit: missing old string must fail
	if _, err := r.Execute(context.Background(), r.FilePolicy(true), Action{
		Kind: "file",
		File: FileOp{Op: "edit", Root: cwd, Path: "u.txt", Old: "nope", New: "z"},
	}); err == nil {
		t.Error("missing old_string: expected error")
	}
}

// TestFileListGrepGlob exercises the directory-walking ops.
func TestFileListGrepGlob(t *testing.T) {
	cwd := t.TempDir()
	mustWriteFile(t, filepath.Join(cwd, "a.go"), "package main\nfunc hello() {}\n")
	mustWriteFile(t, filepath.Join(cwd, "b.txt"), "hello there\n")
	mustWriteFile(t, filepath.Join(cwd, "sub", "c.go"), "package x\nhello world\n")
	r := newTestRunner(t, cwd)

	// list
	res, err := r.Execute(context.Background(), r.FilePolicy(false), Action{
		Kind: "file", File: FileOp{Op: "list", Root: cwd, Path: "."},
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(res.Output, "a.go") || !strings.Contains(res.Output, "dir/ sub") {
		t.Errorf("list output = %q", res.Output)
	}

	// grep (recursive, line numbers)
	res, err = r.Execute(context.Background(), r.FilePolicy(false), Action{
		Kind: "file", File: FileOp{Op: "grep", Root: cwd, Path: ".", Pattern: "hello"},
	})
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	if !strings.Contains(res.Output, "a.go:2:func hello") || !strings.Contains(res.Output, "sub/c.go:2:hello world") {
		t.Errorf("grep output = %q", res.Output)
	}

	// glob (name-only pattern matches at any depth)
	res, err = r.Execute(context.Background(), r.FilePolicy(false), Action{
		Kind: "file", File: FileOp{Op: "glob", Root: cwd, Path: ".", Pattern: "*.go"},
	})
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if !strings.Contains(res.Output, "a.go") || !strings.Contains(res.Output, "sub/c.go") {
		t.Errorf("glob output = %q", res.Output)
	}
}

// TestExecAllowed checks a normal command inside the policy.
func TestExecAllowed(t *testing.T) {
	cwd := t.TempDir()
	mustWriteFile(t, filepath.Join(cwd, "hello.txt"), "hello exec\n")
	r := newTestRunner(t, cwd)

	res, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "cat", Args: []string{"hello.txt"}, Dir: cwd},
	})
	if err != nil {
		t.Fatalf("exec cat: %v (stderr: %s)", err, res.Stderr)
	}
	if res.Output != "hello exec\n" {
		t.Errorf("output = %q", res.Output)
	}
	if res.ExitCode != 0 {
		t.Errorf("exit = %d", res.ExitCode)
	}
}

// TestExecDevNullWritable checks that git and other standard tools can open
// /dev/null for writing. It must be granted by file rather than by making
// all of /dev writable, so TestExecOtherDevNotWritable guards that boundary.
func TestExecDevNullWritable(t *testing.T) {
	r := newTestRunner(t, t.TempDir())

	res, err := r.Execute(t.Context(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "sh", Args: []string{"-c", "echo discarded > /dev/null && cat /dev/null"}, Dir: r.res.Cwd},
	})
	if err != nil {
		t.Fatalf("exec: %v (stderr: %s)", err, res.Stderr)
	}
	if res.ExitCode != 0 || res.Stderr != "" {
		t.Fatalf("exit = %d, stderr = %q, want 0 and empty stderr", res.ExitCode, res.Stderr)
	}
}

// TestExecOtherDevNotWritable checks that the /dev/null file grant does not
// also grant write access to other entries in /dev.
func TestExecOtherDevNotWritable(t *testing.T) {
	r := newTestRunner(t, t.TempDir())

	res, err := r.Execute(t.Context(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "sh", Args: []string{"-c", "echo x > /dev/zero"}, Dir: r.res.Cwd},
	})
	if err != nil {
		t.Fatalf("the command itself should run (denial is the command's problem): %v", err)
	}
	if res.ExitCode == 0 {
		t.Fatal("/dev/zero was writable; the file grant leaked to the rest of /dev")
	}
}

// TestExecExitCodeIsData checks that a non-zero command exit is reported as
// data (ExitCode), not as a sandbox error.
func TestExecExitCodeIsData(t *testing.T) {
	cwd := t.TempDir()
	r := newTestRunner(t, cwd)

	res, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "sh", Args: []string{"-c", "echo boom; exit 7"}, Dir: cwd},
	})
	if err != nil {
		t.Fatalf("expected no sandbox error, got %v", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("exit = %d, want 7", res.ExitCode)
	}
	if res.Output != "boom\n" {
		t.Errorf("output = %q", res.Output)
	}
}

// TestExecReadDeniedOutside checks Landlock read denial for a file outside
// every granted root.
func TestExecReadDeniedOutside(t *testing.T) {
	cwd := t.TempDir()
	sib := t.TempDir()
	mustWriteFile(t, filepath.Join(sib, "secret.txt"), "secret\n")
	r := newTestRunner(t, cwd)

	res, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "cat", Args: []string{filepath.Join(sib, "secret.txt")}, Dir: cwd},
	})
	if err != nil {
		t.Fatalf("the command itself should run (denial is the command's problem): %v", err)
	}
	if res.ExitCode == 0 {
		t.Errorf("expected non-zero exit (Landlock denial), output = %q", res.Output)
	}
	if !strings.Contains(strings.ToLower(res.Stderr), "denied") && !strings.Contains(strings.ToLower(res.Stderr), "permission") {
		t.Errorf("stderr = %q, want a permission error", res.Stderr)
	}
}

// newTestRunnerWithWriteRoots is newTestRunner with an explicit
// [sandbox] write_roots, written to a .fred.toml in the working directory.
func newTestRunnerWithWriteRoots(t *testing.T, cwd string, roots []string) *Runner {
	t.Helper()
	var b strings.Builder
	b.WriteString("[sandbox]\nwrite_roots = [")
	for i, r := range roots {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%q", r)
	}
	b.WriteString("]\n")
	mustWriteFile(t, filepath.Join(cwd, ".fred.toml"), b.String())
	return newTestRunner(t, cwd)
}

// TestExecWriteAllowedInCwdUnderExplicitWriteRoots checks that the working
// directory is writable for the bash tool even when write_roots is set
// explicitly without listing it: like the file tools (FilePolicy), BashPolicy
// always grants the working directory, so a command that creates or edits
// project files keeps working.
func TestExecWriteAllowedInCwdUnderExplicitWriteRoots(t *testing.T) {
	cwd := t.TempDir()
	r := newTestRunnerWithWriteRoots(t, cwd, []string{filepath.Join(cwd, "sub")})

	res, err := r.Execute(t.Context(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{
			Command: "sh",
			Args:    []string{"-c", "echo hello > made-by-bash.txt && cat made-by-bash.txt"},
			Dir:     cwd,
		},
	})
	if err != nil {
		t.Fatalf("exec: %v (stderr: %s)", err, res.Stderr)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit = %d, stderr = %q, want a successful write in the cwd", res.ExitCode, res.Stderr)
	}
	data, err := os.ReadFile(filepath.Join(cwd, "made-by-bash.txt"))
	if err != nil {
		t.Fatalf("file not created in the cwd: %v", err)
	}
	if string(data) != "hello\n" {
		t.Errorf("file content = %q, want %q", data, "hello\n")
	}
}

// TestExecWriteDeniedOutside checks Landlock write denial for a directory
// outside the write roots.
func TestExecWriteDeniedOutside(t *testing.T) {
	cwd := t.TempDir()
	sib := t.TempDir()
	r := newTestRunner(t, cwd)

	_, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{
			Command: "sh",
			Args:    []string{"-c", "echo pwned > " + filepath.Join(sib, "pwned.txt")},
			Dir:     cwd,
		},
	})
	if err != nil {
		t.Fatalf("sandbox error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(sib, "pwned.txt")); statErr == nil {
		t.Error("file was written outside the write roots: Landlock failed to contain the write")
	}
}

// TestExecBinaryDeniedOutside checks that executing a binary that lives
// outside the exec roots is denied.
func TestExecBinaryDeniedOutside(t *testing.T) {
	cwd := t.TempDir()
	sib := t.TempDir()
	catPath, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	// Copy the binary into the sibling dir (parent, unrestricted).
	data, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	odd := filepath.Join(sib, "oddcat")
	if err := os.WriteFile(odd, data, 0o755); err != nil {
		t.Fatal(err)
	}
	// Dynamic binaries need the interpreter; use the real binary path form
	// via env to avoid a copy of the loader. Fallback: still expect denial.
	r := newTestRunner(t, cwd)

	res, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: odd, Args: []string{"--version"}, Dir: cwd},
	})
	if err != nil {
		// Expected: the exec itself is denied (EACCES), reported as a
		// sandbox-level failure with the marker.
		if !strings.Contains(err.Error(), "exec") {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	t.Errorf("expected denial, got exit %d output %q", res.ExitCode, res.Output)
}

// TestExecMissingCommand checks the child's own failure path (marker +
// exit 127) is classified as a sandbox error by the parent.
func TestExecMissingCommand(t *testing.T) {
	cwd := t.TempDir()
	r := newTestRunner(t, cwd)

	_, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "definitely-not-a-real-command-xyz"},
	})
	if err == nil {
		t.Fatal("expected sandbox error for missing command")
	}
	if !strings.Contains(err.Error(), "cannot resolve") {
		t.Errorf("error = %v", err)
	}
}

// TestExecEnvOverride checks that spec env overrides reach the command.
func TestExecEnvOverride(t *testing.T) {
	cwd := t.TempDir()
	r := newTestRunner(t, cwd)

	res, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{
			Command: "sh",
			Args:    []string{"-c", "echo $FRED_TEST_VAR"},
			Env:     []string{"FRED_TEST_VAR=from-spec"},
			Dir:     cwd,
		},
	})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.Output != "from-spec\n" {
		t.Errorf("output = %q, want from-spec", res.Output)
	}
}

// TestExecOutputCapped checks that a chatty command cannot exhaust the
// parent's memory: stdout is captured up to the cap and the marker is set.
func TestExecOutputCapped(t *testing.T) {
	cwd := t.TempDir()
	r := newTestRunner(t, cwd)

	// ~20 MiB of output, well over the 16 MiB capture cap.
	res, err := r.Execute(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "sh", Args: []string{"-c", "yes fredfredfred | head -c 20000000"}, Dir: cwd},
	})
	if err != nil {
		t.Fatalf("exec: %v (stderr: %s)", err, res.Stderr)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit = %d, want 0", res.ExitCode)
	}
	if len(res.Output) > execOutCap+64 {
		t.Errorf("output = %d bytes, want at most ~%d", len(res.Output), execOutCap)
	}
	if !strings.Contains(res.Output, "stdout truncated") {
		t.Errorf("output missing truncation marker (len %d)", len(res.Output))
	}
}

// TestMCPSpawn checks the long-running child path: the child enforces the
// policy and execs the server, which the parent then drives over pipes.
func TestMCPSpawn(t *testing.T) {
	cwd := t.TempDir()
	r := newTestRunner(t, cwd)

	cmd, errb, err := r.SpawnCmd(context.Background(), r.BashPolicy(), Action{
		Kind: "exec",
		Exec: ExecOp{Command: "cat", Dir: cwd}, // cat: stdio echo "server"
	})
	if err != nil {
		t.Fatalf("SpawnCmd: %v", err)
	}
	// The MCP SDK's CommandTransport pipes stdin/stdout itself; mirror that.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v (stderr: %s)", err, errb.String())
	}
	// Reap on any exit; harmless if the process already finished.
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	if _, err := stdin.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = stdin.Close() // cat sees EOF, flushes and exits
	out, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(out) != "ping\n" {
		t.Errorf("echo = %q", out)
	}
}

// TestHTTPFetch checks the sandboxed HTTP action: the child dials the
// pre-resolved IP and returns a JSON result with status and body.
func TestHTTPFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "yes" {
			t.Errorf("X-Test = %q", r.Header.Get("X-Test"))
		}
		fmt.Fprintf(w, "hello from %s", r.URL.Path)
	}))
	defer srv.Close()

	host, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		t.Fatalf("resolve %s: %v", host, err)
	}

	cwd := t.TempDir()
	r := newTestRunner(t, cwd)
	res, err := r.Execute(context.Background(), r.WebPolicy([]uint16{uint16(port)}), Action{
		Kind: "http",
		HTTP: HTTPOp{
			Method: "GET",
			URL:    srv.URL + "/x",
			Header: map[string]string{"X-Test": "yes"},
			IPs:    ipsToStrings(ips),
		},
	})
	if err != nil {
		t.Fatalf("Execute: %v (stderr: %s)", err, res.Stderr)
	}
	var out struct {
		Status int               `json:"status"`
		Header map[string]string `json:"header"`
		Body   string            `json:"body"`
	}
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("decode http result: %v (output: %s)", err, res.Output)
	}
	if out.Status != 200 {
		t.Errorf("status = %d", out.Status)
	}
	if out.Body != "hello from /x" {
		t.Errorf("body = %q", out.Body)
	}
}

// TestHTTPPortDenied checks that a connect to a port outside the policy is
// refused by Landlock, so the child reports a sandbox-level failure rather
// than silently succeeding.
func TestHTTPPortDenied(t *testing.T) {
	// Server A's port is the only one the policy will grant.
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "A")
	}))
	defer srvA.Close()
	_, portA, _ := net.SplitHostPort(srvA.Listener.Addr().String())
	portAi, _ := strconv.Atoi(portA)

	// Server B is on a different, un-granted port.
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "B")
	}))
	defer srvB.Close()
	hostB, _, _ := net.SplitHostPort(srvB.Listener.Addr().String())
	ipsB, err := net.LookupIP(hostB)
	if err != nil {
		t.Fatalf("resolve B: %v", err)
	}

	cwd := t.TempDir()
	r := newTestRunner(t, cwd)
	// Policy grants only port A; the request targets B.
	_, err = r.Execute(context.Background(), r.WebPolicy([]uint16{uint16(portAi)}), Action{
		Kind: "http",
		HTTP: HTTPOp{Method: "GET", URL: srvB.URL, IPs: ipsToStrings(ipsB)},
	})
	if err == nil {
		t.Fatal("expected a sandbox failure for an un-granted port, got success")
	}
}

// ipsToStrings converts net.IP values to their string form for the spec.
func ipsToStrings(ips []net.IP) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out
}

// TestMasterTCPPortsFromConfig checks that the master's network allowlist is
// derived from the effective config: all configured models (not just the
// active one) and the MCP servers' TCP ports.
func TestMasterTCPPortsFromConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // hermetic: no user config
	cwd := t.TempDir()
	mustWriteFile(t, filepath.Join(cwd, ".fred.toml"), `
[providers.local]
kind = "openai"
model = "llama3"
base_url = "http://localhost:8090"
[providers.cloud]
kind = "openai"
model = "gpt-4o"
base_url = "https://api.openai.com/v1"
default = true
[[mcp_servers]]
name = "docs"
command = "true"
tcp_ports = [12345]
`)
	cfg, err := config.Load(t.Context(), "", cwd)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	got := cfg.TCPPorts()
	want := []uint16{443, 8090, 12345}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("TCPPorts = %v, want %v", got, want)
	}
}
