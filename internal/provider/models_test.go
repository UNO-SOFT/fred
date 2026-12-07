// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package provider

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/UNO-SOFT/fred/internal/config"
)

// stubTransport answers requests from a fixed function, so tests need no
// network (the agent's sandbox forbids even loopback TCP).
type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newStubProvider(t *testing.T, kind string, fn stubTransport) Provider {
	t.Helper()
	p, err := New(config.ProviderConfig{Kind: kind, Model: "test-model", APIKey: "sk-test", BaseURL: "http://example.invalid"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	switch v := p.(type) {
	case *openaiProvider:
		v.ep.hc = &http.Client{Transport: fn}
	case *anthropicProvider:
		v.ep.hc = &http.Client{Transport: fn}
	}
	return p
}

func jsonResponse(status int, body string) (*http.Response, error) {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}, nil
}

// TestOpenAIModels exercises GET /models (with auth and sorting).
func TestOpenAIModels(t *testing.T) {
	var gotPath, gotAuth, gotMethod string
	p := newStubProvider(t, "openai", func(r *http.Request) (*http.Response, error) {
		gotPath, gotAuth, gotMethod = r.URL.Path, r.Header.Get("Authorization"), r.Method
		return jsonResponse(200, `{"object":"list","data":[
			{"id":"zeta","owned_by":"acme"},
			{"id":"alpha","owned_by":"local"},
			{"id":"","owned_by":"ignored"}]}`)
	})
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/models" {
		t.Errorf("request = %s %s, want GET /models", gotMethod, gotPath)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization = %q, want Bearer sk-test", gotAuth)
	}
	if len(models) != 2 || models[0].ID != "alpha" || models[1].ID != "zeta" {
		t.Fatalf("models = %+v, want alpha and zeta (sorted)", models)
	}
	if models[0].OwnedBy != "local" {
		t.Errorf("owned_by = %q, want local", models[0].OwnedBy)
	}
}

func TestAnthropicModels(t *testing.T) {
	var gotPath, gotKey string
	p := newStubProvider(t, "anthropic", func(r *http.Request) (*http.Response, error) {
		gotPath, gotKey = r.URL.Path, r.Header.Get("x-api-key")
		return jsonResponse(200, `{"data":[
			{"id":"claude-sonnet","display_name":"Sonnet"},
			{"id":"claude-haiku","display_name":"Haiku"}],"has_more":false}`)
	})
	models, err := p.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if gotPath != "/v1/models" || gotKey != "sk-test" {
		t.Errorf("request path=%q key=%q, want /v1/models and sk-test", gotPath, gotKey)
	}
	if len(models) != 2 || models[0].ID != "claude-haiku" || models[0].OwnedBy != "Haiku" {
		t.Errorf("models = %+v", models)
	}
}

// Endpoints that do not implement /models should surface the HTTP error to
// the caller so /model can show it instead of an empty list.
func TestModelsHTTPError(t *testing.T) {
	p := newStubProvider(t, "openai", func(r *http.Request) (*http.Response, error) {
		return jsonResponse(404, `{"error":"not found"}`)
	})
	if _, err := p.Models(context.Background()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("error = %v, want HTTP 404", err)
	}
}

func TestModelsInvalidJSON(t *testing.T) {
	p := newStubProvider(t, "openai", func(r *http.Request) (*http.Response, error) {
		return jsonResponse(200, "not json")
	})
	if _, err := p.Models(context.Background()); err == nil || !strings.Contains(err.Error(), "decode models") {
		t.Errorf("error = %v, want decode error", err)
	}
}
