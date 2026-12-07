// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	return NewStoreFiles(
		filepath.Join(dir, "global", "memory.json"),
		filepath.Join(dir, "project", ".fred", "memory.json"),
	)
}

func add(t *testing.T, s *Store, scope Scope, typ, title, content string, tags ...string) Fragment {
	t.Helper()
	f, err := s.Add(scope, Fragment{Type: typ, Title: title, Content: content, Tags: tags})
	if err != nil {
		t.Fatalf("Add(%s, %q): %v", scope, title, err)
	}
	return f
}

// Fragments round-trip through disk, stay separated by scope, and keep their
// ids stable.
func TestAddAndReload(t *testing.T) {
	s := testStore(t)
	p := add(t, s, Project, "fact", "Build uses make", "Run make check before committing.", "build", "go")
	g := add(t, s, Global, "warning", "Never force push", "Force pushing main breaks others.", "git")

	if p.ID == "" || g.ID == "" || p.ID == g.ID {
		t.Fatalf("ids = %q, %q", p.ID, g.ID)
	}
	if u := s.ProjectPath(); !strings.HasSuffix(u, filepath.Join(".fred", "memory.json")) {
		t.Errorf("project path = %q", u)
	}
	reloaded := testStoreFiles(t, s)
	got, err := reloaded.Get(All, p.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Title != "Build uses make" || got.Scope != Project {
		t.Errorf("reloaded = %+v", got)
	}
	if got, err := reloaded.Get(All, g.ID); err != nil || got.Scope != Global {
		t.Errorf("global reload = %+v, %v", got, err)
	}
}

// testStoreFiles builds a second store over the same files.
func testStoreFiles(t *testing.T, s *Store) *Store {
	t.Helper()
	return NewStoreFiles(s.GlobalPath(), s.ProjectPath())
}

func TestValidation(t *testing.T) {
	s := testStore(t)
	for _, tc := range []struct {
		name  string
		scope Scope
		f     Fragment
	}{
		{"bad scope", All, Fragment{Title: "t", Content: "c"}},
		{"bad type", Project, Fragment{Type: "nope", Title: "t", Content: "c"}},
		{"no title", Project, Fragment{Content: "c"}},
		{"no content", Project, Fragment{Title: "t"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Add(tc.scope, tc.f); err == nil {
				t.Error("invalid fragment accepted")
			}
		})
	}
}

// Search matches title, content and tags, ranks title hits first, and can be
// limited.
func TestSearch(t *testing.T) {
	s := testStore(t)
	titleHit := add(t, s, Project, "pattern", "sandbox runner", "Uses Landlock.")
	add(t, s, Project, "lesson", "unrelated", "nothing about permissions")
	tagHit := add(t, s, Project, "fact", "permissions note", "short", "sandbox")

	got, err := s.Search(Project, "sandbox", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Search returned %d results", len(got))
	}
	if got[0].ID != titleHit.ID {
		t.Errorf("first result = %q, want the title hit %q", got[0].Title, titleHit.Title)
	}
	if got[1].ID != tagHit.ID {
		t.Errorf("second result = %q", got[1].Title)
	}

	got, err = s.Search(All, "SANDBOX", 1)
	if err != nil || len(got) != 1 {
		t.Errorf("limited search = %d results, %v", len(got), err)
	}

	if got, err := s.List(Project); err != nil || len(got) != 3 {
		t.Errorf("List = %d, %v", len(got), err)
	}
	if got, err := s.List(Global); err != nil || len(got) != 0 {
		t.Errorf("global List = %d, %v", len(got), err)
	}
}

func TestDeleteAndRelations(t *testing.T) {
	s := testStore(t)
	a := add(t, s, Project, "fact", "A", "alpha")
	b := add(t, s, Project, "fact", "B", "beta")

	if err := s.Link(Project, a.ID, "supports", b.ID); err != nil {
		t.Fatalf("Link: %v", err)
	}
	if err := s.Link(Project, a.ID, "supports", b.ID); err != nil {
		t.Errorf("Link is not idempotent: %v", err)
	}
	rels, err := s.Relations(All, a.ID)
	if err != nil || len(rels) != 1 {
		t.Fatalf("Relations = %+v, %v", rels, err)
	}
	if err := s.Link(Project, a.ID, "bogus", b.ID); err == nil {
		t.Error("invalid relation kind accepted")
	}
	if err := s.Link(Project, a.ID, "supports", "missing"); err == nil {
		t.Error("link to a missing target accepted")
	}

	if err := s.Delete(Project, b.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(All, b.ID); err == nil {
		t.Error("deleted fragment is still readable")
	}
	if rels, _ := s.Relations(All, a.ID); len(rels) != 0 {
		t.Errorf("relations survived deletion: %+v", rels)
	}
}

func TestPractice(t *testing.T) {
	s := testStore(t)
	g := add(t, s, Global, "guide", "Deploy checklist", "1. test\n2. build\n3. ship")
	if _, err := s.Practice(Global, g.ID, true); err != nil {
		t.Fatalf("Practice: %v", err)
	}
	got, err := s.Practice(Global, g.ID, false)
	if err != nil {
		t.Fatalf("Practice: %v", err)
	}
	if got.Uses != 2 || got.Successes != 1 || got.Failures != 1 {
		t.Errorf("counters = %+v", got)
	}
	if _, err := s.Practice(Global, "missing", true); err == nil {
		t.Error("practice on a missing id succeeded")
	}
}

// A corrupt file is an error, not silent data loss.
func TestCorruptFile(t *testing.T) {
	s := testStore(t)
	if err := os.MkdirAll(filepath.Dir(s.GlobalPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.GlobalPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Search(All, "x", 10); err == nil {
		t.Error("corrupt memory file was ignored")
	}
}

func TestFormat(t *testing.T) {
	fs := []Fragment{
		{ID: "abcd", Type: "fact", Title: "one", Content: "content one", Scope: Project},
		{ID: "ef01", Type: "guide", Title: "two", Content: "content two", Tags: []string{"x"}, Uses: 2, Successes: 2},
	}
	list := FormatList(fs)
	for _, want := range []string{"abcd [fact] one (project)", "uses=2 ok=2 fail=0"} {
		if !strings.Contains(list, want) {
			t.Errorf("FormatList = %q, missing %q", list, want)
		}
	}
	full := FormatFull(fs)
	for _, want := range []string{"content one", "tags: x", "successes=2"} {
		if !strings.Contains(full, want) {
			t.Errorf("FormatFull = %q, missing %q", full, want)
		}
	}
	if FormatList(nil) != "(no memory fragments)" {
		t.Errorf("empty FormatList = %q", FormatList(nil))
	}
	if got := Snippet("abcdef", 3); got != "abc…" {
		t.Errorf("Snippet = %q", got)
	}
}
