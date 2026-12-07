// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// taskOutputCap bounds the text a subagent can return to the commander, so
// one delegated step cannot flood the parent context.
const taskOutputCap = 64_000

// taskTool lets the commander (the main agent) delegate one self-contained
// part of a plan to a subagent: a planner, a worker or a reviewer. The
// subagent gets its own ephemeral session and the same tools, except task
// itself (no recursive delegation) and the todo tools (the checklist belongs
// to the commander).
type taskTool struct {
	prov provider.Provider
	reg  *tools.Registry
	res  *config.Resolved
}

// NewTaskTool builds the delegation tool over the provider, the current
// registry and the resolved config.
func NewTaskTool(prov provider.Provider, reg *tools.Registry, res *config.Resolved) tools.Tool {
	return &taskTool{prov: prov, reg: reg, res: res}
}

func (t *taskTool) Spec() provider.ToolSpec {
	return provider.ToolSpec{
		Name:        "task",
		Description: "Delegate one self-contained part of the plan to a subagent. subagent is \"planner\" (produce a detailed plan, no execution), \"worker\" (execute the assigned work with tools) or \"reviewer\" (inspect and report problems, no edits). The subagent does NOT see this conversation, so the prompt must be complete and self-contained.",
		Parameters:  `{"type":"object","properties":{"subagent":{"type":"string","enum":["planner","worker","reviewer"],"description":"role of the subagent (default worker)"},"description":{"type":"string","description":"short label for this delegation"},"prompt":{"type":"string","description":"complete, self-contained instructions for the subagent"}},"required":["prompt"]}`,
	}
}

func (t *taskTool) Run(ctx context.Context, args string) (string, error) {
	var in struct {
		Subagent    string `json:"subagent"`
		Description string `json:"description"`
		Prompt      string `json:"prompt"`
	}
	if err := tools.ParseArgs(args, &in); err != nil {
		return "", err
	}
	role := strings.ToLower(strings.TrimSpace(in.Subagent))
	if role == "" {
		role = "worker"
	}
	if _, ok := subagentPrompts[role]; !ok {
		return "", fmt.Errorf("task: unknown subagent %q (want planner, worker or reviewer)", in.Subagent)
	}
	job := strings.TrimSpace(in.Prompt)
	if job == "" {
		return "", fmt.Errorf("task: prompt must not be empty")
	}

	subReg := t.reg.Clone()
	subReg.Remove("task")
	subReg.Remove("todo_write")
	subReg.Remove("todo_read")

	se := session.NewEphemeral(t.res.Provider.Model)
	a := NewWithSystemPrompt(t.prov, subReg, se, t.res, subagentSystemPrompt(t.res, role))
	out, err := a.Run(ctx, job)
	if err != nil {
		return "", fmt.Errorf("task (%s): %v", role, err)
	}
	out = strings.TrimSpace(out)
	if len(out) > taskOutputCap {
		out = out[:taskOutputCap] + "\n[... subagent output truncated]"
	}
	desc := strings.TrimSpace(in.Description)
	if desc == "" {
		desc = role
	}
	return fmt.Sprintf("<subagent role=%q description=%q>\n%s\n</subagent>", role, desc, out), nil
}
