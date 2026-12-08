// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package memory

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// This file holds the arithmetic that makes memory evolve: how much confidence
// a fragment gains or loses, how it ages, how it ranks for injection, and how
// the injected block is fitted into a token budget. The constants are collected
// here so the model can be reasoned about (and tuned) in one place.
//
// They follow lemma's model, with three deliberate departures:
//
//   - decay is lazy and wall-clock based (lemma decays a flat amount per
//     process start, so a frequently restarted client forgets much faster);
//   - injection is recorded as an "impression", a discounted signal that is
//     distinct from a real read, so "seen but never used" fragments do age
//     instead of occupying the budget forever;
//   - the token estimate matches agent.estimateTokens, so the injected block is
//     counted the same way as the rest of the context.

const (
	// DefaultConfidence is the confidence of a freshly added fragment: we
	// start neutral and let use move it.
	DefaultConfidence = 0.5
	// ConfidenceFloor is the lowest confidence a migration or a decay sweep
	// restores an unconfident fragment to.
	ConfidenceFloor = 0.3

	// BoostAccess is the confidence gained by an explicit read.
	BoostAccess = 0.015
	// PenaltyUseless is the confidence lost on a negative feedback.
	PenaltyUseless = 0.02
	// PracticeSuccess and PracticeFailure move a guide's confidence by its
	// track record.
	PracticeSuccess = 0.02
	PracticeFailure = 0.03

	// ImpressionPenalty is the confidence lost per ten injections in which
	// the fragment was never read. It is deliberately an order of magnitude
	// below BoostAccess: being ignored is weak evidence, reading is strong.
	ImpressionPenalty = 0.002
	// ImpressionEvery is how many injections make up one penalty unit.
	ImpressionEvery = 10

	// DecayRate is the linear confidence lost per day of inactivity. A
	// fragment untouched for a year loses 0.73 of confidence.
	DecayRate = 0.002
	// RecencyDays is the horizon of the recency term of InjectionScore:
	// beyond it a fragment scores on confidence alone.
	RecencyDays = 180

	// RedundancyThreshold is the word overlap above which two fragments are
	// considered duplicates for injection (only the higher ranked survives).
	//
	// It is deliberately strict. lemma uses 0.6 on the whole fragment text,
	// which collapses any corpus that repeats a few domain words: measured
	// against itself, eight unrelated fred notes about different subsystems
	// came out as one fragment. At 0.9 only genuine near-duplicates (a
	// re-saved note with a couple of words added) are dropped.
	RedundancyThreshold = 0.9
)

// halfLives is the Ebbinghaus retention horizon per fragment type: the number
// of days after which an unaccessed fragment of that type retains half its
// confidence. Facts rot fastest, patterns last longest.
//
// The horizon is deliberately long compared with lemma's (whose warning
// half-life is 30 days, i.e. a warning is gone in three months). fred's memory
// is written by hand and by the model over months, and losing a warning that
// fast is worse than keeping a stale one: a fragment that is genuinely wrong
// should be corrected with memory_feedback or deleted, not eroded by time.
var halfLives = map[string]float64{
	"pattern": 720,
	"context": 540,
	"lesson":  360,
	"guide":   360,
	"fact":    240,
	"warning": 180,
}

// DecayModel selects how an unaccessed fragment loses confidence.
type DecayModel string

const (
	// DecayLinear loses DecayRate per day of inactivity, floored at zero.
	// It is the default: simple and predictable.
	DecayLinear DecayModel = "linear"
	// DecayEbbinghaus multiplies confidence by 0.5^(days/halfLife) using the
	// per-type half-life. It keeps young fragments and drops old ones.
	DecayEbbinghaus DecayModel = "ebbinghaus"
)

// halfLife reports the Ebbinghaus half-life of a fragment type, defaulting to
// the generic one.
func halfLife(typ string) float64 {
	if h, ok := halfLives[strings.ToLower(typ)]; ok && h > 0 {
		return h
	}
	return 360
}

// clamp01 keeps c inside [0, 1].
func clamp01(c float64) float64 {
	switch {
	case c <= 0:
		return 0
	case c >= 1:
		return 1
	default:
		return c
	}
}

// InjectionScore ranks a fragment for injection and listing: confidence
// dominates, recency breaks ties. It uses the creation age, not the last
// access: a fragment that is still relevant should not stay on top forever
// just because it keeps being read.
func InjectionScore(f Fragment, now time.Time) float64 {
	age := now.Sub(f.Created).Hours() / 24
	recency := math.Max(0, 1-age/RecencyDays)
	return clamp01(f.Confidence)*0.7 + recency*0.3
}

// Quality is a composite health score in [0, 1]: confidence, track record,
// how often it is consulted and how fresh it is, minus the negatives. It is
// advisory (a hint that a fragment should be refined), never a delete.
func Quality(f Fragment, now time.Time) float64 {
	feedback := f.Uses + f.Failures
	ratio := 0.0
	if feedback > 0 {
		ratio = float64(f.Successes) / float64(feedback)
	}
	age := daysBetween(f.Created, now)
	q := 0.40*clamp01(f.Confidence) +
		0.20*ratio +
		0.15*math.Min(float64(f.Uses)/10, 1) +
		0.15*math.Max(0, 1-age/RecencyDays)
	if f.Failures > 0 {
		q -= 0.35 * math.Min(float64(f.Failures)/4, 1)
	}
	return clamp01(q)
}

// maxTime returns the latest of the given instants, ignoring zero values.
func maxTime(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// daysBetween is the elapsed days from a to b, never negative.
func daysBetween(a, b time.Time) float64 {
	if b.Before(a) {
		return 0
	}
	return b.Sub(a).Hours() / 24
}

// Retention reports the fraction of confidence a fragment of this type keeps
// after d days without being accessed, under the given decay model.
func Retention(model DecayModel, typ string, d float64) float64 {
	if d <= 0 {
		return 1
	}
	switch model {
	case DecayEbbinghaus:
		return math.Pow(0.5, d/halfLife(typ))
	default:
		return math.Max(0, 1-DecayRate*d)
	}
}

// Decay applies the decay model to one fragment for the time since it was
// last touched (accessed, decayed or created, whichever is newest). It
// returns the new confidence and the instant it was decayed to, so repeated
// calls are idempotent and a fragment that was read in between is shielded.
func Decay(f Fragment, model DecayModel, now time.Time) (float64, time.Time) {
	// The decay clock restarts whenever the fragment is touched, so the
	// anchor is the later of the last access and the last decay. A fragment
	// touched in the future (a clock jump) is left alone.
	last := maxTime(f.LastAccessed, f.DecayedAt, f.Created)
	if now.Before(last) {
		return clamp01(f.Confidence), now
	}
	c := clamp01(f.Confidence) * Retention(model, f.Type, daysBetween(last, now))
	// Being injected and never read is weak evidence of staleness, so it
	// applies even to a fragment that was just consulted.
	if f.Impressions >= ImpressionEvery {
		c -= ImpressionPenalty * float64(f.Impressions/ImpressionEvery)
	}
	return clamp01(c), now
}

// ConfidenceBand renders a confidence as a word. The model never sees the
// float: a three-digit number invites false precision and burns tokens.
func ConfidenceBand(c float64) string {
	switch {
	case c >= 0.75:
		return "high"
	case c >= 0.4:
		return "medium"
	default:
		return "low"
	}
}

// AgeLabel renders an age compactly: "today", "3d" or "7mo".
func AgeLabel(created, now time.Time) string {
	d := int(daysBetween(created, now))
	switch {
	case d < 1:
		return "today"
	case d < 60:
		return fmt.Sprintf("%dd", d)
	default:
		return fmt.Sprintf("%dmo", d/30)
	}
}

// EstimateTokens approximates a text's size: one token per four ASCII
// characters, one per non-ASCII rune. It matches agent.estimateTokens so the
// injected block is budgeted the same way as the rest of the context.
func EstimateTokens(s string) int {
	n := 0
	for _, r := range s {
		if r < 0x80 {
			n++
		} else {
			n += 4
		}
	}
	return (n + 3) / 4
}

// Rank sorts fragments by InjectionScore, most confident and freshest first.
// The sort is stable, so equal scores keep their file order.
func Rank(fs []Fragment, now time.Time) []Fragment {
	out := append([]Fragment(nil), fs...)
	sort.SliceStable(out, func(i, j int) bool {
		return InjectionScore(out[i], now) > InjectionScore(out[j], now)
	})
	return out
}

// words splits s into the words the overlap test compares: lowercase, at
// least three runes, so articles and code noise do not match everything.
func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(strings.ToLower(s)) {
		if len([]rune(w)) > 2 {
			out[w] = true
		}
	}
	return out
}

// tokenOverlap is the fraction of the smaller word set that the other one
// also contains: 1.0 for identical texts, 0.0 for disjoint ones.
func tokenOverlap(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(b) < len(a) {
		small, large = b, a
	}
	shared := 0
	for w := range small {
		if large[w] {
			shared++
		}
	}
	return float64(shared) / float64(len(small))
}

// DropRedundant keeps the first fragment of every near-duplicate cluster, so
// a set of fragments that all say the same thing does not consume the whole
// injection budget. fs must already be in rank order.
func DropRedundant(fs []Fragment, threshold float64) []Fragment {
	type cached struct {
		f Fragment
		w map[string]bool
	}
	var kept []cached
	for _, f := range fs {
		w := words(f.Title + " " + f.Content)
		dup := false
		for _, k := range kept {
			if tokenOverlap(k.w, w) >= threshold {
				dup = true
				break
			}
		}
		if !dup {
			kept = append(kept, cached{f: f, w: w})
		}
	}
	out := make([]Fragment, 0, len(kept))
	for _, k := range kept {
		out = append(out, k.f)
	}
	return out
}
