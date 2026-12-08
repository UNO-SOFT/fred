// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package builtin

import (
	"context"
	"fmt"
	"strings"

	"github.com/UNO-SOFT/fred/internal/memory"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// parseScope maps a tool argument to a memory scope. Empty means "all" for
// lookups; writers require an explicit global or project scope.
func parseScope(s string) memory.Scope {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "all":
		return memory.All
	case "global":
		return memory.Global
	case "project":
		return memory.Project
	default:
		return memory.Scope(strings.ToLower(strings.TrimSpace(s)))
	}
}

// memorySaveTool stores one durable fragment (fact, pattern, lesson,
// warning, context or guide).
type memorySaveTool struct{ d *Deps }

func (t *memorySaveTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "memory_save",
		Description: "Save a durable memory fragment for future sessions. Use \"project\" for facts about this repository and \"global\" for general knowledge. Types: fact, pattern, lesson, warning, context, guide. Keep the title short and the content self-contained; do not save transient task state.",
		Parameters:  `{"type":"object","properties":{"scope":{"type":"string","enum":["global","project"],"description":"where to store it (default project)"},"type":{"type":"string","enum":["fact","pattern","lesson","warning","context","guide"],"description":"fragment type (default fact)"},"title":{"type":"string","description":"short one-line title"},"content":{"type":"string","description":"the durable knowledge, with concrete identifiers"},"tags":{"type":"array","items":{"type":"string"},"description":"optional search tags"}},"required":["title","content"]}`,
	}
}

func (t *memorySaveTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Memory == nil {
		return "", fmt.Errorf("memory_save: memory is not available")
	}
	var in struct {
		Scope   string   `json:"scope"`
		Type    string   `json:"type"`
		Title   string   `json:"title"`
		Content string   `json:"content"`
		Tags    []string `json:"tags"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	scope := parseScope(in.Scope)
	if scope == memory.All {
		scope = memory.Project
	}
	f, err := t.d.Memory.Add(scope, memory.Fragment{
		Type: in.Type, Title: in.Title, Content: in.Content, Tags: in.Tags,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("saved %s [%s] %s", f.ID, f.Type, f.Title), nil
}

// memorySearchTool finds fragments by text.
type memorySearchTool struct{ d *Deps }

func (t *memorySearchTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "memory_search",
		Description: "Search durable memory before starting a task, and to recall earlier lessons, warnings and guides. Matches title, content and tags across the project and global memory files.",
		Parameters:  `{"type":"object","properties":{"query":{"type":"string","description":"words to match (empty lists the newest fragments)"},"scope":{"type":"string","enum":["all","global","project"],"description":"default all"},"limit":{"type":"integer","description":"maximum results (default 10, max 50)"}}}`,
	}
}

func (t *memorySearchTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Memory == nil {
		return "", fmt.Errorf("memory_search: memory is not available")
	}
	var in struct {
		Query string `json:"query"`
		Scope string `json:"scope"`
		Limit int    `json:"limit"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	fs, err := t.d.Memory.Search(parseScope(in.Scope), in.Query, in.Limit)
	if err != nil {
		return "", err
	}
	// Reading a fragment is the strongest positive signal memory has, so a
	// result the model is handed counts as a use.
	for _, f := range fs {
		if f.Scope != "" {
			_, _ = t.d.Memory.Access(f.Scope, f.ID)
		}
	}
	return memory.FormatFull(fs), nil
}

// memoryReadTool returns one fragment and its relations.
type memoryReadTool struct{ d *Deps }

func (t *memoryReadTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "memory_read",
		Description: "Read one memory fragment by id, including its relations.",
		Parameters:  `{"type":"object","properties":{"id":{"type":"string"},"scope":{"type":"string","enum":["all","global","project"],"description":"default all"}},"required":["id"]}`,
	}
}

func (t *memoryReadTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Memory == nil {
		return "", fmt.Errorf("memory_read: memory is not available")
	}
	var in struct {
		ID    string `json:"id"`
		Scope string `json:"scope"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	scope := parseScope(in.Scope)
	f, err := t.d.Memory.Get(scope, in.ID)
	if err != nil {
		return "", err
	}
	if f.Scope != "" {
		_, _ = t.d.Memory.Access(f.Scope, in.ID)
	}
	rels, err := t.d.Memory.Relations(scope, in.ID)
	if err != nil {
		return "", err
	}
	return memory.FormatFull([]memory.Fragment{f}) + memory.FormatRelations(rels), nil
}

// memoryDeleteTool removes a fragment.
type memoryDeleteTool struct{ d *Deps }

func (t *memoryDeleteTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "memory_delete",
		Description: "Delete a memory fragment that is wrong, obsolete or superseded.",
		Parameters:  `{"type":"object","properties":{"id":{"type":"string"},"scope":{"type":"string","enum":["all","global","project"],"description":"default all"}},"required":["id"]}`,
	}
}

func (t *memoryDeleteTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Memory == nil {
		return "", fmt.Errorf("memory_delete: memory is not available")
	}
	var in struct {
		ID    string `json:"id"`
		Scope string `json:"scope"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	if err := t.d.Memory.Delete(parseScope(in.Scope), in.ID); err != nil {
		return "", err
	}
	return "deleted " + in.ID, nil
}

// memoryLinkTool relates two fragments.
type memoryLinkTool struct{ d *Deps }

func (t *memoryLinkTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "memory_link",
		Description: "Relate two memory fragments: supports, contradicts, supersedes or related_to.",
		Parameters:  `{"type":"object","properties":{"from":{"type":"string"},"relation":{"type":"string","enum":["supports","contradicts","supersedes","related_to"]},"to":{"type":"string"},"scope":{"type":"string","enum":["all","global","project"],"description":"default all"}},"required":["from","relation","to"]}`,
	}
}

func (t *memoryLinkTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Memory == nil {
		return "", fmt.Errorf("memory_link: memory is not available")
	}
	var in struct {
		From     string `json:"from"`
		Relation string `json:"relation"`
		To       string `json:"to"`
		Scope    string `json:"scope"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	if err := t.d.Memory.Link(parseScope(in.Scope), in.From, in.Relation, in.To); err != nil {
		return "", err
	}
	return fmt.Sprintf("linked %s --%s--> %s", in.From, in.Relation, in.To), nil
}

// memoryPracticeTool records that a guide was used.
type memoryPracticeTool struct{ d *Deps }

func (t *memoryPracticeTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "memory_practice",
		Description: "Record that a guide (or other fragment) was used after applying it, and whether it worked. This tracks its success rate.",
		Parameters:  `{"type":"object","properties":{"id":{"type":"string"},"success":{"type":"boolean"},"scope":{"type":"string","enum":["all","global","project"],"description":"default all"}},"required":["id"]}`,
	}
}

func (t *memoryPracticeTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Memory == nil {
		return "", fmt.Errorf("memory_practice: memory is not available")
	}
	var in struct {
		ID      string `json:"id"`
		Success bool   `json:"success"`
		Scope   string `json:"scope"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	f, err := t.d.Memory.Practice(parseScope(in.Scope), in.ID, in.Success)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("recorded use of %s (uses=%d successes=%d failures=%d)",
		f.ID, f.Uses, f.Successes, f.Failures), nil
}

// memoryFeedbackTool records an explicit verdict on a fragment: it was right
// or it was wrong. This is how a stale memory loses ground without anyone
// having to delete it.
type memoryFeedbackTool struct{ d *Deps }

func (t *memoryFeedbackTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "memory_feedback",
		Description: "Record a verdict on one memory fragment: useful=true when it turned out correct and helped, useful=false when it was wrong, stale or misleading. Negative feedback lowers its confidence so it stops being offered.",
		Parameters:  `{"type":"object","properties":{"id":{"type":"string"},"useful":{"type":"boolean"},"scope":{"type":"string","enum":["all","global","project"],"description":"default all"}},"required":["id","useful"]}`,
	}
}

func (t *memoryFeedbackTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Memory == nil {
		return "", fmt.Errorf("memory_feedback: memory is not available")
	}
	var in struct {
		ID     string `json:"id"`
		Useful bool   `json:"useful"`
		Scope  string `json:"scope"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	f, err := t.d.Memory.Feedback(parseScope(in.Scope), in.ID, in.Useful)
	if err != nil {
		return "", err
	}
	verdict := "useful"
	if !in.Useful {
		verdict = "not useful"
	}
	return fmt.Sprintf("%s %s: %s (confidence %.2f, %s)", f.ID, verdict, f.Title,
		f.Confidence, memory.ConfidenceBand(f.Confidence)), nil
}
