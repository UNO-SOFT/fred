// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/memory"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/skills"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// childBinary is the test helper binary (the "__sandbox-run" side), built
// once in TestMain, mirroring internal/sandbox's TestMain.
var childBinary string

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "fred-builtin-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmp)
	childBinary = filepath.Join(tmp, "child")

	root := filepath.Join("..", "..", "..")
	build := exec.Command("go", "build", "-o", childBinary,
		"github.com/UNO-SOFT/fred/internal/sandbox/testdata/childmain")
	build.Dir = root
	out, err := build.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "builtin test: cannot build child helper: %v\n%s\n", err, out)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// newDeps builds a Deps over a hermetic temp working directory.
func newDeps(t *testing.T) *Deps {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // hermetic: no user config
	t.Setenv("XDG_DATA_HOME", t.TempDir())   // hermetic: no global memory file
	cwd := t.TempDir()
	res, err := config.LoadWithProvider(t.Context(), "", cwd, "")
	if err != nil {
		t.Fatalf("config.LoadWithProvider: %v", err)
	}
	runner := sandbox.NewWithBinary(res, childBinary)
	mem, err := memory.NewStore(cwd)
	if err != nil {
		t.Fatalf("memory.NewStore: %v", err)
	}
	return &Deps{Res: res, Runner: runner, Store: skills.New(res, runner), Session: session.NewEphemeral("test-model"), Memory: mem}
}

func writeFile(t *testing.T, cwd, rel, content string) {
	t.Helper()
	full := filepath.Join(cwd, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, d *Deps, name, args string) (string, error) {
	t.Helper()
	reg := tools.NewRegistry()
	for _, tl := range All(d) {
		if err := reg.Add(tl); err != nil {
			t.Fatalf("Add %s: %v", tl.Spec().Name, err)
		}
	}
	tl, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	return tl.Run(context.Background(), args)
}

func TestReadWriteEdit(t *testing.T) {
	d := newDeps(t)

	out, err := run(t, d, "write", `{"path":"src/a.txt","content":"hello\n"}`)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strings.Contains(out, "wrote") {
		t.Errorf("write out = %q", out)
	}
	got, err := os.ReadFile(filepath.Join(d.Res.Cwd, "src/a.txt"))
	if err != nil {
		t.Fatalf("parent read-back: %v", err)
	}
	if string(got) != "hello\n" {
		t.Errorf("file content = %q, want %q", got, "hello\n")
	}

	out, err = run(t, d, "read", `{"path":"src/a.txt"}`)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if out != "hello\n" {
		t.Errorf("read out = %q, want %q", out, "hello\n")
	}

	// Unique edit.
	out, err = run(t, d, "edit", `{"path":"src/a.txt","old_string":"hello","new_string":"goodbye"}`)
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if !strings.Contains(out, "replaced 1") {
		t.Errorf("edit out = %q", out)
	}
	got, _ = os.ReadFile(filepath.Join(d.Res.Cwd, "src/a.txt"))
	if string(got) != "goodbye\n" {
		t.Errorf("after edit = %q", got)
	}

	// Non-unique edit without replace_all is an error.
	if err := os.WriteFile(filepath.Join(d.Res.Cwd, "src/a.txt"), []byte("x\nx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, d, "edit", `{"path":"src/a.txt","old_string":"x","new_string":"y"}`); err == nil {
		t.Error("edit non-unique: expected an error")
	}

	// replace_all edits every occurrence.
	out, err = run(t, d, "edit", `{"path":"src/a.txt","old_string":"x","new_string":"y","replace_all":true}`)
	if err != nil {
		t.Fatalf("edit replace_all: %v", err)
	}
	if !strings.Contains(out, "replaced 2") {
		t.Errorf("edit replace_all out = %q", out)
	}
	got, _ = os.ReadFile(filepath.Join(d.Res.Cwd, "src/a.txt"))
	if string(got) != "y\ny\n" {
		t.Errorf("after replace_all = %q", got)
	}
}

func TestPathContainment(t *testing.T) {
	d := newDeps(t)
	// A file just outside the root, to prove it is not reachable.
	outside := filepath.Join(filepath.Dir(d.Res.Cwd), "fred-outside.txt")
	writeFile(t, filepath.Dir(d.Res.Cwd), filepath.Base(outside), "secret")
	defer os.Remove(outside)

	// Absolute path: rejected.
	if _, err := run(t, d, "read", `{"path":"/etc/passwd"}`); err == nil {
		t.Error("read absolute path: expected an error")
	}
	// Traversal: rejected.
	if _, err := run(t, d, "read", `{"path":"../fred-outside.txt"}`); err == nil {
		t.Error("read traversal: expected an error")
	}
	// Write traversal: rejected and the file must not appear.
	if _, err := run(t, d, "write", `{"path":"../fred-evil.txt","content":"x"}`); err == nil {
		t.Error("write traversal: expected an error")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(d.Res.Cwd), "fred-evil.txt")); err == nil {
		t.Error("write traversal: file created outside the root")
	}
}

func TestListGrepGlob(t *testing.T) {
	d := newDeps(t)
	writeFile(t, d.Res.Cwd, "a/b.txt", "foo bar\n")
	writeFile(t, d.Res.Cwd, "a/c.md", "baz\n")
	writeFile(t, d.Res.Cwd, "d/e.txt", "foobar\n")

	out, err := run(t, d, "list", `{}`)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, want := range []string{"a", "d"} {
		if !strings.Contains(out, want) {
			t.Errorf("list = %q, want it to contain %q", out, want)
		}
	}

	out, err = run(t, d, "grep", `{"pattern":"foo"}`)
	if err != nil {
		t.Fatalf("grep: %v", err)
	}
	for _, want := range []string{"a/b.txt:1:foo bar", "d/e.txt:1:foobar"} {
		if !strings.Contains(out, want) {
			t.Errorf("grep = %q, want it to contain %q", out, want)
		}
	}

	// A bare name matches at any depth.
	out, err = run(t, d, "glob", `{"pattern":"*.txt"}`)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	for _, want := range []string{"a/b.txt", "d/e.txt"} {
		if !strings.Contains(out, want) {
			t.Errorf("glob = %q, want it to contain %q", out, want)
		}
	}

	// A pattern with a separator matches the full relative path.
	out, err = run(t, d, "glob", `{"pattern":"a/*.md"}`)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if !strings.Contains(out, "a/c.md") {
		t.Errorf("glob a/*.md = %q, want a/c.md", out)
	}
}

func TestBash(t *testing.T) {
	d := newDeps(t)

	out, err := run(t, d, "bash", `{"command":"echo hi"}`)
	if err != nil {
		t.Fatalf("bash echo: %v", err)
	}
	for _, want := range []string{"exit code: 0", "hi"} {
		if !strings.Contains(out, want) {
			t.Errorf("bash echo out = %q, want it to contain %q", out, want)
		}
	}

	// A non-zero exit is data, not an error.
	out, err = run(t, d, "bash", `{"command":"echo err >&2; exit 3"}`)
	if err != nil {
		t.Fatalf("bash exit 3: %v (a non-zero exit must be data)", err)
	}
	for _, want := range []string{"exit code: 3", "err"} {
		if !strings.Contains(out, want) {
			t.Errorf("bash exit 3 out = %q, want it to contain %q", out, want)
		}
	}

	// Environment overrides.
	out, err = run(t, d, "bash", `{"command":"printf %s \"$MYVAR\"","env":["MYVAR=42"]}`)
	if err != nil {
		t.Fatalf("bash env: %v", err)
	}
	if !strings.Contains(out, "42") {
		t.Errorf("bash env out = %q, want 42", out)
	}

	// An invalid env override is rejected before running.
	if _, err := run(t, d, "bash", `{"command":"true","env":["BAD"]}`); err == nil {
		t.Error("bash invalid env: expected an error")
	}

	// An unresolvable inner command: sh reports exit 127, which is data
	// (the bash tool's contract), not a tool error.
	out, err = run(t, d, "bash", `{"command":"definitely-not-a-command-xyz"}`)
	if err != nil {
		t.Fatalf("bash unknown command: %v", err)
	}
	if !strings.Contains(out, "exit code: 127") {
		t.Errorf("bash unknown command out = %q, want exit code 127", out)
	}
}

func TestBashTimeout(t *testing.T) {
	d := newDeps(t)
	_, err := run(t, d, "bash", `{"command":"sleep 5","timeout":"300ms"}`)
	if err == nil {
		t.Fatal("bash sleep 5 with 300ms timeout: expected an error")
	}
	if !strings.Contains(err.Error(), "deadline") && !strings.Contains(err.Error(), "context") {
		t.Errorf("bash timeout error = %v, want a context/deadline error", err)
	}
}

func TestSkillTools(t *testing.T) {
	d := newDeps(t)
	skillDir := t.TempDir()
	writeFile(t, skillDir, "demo.md", "# demo\nskill body\n")
	d.Res.SkillDirs = []string{skillDir}

	out, err := run(t, d, "list_skills", `{}`)
	if err != nil {
		t.Fatalf("list_skills: %v", err)
	}
	if out != "demo" {
		t.Errorf("list_skills out = %q, want demo", out)
	}

	out, err = run(t, d, "load_skill", `{"name":"demo"}`)
	if err != nil {
		t.Fatalf("load_skill: %v", err)
	}
	if out != "# demo\nskill body\n" {
		t.Errorf("load_skill out = %q", out)
	}

	if _, err := run(t, d, "load_skill", `{"name":"missing"}`); err == nil {
		t.Error("load_skill missing: expected an error")
	}
}

func TestHTTPFetchLoopback(t *testing.T) {
	d := newDeps(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"path":"`+r.URL.Path+`"}`)
	}))
	defer srv.Close()

	out, err := run(t, d, "http_fetch", `{"url":"`+srv.URL+`/x"}`)
	if err != nil {
		t.Fatalf("http_fetch: %v", err)
	}
	var hr httpResult
	if err := json.Unmarshal([]byte(out), &hr); err != nil {
		t.Fatalf("http_fetch out not JSON: %v (out = %q)", err, out)
	}
	if hr.Status != 200 {
		t.Errorf("status = %d, want 200", hr.Status)
	}
	if !strings.Contains(hr.Body, `"/x"`) {
		t.Errorf("body = %q, want path /x", hr.Body)
	}
}

func TestHTTPFetchRedirectIsData(t *testing.T) {
	d := newDeps(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/landed", http.StatusFound)
	}))
	defer srv.Close()

	out, err := run(t, d, "http_fetch", `{"url":"`+srv.URL+`/go"}`)
	if err != nil {
		t.Fatalf("http_fetch redirect: %v", err)
	}
	var hr httpResult
	if err := json.Unmarshal([]byte(out), &hr); err != nil {
		t.Fatalf("http_fetch out not JSON: %v (out = %q)", err, out)
	}
	if hr.Status != 302 {
		t.Errorf("status = %d, want 302 (redirects are data)", hr.Status)
	}
	if hr.Header["location"] != "/landed" {
		t.Errorf("location = %q, want /landed", hr.Header["location"])
	}
}

func TestFormatSearch(t *testing.T) {
	d := newDeps(t)
	d.Res.Cfg.Web.SearchMaxResults = 3

	body := `{
		"Heading":"Go (programming language)",
		"AbstractText":"Go is a programming language.",
		"AbstractURL":"https://en.wikipedia.org/wiki/Go_(programming_language)",
		"RelatedTopics":[
			{"Text":"golang.org","FirstURL":"https://go.dev"},
			{"Name":"Spec","Items":[{"Text":"Go spec","FirstURL":"https://go.dev/ref/spec"}]},
			{"Name":"Nested","Topics":[{"Items":[{"Text":"deep link","FirstURL":"https://example.org"}]}]},
			{"Text":"fourth","FirstURL":"https://fourth.example"}
		]
	}`
	raw, _ := json.Marshal(map[string]any{"status": 200, "header": map[string]string{}, "body": body})

	out := d.formatSearch(string(raw))
	for _, want := range []string{"Go (programming language)", "golang.org", "Go spec", "deep link", "https://go.dev"} {
		if !strings.Contains(out, want) {
			t.Errorf("formatSearch = %q, want it to contain %q", out, want)
		}
	}
	// Cap: SearchMaxResults=3 keeps the first 3 results and drops the 4th.
	if strings.Contains(out, "https://fourth.example") {
		t.Errorf("formatSearch = %q, want the 4th result dropped (SearchMaxResults=3)", out)
	}

	// A non-2xx status is returned as data.
	raw404, _ := json.Marshal(map[string]any{"status": 404, "body": "nope"})
	if out := d.formatSearch(string(raw404)); !strings.Contains(out, "status: 404") {
		t.Errorf("formatSearch(404) = %q, want status: 404", out)
	}

	// An unparsable body passes through.
	if out := d.formatSearch("not json"); out != "not json" {
		t.Errorf("formatSearch(raw) = %q", out)
	}
}

func TestSpecsAreValidAndUnique(t *testing.T) {
	d := newDeps(t)
	seen := map[string]bool{}
	for _, tl := range All(d) {
		name := tl.Spec().Name
		if name == "" {
			t.Error("tool with empty name")
		}
		if seen[name] {
			t.Errorf("duplicate tool name %q", name)
		}
		seen[name] = true
		var m map[string]any
		if err := json.Unmarshal([]byte(tl.Spec().Parameters), &m); err != nil {
			t.Errorf("%s: Parameters is not valid JSON: %v", name, err)
		}
	}
	if len(seen) != 20 {
		t.Errorf("expected 20 built-in tools, got %d", len(seen))
	}
}

// todo_write replaces the checklist and todo_read returns it; invalid input
// is rejected without changing the checklist.
func TestTodoTools(t *testing.T) {
	d := newDeps(t)
	out, err := run(t, d, "todo_write", `{"items":[{"text":"write code"},{"text":"test it","status":"in_progress"}]}`)
	if err != nil {
		t.Fatalf("todo_write: %v", err)
	}
	if !strings.Contains(out, "[~] test it") || !strings.Contains(out, "[ ] write code") {
		t.Errorf("todo_write out = %q", out)
	}
	out, err = run(t, d, "todo_read", `{}`)
	if err != nil {
		t.Fatalf("todo_read: %v", err)
	}
	if !strings.Contains(out, "write code") || !strings.Contains(out, "test it") {
		t.Errorf("todo_read out = %q", out)
	}

	if _, err := run(t, d, "todo_write", `{"items":[{"text":"x","status":"bogus"}]}`); err == nil {
		t.Error("todo_write accepted an invalid status")
	}
	if _, err := run(t, d, "todo_write", `{"items":[{"text":"  "}]}`); err == nil {
		t.Error("todo_write accepted an empty item")
	}
	if got := d.Session.Todo(); len(got) != 2 {
		t.Errorf("checklist changed after rejected writes: %+v", got)
	}
}

// A negative verdict lowers a fragment's confidence: that is how a stale
// memory stops being offered without anyone having to delete it.
func TestMemoryFeedback(t *testing.T) {
	d := newDeps(t)
	out, err := run(t, d, "memory_save", `{"scope":"project","type":"fact","title":"old claim","content":"the build uses make"}`)
	if err != nil {
		t.Fatalf("memory_save: %v", err)
	}
	id := strings.Fields(out)[1]
	before, err := d.Memory.Get(memory.Project, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	out, err = run(t, d, "memory_feedback", `{"id":"`+id+`","useful":false}`)
	if err != nil {
		t.Fatalf("memory_feedback: %v", err)
	}
	if !strings.Contains(out, "not useful") {
		t.Errorf("memory_feedback out = %q", out)
	}
	after, err := d.Memory.Get(memory.Project, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if after.Confidence >= before.Confidence {
		t.Errorf("negative feedback did not lower confidence: %v -> %v", before.Confidence, after.Confidence)
	}
	if _, err := run(t, d, "memory_feedback", `{"id":"missing","useful":true}`); err == nil {
		t.Error("feedback on a missing id succeeded")
	}
}

// The memory tools save, search, link, practice and delete fragments.
func TestMemoryTools(t *testing.T) {
	d := newDeps(t)
	out, err := run(t, d, "memory_save", `{"scope":"project","type":"fact","title":"build command","content":"run make check","tags":["go"]}`)
	if err != nil {
		t.Fatalf("memory_save: %v", err)
	}
	fields := strings.Fields(out)
	if len(fields) < 2 || fields[0] != "saved" {
		t.Fatalf("memory_save out = %q", out)
	}
	first := fields[1]

	out, err = run(t, d, "memory_save", `{"scope":"project","type":"guide","title":"release steps","content":"tag, build, publish"}`)
	if err != nil {
		t.Fatalf("memory_save: %v", err)
	}
	fields = strings.Fields(out)
	if len(fields) < 2 {
		t.Fatalf("memory_save out = %q", out)
	}
	second := fields[1]

	out, err = run(t, d, "memory_search", `{"query":"make check"}`)
	if err != nil {
		t.Fatalf("memory_search: %v", err)
	}
	if !strings.Contains(out, "build command") || !strings.Contains(out, "run make check") {
		t.Errorf("memory_search out = %q", out)
	}

	if _, err := run(t, d, "memory_link", `{"from":"`+first+`","relation":"supports","to":"`+second+`"}`); err != nil {
		t.Fatalf("memory_link: %v", err)
	}
	out, err = run(t, d, "memory_read", `{"id":"`+first+`"}`)
	if err != nil {
		t.Fatalf("memory_read: %v", err)
	}
	if !strings.Contains(out, "supports") || !strings.Contains(out, second) {
		t.Errorf("memory_read relations = %q", out)
	}

	out, err = run(t, d, "memory_practice", `{"id":"`+second+`","success":true}`)
	if err != nil {
		t.Fatalf("memory_practice: %v", err)
	}
	if !strings.Contains(out, "uses=1 successes=1 failures=0") {
		t.Errorf("memory_practice out = %q", out)
	}

	// A failed practice lowers the guide's confidence.
	out, err = run(t, d, "memory_practice", `{"id":"`+second+`","success":false}`)
	if err != nil {
		t.Fatalf("memory_practice: %v", err)
	}
	if !strings.Contains(out, "uses=2 successes=1 failures=1") {
		t.Errorf("memory_practice out = %q", out)
	}

	if _, err := run(t, d, "memory_delete", `{"id":"`+first+`"}`); err != nil {
		t.Fatalf("memory_delete: %v", err)
	}
	if _, err := run(t, d, "memory_read", `{"id":"`+first+`"}`); err == nil {
		t.Error("deleted fragment is still readable")
	}
}
