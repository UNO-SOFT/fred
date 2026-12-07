// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package builtin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// bashTool runs a command inside the sandbox.
type bashTool struct{ d *Deps }

func (t *bashTool) Spec() provider.ToolSpec {
	return fileToolSpec("bash", "Run a shell command inside the sandbox. The command's exit code and output are returned as data.", map[string]objProp{
		"command": {Type: "string", Description: "Command and its arguments as a single shell string (e.g. \"git status --porcelain\")"},
		"dir":     {Type: "string", Description: "Working directory for the command (relative to the working directory)"},
		"env":     {Type: "array", Description: "KEY=VALUE environment variable overrides"},
		"timeout": {Type: "string", Description: "Maximum run time (default from config, e.g. \"120s\")"},
	}, []string{"command"})
}

func (t *bashTool) Gate() bool { return true }

func (t *bashTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Command string   `json:"command"`
		Dir     string   `json:"dir"`
		Env     []string `json:"env"`
		Timeout string   `json:"timeout"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Command) == "" {
		return "", fmt.Errorf("bash: command is required")
	}
	for _, kv := range a.Env {
		if eq := strings.IndexByte(kv, '='); eq <= 0 {
			return "", fmt.Errorf("bash: invalid env override %q (want KEY=VALUE)", kv)
		}
	}

	// Bound the run with the configured (or requested) timeout.
	timeout := t.d.Res.BashTimeout
	if a.Timeout != "" {
		d, err := time.ParseDuration(a.Timeout)
		if err != nil {
			if u, err2 := strconv.ParseUint(a.Timeout, 10, 32); err2 == nil {
				d = time.Second * time.Duration(u)
			} else {
				return "", fmt.Errorf("bash: invalid timeout %q: %v", a.Timeout, err)
			}
		}
		timeout = d
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := t.d.Runner.Execute(cctx, t.d.Runner.BashPolicy(), sandbox.Action{
		Kind: "exec",
		Exec: sandbox.ExecOp{
			Command: "sh",
			Args:    []string{"-c", a.Command},
			Dir:     a.Dir,
			Env:     a.Env,
		},
	})
	if err != nil {
		return "", err
	}
	return formatExec(res), nil
}

// formatExec renders a sandboxed exec result as text for the model.
func formatExec(res sandbox.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit code: %d\n", res.ExitCode)
	if res.Output != "" {
		b.WriteString("--- stdout ---\n")
		b.WriteString(res.Output)
		if !strings.HasSuffix(res.Output, "\n") {
			b.WriteByte('\n')
		}
	}
	if res.Stderr != "" {
		b.WriteString("--- stderr ---\n")
		b.WriteString(res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
