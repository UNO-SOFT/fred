// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package router

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/provider"
)

// fakeCompleter returns a fixed reply and records the request.
type fakeCompleter struct {
	reply string
	err   error
	last  provider.Request
	calls int
}

func (f *fakeCompleter) Complete(ctx context.Context, sessionID string, req provider.Request) (provider.Response, error) {
	f.calls++
	f.last = req
	if f.err != nil {
		return provider.Response{}, f.err
	}
	return provider.Response{Content: f.reply}, nil
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
		want  int
		ok    bool
	}{
		{"bare", "3", 3, true},
		{"with slash", "4/5", 4, true},
		{"labelled", "Difficulty: 2\n", 2, true},
		{"sentence", "This is a 5, very hard.", 5, true},
		{"out of range", "9", 0, false},
		{"empty", "", 0, false},
		{"words", "hard", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseScore(tc.reply)
			if ok != tc.ok || got != tc.want {
				t.Errorf("parseScore(%q) = %d, %v; want %d, %v", tc.reply, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestRouter_Classify(t *testing.T) {
	f := &fakeCompleter{reply: "2"}
	r := New(f, "small-model")
	score, err := r.Classify(context.Background(), "fix a typo")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if score != 2 {
		t.Errorf("score = %d, want 2", score)
	}
	if f.last.Model != "small-model" {
		t.Errorf("model = %q, want small-model", f.last.Model)
	}
	if f.last.MaxTokens > 64 {
		t.Errorf("MaxTokens = %d, want a small cap", f.last.MaxTokens)
	}
	if !strings.Contains(f.last.Messages[0].Content, "fix a typo") {
		t.Error("request does not contain the task text")
	}
	if !strings.Contains(f.last.Messages[0].Content, "1 = trivial") {
		t.Error("request does not contain the rubric")
	}
}

func TestRouter_EmptyInput(t *testing.T) {
	f := &fakeCompleter{reply: "5"}
	score, err := New(f, "m").Classify(context.Background(), "   ")
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if score != 1 {
		t.Errorf("score = %d, want 1 for an empty task", score)
	}
	if f.calls != 0 {
		t.Error("empty input should not call the provider")
	}
}

func TestRouter_CapsInput(t *testing.T) {
	f := &fakeCompleter{reply: "3"}
	if _, err := New(f, "m").Classify(context.Background(), strings.Repeat("x", inputCap+100)); err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if n := len([]rune(f.last.Messages[0].Content)); n > inputCap+len(classifyPrompt)+1 {
		t.Errorf("request is %d runes; input was not capped", n)
	}
}

func TestRouter_Errors(t *testing.T) {
	if _, err := New(&fakeCompleter{err: errors.New("boom")}, "m").Classify(context.Background(), "x"); err == nil {
		t.Error("provider error was swallowed")
	}
	if _, err := New(&fakeCompleter{reply: "none"}, "m").Classify(context.Background(), "x"); err == nil {
		t.Error("unparseable reply was accepted")
	}
}
