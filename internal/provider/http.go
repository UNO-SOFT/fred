// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// retryBackoff is the delay between retry attempts. Kept short so tests that
// exercise the retry path stay fast; production latency is dominated by the
// model, not this backoff.
var retryBackoff = 50 * time.Millisecond

// endpoint is a preconfigured LLM HTTP target with an optional API key.
type endpoint struct {
	hc      *http.Client
	baseURL string
	// apiKey is the credential. authHeader is the header that carries it
	// (e.g. "Authorization" or "x-api-key"); authPrefix is prepended to the
	// key value (e.g. "Bearer " for OpenAI, "" for Anthropic).
	apiKey     string
	authHeader string
	authPrefix string
}

// postJSON POSTs body to baseURL+path, retrying on 429 and 5xx, and returns
// the raw response body for a 2xx status. A 4xx (other than 429) is returned
// immediately without retry.
func (e *endpoint) postJSON(ctx context.Context, path string, body []byte) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryBackoff):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.baseURL+path, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("provider: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if e.apiKey != "" {
			h := e.authHeader
			if h == "" {
				h = "Authorization"
			}
			req.Header.Set(h, e.authPrefix+e.apiKey)
		}
		resp, err := e.hc.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			continue
		}
		switch {
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("provider: HTTP %d: %s", resp.StatusCode, snippet(data))
			continue // retry
		case resp.StatusCode >= 400:
			return nil, fmt.Errorf("provider: HTTP %d: %s", resp.StatusCode, snippet(data))
		}
		return data, nil
	}
	return nil, fmt.Errorf("provider: gave up after 3 attempts: %v", lastErr)
}

// snippet truncates a response body for error messages.
func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	if s == "" {
		s = "(empty body)"
	}
	return s
}
