// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package tools

import (
	"testing"

	"github.com/UNO-SOFT/fred/internal/mcp"
)

// TestMCPToolNames checks that MCP tools are namespaced as
// mcp_<server>_<tool>.
func TestMCPToolNames(t *testing.T) {
	list := []mcp.Tool{{Name: "echo", Description: "echoes", Parameters: `{"type":"object"}`}}

	tools := NewMCPTools("srv", list, nil)
	if len(tools) != 1 {
		t.Fatalf("len(tools) = %d, want 1", len(tools))
	}
	if got := tools[0].Spec().Name; got != "mcp_srv_echo" {
		t.Errorf("name = %q, want mcp_srv_echo", got)
	}
}
