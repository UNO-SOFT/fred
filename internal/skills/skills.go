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
//   - <name>/SKILL.md in a subdirectory: the skill is named <name>.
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
// including skills in subdirectories (a subdirectory counts only if it
// contains a SKILL.md). A missing directory is not an error (it simply
// contributes nothing).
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
			if c.probe {
				// Directory-based candidate: it is a skill only if it
				// actually has a SKILL.md.
				if _, err := s.read(ctx, dir, c.path); err != nil {
					if !isNotExist(err) {
						return nil, fmt.Errorf("skills: list %s: %v", dir, err)
					}
					continue
				}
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
// path relative to the directory, the skill name it carries, and whether
// its existence must be probed (directory-based candidates).
type candidate struct {
	name  string
	path  string
	probe bool
}

// candidates derives the candidate skills from one "list" output of the
// skill directory's top level:
//
//   - a *.md file (or a symlink named *.md) -> name = file name without
//     .md, no probe (the listing proves it exists);
//   - a subdirectory (or a symlink named without .md) -> name = directory
//     name, path = <dir>/SKILL.md, probed before being reported.
//
// Files are returned before directories, so that a <name>.md file wins over
// a <name>/SKILL.md directory of the same name (the same precedence Load
// applies). The listing itself is not ordered by kind.
//
// Symlinks are classified by name only; a broken or mismatched symlink
// simply fails its probe (or its load) and is dropped.
func candidates(listOut string) []candidate {
	var files, dirs []candidate
	for _, line := range strings.Split(listOut, "\n") {
		line = strings.TrimSpace(line)
		sp := strings.IndexByte(line, ' ')
		if sp <= 0 {
			continue
		}
		kind, rest := line[:sp], line[sp+1:]
		// rest: "<name> (<size>)"; drop the size suffix (the last " (").
		if idx := strings.LastIndex(rest, " ("); idx > 0 {
			rest = rest[:idx]
		}
		name := strings.TrimSpace(rest)
		if name == "" {
			continue
		}
		if kind == "file" || (kind == "link" && strings.HasSuffix(name, ".md")) {
			if !strings.HasSuffix(name, ".md") {
				continue
			}
			files = append(files, candidate{name: strings.TrimSuffix(name, ".md"), path: name})
		} else {
			// dir/ and non-.md links: treat as a directory with SKILL.md.
			dirs = append(dirs, candidate{name: name, path: name + "/SKILL.md", probe: true})
		}
	}
	return append(files, dirs...)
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
