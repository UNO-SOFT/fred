// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package agent

import (
	"fmt"
	"strings"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/memory"
)

// SystemPrompt builds fred's system message from the resolved config. It is
// regenerated for every request (never persisted in the session), so a
// changed working directory, tool set or locality is always reflected.
func SystemPrompt(res *config.Resolved) string {
	return systemPrompt(res, true)
}

// SystemPromptWithMemory is SystemPrompt plus the durable memory block. It is
// what the agent actually sends: the memory is regenerated per turn, so a
// fragment saved a moment ago is already in context, and nothing about it is
// ever written into the session.
//
// mem may be nil (memory disabled), in which case this is SystemPrompt.
func SystemPromptWithMemory(res *config.Resolved, mem *memory.Store) string {
	base := systemPrompt(res, true)
	if mem == nil {
		return base
	}
	block, _, err := mem.Inject(memory.InjectConfig{
		FullTokens:    res.Cfg.Memory.FullTokens,
		SummaryTokens: res.Cfg.Memory.SummaryTokens,
		GuideTokens:   res.Cfg.Memory.GuideTokens,
		FullCount:     res.Cfg.Memory.FullCount,
		SummaryCount:  res.Cfg.Memory.SummaryCount,
		GuideCount:    res.Cfg.Memory.GuideCount,
	})
	if err != nil || strings.TrimSpace(block) == "" {
		// A memory read failure must not break the turn: the model can
		// still call memory_search.
		return base
	}
	return base + block
}

// subagentSystemPrompt is the base prompt without the orchestration section
// (a subagent has neither the todo nor the task tool), plus its role.
func subagentSystemPrompt(res *config.Resolved, role string) string {
	return systemPrompt(res, false) + "\n\n" + subagentPrompts[role]
}

func systemPrompt(res *config.Resolved, orchestrate bool) string {
	var b strings.Builder
	b.WriteString("You are fred, a terminal coding agent.\n\n")

	b.WriteString("## Environment\n")
	fmt.Fprintf(&b, "- Working directory: %s\n", res.Cwd)
	if res.Worktree != nil {
		fmt.Fprintf(&b, "- This session runs in its own git worktree on branch %s. The main checkout is %s; do not merge or rebase it — leave that to the user.\n", res.Worktree.Branch, res.Worktree.Main)
	}
	b.WriteString("- File tool paths are RELATIVE to the working directory; absolute paths and \"..\" are rejected by the sandbox.\n")
	if res.ProviderLocal {
		b.WriteString("- The LLM endpoint is local: prompts and code do not leave this machine.\n")
	}

	b.WriteString("\n## Sandbox\n")
	b.WriteString("- Every tool call runs in a freshly spawned, Landlock-sandboxed child of the fred binary; the child is killed when the call ends.\n")
	b.WriteString("- bash: runs via sh -c in the sandbox. A non-zero exit is DATA, not a failure: the result starts with \"exit code: N\" followed by stdout and stderr sections. Exit 127 means the command was not found.\n")
	b.WriteString("- bash's write surface is the configured write roots only; /tmp is not writable unless configured.\n")

	b.WriteString("\n## Tool result conventions\n")
	b.WriteString("- <tool_call_error>...</tool_call_error>: the call failed or the tool is unknown. Fix the problem or choose another approach; do not retry the identical failing call.\n")

	b.WriteString("\n## Memory\n")
	b.WriteString("- Before a substantial task, use memory_search to recall relevant facts, lessons, warnings and guides. Search project memory for this repository and global memory for general knowledge.\n")
	b.WriteString("- After learning something durable, save it with memory_save: a short title and a self-contained content with concrete identifiers. Use \"project\" scope for facts about this repository and \"global\" for reusable knowledge. Do not save transient task state or secrets.\n")
	b.WriteString("- Use memory_link to relate fragments (supports, contradicts, supersedes, related_to) and memory_practice after applying a guide, reporting whether it worked.\n")
	b.WriteString("- Use memory_feedback when a fragment turns out to be wrong or stale: it lowers that fragment's confidence so it stops being offered.\n")

	b.WriteString("\n## Working style\n")
	b.WriteString("- Be concise. Do the work, then summarize what changed and how it was verified.\n")
	b.WriteString("- Inspect with read, list, grep and glob before writing.\n")

	if orchestrate {
		b.WriteString("\n## Orchestration\n")
		b.WriteString("- You own the mission: for a multi-step task, write the checklist first with todo_write, and update it (in_progress → completed) as steps advance. todo_read re-reads it.\n")
		b.WriteString("- Use the task tool to delegate self-contained work to a subagent. It is optional: small questions and single edits should be done directly.\n")
		b.WriteString("- task subagents: \"planner\" returns a detailed, ordered plan without executing it; \"worker\" executes one part of the plan with the tools and reports back; \"reviewer\" inspects work and reports problems without editing.\n")
		b.WriteString("- Give a subagent a complete, self-contained prompt: it does not see this conversation. Ask for concrete results (files, commands, verification), then integrate its answer.\n")
	}
	return b.String()
}

// Subagent role prompts are appended to the base system prompt for a task
// tool invocation. They are deliberately narrow: a subagent owns one part of
// the plan and reports back to the commander.
var subagentPrompts = map[string]string{
	"planner": `## Subagent role: planner
You are the planner. Produce a detailed, ordered plan for the assigned goal:
concrete steps, the files/tools each step needs, and how to verify the result.
Do not implement anything and do not modify files. Reply with the plan only.`,
	"worker": `## Subagent role: worker
You are a worker executing one assigned part of a larger plan. Do the work with
the tools, stay within the assigned scope, and verify what you changed. Reply
with a concise report: what you changed, what you checked, and any blockers.`,
	"reviewer": `## Subagent role: reviewer
You are a reviewer. Inspect the assigned work and report correctness problems,
risks and missing verification. Do not edit files unless the prompt explicitly
asks you to fix something. Reply with findings, most important first.`,
}
