// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package tools defines fred's tool surface: the Tool interface, a named
// registry, and the MCP adapter.
//
// A Tool is one named capability the model may call: a Spec (the
// model-facing name, description and JSON-schema arguments) plus a Run
// method. Tools that change state or leave the machine (write, edit, bash,
// web_search, http_fetch, and MCP tools by default) are gated: they
// require a human approval before they run. The gate is enforced by the
// agent through IsGated; the tool itself never asks, and an agent with no
// approver installed denies every gated call (fail-closed).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/UNO-SOFT/fred/internal/provider"
)

// Tool is a named capability the model may invoke.
type Tool interface {
	// Spec is the model-facing description.
	Spec() provider.ToolSpec
	// Run executes the tool with the model's JSON arguments object and
	// returns the result text the agent feeds back to the model.
	Run(ctx context.Context, args string) (string, error)
}

// Gated is implemented by tools that change state or leave the machine and
// therefore require human approval before they run. The agent enforces the
// gate; a tool itself never asks.
type Gated interface {
	// Gate reports whether the tool requires approval.
	Gate() bool
}

// IsGated reports whether t requires human approval. A tool that does not
// implement Gated is treated as gated: fail closed, so a new tool cannot
// slip past the approval gate by forgetting the method.
func IsGated(t Tool) bool {
	g, ok := t.(Gated)
	if !ok {
		return true
	}
	return g.Gate()
}

// Registry is an ordered set of tools keyed by name.
type Registry struct {
	byName map[string]Tool
	order  []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{byName: make(map[string]Tool)}
}

// Add registers t under its spec name. Duplicate names are an error.
func (r *Registry) Add(t Tool) error {
	name := t.Spec().Name
	if name == "" {
		return errors.New("tools: tool without a name")
	}
	if _, dup := r.byName[name]; dup {
		return fmt.Errorf("tools: duplicate tool name %q", name)
	}
	r.byName[name] = t
	r.order = append(r.order, name)
	return nil
}

// Get looks up a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

// List returns the tools in registration order.
func (r *Registry) List() []Tool {
	out := make([]Tool, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.byName[name])
	}
	return out
}

// Specs returns the model-facing specs in registration order.
func (r *Registry) Specs() []provider.ToolSpec {
	out := make([]provider.ToolSpec, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.byName[name].Spec())
	}
	return out
}

// ParseArgs unmarshals the model's JSON arguments object into dst. Empty or
// "{}" arguments leave dst at its zero value; malformed JSON is an error the
// agent reports back to the model as a tool error.
func ParseArgs(args string, dst any) error {
	s := strings.TrimSpace(args)
	if s == "" || s == "{}" {
		return nil
	}
	if err := json.Unmarshal([]byte(s), dst); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}
