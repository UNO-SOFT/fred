// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package skills discovers and loads markdown skills.
//
// A skill is a single .md file in one of the configured skill directories
// (the project .fred/skills and the user config skills dir by default). Its
// file name (without .md) is the skill's name. Skills are plain instructional
// text the model can load on demand; they are read through the same sandboxed
// file path as every other tool, so a skill cannot escape the read roots.
package skills

import (
	"context"
	"fmt"
	"strings"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/sandbox"
)

// Store reads skills from the configured directories via the sandbox.
type Store struct {
	res    *config.Resolved
	runner *sandbox.Runner
}

// New returns a Store over the resolved config and sandbox runner.
func New(res *config.Resolved, runner *sandbox.Runner) *Store {
	return &Store{res: res, runner: runner}
}

// Skill is one discovered skill.
type Skill struct {
	Name string // file name without .md
	Dir  string // skill directory it was found in
}

// validName reports whether s is a safe skill name ([a-z0-9_-]+).
func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// List returns the available skills across all configured directories.
// A missing directory is not an error (it simply contributes nothing).
func (s *Store) List(ctx context.Context) ([]Skill, error) {
	var out []Skill
	seen := map[string]bool{}
	for _, dir := range s.res.SkillDirs {
		res, err := s.runner.Execute(ctx, s.runner.SkillPolicy(), sandbox.Action{
			Kind: "file",
			File: sandbox.FileOp{Op: "list", Root: dir, Path: "."},
		})
		if err != nil {
			// A missing directory is expected; a real failure (e.g. the
			// sandbox refused to run) is reported.
			if isNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("skills: list %s: %v", dir, err)
		}
		for _, line := range strings.Split(res.Output, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || !strings.HasPrefix(line, "file ") {
				continue
			}
			// line: "file <name> (<size>)"
			rest := strings.TrimPrefix(line, "file ")
			name := strings.TrimSpace(rest)
			if idx := strings.Index(name, " ("); idx > 0 {
				name = name[:idx]
			}
			name = strings.TrimSpace(name)
			if !strings.HasSuffix(name, ".md") {
				continue
			}
			base := strings.TrimSuffix(name, ".md")
			if !validName(base) || seen[base] {
				continue
			}
			seen[base] = true
			out = append(out, Skill{Name: base, Dir: dir})
		}
	}
	return out, nil
}

// Load returns the content of the named skill. Directories are tried in
// order; the first that contains the skill wins.
func (s *Store) Load(ctx context.Context, name string) (string, error) {
	if !validName(name) {
		return "", fmt.Errorf("skills: invalid name %q (want [a-z0-9_-]+)", name)
	}
	var lastErr error
	for _, dir := range s.res.SkillDirs {
		res, err := s.runner.Execute(ctx, s.runner.SkillPolicy(), sandbox.Action{
			Kind: "file",
			File: sandbox.FileOp{Op: "read", Root: dir, Path: name + ".md"},
		})
		if err != nil {
			lastErr = err
			if isNotExist(err) {
				continue
			}
			return "", fmt.Errorf("skills: load %q: %v", name, err)
		}
		return res.Output, nil
	}
	if lastErr != nil {
		return "", fmt.Errorf("skills: load %q: %v", name, lastErr)
	}
	return "", fmt.Errorf("skills: %q not found; use list_skills to see available skills", name)
}

// isNotExist reports whether a sandbox error is a "file/directory not found".
func isNotExist(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no such file") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "no such directory")
}
