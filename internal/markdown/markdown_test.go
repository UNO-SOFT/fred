// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

package markdown

import (
	"regexp"
	"strings"
	"testing"
)

// ansiRE matches SGR and OSC 8 sequences so tests can assert on visible text.
var ansiRE = regexp.MustCompile("\x1b\\[[0-9;]*m|\x1b\\]8;;[^\x1b]*\x1b\\\\")

func visible(s string) string { return ansiRE.ReplaceAllString(s, "") }

// Without colors the source must be returned byte-for-byte so piped output
// stays plain Markdown.
func TestRender_PlainPassthrough(t *testing.T) {
	src := "# Title\n\n**bold** and `code`\n"
	if got := (Renderer{}).Render(src); got != src {
		t.Errorf("plain render changed source:\n got %q\nwant %q", got, src)
	}
}

func TestRender_Headings(t *testing.T) {
	got := visible((Renderer{Color: true}).Render("## Hello\n"))
	if got != "Hello\n" {
		t.Errorf("heading = %q, want %q", got, "Hello\n")
	}
	if !strings.Contains((Renderer{Color: true}).Render("## Hello"), "\x1b[") {
		t.Error("colored heading has no escape sequence")
	}
}

func TestRender_Inline(t *testing.T) {
	got := (Renderer{Color: true}).Render("a **b** *c* ~~d~~ `e`")
	if !strings.Contains(got, "\x1b[1m") {
		t.Errorf("no bold escape in %q", got)
	}
	if !strings.Contains(got, "\x1b[3m") {
		t.Errorf("no italic escape in %q", got)
	}
	if !strings.Contains(got, "\x1b[9m") {
		t.Errorf("no strike escape in %q", got)
	}
	if vis := visible(got); vis != "a b c d e" {
		t.Errorf("visible = %q, want %q", vis, "a b c d e")
	}
}

func TestRender_Link(t *testing.T) {
	got := (Renderer{Color: true}).Render("see [docs](https://example.com)")
	if !strings.Contains(got, "\x1b]8;;https://example.com") {
		t.Errorf("missing OSC 8 hyperlink: %q", got)
	}
	if vis := visible(got); vis != "see docs (https://example.com)" {
		t.Errorf("visible = %q", vis)
	}
}

func TestRender_ListsAndTasks(t *testing.T) {
	r := Renderer{Color: true}
	got := visible(r.Render("- one\n- [ ] two\n- [x] three\n1. four\n"))
	want := "• one\n• ☐ two\n• ☑ three\n1. four\n"
	if got != want {
		t.Errorf("lists = %q, want %q", got, want)
	}
}

func TestRender_CodeFence(t *testing.T) {
	src := "```go\nfunc main() {}\n```\n"
	got := visible((Renderer{Color: true}).Render(src))
	for _, want := range []string{"╭─ go", "│ func main() {}", "╰─"} {
		if !strings.Contains(got, want) {
			t.Errorf("code fence output %q missing %q", got, want)
		}
	}
}

func TestRender_Table(t *testing.T) {
	src := "| Name | Value |\n|:-----|------:|\n| a    | 1     |\n"
	got := visible((Renderer{Color: true}).Render(src))
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("table lines = %d (%q)", len(lines), got)
	}
	if !strings.Contains(lines[0], "Name") || !strings.Contains(lines[0], "Value") {
		t.Errorf("header row = %q", lines[0])
	}
	if !strings.Contains(lines[1], "┼") {
		t.Errorf("missing rule row: %q", lines[1])
	}
	if !strings.Contains(lines[2], "a") || !strings.Contains(lines[2], "1") {
		t.Errorf("body row = %q", lines[2])
	}
}

// Underscores inside identifiers must not turn into emphasis.
func TestRender_SnakeCaseUntouched(t *testing.T) {
	got := visible((Renderer{Color: true}).Render("use snake_case_name here"))
	if got != "use snake_case_name here" {
		t.Errorf("snake_case mangled: %q", got)
	}
}

func TestRender_Blockquote(t *testing.T) {
	got := visible((Renderer{Color: true}).Render("> quoted\n"))
	if strings.TrimSpace(got) != "│ quoted" {
		t.Errorf("quote = %q", got)
	}
}

func TestColorEnabled_NonTerminal(t *testing.T) {
	var b strings.Builder
	if ColorEnabled(&b) {
		t.Error("ColorEnabled reported true for a non-file writer")
	}
}
