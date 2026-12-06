// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package builtin

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// schema builds a JSON-Schema object string from a Go struct's json tags by
// marshaling a template. It keeps the tool specs terse and consistent.
func schema(definition any) string {
	b, _ := json.Marshal(definition)
	return string(b)
}

// objProp is one property entry in a tool's JSON schema.
type objProp struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type objSchema struct {
	Type       string             `json:"type"`
	Properties map[string]objProp `json:"properties,omitempty"`
	Required   []string           `json:"required,omitempty"`
}

func fileToolSpec(name, description string, props map[string]objProp, required []string) provider.ToolSpec {
	return provider.ToolSpec{
		Name:        name,
		Description: description,
		Parameters:  schema(objSchema{Type: "object", Properties: props, Required: required}),
	}
}

// pathProp is the shared "path relative to the working directory" property.
func pathProp(desc string) objProp {
	return objProp{Type: "string", Description: desc + " (relative to the working directory; absolute paths and \"..\" are rejected)"}
}

// readTool reads a file's contents.
type readTool struct{ d *Deps }

func (t *readTool) Spec() provider.ToolSpec {
	return fileToolSpec("read", "Read a file's contents as text.", map[string]objProp{
		"path":      pathProp("File to read"),
		"max_bytes": {Type: "integer", Description: "Maximum bytes to read (default 1048576)"},
	}, []string{"path"})
}

func (t *readTool) Gate() bool { return false }

func (t *readTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Path     string `json:"path"`
		MaxBytes int    `json:"max_bytes"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Path == "" {
		return "", fmt.Errorf("read: path is required")
	}
	return t.d.fileOp(ctx, false, sandbox.FileOp{Op: "read", Path: a.Path, Max: a.MaxBytes})
}

// writeTool writes a file (creating parent directories), overwriting.
type writeTool struct{ d *Deps }

func (t *writeTool) Spec() provider.ToolSpec {
	return fileToolSpec("write", "Write content to a file, creating parent directories and overwriting existing content.", map[string]objProp{
		"path":    pathProp("File to write"),
		"content": {Type: "string", Description: "Full new content of the file"},
	}, []string{"path", "content"})
}

func (t *writeTool) Gate() bool { return true }

func (t *writeTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Path == "" {
		return "", fmt.Errorf("write: path is required")
	}
	return t.d.fileOp(ctx, true, sandbox.FileOp{Op: "write", Path: a.Path, Data: a.Content})
}

// editTool replaces an exact substring in a file (unique match required
// unless replace_all is set).
type editTool struct{ d *Deps }

func (t *editTool) Spec() provider.ToolSpec {
	return fileToolSpec("edit", "Replace an exact substring in a file. old_string must occur exactly once unless replace_all is true.", map[string]objProp{
		"path":        pathProp("File to edit"),
		"old_string":  {Type: "string", Description: "Exact text to find"},
		"new_string":  {Type: "string", Description: "Replacement text"},
		"replace_all": {Type: "boolean", Description: "Replace every occurrence (default false)"},
	}, []string{"path", "old_string", "new_string"})
}

func (t *editTool) Gate() bool { return true }

func (t *editTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Path       string `json:"path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Path == "" || a.OldString == "" {
		return "", fmt.Errorf("edit: path and old_string are required")
	}
	return t.d.fileOp(ctx, true, sandbox.FileOp{
		Op: "edit", Path: a.Path, Old: a.OldString, New: a.NewString, ReplAll: a.ReplaceAll,
	})
}

// listTool lists a directory (one level).
type listTool struct{ d *Deps }

func (t *listTool) Spec() provider.ToolSpec {
	return fileToolSpec("list", "List the entries of a directory (one level).", map[string]objProp{
		"path": pathProp("Directory to list (default \".\")"),
		"max":  {Type: "integer", Description: "Maximum entries (default 500)"},
	}, nil)
}

func (t *listTool) Gate() bool { return false }

func (t *listTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Path string `json:"path"`
		Max  int    `json:"max"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Path == "" {
		a.Path = "."
	}
	return t.d.fileOp(ctx, false, sandbox.FileOp{Op: "list", Path: a.Path, Max: a.Max})
}

// grepTool searches for lines matching a regular expression.
type grepTool struct{ d *Deps }

func (t *grepTool) Spec() provider.ToolSpec {
	return fileToolSpec("grep", "Search for lines matching a regular expression in files under a path (recursive).", map[string]objProp{
		"pattern": {Type: "string", Description: "Regular expression (Go syntax) matched against each line"},
		"path":    pathProp("File or directory to search (default \".\")"),
		"max":     {Type: "integer", Description: "Maximum matches (default 200)"},
	}, []string{"pattern"})
}

func (t *grepTool) Gate() bool { return false }

func (t *grepTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Max     int    `json:"max"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Pattern == "" {
		return "", fmt.Errorf("grep: pattern is required")
	}
	if a.Path == "" {
		a.Path = "."
	}
	return t.d.fileOp(ctx, false, sandbox.FileOp{Op: "grep", Path: a.Path, Pattern: a.Pattern, Max: a.Max})
}

// globTool finds files matching a glob pattern.
type globTool struct{ d *Deps }

func (t *globTool) Spec() provider.ToolSpec {
	return fileToolSpec("glob", "Find files matching a glob pattern under a path (recursive).", map[string]objProp{
		"pattern": {Type: "string", Description: "Glob pattern; without a \"/\" it matches file names at any depth"},
		"path":    pathProp("Directory to search (default \".\")"),
		"max":     {Type: "integer", Description: "Maximum matches (default 500)"},
	}, []string{"pattern"})
}

func (t *globTool) Gate() bool { return false }

func (t *globTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Max     int    `json:"max"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Pattern == "" {
		return "", fmt.Errorf("glob: pattern is required")
	}
	if a.Path == "" {
		a.Path = "."
	}
	return t.d.fileOp(ctx, false, sandbox.FileOp{Op: "glob", Path: a.Path, Pattern: a.Pattern, Max: a.Max})
}
