// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package mcp is a stdio Model Context Protocol (MCP) client built on the
// official Go SDK (github.com/modelcontextprotocol/go-sdk).
//
// Every call (listing tools or invoking one) spawns a FRESH sandboxed
// server process: the same fred binary's "__sandbox-run" child, which
// applies the per-call Landlock policy and then execs the configured
// server. This keeps every MCP tool subject to the same per-call Landlock
// policy and human gate as the built-in tools.
//
// Trade-off (documented): because the process is not kept alive between
// calls, MCP servers that hold state across requests (connections, caches,
// sessions) are not supported. Each invocation is independent.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/sandbox"
)

// clientName is the implementation name fred advertises in the MCP
// initialize handshake.
const clientName = "fred"

// clientVersion is the implementation version fred advertises.
const clientVersion = "0.1.0"

// Client drives one configured MCP stdio server through the sandbox.
type Client struct {
	cfg    *config.MCPServerConfig
	res    *config.Resolved
	runner *sandbox.Runner
}

// New returns a Client for the given MCP server config.
func New(cfg *config.MCPServerConfig, res *config.Resolved, runner *sandbox.Runner) *Client {
	return &Client{cfg: cfg, res: res, runner: runner}
}

// ServerName is the MCP server's configured name (used to namespace its
// tools as mcp_<server>_<tool>).
func (c *Client) ServerName() string { return c.cfg.Name }

// Tool is one tool the server advertises.
type Tool struct {
	Name        string
	Description string
	Parameters  string // the tool's inputSchema (JSON) as a string
}

// Tools connects, initializes, and lists the server's tools.
func (c *Client) Tools(ctx context.Context) ([]Tool, error) {
	var tools []Tool
	err := c.withSession(ctx, func(cs *mcp.ClientSession) error {
		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			return fmt.Errorf("list tools: %v", err)
		}
		tools = make([]Tool, 0, len(res.Tools))
		for _, t := range res.Tools {
			tools = append(tools, Tool{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  inputSchema(t.InputSchema),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tools, nil
}

// maxToolText bounds the tool text fed back to the model: a chatty MCP tool
// must not flood the context window (the built-in tools already cap their
// own output).
const maxToolText = 256 << 10

// Call invokes the named tool with argsJSON (a JSON object, or "" for none)
// and returns the tool's text output.
func (c *Client) Call(ctx context.Context, name, argsJSON string) (string, error) {
	var args any
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return "", fmt.Errorf("mcp %s: invalid arguments for %s: %v", c.cfg.Name, name, err)
		}
	} else {
		args = map[string]any{}
	}
	var text string
	err := c.withSession(ctx, func(cs *mcp.ClientSession) error {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return fmt.Errorf("call %s: %v", name, err)
		}
		var b strings.Builder
		for _, content := range res.Content {
			if tc, ok := content.(*mcp.TextContent); ok {
				b.WriteString(tc.Text)
				b.WriteString("\n")
			}
		}
		text = strings.TrimRight(b.String(), "\n")
		if len(text) > maxToolText {
			text = text[:maxToolText] + "\n[fred: mcp tool output truncated]"
		}
		if res.IsError {
			return fmt.Errorf("mcp tool %s reported an error: %s", name, text)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return text, nil
}

// inputSchema renders a tool's input schema (which the SDK delivers as any
// value that JSON-marshals to a JSON schema) as a JSON string, falling back
// to the empty-object schema when the server did not provide one.
func inputSchema(schema any) string {
	if schema != nil {
		if b, err := json.Marshal(schema); err == nil {
			s := string(b)
			if s != "null" {
				return s
			}
		}
	}
	return `{"type":"object","properties":{}}`
}

// withSession spawns a fresh sandboxed server, connects the SDK client to
// it (which performs the initialize handshake), runs fn, and always tears
// the session and process down.
func (c *Client) withSession(ctx context.Context, fn func(cs *mcp.ClientSession) error) error {
	cmd, errb, err := c.runner.SpawnCmd(ctx,
		c.runner.MCPPolicy(c.cfg.ReadRoots, c.cfg.WriteRoots, c.cfg.TCP),
		sandbox.Action{
			Kind: "exec",
			Exec: sandbox.ExecOp{
				Command: c.cfg.Command,
				Args:    c.cfg.Args,
				Env:     envs(c.cfg.Env),
			},
		})
	if err != nil {
		return fmt.Errorf("mcp %s: spawn: %v", c.cfg.Name, err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: clientVersion}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return fmt.Errorf("mcp %s: connect: %v (server stderr: %s)", c.cfg.Name, err, capped(errb))
	}
	// Closes stdin, reaps the server (waiting, then SIGTERM/SIGKILL).
	defer func() { _ = cs.Close() }()

	return fn(cs)
}

// envs returns the server's Env config as "KEY=VALUE" overrides.
func envs(env map[string]string) []string {
	var out []string
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// capped returns the captured server stderr for error context, trimmed and
// capped.
func capped(b *bytes.Buffer) string {
	s := strings.TrimSpace(b.String())
	const max = 4096
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}
