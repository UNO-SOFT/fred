// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package mcp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/sandbox"
)

// childBinary is the sandbox "__sandbox-run" helper, built once in TestMain
// (the same pattern the sandbox package tests use).
var childBinary string

// serverBinary is the fixture MCP stdio server.
var serverBinary string

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "fred-mcp-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmp)
	childBinary = filepath.Join(tmp, "child")
	serverBinary = filepath.Join(tmp, "mcpserver")

	// The test runs from internal/mcp; the repo root is two up.
	root := filepath.Join("..", "..")
	targets := map[string]string{
		childBinary:  "github.com/UNO-SOFT/fred/internal/sandbox/testdata/childmain",
		serverBinary: "github.com/UNO-SOFT/fred/internal/mcp/testdata/mcpserver",
	}
	for target, pkg := range targets {
		build := exec.Command("go", "build", "-o", target, pkg)
		build.Dir = root
		out, err := build.CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "mcp test: cannot build %s: %v\n%s\n", pkg, err, out)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

// newTestClient returns a Client that runs the given server config through a
// real sandbox child. The fixture's directory is granted for exec, since
// Landlock resolves symlinks to the target inode before the check.
func newTestClient(t *testing.T, cfg *config.MCPServerConfig) *Client {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // hermetic: no user config
	cwd := t.TempDir()
	res, err := config.LoadWithProvider(t.Context(), "", cwd, "")
	if err != nil {
		t.Fatalf("config.LoadWithProvider: %v", err)
	}
	res.ExecRoots = append(res.ExecRoots, filepath.Dir(serverBinary))
	runner := sandbox.NewWithBinary(res, childBinary)
	return New(cfg, res, runner)
}

// fakeServer returns the base server config pointing at the fixture.
func fakeServer() *config.MCPServerConfig {
	return &config.MCPServerConfig{
		Name:    "fake",
		Command: serverBinary,
	}
}

func findTool(t *testing.T, tools []Tool, name string) Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found in %v", name, tools)
	return Tool{}
}

// TestTools lists the fixture's tools through the SDK and the sandbox.
func TestTools(t *testing.T) {
	c := newTestClient(t, fakeServer())

	tools, err := c.Tools(context.Background())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(tools) != 3 {
		t.Fatalf("len(tools) = %d, want 3: %v", len(tools), tools)
	}
	echo := findTool(t, tools, "echo")
	if !strings.Contains(echo.Parameters, `"msg"`) {
		t.Errorf("echo parameters = %q, want a schema with msg", echo.Parameters)
	}
	if echo.Description != "echoes its message" {
		t.Errorf("echo description = %q", echo.Description)
	}
	findTool(t, tools, "envval")
	findTool(t, tools, "boom")
}

// TestCallEcho invokes a tool and checks the text result.
func TestCallEcho(t *testing.T) {
	c := newTestClient(t, fakeServer())

	out, err := c.Call(context.Background(), "echo", `{"msg":"hi fred"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if out != "echo: hi fred" {
		t.Errorf("output = %q, want %q", out, "echo: hi fred")
	}
}

// TestCallEnvPropagation checks that the server's configured Env overrides
// reach the server process.
func TestCallEnvPropagation(t *testing.T) {
	cfg := fakeServer()
	cfg.Env = map[string]string{"FRED_TEST_ENV": "from-config"}
	c := newTestClient(t, cfg)

	out, err := c.Call(context.Background(), "envval", `{"name":"FRED_TEST_ENV"}`)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if out != "from-config" {
		t.Errorf("output = %q, want %q", out, "from-config")
	}
}

// TestCallError checks that a tool flagged isError is reported as an error
// carrying the tool's text.
func TestCallError(t *testing.T) {
	c := newTestClient(t, fakeServer())

	_, err := c.Call(context.Background(), "boom", "")
	if err == nil {
		t.Fatal("Call(boom): expected error, got nil")
	}
	if !strings.Contains(err.Error(), "kaboom") {
		t.Errorf("error = %v, want it to carry the tool's text", err)
	}
}

// TestCallInvalidArgs checks that malformed arguments are rejected before
// reaching the server.
func TestCallInvalidArgs(t *testing.T) {
	c := newTestClient(t, fakeServer())

	_, err := c.Call(context.Background(), "echo", `{not json`)
	if err == nil {
		t.Fatal("Call(bad args): expected error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid arguments") {
		t.Errorf("error = %v, want an argument error", err)
	}
}

// TestConnectFailure checks that a server that cannot start fails fast with
// the child's stderr (the sandbox failure marker) in the error.
func TestConnectFailure(t *testing.T) {
	cfg := fakeServer()
	cfg.Command = filepath.Join(filepath.Dir(serverBinary), "definitely-missing")
	c := newTestClient(t, cfg)

	_, err := c.Tools(context.Background())
	if err == nil {
		t.Fatal("Tools(missing server): expected error, got nil")
	}
	if !strings.Contains(err.Error(), "FRED_SANDBOX_ERR") {
		t.Errorf("error = %v, want it to carry the sandbox failure context", err)
	}
}
