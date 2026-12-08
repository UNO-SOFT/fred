// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package memory stores durable facts, patterns, lessons, warnings, context
// and guides across sessions, in the spirit of lemma. Fragments are kept in
// two JSON files: a global one under the fred data directory and a
// project-specific one in <cwd>/.fred/memory.json. A small set of tools lets
// the model write, search, link and prune them; nothing is inferred
// automatically.
package memory

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Scope selects one memory file.
type Scope string

const (
	// Global fragments are useful across every project.
	Global Scope = "global"
	// Project fragments are tied to the current working directory.
	Project Scope = "project"
	// All searches or lists both files.
	All Scope = "all"
)

// Fragment types mirror lemma's taxonomy. "guide" is a procedural entry
// whose success rate is tracked by Practice.
var fragmentTypes = map[string]bool{
	"fact":    true,
	"pattern": true,
	"lesson":  true,
	"warning": true,
	"context": true,
	"guide":   true,
}

var relationKinds = map[string]bool{
	"supports":    true,
	"contradicts": true,
	"supersedes":  true,
	"related_to":  true,
}

// Fragment is one durable memory entry.
type Fragment struct {
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
	ID      string    `json:"id"`
	Type    string    `json:"type"`
	Title   string    `json:"title"`
	Content string    `json:"content"`
	// Scope is set when a fragment is read; it is not part of the file.
	Scope     Scope    `json:"-"`
	Tags      []string `json:"tags,omitempty"`
	Uses      int      `json:"uses,omitempty"`
	Successes int      `json:"successes,omitempty"`
	Failures  int      `json:"failures,omitempty"`

	// Confidence is how much the fragment is trusted, in [0, 1]; it starts
	// at DefaultConfidence and moves with use (see scoring.go). Fragments
	// written before confidence existed decode to 0 and are floored on load.
	Confidence float64 `json:"confidence,omitempty"`
	// Accessed counts explicit reads. It is lifetime statistics, never
	// reset: what shields a fragment from decay is LastAccessed.
	Accessed int `json:"accessed,omitempty"`
	// Impressions counts injections in which the fragment was offered to
	// the model. It is kept apart from Accessed on purpose: being shown is
	// not the same as being used.
	Impressions int `json:"impressions,omitempty"`
	// LastAccessed is the last time the fragment was read or decayed. It is
	// the anchor of the decay window.
	LastAccessed time.Time `json:"last_accessed,omitempty"`
	// DecayedAt is the instant the stored Confidence was decayed to, so a
	// lazy decay never applies the same elapsed time twice.
	DecayedAt time.Time `json:"decayed_at,omitempty"`
}

// normalized returns a copy with the evolution fields filled in for fragments
// that predate them (or that were built in code): a missing confidence is the
// default one, and a fragment that was never touched decays from creation.
func (f Fragment) normalized() Fragment {
	if f.Confidence <= 0 {
		f.Confidence = DefaultConfidence
	}
	f.Confidence = clamp01(f.Confidence)
	if f.Created.IsZero() {
		f.Created = time.Now()
	}
	if f.Updated.IsZero() {
		f.Updated = f.Created
	}
	// The decay clock starts at creation: a fragment written before the
	// evolution fields existed must not be charged for the whole time since
	// it was first saved.
	if f.DecayedAt.IsZero() {
		f.DecayedAt = f.Created
	}
	if f.LastAccessed.IsZero() {
		f.LastAccessed = f.Created
	}
	return f
}

// Relation links two fragments ("supports", "contradicts", "supersedes" or
// "related_to").
type Relation struct {
	From string `json:"from"`
	Kind string `json:"kind"`
	To   string `json:"to"`
}

type file struct {
	Fragments []Fragment `json:"fragments"`
	Relations []Relation `json:"relations"`
}

// Store is the pair of memory files.
type Store struct {
	globalPath  string
	projectPath string
	// decay selects how unaccessed fragments lose confidence ("" = linear).
	decay DecayModel
}

// SetDecayModel chooses the decay model for subsequent Decay calls and for
// the confidence an unaccessed fragment retains. An empty model means
// DecayLinear.
func (s *Store) SetDecayModel(m DecayModel) { s.decay = m }

// NewStore builds the default store for cwd: the global file under
// $XDG_DATA_HOME/fred (or ~/.local/share/fred) and the project file under
// <cwd>/.fred. Directories are created lazily on the first write.
func NewStore(cwd string) (*Store, error) {
	if cwd == "" {
		return nil, fmt.Errorf("memory: empty working directory")
	}
	if cwd, _ = filepath.Abs(cwd); cwd == "" {
		return nil, fmt.Errorf("memory: cannot resolve working directory")
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("memory: %v", err)
		}
		data = filepath.Join(home, ".local", "share")
	}
	return &Store{
		globalPath:  filepath.Join(data, "fred", "memory.json"),
		projectPath: filepath.Join(cwd, ".fred", "memory.json"),
	}, nil
}

// NewStoreFiles builds a store over explicit file paths (for tests).
func NewStoreFiles(globalPath, projectPath string) *Store {
	return &Store{globalPath: globalPath, projectPath: projectPath}
}

// GlobalPath and ProjectPath report the backing files.
func (s *Store) GlobalPath() string  { return s.globalPath }
func (s *Store) ProjectPath() string { return s.projectPath }

func (s *Store) path(scope Scope) (string, error) {
	switch scope {
	case Global:
		return s.globalPath, nil
	case Project:
		return s.projectPath, nil
	default:
		return "", fmt.Errorf("memory: invalid scope %q (want global or project)", scope)
	}
}

// scopes expands a scope argument to the files it covers.
func scopes(scope Scope) ([]Scope, error) {
	switch scope {
	case "":
		return []Scope{Project, Global}, nil
	case Global:
		return []Scope{Global}, nil
	case Project:
		return []Scope{Project}, nil
	case All:
		return []Scope{Project, Global}, nil
	default:
		return nil, fmt.Errorf("memory: invalid scope %q (want global, project or all)", scope)
	}
}

func (s *Store) load(scope Scope) (*file, error) {
	f, err := s.loadRaw(scope)
	if err != nil {
		return nil, err
	}
	// Reading ages memory: apply the decay model up to now and, when it
	// moved something, persist it. Decay is lazy and wall-clock based, so
	// there is no timer and no background sweep to get wrong.
	now := time.Now().UTC()
	dirty := false
	for i := range f.Fragments {
		before := f.Fragments[i]
		c, at := Decay(before, s.decay, now)
		f.Fragments[i].Confidence, f.Fragments[i].DecayedAt = c, at
		// Only a real change marks the file dirty, so reading memory does not
		// rewrite it on every call.
		if c != before.Confidence || !at.Equal(before.DecayedAt) {
			dirty = true
		}
	}
	if dirty {
		if err := s.save(scope, f); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// loadRaw reads and normalizes one scope without decaying it.
func (s *Store) loadRaw(scope Scope) (*file, error) {
	p, err := s.path(scope)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return &file{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memory: read %s: %v", p, err)
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("memory: corrupt %s: %v", p, err)
	}
	for i := range f.Fragments {
		f.Fragments[i].Scope = scope
		f.Fragments[i] = f.Fragments[i].normalized()
	}
	return &f, nil
}

// mutate loads one scope, applies fn to it and writes it back. Every write
// path goes through here so the load-modify-save sequence stays in one place.
// The fragment set is handed to fn undecayed and written back as it is, so a
// write never silently ages (or revives) the rest of the corpus.
func (s *Store) mutate(scope Scope, fn func(*file) error) error {
	fl, err := s.load(scope)
	if err != nil {
		return err
	}
	if err := fn(fl); err != nil {
		return err
	}
	return s.save(scope, fl)
}

// update rewrites every fragment with the given id, in the given scope or in
// both when the scope is All.
func (s *Store) update(scope Scope, id string, fn func(*Fragment)) error {
	scopes, err := scopes(scope)
	if err != nil {
		return err
	}
	for _, sc := range scopes {
		if err := s.mutate(sc, func(fl *file) error {
			for i := range fl.Fragments {
				if fl.Fragments[i].ID == id {
					fn(&fl.Fragments[i])
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) save(scope Scope, f *file) error {
	p, err := s.path(scope)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return fmt.Errorf("memory: create %s: %v", filepath.Dir(p), err)
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return fmt.Errorf("memory: write %s: %v", tmp, err)
	}
	if err := os.Rename(tmp, p); err != nil {
		return fmt.Errorf("memory: replace %s: %v", p, err)
	}
	return nil
}

// Add validates and stores one fragment, assigning its id and timestamps.
func (s *Store) Add(scope Scope, f Fragment) (Fragment, error) {
	if scope != Global && scope != Project {
		return Fragment{}, fmt.Errorf("memory: add needs scope global or project, got %q", scope)
	}
	f.Type = strings.ToLower(strings.TrimSpace(f.Type))
	if f.Type == "" {
		f.Type = "fact"
	}
	if !fragmentTypes[f.Type] {
		return Fragment{}, fmt.Errorf("memory: invalid type %q (want fact, pattern, lesson, warning, context or guide)", f.Type)
	}
	f.Title = strings.TrimSpace(f.Title)
	f.Content = strings.TrimSpace(f.Content)
	if f.Title == "" {
		return Fragment{}, fmt.Errorf("memory: title must not be empty")
	}
	if f.Content == "" {
		return Fragment{}, fmt.Errorf("memory: content must not be empty")
	}
	f.Tags = normalizeTags(f.Tags)
	f.Confidence = DefaultConfidence

	fl, err := s.load(scope)
	if err != nil {
		return Fragment{}, err
	}
	f.ID, err = newID(fl)
	if err != nil {
		return Fragment{}, err
	}
	now := time.Now().UTC()
	f.Created, f.Updated = now, now
	f.DecayedAt = now
	f.Scope = scope
	fl.Fragments = append(fl.Fragments, f)
	if err := s.save(scope, fl); err != nil {
		return Fragment{}, err
	}
	return f, nil
}

func normalizeTags(tags []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func newID(fl *file) (string, error) {
	used := make(map[string]bool, len(fl.Fragments))
	for _, f := range fl.Fragments {
		used[f.ID] = true
	}
	for range 100 {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("memory: id: %v", err)
		}
		id := hex.EncodeToString(b[:])
		if !used[id] {
			return id, nil
		}
	}
	return "", fmt.Errorf("memory: cannot allocate a unique id")
}

// Search returns fragments matching every term in query (title, content or
// tags). A limit <= 0 means DefaultLimit, capped at MaxLimit.
//
// The query decides what matches; confidence decides what wins. Hits are
// ranked by relevance (title, then tag, then content) weighted by
// InjectionScore, so a well-trusted fragment beats a barely trusted one that
// merely matches in the body text. With an empty query there is no relevance
// signal and the ranking is InjectionScore alone, i.e. "the most valuable
// fragments first".
func (s *Store) Search(scope Scope, query string, limit int) ([]Fragment, error) {
	return s.search(scope, query, limit)
}

// search is Search with an explicit limit. limit <= 0 means DefaultLimit; a
// positive limit is used as given (internal callers ask for more than the
// model-facing cap allows).
func (s *Store) search(scope Scope, query string, limit int) ([]Fragment, error) {
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	ss, err := scopes(scope)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	terms := strings.Fields(strings.ToLower(query))
	type scored struct {
		f     Fragment
		score float64
	}
	var hits []scored
	for _, sc := range ss {
		fl, err := s.load(sc)
		if err != nil {
			return nil, err
		}
		for _, f := range fl.Fragments {
			if f.Scope == "" {
				f.Scope = sc
			}
			var rel float64
			if len(terms) == 0 {
				rel = 1
			} else {
				for _, t := range terms {
					rel += float64(fragmentScore(f, t))
				}
				if rel <= 0 {
					continue
				}
			}
			hits = append(hits, scored{f: f, score: rel * InjectionScore(f, now)})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].f.Updated.After(hits[j].f.Updated)
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]Fragment, len(hits))
	for i := range hits {
		out[i] = hits[i].f
	}
	return out, nil
}

func fragmentScore(f Fragment, term string) int {
	score := 0
	if strings.Contains(strings.ToLower(f.Title), term) {
		score += 3
	}
	for _, tag := range f.Tags {
		if strings.Contains(tag, term) {
			score += 2
		}
	}
	if strings.Contains(strings.ToLower(f.Content), term) {
		score++
	}
	return score
}

// DefaultLimit and MaxLimit bound the model-facing search.
const (
	DefaultLimit = 10
	MaxLimit     = 50
)

// List returns the fragments in scope, most valuable first.
func (s *Store) List(scope Scope) ([]Fragment, error) { return s.Search(scope, "", DefaultLimit) }

// Access records that a fragment was read: it gains confidence, its read
// counter goes up, and its decay clock restarts. Reading is the strongest
// positive signal memory has, so it is the only path that both boosts and
// shields.
func (s *Store) Access(scope Scope, id string) (Fragment, error) {
	return s.evolve(scope, id, func(f *Fragment, now time.Time) {
		f.Confidence = clamp01(f.Confidence + BoostAccess)
		f.Accessed++
		f.LastAccessed = now
		f.DecayedAt = now
		f.Updated = now
	})
}

// Feedback records an explicit verdict on a fragment. useful=false loses
// confidence and counts as a failure; useful=true is worth less than a read
// (the model is guessing, not using) but still positive. An All scope is
// resolved against both files.
func (s *Store) Feedback(scope Scope, id string, useful bool) (Fragment, error) {
	if scope == All {
		var lastErr error
		for _, sc := range []Scope{Project, Global} {
			f, err := s.Feedback(sc, id, useful)
			if err == nil {
				return f, nil
			}
			lastErr = err
		}
		return Fragment{}, lastErr
	}
	return s.evolve(scope, id, func(f *Fragment, now time.Time) {
		if useful {
			f.Confidence = clamp01(f.Confidence + BoostAccess)
			f.Successes++
		} else {
			f.Confidence = clamp01(f.Confidence - PenaltyUseless)
			f.Failures++
		}
		f.LastAccessed = now
		f.DecayedAt = now
		f.Updated = now
	})
}

// Practice records that a fragment (typically a guide) was applied, and
// whether it worked. Guides move further than ordinary fragments: a procedure
// that keeps failing should lose ground faster than a fact.
//
// An All scope is resolved against both files: the first fragment with that id
// wins, which is unambiguous because ids are random.
func (s *Store) Practice(scope Scope, id string, success bool) (Fragment, error) {
	if scope == All {
		return s.practiceAny(id, success)
	}
	return s.evolve(scope, id, func(f *Fragment, now time.Time) {
		f.Uses++
		if success {
			f.Successes++
			f.Confidence = clamp01(f.Confidence + PracticeSuccess)
		} else {
			f.Failures++
			f.Confidence = clamp01(f.Confidence - PracticeFailure)
		}
		f.LastAccessed = now
		f.DecayedAt = now
		f.Updated = now
	})
}

// practiceAny applies Practice to whichever scope holds the id.
func (s *Store) practiceAny(id string, success bool) (Fragment, error) {
	var lastErr error
	for _, sc := range []Scope{Project, Global} {
		f, err := s.Practice(sc, id, success)
		if err == nil {
			return f, nil
		}
		lastErr = err
	}
	return Fragment{}, lastErr
}

// evolve applies fn to one fragment and persists the result.
func (s *Store) evolve(scope Scope, id string, fn func(*Fragment, time.Time)) (Fragment, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Fragment{}, fmt.Errorf("memory: id must not be empty")
	}
	now := time.Now().UTC()
	var out Fragment
	found := false
	err := s.mutate(scope, func(fl *file) error {
		for i := range fl.Fragments {
			if fl.Fragments[i].ID != id {
				continue
			}
			fn(&fl.Fragments[i], now)
			out = fl.Fragments[i]
			out.Scope = scope
			found = true
		}
		return nil
	})
	if err != nil {
		return Fragment{}, err
	}
	if !found {
		return Fragment{}, fmt.Errorf("memory: no fragment %q", id)
	}
	return out, nil
}

// Get finds one fragment by id.
func (s *Store) Get(scope Scope, id string) (Fragment, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Fragment{}, fmt.Errorf("memory: id must not be empty")
	}
	ss, err := scopes(scope)
	if err != nil {
		return Fragment{}, err
	}
	for _, sc := range ss {
		fl, err := s.load(sc)
		if err != nil {
			return Fragment{}, err
		}
		for _, f := range fl.Fragments {
			if f.ID == id {
				if f.Scope == "" {
					f.Scope = sc
				}
				return f, nil
			}
		}
	}
	return Fragment{}, fmt.Errorf("memory: no fragment %q", id)
}

// Delete removes a fragment and every relation that mentions it.
func (s *Store) Delete(scope Scope, id string) error {
	f, err := s.Get(scope, id)
	if err != nil {
		return err
	}
	fl, err := s.load(f.Scope)
	if err != nil {
		return err
	}
	out := fl.Fragments[:0]
	for _, x := range fl.Fragments {
		if x.ID != id {
			out = append(out, x)
		}
	}
	fl.Fragments = out
	rels := fl.Relations[:0]
	for _, r := range fl.Relations {
		if r.From != id && r.To != id {
			rels = append(rels, r)
		}
	}
	fl.Relations = rels
	return s.save(f.Scope, fl)
}

// Link records a relation between two fragments in the same scope.
func (s *Store) Link(scope Scope, from, kind, to string) error {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if !relationKinds[kind] {
		return fmt.Errorf("memory: invalid relation %q (want supports, contradicts, supersedes or related_to)", kind)
	}
	f, err := s.Get(scope, from)
	if err != nil {
		return fmt.Errorf("memory: link: source: %v", err)
	}
	if _, err := s.Get(scope, to); err != nil {
		return fmt.Errorf("memory: link: target: %v", err)
	}
	fl, err := s.load(f.Scope)
	if err != nil {
		return err
	}
	for _, r := range fl.Relations {
		if r.From == from && r.Kind == kind && r.To == to {
			return nil // idempotent
		}
	}
	fl.Relations = append(fl.Relations, Relation{From: from, Kind: kind, To: to})
	return s.save(f.Scope, fl)
}

// Relations returns every relation touching id.
func (s *Store) Relations(scope Scope, id string) ([]Relation, error) {
	f, err := s.Get(scope, id)
	if err != nil {
		return nil, err
	}
	fl, err := s.load(f.Scope)
	if err != nil {
		return nil, err
	}
	var out []Relation
	for _, r := range fl.Relations {
		if r.From == id || r.To == id {
			out = append(out, r)
		}
	}
	return out, nil
}

// FormatList renders one short line per fragment.
func FormatList(fs []Fragment) string {
	if len(fs) == 0 {
		return "(no memory fragments)"
	}
	var b strings.Builder
	for _, f := range fs {
		line := fmt.Sprintf("%s [%s] %s", f.ID, f.Type, f.Title)
		if f.Scope != "" {
			line += " (" + string(f.Scope) + ")"
		}
		if f.Uses > 0 {
			line += fmt.Sprintf(" uses=%d ok=%d fail=%d", f.Uses, f.Successes, f.Failures)
		}
		fmt.Fprintln(&b, line)
	}
	return b.String()
}

// FormatFull renders fragments with their content, for the model.
func FormatFull(fs []Fragment) string {
	if len(fs) == 0 {
		return "(no memory fragments)"
	}
	var b strings.Builder
	for _, f := range fs {
		fmt.Fprintf(&b, "%s [%s] %s", f.ID, f.Type, f.Title)
		if f.Scope != "" {
			fmt.Fprintf(&b, " (%s)", f.Scope)
		}
		fmt.Fprintf(&b, "\n%s\n", f.Content)
		if len(f.Tags) > 0 {
			fmt.Fprintf(&b, "tags: %s\n", strings.Join(f.Tags, ", "))
		}
		if f.Uses > 0 {
			fmt.Fprintf(&b, "uses=%d successes=%d failures=%d\n", f.Uses, f.Successes, f.Failures)
		}
	}
	return b.String()
}

// FormatRelations renders relations for the model.
func FormatRelations(rels []Relation) string {
	if len(rels) == 0 {
		return "(no relations)"
	}
	var b strings.Builder
	for _, r := range rels {
		fmt.Fprintf(&b, "%s --%s--> %s\n", r.From, r.Kind, r.To)
	}
	return b.String()
}

// Snippet shortens s to at most n runes, appending an ellipsis when cut.
func Snippet(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
