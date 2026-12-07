// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package tools

import (
	"context"
	"testing"

	"github.com/UNO-SOFT/fred/internal/mcp"
	"github.com/UNO-SOFT/fred/internal/provider"
)

// TestMCPToolGate checks that MCP tools honour the server's gate setting.
// An unset gate in the config means gated (fail-safe), so the caller passes
// the resolved flag; an ungated server's tools must never report gated.
func TestMCPToolGate(t *testing.T) {
	list := []mcp.Tool{{Name: "echo", Description: "echoes", Parameters: `{"type":"object"}`}}

	for _, gated := range []bool{true, false} {
		tools := NewMCPTools("srv", list, nil, gated)
		if len(tools) != 1 {
			t.Fatalf("len(tools) = %d, want 1", len(tools))
		}
		if got := IsGated(tools[0]); got != gated {
			t.Errorf("IsGated = %v, want %v", got, gated)
		}
		if got := tools[0].Spec().Name; got != "mcp_srv_echo" {
			t.Errorf("name = %q, want mcp_srv_echo", got)
		}
	}
}

// TestUngatedToolFailsClosed checks the fail-closed rule for a tool that
// does not implement Gated at all: it is treated as gated, so a new tool
// cannot reach the model's hands by forgetting the method.
func TestUngatedToolFailsClosed(t *testing.T) {
	var tool Tool = noGateTool{}
	if !IsGated(tool) {
		t.Error("a tool without a Gate method must be treated as gated")
	}
}

// noGateTool implements Tool but deliberately not Gated.
type noGateTool struct{}

func (noGateTool) Spec() provider.ToolSpec { return provider.ToolSpec{Name: "nogate"} }

func (noGateTool) Run(ctx context.Context, args string) (string, error) { return "", nil }
