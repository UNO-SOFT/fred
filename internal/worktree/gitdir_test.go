// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSetup_RecordsGitDir(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()

	info, err := Setup(ctx, repo, "ses_gitdir", t.TempDir())
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	want := filepath.Join(repo, ".git", "worktrees", filepath.Base(info.Path))
	if info.GitDir != want {
		t.Errorf("GitDir = %q, want %q (the per-worktree git dir, for the sandbox index grant)", info.GitDir, want)
	}
	if _, err := os.Stat(filepath.Join(info.GitDir, "index")); err != nil {
		t.Errorf("recorded git dir has no index: %v", err)
	}

	// The record round-trips through the sidecar, so a resumed session
	// keeps the grant.
	info2, err := load(filepath.Dir(info.Path), "ses_gitdir")
	if err != nil || info2 == nil {
		t.Fatalf("load record: %v", err)
	}
	if info2.GitDir != want {
		t.Errorf("resumed GitDir = %q, want %q", info2.GitDir, want)
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("-C", dir, "init", "-b", "main")
	run("-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-m", "init")
	return dir
}
