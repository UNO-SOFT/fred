// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package tools

import (
	"context"
	"strings"
	"unicode"

	"github.com/UNO-SOFT/fred/internal/mcp"
	"github.com/UNO-SOFT/fred/internal/provider"
)

// MCPName is the namespaced fred tool name for one MCP server tool:
// mcp_<server>_<tool>.
func MCPName(server, tool string) string {
	return "mcp_" + safePart(server) + "_" + safePart(tool)
}

// MCPTool adapts one tool of one configured MCP stdio server to the fred
// Tool interface. Each Run spawns a fresh sandboxed server (see the mcp
// package); state does not survive between calls.
type MCPTool struct {
	server string
	raw    mcp.Tool
	name   string
	gate   bool
	client *mcp.Client
}

// NewMCPTools returns one Tool per tool the server advertises.
func NewMCPTools(server string, list []mcp.Tool, client *mcp.Client, gate bool) []Tool {
	out := make([]Tool, 0, len(list))
	for _, t := range list {
		out = append(out, &MCPTool{
			server: server,
			raw:    t,
			name:   MCPName(server, t.Name),
			gate:   gate,
			client: client,
		})
	}
	return out
}

// Spec implements Tool.
func (t *MCPTool) Spec() provider.ToolSpec {
	desc := strings.TrimSpace(t.raw.Description)
	if desc == "" {
		desc = "MCP tool"
	}
	return provider.ToolSpec{
		Name:        t.name,
		Description: "MCP server \"" + t.server + "\": " + desc,
		Parameters:  t.raw.Parameters,
	}
}

// Gate implements Tool.
func (t *MCPTool) Gate() bool { return t.gate }

// Run implements Tool.
func (t *MCPTool) Run(ctx context.Context, args string) (string, error) {
	return t.client.Call(ctx, t.raw.Name, args)
}

// safePart normalizes one name component to the tool-name charset
// ([a-z0-9_-]); every other character becomes an underscore.
func safePart(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}
