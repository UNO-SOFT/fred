// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package builtin

import (
	"context"
	"fmt"
	"strings"

	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// listSkillsTool lists the available markdown skills.
type listSkillsTool struct{ d *Deps }

func (t *listSkillsTool) Spec() provider.ToolSpec {
	return fileToolSpec("list_skills", "List the available markdown skills (by name).", nil, nil)
}

func (t *listSkillsTool) Gate() bool { return false }

func (t *listSkillsTool) Run(ctx context.Context, args string) (string, error) {
	if args != "" {
		if err := tools.ParseArgs(args, &struct{}{}); err != nil {
			return "", err
		}
	}
	list, err := t.d.Store.List(ctx)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "(no skills available)", nil
	}
	var b strings.Builder
	for _, s := range list {
		fmt.Fprintf(&b, "%s\n", s.Name)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// loadSkillTool loads a skill's markdown content by name.
type loadSkillTool struct{ d *Deps }

func (t *loadSkillTool) Spec() provider.ToolSpec {
	return fileToolSpec("load_skill", "Load a markdown skill by name and return its content as instructions.", map[string]objProp{
		"name": {Type: "string", Description: "Skill name (the .md file name without .md, or the subdirectory containing SKILL.md; see list_skills)"},
	}, []string{"name"})
}

func (t *loadSkillTool) Gate() bool { return false }

func (t *loadSkillTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Name string `json:"name"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Name == "" {
		return "", fmt.Errorf("load_skill: name is required")
	}
	body, err := t.d.Store.Load(ctx, a.Name)
	if err != nil {
		return "", err
	}
	return body, nil
}
