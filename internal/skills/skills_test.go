// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package skills

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/sandbox"
)

// childBinary is the test helper binary (the "__sandbox-run" side), built
// once in TestMain, mirroring internal/sandbox's TestMain.
var childBinary string

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "fred-skills-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmp)
	childBinary = filepath.Join(tmp, "child")

	root := filepath.Join("..", "..")
	build := exec.Command("go", "build", "-o", childBinary,
		"github.com/UNO-SOFT/fred/internal/sandbox/testdata/childmain")
	build.Dir = root
	out, err := build.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "skills test: cannot build child helper: %v\n%s\n", err, out)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// newStore builds a skills Store over a temp project dir with the given
// skill dirs, using the default (unpinned) configuration.
func newStore(t *testing.T, skillDirs []string) (*Store, *sandbox.Runner) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // hermetic: no user config
	res, err := config.LoadWithProvider(t.Context(), "", t.TempDir(), "")
	if err != nil {
		t.Fatalf("config.LoadWithProvider: %v", err)
	}
	res.SkillDirs = skillDirs
	runner := sandbox.NewWithBinary(res, childBinary)
	return New(res, runner), runner
}

func writeSkill(t *testing.T, dir, name, content string) {
	t.Helper()
	full := filepath.Join(dir, name+".md")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListAndLoad(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	writeSkill(t, dirA, "alpha", "# alpha\nskill body A\n")
	writeSkill(t, dirA, "beta", "# beta\n")
	writeSkill(t, dirB, "beta", "# beta override\n") // same name in a later dir; dirA wins
	writeSkill(t, dirB, "gamma", "# gamma\n")
	// A non-skill file and a badly named one are ignored.
	if err := os.WriteFile(filepath.Join(dirA, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "bad Name.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, _ := newStore(t, []string{dirA, dirB})
	ctx := context.Background()

	list, err := st.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var names []string
	for _, s := range list {
		names = append(names, s.Name)
	}
	// alpha, beta, gamma (no dupes; order: dirA alpha, beta; dirB gamma).
	got := map[string]bool{}
	for _, n := range names {
		got[n] = true
	}
	for _, want := range []string{"alpha", "beta", "gamma"} {
		if !got[want] {
			t.Errorf("List missing %q (got %v)", want, names)
		}
	}
	if len(list) != 3 {
		t.Errorf("List len = %d, want 3 (%v)", len(list), names)
	}

	body, err := st.Load(ctx, "alpha")
	if err != nil {
		t.Fatalf("Load alpha: %v", err)
	}
	if body != "# alpha\nskill body A\n" {
		t.Errorf("alpha body = %q", body)
	}
	// dirA is listed first, so its beta wins (project-before-user semantics).
	body, err = st.Load(ctx, "beta")
	if err != nil {
		t.Fatalf("Load beta: %v", err)
	}
	if body != "# beta\n" {
		t.Errorf("beta body = %q, want the dirA (earlier dir) copy", body)
	}
}

func TestSubdirSkill(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "top", "# top\n")
	// Subdir layout: <skill dir>/<name>/SKILL.md.
	writeSkill(t, filepath.Join(dir, "go"), "SKILL", "# go\n")
	// A directory without a SKILL.md is not a skill.
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Skills are only discovered one level deep: a SKILL.md buried in a
	// deeper hierarchy is not a skill.
	writeSkill(t, filepath.Join(dir, "deep", "deeper"), "SKILL", "# deeper\n")
	// A top-level SKILL.md is not a skill (it names nothing).
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A non-SKILL .md file in a subdir is not a skill.
	if err := os.WriteFile(filepath.Join(dir, "go", "notes.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, _ := newStore(t, []string{dir})
	ctx := context.Background()

	list, err := st.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string]string{} // name -> path
	for _, s := range list {
		got[s.Name] = s.Path
	}
	for _, want := range []string{"top", "go"} {
		if _, ok := got[want]; !ok {
			t.Errorf("List missing %q (got %v)", want, got)
		}
	}
	if len(list) != 2 {
		t.Errorf("List len = %d, want 2 (%v)", len(list), got)
	}
	if got["go"] != "go/SKILL.md" {
		t.Errorf("go path = %q, want go/SKILL.md", got["go"])
	}

	for name, want := range map[string]string{
		"top": "# top\n",
		"go":  "# go\n",
	} {
		body, err := st.Load(ctx, name)
		if err != nil {
			t.Fatalf("Load %s: %v", name, err)
		}
		if body != want {
			t.Errorf("%s body = %q, want %q", name, body, want)
		}
	}
	// "empty", "deep", "deeper" and "skill" (top-level SKILL.md) must not
	// load.
	for _, bad := range []string{"empty", "deep", "deeper", "skill"} {
		if _, err := st.Load(ctx, bad); err == nil {
			t.Errorf("Load(%q): expected an error", bad)
		}
	}
}

func TestSubdirSkillShadowsTopLevel(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "beta", "# beta file\n")
	writeSkill(t, filepath.Join(dir, "beta"), "SKILL", "# beta subdir\n")
	// Within one dir the top-level file wins; an earlier dir wins overall.
	dir2 := t.TempDir()
	writeSkill(t, filepath.Join(dir2, "beta"), "SKILL", "# beta dir2\n")
	st, _ := newStore(t, []string{dir, dir2})

	body, err := st.Load(context.Background(), "beta")
	if err != nil {
		t.Fatalf("Load beta: %v", err)
	}
	if body != "# beta file\n" {
		t.Errorf("beta body = %q, want the top-level file copy", body)
	}

	list, err := st.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Name != "beta" || list[0].Path != "beta.md" {
		t.Errorf("List = %#v, want one beta at beta.md", list)
	}
}

func TestLoadNotFound(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "# alpha\n")
	st, _ := newStore(t, []string{dir})

	if _, err := st.Load(context.Background(), "missing"); err == nil {
		t.Error("Load(missing): expected an error")
	}
}

func TestLoadRejectsBadName(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "# alpha\n")
	st, _ := newStore(t, []string{dir})
	for _, bad := range []string{"../etc/passwd", "a/b", "UPPER", "a b", ""} {
		if _, err := st.Load(context.Background(), bad); err == nil {
			t.Errorf("Load(%q): expected an error", bad)
		}
	}
}

func TestListMissingDirIsNotAnError(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "# alpha\n")
	// Second dir does not exist: must be skipped, not an error.
	st, _ := newStore(t, []string{dir, filepath.Join(t.TempDir(), "nope")})

	list, err := st.List(context.Background())
	if err != nil {
		t.Fatalf("List with a missing dir: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("List len = %d, want 1", len(list))
	}
}

func TestLoadMissingDirIsNotAnError(t *testing.T) {
	// Only a missing dir: Load must report "not found", not a sandbox error.
	st, _ := newStore(t, []string{filepath.Join(t.TempDir(), "nope")})
	if _, err := st.Load(context.Background(), "alpha"); err == nil {
		t.Error("Load: expected not-found error")
	}
}
