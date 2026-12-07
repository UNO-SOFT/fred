// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package router decides how hard a request is, using a small model. The
// agent uses the score to pick between the cheap model and the configured
// one (the autorouter).
package router

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/UNO-SOFT/fred/internal/provider"
)

// Completer is the subset of provider.Provider the router needs. It is an
// interface so tests can stub the ranking call.
type Completer interface {
	Complete(ctx context.Context, sessionID string, req provider.Request) (provider.Response, error)
}

// Router ranks requests with a small model.
type Router struct {
	prov  Completer
	model string
}

// New builds a router that asks model (on prov) for a difficulty score.
func New(prov Completer, model string) *Router {
	return &Router{prov: prov, model: model}
}

// Model reports the ranking model.
func (r *Router) Model() string { return r.model }

// classifyPrompt asks for exactly one digit. It is intentionally terse: the
// whole point of the autorouter is a cheap extra call.
const classifyPrompt = `You classify how hard a coding task is for an AI coding agent.
Reply with exactly one digit and nothing else:
1 = trivial: a question, a greeting, a one-line edit
2 = simple: one file, a clear small change
3 = moderate: a few files, tests included
4 = complex: several files, design or debugging across layers
5 = very hard: deep debugging, architecture, or a large refactor

Task:
`

// inputCap bounds the request text sent to the ranker (in runes), so a huge
// prompt does not make the cheap classification call expensive.
const inputCap = 8000

// Classify returns the difficulty of input on a 1..5 scale.
func (r *Router) Classify(ctx context.Context, input string) (int, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return 1, nil
	}
	if runes := []rune(s); len(runes) > inputCap {
		s = string(runes[:inputCap])
	}
	resp, err := r.prov.Complete(ctx, "", provider.Request{
		Model:     r.model,
		Messages:  []provider.Message{{Role: provider.RoleUser, Content: classifyPrompt + s}},
		MaxTokens: 4,
	})
	if err != nil {
		return 0, fmt.Errorf("router: %v", err)
	}
	score, ok := parseScore(resp.Content)
	if !ok {
		return 0, fmt.Errorf("router: cannot read a difficulty from %q", strings.TrimSpace(resp.Content))
	}
	return score, nil
}

// parseScore extracts a single 1..5 digit from a model reply. The prompt
// asks for a bare digit, but models sometimes answer "3/5" or "Difficulty:
// 2", so the first standalone digit wins.
func parseScore(s string) (int, bool) {
	fields := strings.Fields(s)
	for _, f := range fields {
		f = strings.TrimFunc(f, func(r rune) bool {
			return !unicode.IsDigit(r)
		})
		if len(f) == 1 && f[0] >= '1' && f[0] <= '5' {
			return int(f[0] - '0'), true
		}
	}
	for _, r := range s {
		if r >= '1' && r <= '5' {
			return int(r - '0'), true
		}
	}
	return 0, false
}
