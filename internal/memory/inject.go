// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package memory

import (
	"fmt"
	"strings"
	"time"
)

// InjectConfig bounds the injected memory block. Zero fields take the
// defaults; a negative field disables that layer entirely.
type InjectConfig struct {
	// FullTokens, SummaryTokens and GuideTokens are per-layer token budgets.
	FullTokens    int
	SummaryTokens int
	GuideTokens   int
	// FullCount, SummaryCount and GuideCount cap how many entries each layer
	// may hold, independently of the token budget.
	FullCount    int
	SummaryCount int
	GuideCount   int
	// MaxLearnings caps how many tags a guide line shows.
	MaxLearnings int
	// CountImpressions records that the fragments shown were offered to the
	// model. It is off by default: the caller would have to rewrite the whole
	// corpus once per turn, and being shown is weak evidence anyway. Set it
	// when the injection happens at a bounded rate (a session start, say)
	// rather than on every request.
	CountImpressions bool
}

// InjectDefaults returns the budgets fred injects with: about 1400 tokens in
// total, which is a rounding error against a coding-agent context window and
// small enough that the block never pushes real work out.
func InjectDefaults() InjectConfig {
	return InjectConfig{
		FullTokens: 800, SummaryTokens: 300, GuideTokens: 300,
		FullCount: 8, SummaryCount: 20, GuideCount: 6,
		MaxLearnings: 2,
	}
}

// fill applies the defaults to the unset fields.
func (c InjectConfig) fill() InjectConfig {
	d := InjectDefaults()
	if c.FullTokens == 0 {
		c.FullTokens = d.FullTokens
	}
	if c.SummaryTokens == 0 {
		c.SummaryTokens = d.SummaryTokens
	}
	if c.GuideTokens == 0 {
		c.GuideTokens = d.GuideTokens
	}
	if c.FullCount == 0 {
		c.FullCount = d.FullCount
	}
	if c.SummaryCount == 0 {
		c.SummaryCount = d.SummaryCount
	}
	if c.GuideCount == 0 {
		c.GuideCount = d.GuideCount
	}
	if c.MaxLearnings == 0 {
		c.MaxLearnings = d.MaxLearnings
	}
	return c
}

// Total reports the budget of the whole block, for callers that want to
// reserve space.
func (c InjectConfig) Total() int {
	return c.FullTokens + c.SummaryTokens + c.GuideTokens
}

// Inject renders the memory block that goes into the system prompt: the most
// valuable fragments in full, an index of the next tier, and the guides that
// have earned their place. It returns "" when there is nothing worth saying,
// so an empty memory costs no tokens.
//
// Fragments are aged to now first (Decay), then ranked by InjectionScore,
// then thinned by DropRedundant so a cluster of near-duplicates cannot eat
// the budget. Each layer fills greedily and stops before an entry that does
// not fit: an entry is never truncated mid-way.
func (s *Store) Inject(cfg InjectConfig) (string, []string, error) {
	cfg = cfg.fill()
	now := time.Now().UTC()
	// Impression charges a little staleness to fragments that are shown but
	// never read (see Decay), which is how "seen and ignored" knowledge stops
	// crowding out the rest. It is opt-in: it rewrites the corpus.
	impressions := func(ids []string) {
		if !cfg.CountImpressions {
			return
		}
		for _, id := range ids {
			_ = s.update(All, id, func(f *Fragment) { f.Impressions++ })
		}
	}

	// The candidate pool is wider than the model-facing search cap: the
	// index layer exists precisely to point at fragments the full layer did
	// not fit.
	all, err := s.search(All, "", 200)
	if err != nil {
		return "", nil, err
	}
	ranked := DropRedundant(Rank(all, now), RedundancyThreshold)

	var full []string
	var fullIDs []string
	budget := cfg.FullTokens
	for _, f := range ranked {
		if len(full) >= cfg.FullCount || budget <= 0 {
			break
		}
		entry := formatMemory(f, now)
		n := EstimateTokens(entry)
		if n > budget {
			break
		}
		budget -= n
		full = append(full, entry)
		fullIDs = append(fullIDs, f.ID)
	}
	// The index covers what the full layer did not show.
	rest := ranked[len(full):]
	if len(rest) > cfg.SummaryCount {
		rest = rest[:cfg.SummaryCount]
	}
	budget = cfg.SummaryTokens
	var summary []string
	var summaryIDs []string
	for _, f := range rest {
		line := formatIndex(f)
		n := EstimateTokens(line) + 1
		if n > budget {
			break
		}
		budget -= n
		summary = append(summary, line)
		summaryIDs = append(summaryIDs, f.ID)
	}

	guides := make([]Fragment, 0, len(ranked))
	for _, f := range ranked {
		if f.Type == "guide" {
			guides = append(guides, f)
		}
	}
	guideText, guideIDs := formatGuides(guides, cfg, now, cfg.GuideTokens)

	var b strings.Builder
	if len(full) == 0 && len(summary) == 0 && guideText == "" {
		return "", nil, nil
	}
	b.WriteString("\n## Durable memory\n")
	b.WriteString("- These fragments are yours from earlier sessions. Trust them, but verify anything that touches the current code.\n")
	if len(full) > 0 {
		fmt.Fprintf(&b, "\n### Full\n%s\n", strings.Join(full, "\n"))
	}
	if len(summary) > 0 {
		b.WriteString("\n### Index (memory_read for the full text)\n")
		for _, line := range summary {
			fmt.Fprintf(&b, "- %s\n", line)
		}
	}
	if guideText != "" {
		b.WriteString("\n### Guides (memory_practice after using one)\n")
		b.WriteString(guideText)
	}
	b.WriteString("\n- memory_search finds more; memory_save adds new knowledge.\n")

	ids := append(append([]string(nil), fullIDs...), summaryIDs...)
	ids = append(ids, guideIDs...)
	impressions(ids)
	return b.String(), ids, nil
}

// formatMemory renders one fragment in full, XML-tagged so the model can
// point at it. Confidence and age are banded words, not floats: a three-digit
// number invites false precision.
func formatMemory(f Fragment, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<memory id=%q scope=%s type=%s confidence=%s age=%s>\n%s\n%s\n</memory>\n",
		f.ID, string(f.Scope), f.Type, ConfidenceBand(f.Confidence), AgeLabel(f.Created, now), f.Title, f.Content)
	return strings.TrimRight(b.String(), "\n")
}

// formatIndex renders the one-line form of a fragment.
func formatIndex(f Fragment) string {
	return fmt.Sprintf("%s [%s/%s] %s (%s)", f.ID, f.Scope, f.Type, f.Title, ConfidenceBand(f.Confidence))
}

// formatGuides renders the guide layer within a token budget. It returns the
// text and the ids it showed (so they can be recorded as impressions).
func formatGuides(guides []Fragment, cfg InjectConfig, now time.Time, budget int) (string, []string) {
	if budget <= 0 || len(guides) == 0 {
		return "", nil
	}
	var lines []string
	var ids []string
	used := 0
	for _, g := range guides {
		if len(lines) >= cfg.GuideCount {
			break
		}
		line := formatGuide(g, cfg.MaxLearnings)
		n := EstimateTokens(line) + 1
		if used+n > budget {
			break
		}
		used += n
		lines = append(lines, line)
		ids = append(ids, g.ID)
	}
	return strings.Join(lines, "\n"), ids
}

// formatGuide renders one guide with its track record. A guide with no uses
// is shown without a record rather than with a misleading 0/0.
func formatGuide(g Fragment, maxLearnings int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s [%s]", g.ID, g.Title)
	if g.Uses > 0 {
		fmt.Fprintf(&b, " (used %dx, %d worked, %d failed, %s)",
			g.Uses, g.Successes, g.Failures, ConfidenceBand(g.Confidence))
	}
	if len(g.Tags) > 0 {
		tags := g.Tags
		if len(tags) > maxLearnings {
			tags = tags[:maxLearnings]
		}
		fmt.Fprintf(&b, " tags: %s", strings.Join(tags, ", "))
	}
	return b.String()
}
