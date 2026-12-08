// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/memory"
)

// The system prompt carries the most valuable fragments, and nothing at all
// when the memory is empty or unavailable.
func TestSystemPromptWithMemory(t *testing.T) {
	res := testRes(t)
	base := SystemPrompt(res)

	// No store: exactly the plain prompt.
	if got := SystemPromptWithMemory(res, nil); got != base {
		t.Errorf("a nil store changed the prompt")
	}

	dir := t.TempDir()
	store := memory.NewStoreFiles(
		filepath.Join(dir, "global.json"),
		filepath.Join(dir, ".fred", "memory.json"),
	)
	// Empty memory: no block, no tokens spent.
	if got := SystemPromptWithMemory(res, store); got != base {
		t.Errorf("an empty memory changed the prompt")
	}

	if _, err := store.Add(memory.Project, memory.Fragment{
		Type: "warning", Title: "never rebase a shared branch",
		Content: "Rebasing main after other people pulled it forces everyone to reset.",
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	got := SystemPromptWithMemory(res, store)
	if !strings.HasPrefix(got, base) {
		t.Fatalf("the memory block is not appended to the base prompt")
	}
	block := strings.TrimPrefix(got, base)
	for _, want := range []string{"## Durable memory", "never rebase a shared branch", "confidence=", "age="} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
	// The model sees a band, not a float.
	if strings.Contains(block, "0.50") {
		t.Errorf("a raw confidence leaked into the prompt:\n%s", block)
	}
	// And it is small: the whole point is that it never crowds out real work.
	if n := estimateTokens(block); n > 400 {
		t.Errorf("the injected block is %d tokens", n)
	}
}
