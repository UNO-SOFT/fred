// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// child.go implements the "fred __sandbox-run" child process: the Landlock
// entry point that every fred tool call passes through.
//
// The child:
//  1. reads its spec (policy + action) from the FRED_SANDBOX_SPEC env var,
//  2. enforces the Landlock policy on itself (all threads), fail-closed,
//  3. either performs a rooted file operation via os.Root, or execs the
//     requested command (bash tool, MCP server) inside the policy.
//
// It never runs without enforcement.
package sandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/adrg/xdg"
	"github.com/landlock-lsm/go-landlock/landlock"
)

// landlockABI is the Landlock ABI level the child enforces. V4 = file
// access + classic TCP networking. The current kernel (ABI 7) honors it;
// UDP networking (V10+) and thread-sync (V8+) are deliberately not
// required, so the policy works on older kernels too.
var landlockABI = landlock.V7

// RunMaster runs the sandboxed master constrained to $HOME.
//
// Flags are parsed and the config is loaded BEFORE restricting: the
// effective config decides which endpoints (models) and MCP servers the
// master must be able to reach, so those ports have to be known before
// Landlock becomes sticky. Bare -p / --print remain usable for quick one-shot
// prompts with the default config.
func RunMaster(ctx context.Context, p Policy) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("cannot determine working directory: %w", err)
	}

	// Build all file rules first; adding network rules is the last step so
	// nothing can need a connection after Landlock has been applied.
	var rules []landlock.Rule
	u, err := user.Current()
	if err != nil {
		return err
	}
	p.RODirs = append(p.RODirs, u.HomeDir,
		"/proc",
		"/etc/profiles",
		"/bin", "/usr/bin", "/usr/sbin", "/sbin", "/usr/local/bin",
		"/nix/store", "/nix/var",
		xdg.ConfigHome, xdg.Home,
	)
	p.RWDirs = append(p.RWDirs,
		"/dev", // /dev/null
		os.TempDir(),
		xdg.BinHome, xdg.CacheHome, xdg.DataHome, xdg.RuntimeDir, xdg.StateHome,
	)
	if cwd != "" {
		p.RWDirs = append(p.RWDirs, cwd)
	}

	b, _ := exec.CommandContext(ctx, "go", "env").Output()
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if k, v, ok := bytes.Cut(line, []byte("=")); ok && len(k) != 0 && len(v) != 0 {
			if v = bytes.TrimSpace(v); len(v) == 0 {
				continue
			}
			if bytes.HasSuffix(k, []byte("CACHE")) || bytes.Equal(k, []byte("GOBIN")) {
				p.RWDirs = append(p.RWDirs, string(v))
			} else if bytes.Equal(k, []byte("GOPATH")) || bytes.Equal(k, []byte("GOTOOLDIR")) || bytes.Equal(k, []byte("GOROOT")) {
				p.RODirs = append(p.RODirs, string(v))
			}
		}
	}

	slices.Sort(p.RODirs)
	rules = append(rules, landlock.RODirs(slices.Compact(p.RODirs)...).IgnoreIfMissing())
	slices.Sort(p.RWDirs)
	rules = append(rules, landlock.RWDirs(slices.Compact(p.RWDirs)...).IgnoreIfMissing())

	p.TCP = append(p.TCP, 443)
	slices.Sort(p.TCP)
	for _, port := range slices.Compact(p.TCP) {
		if 0 <= port && port <= 65535 {
			rules = append(rules, landlock.ConnectTCP(uint16(port)))
		}
	}
	if false {
		rules = append(rules, landlock.ConnectSendUDP(443), landlock.ConnectSendUDP(53))
	}
	slog.Debug("RunMaster", "rules", rules)
	return landlockABI.Restrict(rules...)
}

// RunChild runs the sandboxed child for one tool call. It is called by
// cmd/fred when the binary starts with the hidden "__sandbox-run"
// subcommand. It returns the process exit code: 0 on success, non-zero on
// failure (with a sandboxErrMarker line on stderr).
func RunChild() int {
	raw := os.Getenv("FRED_SANDBOX_SPEC")
	if raw == "" {
		return fail(2, "missing FRED_SANDBOX_SPEC environment variable")
	}
	var sp spec
	if err := json.Unmarshal([]byte(raw), &sp); err != nil {
		return fail(2, fmt.Sprintf("parse sandbox spec: %v", err))
	}

	if err := applyLandlock(sp.Policy); err != nil {
		return fail(3, fmt.Sprintf("landlock enforcement failed (fail-closed, refusing to run unsandboxed): %v", err))
	}

	switch sp.Action.Kind {
	case "file":
		return runFile(sp.Action.File)
	case "exec":
		return runExec(sp.Action.Exec) // returns only on error; success replaces the process
	case "http":
		return runHTTP(sp.Action.HTTP)
	default:
		return fail(2, fmt.Sprintf("unknown action kind %q", sp.Action.Kind))
	}
}

// fail writes a marker-prefixed error to stderr and returns the exit code.
func fail(code int, msg string) int {
	fmt.Fprintf(os.Stderr, "%s %s\n", sandboxErrMarker, msg)
	return code
}

// applyLandlock enforces the policy on this process, all threads. It is
// strict (not best-effort): if the kernel cannot honor the requested
// access rights, it returns an error and the caller refuses to run.
// Paths that do not exist are skipped (IgnoreIfMissing) so a missing
// optional directory cannot break the call; every path that does exist is
// still strictly enforced.
func applyLandlock(p Policy) error {
	var rules []landlock.Rule
	// /dev/null is opened for writing by programs such as git and the Go
	// toolchain. Grant just this file; making all of /dev writable would
	// expose unrelated devices. Keep it separate from directory rules so
	// it applies to every exec policy, independently of its other roots.
	if len(p.RODirs) > 0 || len(p.RWDirs) > 0 || len(p.ROFiles) > 0 || len(p.RWFiles) > 0 {
		rules = append(rules, landlock.RWFiles("/dev/null").IgnoreIfMissing())
	}
	if len(p.RODirs) > 0 {
		rules = append(rules, landlock.RODirs(p.RODirs...).IgnoreIfMissing())
	}
	if len(p.ROFiles) > 0 {
		rules = append(rules, landlock.ROFiles(p.ROFiles...).IgnoreIfMissing())
	}
	if len(p.RWFiles) > 0 {
		rules = append(rules, landlock.RWFiles(p.RWFiles...).IgnoreIfMissing())
	}
	if len(p.RWDirs) > 0 {
		rules = append(rules, landlock.RWDirs(p.RWDirs...).IgnoreIfMissing())
	}
	for _, port := range p.TCP {
		rules = append(rules, landlock.ConnectTCP(uint16(port)))
	}
	return landlockABI.Restrict(rules...)
}

// errStop aborts a walk early (result cap reached).
type errStop struct{}

func (errStop) Error() string { return "stop" }

// runFile performs one rooted file operation via os.Root.
func runFile(op FileOp) int {
	p := op.Path
	if p == "" {
		p = "."
	}
	if filepath.IsAbs(p) {
		return fail(1, fmt.Sprintf("path %q must be relative to the root", op.Path))
	}
	if strings.Contains(p, "..") {
		return fail(1, fmt.Sprintf("path %q must not contain \"..\"", op.Path))
	}

	root, err := os.OpenRoot(op.Root)
	if err != nil {
		return fail(1, fmt.Sprintf("open root %s: %v", op.Root, err))
	}
	defer root.Close()

	var out string
	switch op.Op {
	case "read":
		data, err := root.ReadFile(p)
		if err != nil {
			return fail(1, err.Error())
		}
		cap := op.Max
		if cap <= 0 {
			cap = 1 << 20
		}
		if len(data) > cap {
			out = string(data[:cap]) + fmt.Sprintf("\n[fred: output truncated at %d bytes]", cap)
		} else {
			out = string(data)
		}

	case "write":
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fail(1, fmt.Sprintf("read stdin: %v", err))
		}
		if dir := filepath.Dir(p); dir != "." && dir != "" {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return fail(1, fmt.Sprintf("create parent dir %s: %v", dir, err))
			}
		}
		if err := root.WriteFile(p, data, 0o644); err != nil {
			return fail(1, err.Error())
		}
		out = fmt.Sprintf("wrote %d bytes to %s", len(data), p)

	case "edit":
		data, err := root.ReadFile(p)
		if err != nil {
			return fail(1, err.Error())
		}
		n := strings.Count(string(data), op.Old)
		if n == 0 {
			return fail(1, fmt.Sprintf("old_string not found in %s", p))
		}
		if n > 1 && !op.ReplAll {
			return fail(1, fmt.Sprintf("old_string is not unique: found %d times in %s; add more context or set replace_all", n, p))
		}
		var replaced string
		if op.ReplAll {
			replaced = strings.ReplaceAll(string(data), op.Old, op.New)
		} else {
			replaced = strings.Replace(string(data), op.Old, op.New, 1)
		}
		if err := root.WriteFile(p, []byte(replaced), 0o644); err != nil {
			return fail(1, err.Error())
		}
		out = fmt.Sprintf("replaced %d occurrence(s) in %s", n, p)

	case "list":
		out, err = listDir(root, p, op.Max)
		if err != nil {
			return fail(1, err.Error())
		}

	case "grep":
		out, err = grepTree(root, p, op.Pattern, op.Max)
		if err != nil {
			return fail(1, err.Error())
		}

	case "glob":
		out, err = globTree(root, p, op.Pattern, op.Max)
		if err != nil {
			return fail(1, err.Error())
		}

	default:
		return fail(1, fmt.Sprintf("unknown file op %q", op.Op))
	}

	fmt.Fprint(os.Stdout, out)
	return 0
}

func listDir(root *os.Root, dir string, max int) (string, error) {
	f, err := root.Open(dir)
	if err != nil {
		return "", err
	}
	entries, err := f.Readdir(-1)
	f.Close()
	if err != nil {
		return "", err
	}
	if max <= 0 {
		max = 500
	}
	lines := make([]string, 0, len(entries))
	for i, e := range entries {
		if i == max {
			lines = append(lines, fmt.Sprintf("... (%d more)", len(entries)-max))
			break
		}
		kind := "file"
		switch {
		case e.IsDir():
			kind = "dir/"
		case e.Mode()&os.ModeSymlink != 0:
			kind = "link"
		}
		size := int64(-1)
		if !e.IsDir() {
			size = e.Size()
		}
		lines = append(lines, fmt.Sprintf("%s %s (%d)", kind, e.Name(), size))
	}
	return strings.Join(lines, "\n"), nil
}

func grepTree(root *os.Root, start, pattern string, max int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid grep pattern: %v", err)
	}
	if max <= 0 {
		max = 200
	}
	var b strings.Builder
	count := 0
	grepFile := func(rel string) error {
		data, err := root.ReadFile(rel)
		if err != nil {
			return nil // unreadable file: skip
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return nil // binary: skip
		}
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				count++
				fmt.Fprintf(&b, "%s:%d:%s\n", rel, i+1, line)
				if count >= max {
					return errStop{}
				}
			}
		}
		return nil
	}

	fi, err := root.Stat(start)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		if err := grepFile(start); err != nil && err != (errStop{}) {
			return "", err
		}
	} else {
		walkErr := walk(root, start, func(rel string, fi os.FileInfo) error {
			if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			return grepFile(rel)
		})
		if walkErr != nil && walkErr != (errStop{}) {
			return "", walkErr
		}
	}
	if count >= max {
		b.WriteString(fmt.Sprintf("[fred: showing %d matches; cap reached]\n", count))
	}
	return b.String(), nil
}

func globTree(root *os.Root, start, pattern string, max int) (string, error) {
	if max <= 0 {
		max = 500
	}
	// A pattern without a separator matches file names at any depth;
	// a pattern with a separator matches the full relative path.
	match := func(rel string) bool {
		var target string
		if strings.Contains(pattern, "/") {
			target = rel
		} else {
			target = filepath.Base(rel)
		}
		ok, _ := filepath.Match(pattern, target)
		return ok
	}
	var b strings.Builder
	count := 0
	add := func(rel string, isDir bool) error {
		if !match(rel) {
			return nil
		}
		count++
		kind := "f"
		if isDir {
			kind = "d"
		}
		fmt.Fprintf(&b, "%s\t%s\n", kind, rel)
		if count >= max {
			return errStop{}
		}
		return nil
	}

	fi, err := root.Stat(start)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		if err := add(start, false); err != nil && err != (errStop{}) {
			return "", err
		}
	} else {
		walkErr := walk(root, start, func(rel string, fi os.FileInfo) error {
			return add(rel, fi.IsDir())
		})
		if walkErr != nil && walkErr != (errStop{}) {
			return "", walkErr
		}
	}
	return strings.TrimSpace(b.String()), nil
}

// walk calls fn for every entry under dir (relative to root), depth-first,
// in deterministic (sorted) order. It stops early if fn returns errStop.
func walk(root *os.Root, dir string, fn func(rel string, fi os.FileInfo) error) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return err
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		rel := name
		if dir != "." {
			rel = dir + "/" + name
		}
		fi, err := root.Stat(rel)
		if err != nil {
			continue // broken symlink or vanished entry
		}
		if err := fn(rel, fi); err != nil {
			return err
		}
		if fi.IsDir() {
			if err := walk(root, rel, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// runExec execs the requested command inside the enforced policy. It
// returns only on error; on success the process is replaced and the
// command's exit code becomes this process's exit code.
func runExec(op ExecOp) int {
	if op.Command == "" {
		return fail(127, "empty command")
	}
	name := op.Command
	if !filepath.IsAbs(name) {
		if resolved, err := exec.LookPath(name); err == nil {
			name = resolved
		}
	}
	if !filepath.IsAbs(name) {
		return fail(127, fmt.Sprintf("cannot resolve command %q (not found in PATH)", op.Command))
	}

	// Final environment: the child's environment (minus the spec var)
	// plus the op's overrides.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "FRED_SANDBOX_SPEC=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, op.Env...)

	argv := make([]string, 0, 1+len(op.Args))
	argv = append(argv, op.Command)
	argv = append(argv, op.Args...)

	if err := syscall.Exec(name, argv, env); err != nil {
		// Typical cause: Landlock denied reading/executing the binary.
		return fail(127, fmt.Sprintf("exec %s: %v", name, err))
	}
	return 0 // unreachable: exec replaces the process
}

// runHTTP performs one sandboxed HTTP(S) request against pre-resolved IPs and
// prints a JSON result: {"status":N,"header":{...},"body":"..."}.
//
// The host is resolved by the (unrestricted) parent and passed in op.IPs,
// because Go's default DNS resolver uses UDP/53 which Landlock ABI < 10
// cannot grant. Only the pre-resolved IPs are dialed, so a response cannot
// steer the child at a different host. Redirects are not followed; a 3xx is
// returned to the caller with the Location header, as data.
func runHTTP(op HTTPOp) int {
	u, err := url.Parse(op.URL)
	if err != nil {
		return fail(1, fmt.Sprintf("http: parse url: %v", err))
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return fail(1, fmt.Sprintf("http: unsupported scheme %q (only http/https)", u.Scheme))
	}
	method := op.Method
	if method == "" {
		method = http.MethodGet
	}
	host := u.Hostname()
	if host == "" {
		return fail(1, "http: url has no host")
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	if len(op.IPs) == 0 {
		return fail(1, "http: no pre-resolved IPs; the caller must resolve DNS")
	}

	timeout := 30 * time.Second
	if op.Timeout != "" {
		if timeout, err = time.ParseDuration(op.Timeout); err != nil {
			return fail(1, fmt.Sprintf("http: invalid timeout %q: %v", op.Timeout, err))
		}
	}

	dial := func(ctx context.Context) (net.Conn, error) {
		var first error
		for _, ip := range op.IPs {
			c, derr := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
			if derr == nil {
				return c, nil
			}
			first = derr
		}
		return nil, fmt.Errorf("cannot reach %s via pre-resolved IPs %v: %v", host, op.IPs, first)
	}

	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		ForceAttemptHTTP2: false,
	}
	if u.Scheme == "https" {
		tr.TLSClientConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // redirects are data, not followed
		},
	}

	var body io.Reader
	if op.Body != "" {
		body = strings.NewReader(op.Body)
	}
	req, err := http.NewRequest(method, u.String(), body)
	if err != nil {
		return fail(1, fmt.Sprintf("http: %v", err))
	}
	for k, v := range op.Header {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fail(1, fmt.Sprintf("http: %v", err))
	}
	defer resp.Body.Close()

	max := op.MaxBytes
	if max <= 0 {
		max = 1 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)))
	if err != nil {
		return fail(1, fmt.Sprintf("http: read body: %v", err))
	}

	headers := map[string]string{}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		headers["content-type"] = ct
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		headers["content-length"] = cl
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc := resp.Header.Get("Location"); loc != "" {
			headers["location"] = loc
		}
	}

	out, err := json.Marshal(map[string]any{
		"status": resp.StatusCode,
		"header": headers,
		"body":   string(data),
	})
	if err != nil {
		return fail(1, fmt.Sprintf("http: encode result: %v", err))
	}
	fmt.Fprintln(os.Stdout, string(out))
	return 0
}
