// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package agent

import (
	"context"
	"fmt"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/mcp"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/skills"
	"github.com/UNO-SOFT/fred/internal/tools"
	"github.com/UNO-SOFT/fred/internal/tools/builtin"
)

// BuildRegistry assembles fred's full tool surface: the built-in tools plus
// each configured MCP server's tools, namespaced as mcp_<server>_<tool>.
//
// An MCP server that cannot be reached or listed does not fail the whole
// build: its tools are skipped and the problem is returned in warnings so
// the user sees it in the banner.
func BuildRegistry(ctx context.Context, res *config.Resolved, runner *sandbox.Runner) (*tools.Registry, []string, error) {
	reg := tools.NewRegistry()
	deps := &builtin.Deps{
		Res:    res,
		Runner: runner,
		Store:  skills.New(res, runner),
	}
	for _, t := range builtin.All(deps) {
		if err := reg.Add(t); err != nil {
			return nil, nil, err
		}
	}

	var warnings []string
	for i := range res.Cfg.MCPServers {
		srv := &res.Cfg.MCPServers[i]
		client := mcp.New(srv, res, runner)
		list, err := client.Tools(ctx)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("mcp server %q: %v (its tools are unavailable)", srv.Name, err))
			continue
		}
		for _, t := range tools.NewMCPTools(srv.Name, list, client, gateEnabled(srv)) {
			if err := reg.Add(t); err != nil {
				warnings = append(warnings, fmt.Sprintf("mcp server %q: %v", srv.Name, err))
			}
		}
	}
	return reg, warnings, nil
}

// gateEnabled resolves an MCP server's gate setting. The config field is a
// pointer so that "unset" and "false" differ: unset means gated, the
// fail-safe default.
func gateEnabled(srv *config.MCPServerConfig) bool {
	return srv.Gate == nil || *srv.Gate
}
