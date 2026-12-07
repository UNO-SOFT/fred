// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/agent"
	"github.com/UNO-SOFT/fred/internal/config"
	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/session"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// newTestUI builds a UI with a real agent backed by a fake provider that
// returns "ok" for any request. Only used so that runLine can route an agent
// turn without touching the network.
func newTestUI(t *testing.T) (*UI, *fakeProv) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	res, err := config.Load("", t.TempDir())
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	se, err := store.Create("test-model")
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	prov := &fakeProv{resps: []provider.Response{{Content: "ok"}}}
	a := agent.New(prov, tools.NewRegistry(), se, res)
	u := New(store, res, &strings.Builder{}, false)
	u.SetAgent(a)
	return u, prov
}

// fakeProv is a scripted provider: it returns queued responses in order.
type fakeProv struct {
	resps []provider.Response
}

func (f *fakeProv) Complete(ctx context.Context, req provider.Request) (provider.Response, error) {
	if len(f.resps) == 0 {
		return provider.Response{}, errors.New("fakeProv: no scripted response left")
	}
	r := f.resps[0]
	f.resps = f.resps[1:]
	return r, nil
}

func (f *fakeProv) Name() string { return "fake" }

// A "!" line must invoke the shell with the command after the "!", trimmed.
func TestEscape_RunsShellCommand(t *testing.T) {
	var got string
	u := &UI{shell: func(cmd string) error { got = cmd; return nil }}
	u.escape("!echo hello")
	if got != "echo hello" {
		t.Errorf("shell got %q, want %q", got, "echo hello")
	}
}

// Extra spaces after "!" are trimmed; internal spacing is preserved.
func TestEscape_TrimsLeadingSpaces(t *testing.T) {
	var got string
	u := &UI{shell: func(cmd string) error { got = cmd; return nil }}
	u.escape("!   ls -la  ")
	if got != "ls -la" {
		t.Errorf("shell got %q, want %q", got, "ls -la")
	}
}

// A bare "!" (no command) is a no-op: the shell is not invoked.
func TestEscape_EmptyIsNoop(t *testing.T) {
	called := false
	u := &UI{shell: func(cmd string) error { called = true; return nil }}
	u.escape("!")
	u.escape("!   ")
	if called {
		t.Error("shell invoked for an empty escape line")
	}
}

// A shell error (spawn failure, not a non-zero exit) is surfaced on the UI's
// output writer, not as a fatal error.
func TestEscape_ShellErrorSurfaced(t *testing.T) {
	var out strings.Builder
	u := &UI{
		out:   &out,
		shell: func(cmd string) error { return errors.New("no such shell") },
	}
	u.escape("!cmd")
	if !strings.Contains(out.String(), "no such shell") {
		t.Errorf("output = %q, want the shell error reported", out.String())
	}
}

// runLine must route a "!" line to the shell and a normal line to the agent;
// neither should end the loop.
func TestRunLoopLine_RoutesEscapeAndTurn(t *testing.T) {
	u, prov := newTestUI(t)
	shell := false
	u.shell = func(cmd string) error { shell = true; return nil }

	if u.runLine(context.Background(), "!ls") {
		t.Error("escape line should not end the loop")
	}
	if !shell {
		t.Error("escape line did not reach the shell")
	}

	if u.runLine(context.Background(), "hello") {
		t.Error("agent line should not end the loop")
	}
	// The agent turn consumed the one scripted response.
	if len(prov.resps) != 0 {
		t.Errorf("agent turn did not run; %d responses left", len(prov.resps))
	}
}

// runLine must end the loop on /exit and must not invoke the shell.
func TestRunLoopLine_Exit(t *testing.T) {
	u, _ := newTestUI(t)
	shellCalled := false
	u.shell = func(cmd string) error { shellCalled = true; return nil }
	if !u.runLine(context.Background(), "/exit") {
		t.Error("/exit should end the loop")
	}
	if shellCalled {
		t.Error("shell ran for /exit")
	}
}
