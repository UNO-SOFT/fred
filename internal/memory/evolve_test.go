// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package memory

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var epoch = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func frag(daysOld float64, conf float64, typ, title string) Fragment {
	return Fragment{
		ID:         title,
		Type:       typ,
		Title:      title,
		Content:    title + " body text",
		Created:    epoch.Add(-time.Duration(daysOld*24) * time.Hour),
		Updated:    epoch,
		Confidence: conf,
	}
}

// InjectionScore is dominated by confidence, with recency as the tie-break,
// and a fragment older than the horizon scores on confidence alone.
func TestInjectionScore(t *testing.T) {
	fresh := frag(1, 0.9, "fact", "fresh")
	old := frag(400, 0.9, "fact", "old")
	if InjectionScore(fresh, epoch) <= InjectionScore(old, epoch) {
		t.Error("a fresh fragment should outrank an old one of equal confidence")
	}
	if got := InjectionScore(frag(400, 0.5, "fact", "x"), epoch); got != 0.35 {
		t.Errorf("score beyond the horizon = %v, want 0.35 (confidence only)", got)
	}
	if got := InjectionScore(frag(0, 1, "fact", "x"), epoch); got != 1 {
		t.Errorf("score of a fresh, certain fragment = %v, want 1", got)
	}
}

// Reading raises confidence and never past 1; negative feedback lowers it and
// never below 0.
func TestAccessAndFeedbackMoveConfidence(t *testing.T) {
	s := testStore(t)
	f := add(t, s, Project, "fact", "A", "alpha")
	if f.Confidence != DefaultConfidence {
		t.Fatalf("new confidence = %v, want %v", f.Confidence, DefaultConfidence)
	}
	for range 100 {
		got, err := s.Access(Project, f.ID)
		if err != nil {
			t.Fatalf("Access: %v", err)
		}
		f = got
	}
	if f.Confidence != 1 {
		t.Errorf("confidence after 100 reads = %v, want 1", f.Confidence)
	}
	if f.Accessed != 100 {
		t.Errorf("accessed = %d, want 100", f.Accessed)
	}
	for range 200 {
		f, _ = s.Feedback(Project, f.ID, false)
	}
	if f.Confidence != 0 {
		t.Errorf("confidence after 200 negative feedbacks = %v, want 0", f.Confidence)
	}
	if f.Failures != 200 {
		t.Errorf("failures = %d, want 200", f.Failures)
	}
}

// Practice moves a guide further than a read, in both directions.
func TestPracticeMovesGuides(t *testing.T) {
	s := testStore(t)
	g := add(t, s, Global, "guide", "Deploy", "1. test\n2. ship")
	up, err := s.Practice(Global, g.ID, true)
	if err != nil {
		t.Fatalf("Practice: %v", err)
	}
	if math.Abs(up.Confidence-(DefaultConfidence+PracticeSuccess)) > 1e-9 || up.Uses != 1 || up.Successes != 1 {
		t.Errorf("after a success: %+v", up)
	}
	down, _ := s.Practice(Global, g.ID, false)
	if down.Failures != 1 || down.Confidence >= up.Confidence {
		t.Errorf("after a failure: %+v", down)
	}
}

// Decay is lazy and wall-clock based: the same fragment decays the same amount
// whether it is inspected once or a thousand times, and a fragment read in
// between is shielded.
func TestDecayIsTimeBasedAndIdempotent(t *testing.T) {
	s := testStore(t)
	f := add(t, s, Project, "fact", "A", "alpha")

	// Reading is the only thing that moves a fresh fragment, and it moves it
	// by exactly the read boost.
	before, _ := s.Get(Project, f.ID)
	reads := 5
	for range reads {
		if _, err := s.Access(Project, f.ID); err != nil {
			t.Fatalf("Access: %v", err)
		}
	}
	after, _ := s.Get(Project, f.ID)
	if got, want := after.Confidence, before.Confidence+float64(reads)*BoostAccess; math.Abs(got-want) > 1e-9 {
		t.Errorf("confidence after %d reads = %v, want %v (boost only)", reads, got, want)
	}

	// A year of inactivity roughly halves a fact (half-life 240 days).
	aged, at := Decay(frag(0, 1, "fact", "x"), DecayEbbinghaus, epoch.Add(240*24*time.Hour))
	if math.Abs(aged-0.5) > 1e-9 {
		t.Errorf("a fact one half-life old retained %v, want about 0.5", aged)
	}
	if !at.Equal(epoch.Add(240 * 24 * time.Hour)) {
		t.Errorf("Decay returned %v, want the decay instant", at)
	}

	// The linear model is proportional to whole days of inactivity, not to
	// the number of reads: a day apart loses exactly one day of decay.
	one := frag(0, 0.8, "fact", "x")
	c1, t1 := Decay(one, DecayLinear, epoch.Add(25*time.Hour))
	c2, _ := Decay(one, DecayLinear, epoch.Add(49*time.Hour))
	if want := 0.8 * (1 - DecayRate); math.Abs(c1-want) > 1e-4 {
		t.Errorf("one day of linear decay = %v, want %v", c1, want)
	}
	if d := math.Abs(c1 - c2); math.Abs(d-0.8*DecayRate) > 1e-6 {
		t.Errorf("a second day lost %v, want %v", d, 0.8*DecayRate)
	}
	if !t1.Equal(epoch.Add(25 * time.Hour)) {
		t.Errorf("DecayedAt = %v, want the decay instant", t1)
	}
	// A clock that jumped backwards must not drain anything.
	if c, _ := Decay(one, DecayLinear, epoch.Add(-time.Hour)); c != 0.8 {
		t.Errorf("a backwards clock changed confidence to %v", c)
	}
}

// A fragment that keeps being injected but never read slowly loses ground,
// while one that is read keeps it.
func TestImpressionsAgeAnUnusedFragment(t *testing.T) {
	used := frag(0, 0.6, "fact", "used")
	used.Impressions = 30
	used.Accessed = 5
	ignored := frag(0, 0.6, "fact", "ignored")
	ignored.Impressions = 300 // ten times more, never read once
	never := frag(0, 0.6, "fact", "never")

	a, _ := Decay(used, DecayLinear, epoch)
	b, _ := Decay(ignored, DecayLinear, epoch)
	c, _ := Decay(never, DecayLinear, epoch)
	if !(a < c && b < a) {
		t.Errorf("impressions should order confidence: %v (30) vs %v (300) vs %v (0)", a, b, c)
	}
	if want := 0.6 - ImpressionPenalty*3; math.Abs(a-want) > 1e-9 {
		t.Errorf("confidence with 30 impressions = %v, want %v", a, want)
	}
}

// Confidence is shown to the model as a band, never as a float.
func TestBandsAndLabels(t *testing.T) {
	for _, tc := range []struct {
		c    float64
		want string
	}{
		{1, "high"}, {0.8, "high"}, {0.74, "medium"}, {0.4, "medium"}, {0.39, "low"}, {0, "low"},
	} {
		if got := ConfidenceBand(tc.c); got != tc.want {
			t.Errorf("ConfidenceBand(%v) = %q, want %q", tc.c, got, tc.want)
		}
	}
	if got := AgeLabel(epoch, epoch); got != "today" {
		t.Errorf("AgeLabel = %q, want today", got)
	}
	if got := AgeLabel(epoch.Add(-72*time.Hour), epoch); got != "3d" {
		t.Errorf("AgeLabel = %q, want 3d", got)
	}
	if got := AgeLabel(epoch.Add(-200*24*time.Hour), epoch); got != "6mo" {
		t.Errorf("AgeLabel = %q, want 6mo", got)
	}
}

// Near-duplicates collapse to the highest ranked one, so a cluster cannot eat
// the injection budget.
func TestDropRedundant(t *testing.T) {
	a := Fragment{Title: "retry policy", Content: "use exponential backoff with jitter on transient errors"}
	b := Fragment{Title: "retry policy", Content: "use exponential backoff with jitter on transient errors please"}
	c := Fragment{Title: "sqlite locking", Content: "hold the writer lock for the whole transaction"}
	d := Fragment{Title: "landlock note", Content: "the sandbox grants write access per directory root"}
	got := DropRedundant(Rank([]Fragment{a, b, c, d}, epoch), RedundancyThreshold)
	if len(got) != 3 {
		t.Fatalf("DropRedundant kept %d fragments, want 3: %+v", len(got), got)
	}
	if got[0].Title != "retry policy" || got[1].Title != "sqlite locking" || got[2].Title != "landlock note" {
		t.Errorf("kept %+v", got)
	}
	// Unrelated notes must survive: a strict threshold is the point.
	many := []Fragment{}
	for i, topic := range []string{"landlock", "sqlite", "worktree", "readline", "sandbox", "router"} {
		many = append(many, Fragment{Title: topic, Content: fmt.Sprintf("the %s subsystem and how it behaves", topic)})
		_ = i
	}
	if n := len(DropRedundant(many, RedundancyThreshold)); n != len(many) {
		t.Errorf("unrelated notes collapsed to %d of %d", n, len(many))
	}
}

// Inject renders the three layers inside their budgets and returns the ids it
// showed, so they can be recorded as impressions.
func TestInject(t *testing.T) {
	s := testStore(t)
	// Forty unrelated facts. The bodies are deliberately dissimilar: the
	// redundancy filter must not collapse them into one.
	topics := []string{
		"landlock", "sqlite", "worktree", "readline", "sandbox", "router",
		"tui", "provider", "session", "memory", "skills", "toml",
		"gitignore", "chmod", "symlink", "pipe", "signal", "cgo",
		"generic", "closure", "interface", "channel", "mutex", "atomic",
		"timeout", "retry", "cache", "index", "parser", "lexer",
		"ast", "visitor", "embed", "reflect", "unsafe", "pointer",
		"slice", "mapkey", "struct", "pointer",
	}
	for i, topic := range topics {
		title := fmt.Sprintf("%s note %02d", topic, i)
		content := fmt.Sprintf("the %s subsystem behaves differently under %s and %s", topic, topic, topic)
		if _, err := s.Add(Project, Fragment{Type: "fact", Title: title, Content: content}); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	g, err := s.Add(Project, Fragment{Type: "guide", Title: "release checklist", Content: "tag, build, publish"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := s.Practice(Project, g.ID, true); err != nil {
		t.Fatalf("Practice: %v", err)
	}

	block, ids, err := s.Inject(InjectDefaults())
	if err != nil {
		t.Fatalf("Inject: %v", err)
	}
	if block == "" {
		t.Fatal("Inject returned an empty block")
	}
	for _, want := range []string{"## Durable memory", "<memory id=", "### Index", "### Guides", "used 1x"} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "0.50") || strings.Contains(block, "confidence=\"0.") {
		t.Error("a raw confidence float leaked into the block")
	}
	// The layer budgets bound the payload; the section headers and the
	// closing hint add a few dozen tokens on top.
	if n := EstimateTokens(block); n > InjectDefaults().Total()+80 {
		t.Errorf("block is ~%d tokens, want at most %d", n, InjectDefaults().Total())
	}
	if !strings.Contains(block, "### Index") {
		t.Errorf("no index layer although 40 fragments were stored:\n%s", block)
	}
	if len(ids) == 0 {
		t.Error("Inject returned no ids")
	}
	for _, id := range ids {
		if _, err := s.Get(All, id); err != nil {
			t.Errorf("injected id %q does not resolve: %v", id, err)
		}
	}
}

// An empty memory costs no prompt tokens.
func TestInjectEmpty(t *testing.T) {
	s := testStore(t)
	block, ids, err := s.Inject(InjectDefaults())
	if err != nil {
		t.Fatalf("Inject: %v", err)
	}
	if block != "" || ids != nil {
		t.Errorf("empty store produced %q / %v", block, ids)
	}
}

// A tiny budget still yields something rather than nothing: the first entry
// that fits wins.
func TestInjectTinyBudget(t *testing.T) {
	s := testStore(t)
	if _, err := s.Add(Project, Fragment{Type: "fact", Title: "A", Content: "short"}); err != nil {
		t.Fatal(err)
	}
	block, _, err := s.Inject(InjectConfig{FullTokens: 200, SummaryTokens: 0, GuideTokens: 0,
		FullCount: 1, SummaryCount: 1, GuideCount: 1})
	if err != nil {
		t.Fatalf("Inject: %v", err)
	}
	if !strings.Contains(block, "<memory id=") {
		t.Errorf("a 200 token budget produced no full entry:\n%s", block)
	}
	if strings.Contains(block, "### Index") {
		t.Errorf("a zero summary budget still printed the index:\n%s", block)
	}
}

// A memory file written before confidence existed still loads: the new fields
// are optional and default sanely.
func TestLegacyFileLoads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.json")
	legacy := `{"fragments":[{"created":"2026-01-01T00:00:00Z","updated":"2026-01-01T00:00:00Z","id":"abcd1234","type":"fact","title":"old","content":"written before confidence"}],"relations":[]}` + "\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewStoreFiles(path, filepath.Join(dir, "project", ".fred", "memory.json"))
	// The legacy fragment is from two years ago, so a year of decay is the
	// most it can have lost; what must not happen is a collapse to zero.
	got, err := s.Get(All, "abcd1234")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Confidence <= 0 || got.Confidence > DefaultConfidence {
		t.Errorf("legacy confidence = %v, want (0, %v]", got.Confidence, DefaultConfidence)
	}
	block, _, err := s.Inject(InjectDefaults())
	if err != nil || !strings.Contains(block, "written before confidence") {
		t.Errorf("legacy fragment was not injected: %q %v", block, err)
	}
}

// With CountImpressions set, injection records that the fragments were shown,
// which is what lets Decay age a fragment that is never read.
func TestInjectCountsImpressions(t *testing.T) {
	s := testStore(t)
	if _, err := s.Add(Project, Fragment{Type: "fact", Title: "shown", Content: "a fragment that will be injected"}); err != nil {
		t.Fatal(err)
	}
	cfg := InjectDefaults()
	cfg.CountImpressions = true
	for range 3 {
		if _, _, err := s.Inject(cfg); err != nil {
			t.Fatalf("Inject: %v", err)
		}
	}
	fs, err := s.List(Project)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(fs) != 1 || fs[0].Impressions != 3 {
		t.Errorf("impressions = %+v, want one fragment with 3", fs)
	}
}

// Without it, injection writes nothing.
func TestInjectDoesNotWriteByDefault(t *testing.T) {
	s := testStore(t)
	if _, err := s.Add(Project, Fragment{Type: "fact", Title: "shown", Content: "a fragment that will be injected"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Inject(InjectDefaults()); err != nil {
		t.Fatalf("Inject: %v", err)
	}
	fs, _ := s.List(Project)
	if len(fs) != 1 || fs[0].Impressions != 0 {
		t.Errorf("injection wrote to the corpus: %+v", fs)
	}
}
