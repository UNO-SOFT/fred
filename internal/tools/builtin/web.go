// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/UNO-SOFT/fred/internal/provider"
	"github.com/UNO-SOFT/fred/internal/sandbox"
	"github.com/UNO-SOFT/fred/internal/tools"
)

// ddgSearchURL is the keyless DuckDuckGo Instant Answer endpoint used by
// web_search. It is a plain HTTP GET returning JSON.
const ddgSearchURL = "https://api.duckduckgo.com/?q=%s&format=json&no_html=1&no_redirect=1&kl=us-en"

// webSearchTool searches the web via the DuckDuckGo Instant Answer API and
// returns a short, formatted result list.
type webSearchTool struct{ d *Deps }

func (t *webSearchTool) Spec() provider.ToolSpec {
	return fileToolSpec("web_search", "Search the web and return a short list of relevant results (title, text, URL).", map[string]objProp{
		"query": {Type: "string", Description: "Search query"},
	}, []string{"query"})
}

func (t *webSearchTool) Gate() bool { return true }

func (t *webSearchTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		Query string `json:"query"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Query == "" {
		return "", fmt.Errorf("web_search: query is required")
	}
	raw := fmt.Sprintf(ddgSearchURL, url.QueryEscape(a.Query))
	out, err := t.d.httpGet(ctx, raw)
	if err != nil {
		return "", err
	}
	return t.d.formatSearch(out), nil
}

// httpFetchTool fetches an HTTP(S) URL and returns status, headers and body.
type httpFetchTool struct{ d *Deps }

func (t *httpFetchTool) Spec() provider.ToolSpec {
	return fileToolSpec("http_fetch", "Fetch an HTTP(S) URL and return the status code, selected headers and body. Redirects are returned as data, not followed.", map[string]objProp{
		"url":    {Type: "string", Description: "The http or https URL to fetch"},
		"method": {Type: "string", Description: "HTTP method (GET, POST, PUT, DELETE; default GET)"},
		"body":   {Type: "string", Description: "Request body (for POST/PUT)"},
	}, []string{"url"})
}

func (t *httpFetchTool) Gate() bool { return true }

func (t *httpFetchTool) Run(ctx context.Context, args string) (string, error) {
	var a struct {
		URL    string `json:"url"`
		Method string `json:"method"`
		Body   string `json:"body"`
	}
	if err := tools.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.URL == "" {
		return "", fmt.Errorf("http_fetch: url is required")
	}
	method := a.Method
	if method == "" {
		method = "GET"
	}
	op := sandbox.HTTPOp{
		Method:   method,
		URL:      a.URL,
		Body:     a.Body,
		MaxBytes: t.d.Res.Cfg.Web.FetchMaxBytes,
		Timeout:  t.d.Res.WebTimeout.String(),
	}
	return t.d.runHTTP(ctx, &op)
}

// httpGet is the shared GET helper used by web_search.
func (d *Deps) httpGet(ctx context.Context, rawURL string) (string, error) {
	return d.runHTTP(ctx, &sandbox.HTTPOp{
		Method:   "GET",
		URL:      rawURL,
		MaxBytes: d.Res.Cfg.Web.FetchMaxBytes,
		Timeout:  d.Res.WebTimeout.String(),
	})
}

// runHTTP performs one sandboxed HTTP(S) request. The parent (unrestricted)
// resolves the host's DNS and passes the IPs in, because the child's Landlock
// policy cannot grant UDP/53 under ABI < 10. Only the pre-resolved IPs are
// dialed, so a response cannot steer the child at a different host.
func (d *Deps) runHTTP(ctx context.Context, op *sandbox.HTTPOp) (string, error) {
	u, err := url.Parse(op.URL)
	if err != nil {
		return "", fmt.Errorf("http: parse url: %v", err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return "", fmt.Errorf("http: unsupported scheme %q (only http/https)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("http: url has no host")
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", fmt.Errorf("http: invalid port %q", port)
	}

	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return "", fmt.Errorf("http: resolve %s: %v", host, err)
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("http: no addresses for %s", host)
	}
	op.IPs = ips

	res, err := d.Runner.Execute(ctx, d.Runner.WebPolicy([]uint16{uint16(portNum)}), sandbox.Action{
		Kind: "http",
		HTTP: *op,
	})
	if err != nil {
		return "", err
	}
	return res.Output, nil
}

// httpResult is the sandboxed HTTP child's JSON result.
type httpResult struct {
	Header map[string]string `json:"header"`
	Body   string            `json:"body"`
	Status int               `json:"status"`
}

// ddg is the subset of the DuckDuckGo Instant Answer JSON used here.
type ddg struct {
	Heading        string      `json:"Heading"`
	AbstractText   string      `json:"AbstractText"`
	AbstractSource string      `json:"AbstractSource"`
	AbstractURL    string      `json:"AbstractURL"`
	Answer         string      `json:"Answer"`
	Results        []ddgResult `json:"Results"`
	RelatedTopics  []ddgTopic  `json:"RelatedTopics"`
}

type ddgResult struct {
	Text     string `json:"Text"`
	FirstURL string `json:"FirstURL"`
}

type ddgTopic struct {
	Name     string      `json:"Name"`
	Text     string      `json:"Text"`
	FirstURL string      `json:"FirstURL"`
	Items    []ddgResult `json:"Items"`
	Topics   []ddgTopic  `json:"Topics"`
}

// flattenDDG appends every result of a (possibly nested) RelatedTopics tree.
func flattenDDG(topics []ddgTopic, out *[]ddgResult) {
	for _, t := range topics {
		if strings.TrimSpace(t.Text) != "" {
			*out = append(*out, ddgResult{Text: t.Text, FirstURL: t.FirstURL})
		}
		*out = append(*out, t.Items...)
		flattenDDG(t.Topics, out)
	}
}

// formatSearch turns the sandboxed HTTP result of a DuckDuckGo query into a
// short, readable list (bounded by web.search_max_results). It is lenient: a
// non-JSON or empty body still yields the status plus whatever is available,
// so a flaky search never looks like a tool failure.
func (d *Deps) formatSearch(raw string) string {
	var hr httpResult
	if err := json.Unmarshal([]byte(raw), &hr); err != nil {
		return raw
	}
	if hr.Status < 200 || hr.Status >= 300 {
		return fmt.Sprintf("status: %d\nbody: %s", hr.Status, strings.TrimSpace(hr.Body))
	}
	var dsg ddg
	if err := json.Unmarshal([]byte(hr.Body), &dsg); err != nil {
		// Not the expected shape: return the status and the raw body.
		return fmt.Sprintf("status: %d\nbody: %s", hr.Status, strings.TrimSpace(hr.Body))
	}

	var results []ddgResult
	results = append(results, dsg.Results...)
	flattenDDG(dsg.RelatedTopics, &results)
	if len(results) == 0 {
		return "status: " + strconv.Itoa(hr.Status) + "\n(no results)"
	}

	max := d.Res.Cfg.Web.SearchMaxResults
	if max <= 0 {
		max = 5
	}
	if len(results) > max {
		results = results[:max]
	}

	var lines []string
	if dsg.Heading != "" {
		lines = append(lines, dsg.Heading)
	}
	if a := strings.TrimSpace(dsg.Answer); a != "" {
		lines = append(lines, a)
	}
	if a := strings.TrimSpace(dsg.AbstractText); a != "" {
		if dsg.AbstractURL != "" {
			lines = append(lines, a+" ("+dsg.AbstractURL+")")
		} else {
			lines = append(lines, a)
		}
	}
	for _, r := range results {
		text := strings.TrimSpace(r.Text)
		if text == "" {
			continue
		}
		if r.FirstURL != "" {
			lines = append(lines, text+" ("+r.FirstURL+")")
		} else {
			lines = append(lines, text)
		}
	}
	if len(lines) == 0 {
		return "status: " + strconv.Itoa(hr.Status) + "\n(no results)"
	}
	if dsg.Heading != "" {
		return lines[0] + "\n---\n" + strings.Join(lines[1:], "\n")
	}
	return strings.Join(lines, "\n")
}
