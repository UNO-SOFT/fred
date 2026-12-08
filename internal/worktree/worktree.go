// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package worktree gives a session its own git worktree. Each session works
// on a separate branch (fred/<session-id>) in a separate directory, so
// parallel sessions cannot overwrite each other. Merging the branch back is
// left to the user, either by hand or via "fred git merge" and "fred git
// prune" (see the List and Dirty helpers below).
package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/UNO-SOFT/fred/internal/config"
)

// BranchPrefix is prepended to the session id to form the worktree branch.
const BranchPrefix = "fred/"

// Entry is one session worktree found by List.
type Entry struct {
	Session string // the session id recorded in the sidecar
	Path    string // absolute worktree path
}

// List returns the session worktrees recorded in baseDir (empty = the
// default directory). Sidecar records whose worktree directory is gone are
// skipped; the main worktree is never listed.
func List(ctx context.Context, baseDir string) ([]Entry, error) {
	if baseDir == "" {
		baseDir = defaultDir()
	}
	ents, err := os.ReadDir(baseDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("worktree: read %s: %v", baseDir, err)
	}
	var out []Entry
	for _, ent := range ents {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		sessionID := strings.TrimSuffix(name, ".json")
		info, err := load(baseDir, sessionID)
		if err != nil || info == nil {
			continue // unreadable or corrupt record: not ours to prune
		}
		if fi, statErr := os.Stat(info.Path); statErr != nil || !fi.IsDir() {
			continue
		}
		out = append(out, Entry{Session: sessionID, Path: info.Path})
	}
	return out, nil
}

// Dirty reports whether the worktree at path has uncommitted changes
// (staged or unstaged, including untracked files).
func Dirty(ctx context.Context, path string) (bool, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", path, "status", "--porcelain").Output()
	if err != nil {
		return false, fmt.Errorf("git status %s: %v", path, err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// defaultDir returns the default worktree parent: the fred data directory
// ($XDG_DATA_HOME/fred/worktrees, or ~/.local/share/fred/worktrees).
func defaultDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "fred", "worktrees")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".fred", "worktrees")
	}
	return filepath.Join(home, ".local", "share", "fred", "worktrees")
}

// DefaultDir is the worktree parent directory used when no [worktree] dir
// is configured.
func DefaultDir() string { return defaultDir() }

// Setup prepares the worktree for sessionID. repoCwd is the directory fred
// started in; baseDir is the parent for worktrees (empty = the fred data
// directory). If a sidecar already records this session, that worktree is
// reused (resume); otherwise a new branch and worktree are created at HEAD.
func Setup(ctx context.Context, repoCwd, sessionID, baseDir string) (*config.WorktreeInfo, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("worktree: empty session id")
	}
	if baseDir == "" {
		baseDir = defaultDir()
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
	// TODO[tgulacsi]: parse "git worktree --porcelain list" and skip this if branch already is a worktree
	if _, err := git(ctx, root, "worktree", "add", "-b", branch, path, "HEAD"); err != nil {
		// A leftover branch (e.g. after removing the directory by hand) is
		// still usable; attach to it instead of failing.
		if _, err2 := git(ctx, root, "worktree", "add", path, branch); err2 != nil {
			if strings.Contains(err2.Error(), " already used by worktree ") {
				slog.Warn("worktree add", "error", err2, "path", path, "branch", branch, "root", root, "session,", sessionID)
			} else {
				return nil, errors.Join(err, err2)
			}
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
