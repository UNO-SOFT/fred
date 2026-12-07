// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package skills discovers and loads markdown skills.
//
// A skill lives in one of the configured skill directories (the project
// .fred/skills and the user config skills dir by default) in one of two
// layouts:
//
//   - <name>.md directly in a skill dir: the skill is named <name>;
//   - <name>/SKILL.md in a direct subdirectory: the skill is named <name>.
//
// The name identifies it to load_skill. Skills are plain instructional
// text the model can load on demand; they are read through the same
// sandboxed file path as every other tool, so a skill cannot escape the
// read roots.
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
	Name string // skill name (see the package docs)
	Dir  string // skill directory it was found in
	Path string // path of the skill file relative to Dir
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

// List returns the available skills across all configured directories,
// including skills in subdirectories (each with a SKILL.md). A missing
// directory is not an error (it simply contributes nothing).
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
		for _, c := range candidates(res.Output) {
			if !validName(c.name) || seen[c.name] {
				continue
			}
			// A directory only counts as a skill if it actually has a
			// SKILL.md (a stray directory without one must not show up
			// here only to fail on load).
			if _, err := s.read(ctx, dir, c.path); err != nil {
				continue
			}
			seen[c.name] = true
			out = append(out, Skill{Name: c.name, Dir: dir, Path: c.path})
		}
	}
	return out, nil
}

// Load returns the content of the named skill. Directories are tried in
// order; the first that contains the skill wins. Within a directory the
// top-level <name>.md file wins over <name>/SKILL.md.
func (s *Store) Load(ctx context.Context, name string) (string, error) {
	if !validName(name) {
		return "", fmt.Errorf("skills: invalid name %q (want [a-z0-9_-]+)", name)
	}
	var lastErr error
	for _, dir := range s.res.SkillDirs {
		for _, path := range []string{name + ".md", name + "/SKILL.md"} {
			body, err := s.read(ctx, dir, path)
			if err == nil {
				return body, nil
			}
			if isNotExist(err) {
				continue
			}
			lastErr = err
			return "", fmt.Errorf("skills: load %q: %v", name, err)
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("skills: load %q: %v", name, lastErr)
	}
	return "", fmt.Errorf("skills: %q not found; use list_skills to see available skills", name)
}

// read reads the file at path relative to dir through the sandbox.
func (s *Store) read(ctx context.Context, dir, path string) (string, error) {
	res, err := s.runner.Execute(ctx, s.runner.SkillPolicy(), sandbox.Action{
		Kind: "file",
		File: sandbox.FileOp{Op: "read", Root: dir, Path: path},
	})
	if err != nil {
		return "", err
	}
	return res.Output, nil
}

// candidate is a possible skill within one skill directory: the file
// path relative to the directory and the skill name it would carry.
type candidate struct {
	name string
	path string
}

// candidates derives the candidate skills from one "list" output:
// top-level *.md files (name = file name without .md) and subdirectories
// (name = directory name, path = <dir>/SKILL.md). Symlinks are treated
// by their name: *.md like files, everything else like directories; the
// probe read in List decides which it really is.
func candidates(listOut string) []candidate {
	var out []candidate
	for _, line := range strings.Split(listOut, "\n") {
		line = strings.TrimSpace(line)
		sp := strings.IndexByte(line, ' ')
		if sp <= 0 {
			continue
		}
		kind, rest := line[:sp], line[sp+1:]
		// rest: "<name> (<size>)"; the size suffix is the last " ("
		// (a name may itself contain spaces, which is invalid anyway).
		if idx := strings.LastIndex(rest, " ("); idx > 0 {
			rest = rest[:idx]
		}
		name := strings.TrimSpace(rest)
		if name == "" {
			continue
		}
		switch kind {
		case "file":
			if !strings.HasSuffix(name, ".md") {
				continue
			}
			out = append(out, candidate{name: strings.TrimSuffix(name, ".md"), path: name})
		case "dir/", "link":
			if strings.HasSuffix(name, ".md") {
				// A symlink to a file named *.md.
				out = append(out, candidate{name: strings.TrimSuffix(name, ".md"), path: name})
			} else {
				out = append(out, candidate{name: name, path: name + "/SKILL.md"})
			}
		}
	}
	return out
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
