// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package builtin implements fred's built-in tools: the file tools
// (read, write, edit, list, grep, glob), the bash tool, the web tools
// (web_search, http_fetch) and the skill tools (list_skills, load_skill).
//
// Every tool executes through the same sandboxed child (the sandbox
// Runner), so each call passes the Landlock entry point; the file tools are
// additionally contained by os.Root at the working directory.
package builtin

import (
	"context"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/memory"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/skills"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// Deps is the shared dependency set for the built-in tools.
type Deps struct {
	Res    *config.Resolved
	Runner *sandbox.Runner
	Store  *skills.Store
	// Session backs the todo_write/todo_read tools (nil disables them).
	Session *session.Session
	// Memory backs the memory_* tools (nil disables them).
	Memory *memory.Store
	// Inject configures the memory block the agent puts in its system
	// prompt (zero = the defaults).
	Inject memory.InjectConfig
}

// All returns fred's built-in tools.
func All(d *Deps) []tools.Tool {
	return []tools.Tool{
		&readTool{d: d},
		&writeTool{d: d},
		&editTool{d: d},
		&listTool{d: d},
		&grepTool{d: d},
		&globTool{d: d},
		&bashTool{d: d},
		&webSearchTool{d: d},
		&httpFetchTool{d: d},
		&listSkillsTool{d: d},
		&loadSkillTool{d: d},
		&todoWriteTool{d: d},
		&todoReadTool{d: d},
		&memorySaveTool{d: d},
		&memorySearchTool{d: d},
		&memoryReadTool{d: d},
		&memoryDeleteTool{d: d},
		&memoryLinkTool{d: d},
		&memoryPracticeTool{d: d},
		&memoryFeedbackTool{d: d},
	}
}

// fileOp runs one sandboxed rooted file operation with the working
// directory as the root and returns the child's output. Paths are relative
// to the working directory; the sandbox child rejects absolute paths and
// ".." traversal.
func (d *Deps) fileOp(ctx context.Context, write bool, op sandbox.FileOp) (string, error) {
	op.Root = d.Res.Cwd
	res, err := d.Runner.Execute(ctx, d.Runner.FilePolicy(write), sandbox.Action{Kind: "file", File: op})
	if err != nil {
		return "", err
	}
	return res.Output, nil
}
