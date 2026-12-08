// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=fred test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=fred test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// newRepo creates a git repository with one commit and a tracked file. The
// test runs inside it, so the default worktree directory (.fred/worktrees
// relative to the CWD) stays in the temporary repo.
func newRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	gitCmd(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "README.md")
	gitCmd(t, repo, "commit", "-q", "-m", "init")
	t.Chdir(repo)
	return repo
}

func TestSetupAndResume(t *testing.T) {
	repo := newRepo(t)

	info, err := Setup(context.Background(), repo, "ses_test1", "")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if info.Branch != "fred/ses_test1" {
		t.Errorf("branch = %q", info.Branch)
	}
	if info.Session != "ses_test1" {
		t.Errorf("session = %q", info.Session)
	}
	if !strings.HasSuffix(info.Path, filepath.Join(".fred", "worktrees", "ses_test1")) {
		t.Errorf("path = %q", info.Path)
	}
	if _, err := os.Stat(filepath.Join(info.Path, "README.md")); err != nil {
		t.Errorf("tracked file is missing from the worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", repo, "worktree", "remove", "--force", info.Path).Run()
	})

	// Work done in the worktree stays there: the main checkout does not see
	// the file until the user merges.
	if err := os.WriteFile(filepath.Join(info.Path, "work.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "work.txt")); !os.IsNotExist(err) {
		t.Errorf("worktree file leaked into the main checkout (err=%v)", err)
	}

	again, err := Setup(context.Background(), repo, "ses_test1", "")
	if err != nil {
		t.Fatalf("resume Setup: %v", err)
	}
	if again.Path != info.Path || again.Branch != info.Branch {
		t.Errorf("resume returned %+v, want %+v", again, info)
	}
	if _, err := os.Stat(filepath.Join(again.Path, "work.txt")); err != nil {
		t.Errorf("resumed worktree lost its changes: %v", err)
	}

	if _, err := Setup(context.Background(), repo, "", ""); err == nil {
		t.Error("an empty session id was accepted")
	}
}

func TestSetupNotARepo(t *testing.T) {
	if _, err := Setup(context.Background(), t.TempDir(), "ses_x", ""); err == nil {
		t.Error("a non-repository was accepted")
	}
}

// A recorded worktree that was deleted is an error, not a silent new
// worktree (which could hide lost work).
func TestSetupMissingWorktree(t *testing.T) {
	repo := newRepo(t)
	info, err := Setup(context.Background(), repo, "ses_gone", "")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := os.RemoveAll(info.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := Setup(context.Background(), repo, "ses_gone", ""); err == nil {
		t.Error("a missing worktree was silently recreated")
	}
}
