// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package builtin

import (
	"context"
	"fmt"
	"strings"

	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// todoWriteTool replaces the session's task checklist. The commander owns
// the list; this is how it writes and updates it.
type todoWriteTool struct{ d *Deps }

func (t *todoWriteTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "todo_write",
		Description: "Replace the task checklist for the current mission. Use it to plan a multi-step task and to mark steps as they start and finish. Status is \"pending\", \"in_progress\" or \"completed\" (default \"pending\").",
		Parameters:  `{"type":"object","properties":{"items":{"type":"array","items":{"type":"object","properties":{"text":{"type":"string"},"status":{"type":"string","enum":["pending","in_progress","completed"]}},"required":["text"]}}},"required":["items"]}`,
	}
}

func (t *todoWriteTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Session == nil {
		return "", fmt.Errorf("todo_write: no session")
	}
	var in struct {
		Items []struct {
			Text   string `json:"text"`
			Status string `json:"status"`
		} `json:"items"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	items := make([]session.TodoItem, 0, len(in.Items))
	for _, it := range in.Items {
		text := strings.TrimSpace(it.Text)
		if text == "" {
			return "", fmt.Errorf("todo_write: item text must not be empty")
		}
		status := strings.TrimSpace(it.Status)
		switch status {
		case "":
			status = "pending"
		case "pending", "in_progress", "completed":
		default:
			return "", fmt.Errorf("todo_write: invalid status %q (want pending, in_progress or completed)", status)
		}
		items = append(items, session.TodoItem{Text: text, Status: status})
	}
	if err := t.d.Session.SetTodo(items); err != nil {
		return "", err
	}
	return "checklist updated:\n" + session.FormatTodo(items), nil
}

// todoReadTool returns the current checklist.
type todoReadTool struct{ d *Deps }

func (t *todoReadTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "todo_read",
		Description: "Read the current task checklist.",
		Parameters:  `{"type":"object","properties":{}}`,
	}
}

func (t *todoReadTool) Run(ctx context.Context, args string) (string, error) {
	if t.d.Session == nil {
		return "", fmt.Errorf("todo_read: no session")
	}
	return session.FormatTodo(t.d.Session.Todo()), nil
}
