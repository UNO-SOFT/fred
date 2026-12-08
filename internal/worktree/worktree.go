// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package worktree gives a session its own git worktree. Each session works
// on a separate branch (fred/<session-id>) in a separate directory, so
// parallel sessions cannot overwrite each other. Merging the branch back is
// deliberately left to the user.
package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/UNO-SOFT/fred/internal/config"
)

// BranchPrefix is prepended to the session id to form the worktree branch.
const BranchPrefix = "fred/"

// defaultDir returns the default worktree parent: the fred data directory.
func defaultDir() (string, error) {
	return filepath.Join(".fred", "worktrees"), nil
}

// Setup prepares the worktree for sessionID. repoCwd is the directory fred
// started in; baseDir is the parent for worktrees (empty = the fred data
// directory). If a sidecar already records this session, that worktree is
// reused (resume); otherwise a new branch and worktree are created at HEAD.
func Setup(ctx context.Context, repoCwd, sessionID, baseDir string) (*config.WorktreeInfo, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("worktree: empty session id")
	}
	if baseDir == "" {
		var err error
		if baseDir, err = defaultDir(); err != nil {
			return nil, err
		}
	}
	baseDir, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, fmt.Errorf("worktree: %v", err)
	}

	if info, err := load(baseDir, sessionID); err != nil {
		return nil, err
	} else if info != nil {
		fi, statErr := os.Stat(info.Path)
		if statErr != nil || !fi.IsDir() {
			return nil, fmt.Errorf("worktree: session %s was recorded at %s, but that directory is gone; remove %s to start a new worktree",
				sessionID, info.Path, filepath.Join(baseDir, sessionID+".json"))
		}
		return info, nil
	}

	root, err := git(ctx, repoCwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("worktree: %s is not a git repository: %v", repoCwd, err)
	}
	path := filepath.Join(baseDir, sessionID)
	if _, err := os.Stat(path); err == nil {
		return nil, fmt.Errorf("worktree: %s already exists but has no session record", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("worktree: %v", err)
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("worktree: create %s: %v", baseDir, err)
	}

	branch := BranchPrefix + sessionID
	if _, err := git(ctx, root, "worktree", "add", "-b", branch, path, "HEAD"); err != nil {
		// A leftover branch (e.g. after removing the directory by hand) is
		// still usable; attach to it instead of failing.
		if _, err2 := git(ctx, root, "worktree", "add", path, branch); err2 != nil {
			return nil, err
		}
	}

	info := &config.WorktreeInfo{Path: path, Branch: branch, Main: root, Session: sessionID}
	// Record the per-worktree git directory (the .git/worktrees/<name>
	// directory in the main checkout) so the sandbox can grant it write
	// access; the worktree's own .git is only a gitfile pointer.
	if data, err := os.ReadFile(filepath.Join(path, ".git")); err == nil {
		if s := strings.TrimSpace(string(data)); strings.HasPrefix(s, "gitdir:") {
			target := strings.TrimSpace(strings.TrimPrefix(s, "gitdir:"))
			if !filepath.IsAbs(target) {
				target = filepath.Join(path, target)
			}
			info.GitDir = filepath.Clean(target)
		}
	}
	if err := save(baseDir, info); err != nil {
		return nil, err
	}
	return info, nil
}

func sidecarPath(baseDir, sessionID string) string {
	return filepath.Join(baseDir, sessionID+".json")
}

func load(baseDir, sessionID string) (*config.WorktreeInfo, error) {
	b, err := os.ReadFile(sidecarPath(baseDir, sessionID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("worktree: read record: %v", err)
	}
	var info config.WorktreeInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, fmt.Errorf("worktree: corrupt record: %v", err)
	}
	return &info, nil
}

func save(baseDir string, info *config.WorktreeInfo) error {
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	p := sidecarPath(baseDir, info.Session)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("worktree: write record: %v", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		return fmt.Errorf("worktree: record: %v", err)
	}
	return nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	out, err := exec.CommandContext(ctx, "git", full...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text == "" {
			text = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), text)
	}
	return text, nil
}
