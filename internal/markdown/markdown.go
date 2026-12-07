// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package markdown renders the subset of Markdown that models actually emit
// as ANSI-styled terminal text: headings, emphasis, inline code, fenced code,
// lists, block quotes, links, rules and simple tables. It has no external
// dependencies and degrades to an exact copy of the source when colors are
// disabled, so piped output stays plain Markdown.
package markdown

import (
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// reset returns the terminal to its default rendition.
const reset = "\x1b[0m"

// ColorEnabled reports whether w should receive ANSI colors. It honors the
// NO_COLOR convention and TERM=dumb, and requires w to be a terminal.
func ColorEnabled(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// Renderer renders Markdown. The zero value renders plain text: with Color
// false, Render returns the source unchanged.
type Renderer struct {
	Color bool
}

// style is the ANSI rendition of one text segment.
type style struct {
	bold, dim, italic, underline, strike bool
	// fg is a foreground SGR parameter list such as "38;5;81"; empty means
	// the terminal default.
	fg string
	// link is an OSC 8 hyperlink target, if any.
	link string
}

// sgr returns the escape sequence that enables st (empty for default text).
func (st style) sgr() string {
	var p []string
	if st.bold {
		p = append(p, "1")
	}
	if st.dim {
		p = append(p, "2")
	}
	if st.italic {
		p = append(p, "3")
	}
	if st.underline {
		p = append(p, "4")
	}
	if st.strike {
		p = append(p, "9")
	}
	if st.fg != "" {
		p = append(p, st.fg)
	}
	if len(p) == 0 {
		return ""
	}
	return "\x1b[" + strings.Join(p, ";") + "m"
}

// segment is a run of text with a single rendition.
type segment struct {
	text string
	st   style
}

// Render returns src rendered for a terminal when Color is set, or src
// verbatim otherwise.
func (r Renderer) Render(src string) string {
	if !r.Color || src == "" {
		return src
	}
	trailing := strings.HasSuffix(src, "\n")
	lines := strings.Split(strings.TrimSuffix(src, "\n"), "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		line := lines[i]
		if marker, lang, ok := fenceStart(line); ok {
			if lang != "" {
				out = append(out, "  "+paint("38;5;240", "╭─ "+lang))
			} else {
				out = append(out, "  "+paint("38;5;240", "╭─"))
			}
			i++
			for i < len(lines) && !fenceEnd(lines[i], marker) {
				out = append(out, "  "+paint("38;5;240", "│")+" "+lines[i])
				i++
			}
			if i < len(lines) {
				i++ // consume the closing fence
			}
			out = append(out, "  "+paint("38;5;240", "╰─"))
			continue
		}
		if isTableStart(lines, i) {
			rows, next := r.table(lines, i)
			out = append(out, rows...)
			i = next
			continue
		}
		out = append(out, r.line(line))
		i++
	}
	s := strings.Join(out, "\n")
	if trailing {
		s += "\n"
	}
	return s
}

// line renders one non-fenced, non-table line.
func (r Renderer) line(line string) string {
	line = strings.TrimRight(line, " \t")
	if line == "" {
		return ""
	}
	if level, text, ok := heading(line); ok {
		st := style{bold: true, fg: headingColor(level)}
		if level == 1 {
			st.underline = true
		}
		return r.inline(text, st)
	}
	if isRule(line) {
		return "  " + paint("38;5;240", strings.Repeat("─", 48))
	}
	if strings.HasPrefix(strings.TrimLeft(line, " "), ">") {
		return r.quote(line)
	}
	if bullet, rest, indent, ok := listItem(line); ok {
		return indent + bullet + " " + r.inline(rest, style{})
	}
	if num, rest, indent, ok := orderedItem(line); ok {
		return indent + paint("38;5;75", num) + " " + r.inline(rest, style{})
	}
	return r.inline(line, style{})
}

// quote renders a block quote, including nested "> >" markers.
func (r Renderer) quote(line string) string {
	depth := 0
	s := strings.TrimLeft(line, " ")
	for strings.HasPrefix(s, ">") {
		depth++
		s = s[1:]
		if strings.HasPrefix(s, " ") {
			s = s[1:]
		}
	}
	if depth == 0 {
		return r.inline(line, style{})
	}
	prefix := strings.Repeat(paint("38;5;240", "│")+" ", depth)
	return prefix + r.inline(strings.TrimRight(s, " \t"),
		style{dim: true, italic: true, fg: "38;5;252"})
}

// headingColor returns the foreground color for a heading level (1..6).
func headingColor(level int) string {
	switch level {
	case 1:
		return "38;5;81" // bright cyan
	case 2:
		return "38;5;111"
	case 3:
		return "38;5;147"
	case 4:
		return "38;5;180"
	default:
		return "38;5;245"
	}
}

// heading parses an ATX heading ("## title"). Trailing closing hashes are
// dropped when separated by a space, as CommonMark requires.
func heading(line string) (level int, text string, ok bool) {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n < 1 || n > 6 {
		return 0, "", false
	}
	if n < len(line) && line[n] != ' ' && line[n] != '\t' {
		return 0, "", false
	}
	text = strings.TrimSpace(line[n:])
	if i := strings.Index(text, " #"); i >= 0 && strings.Trim(text[i:], " #") == "" {
		text = strings.TrimSpace(text[:i])
	}
	return n, text, true
}

// isRule reports whether line is a thematic break (---, ***, ___).
func isRule(line string) bool {
	t := strings.TrimSpace(line)
	if len(t) < 3 {
		return false
	}
	var ch byte
	n := 0
	for i := 0; i < len(t); i++ {
		switch t[i] {
		case ' ', '\t':
			continue
		case '-', '*', '_':
			if ch == 0 {
				ch = t[i]
			}
			if t[i] != ch {
				return false
			}
			n++
		default:
			return false
		}
	}
	return n >= 3
}

// listItem parses a bullet item ("- foo", "* foo", "+ foo") and converts a
// leading task checkbox to ☐/☑.
func listItem(line string) (bullet, rest, indent string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	indent = line[:len(line)-len(trimmed)]
	if len(trimmed) < 2 {
		return "", "", "", false
	}
	switch trimmed[0] {
	case '-', '*', '+':
	default:
		return "", "", "", false
	}
	if trimmed[1] != ' ' && trimmed[1] != '\t' {
		return "", "", "", false
	}
	rest = strings.TrimLeft(trimmed[2:], " \t")
	if strings.HasPrefix(rest, "[ ] ") {
		rest = "☐ " + rest[4:]
	} else if len(rest) >= 4 && strings.HasPrefix(rest, "[") && rest[2] == ']' && rest[3] == ' ' &&
		(rest[1] == 'x' || rest[1] == 'X') {
		rest = "☑ " + rest[4:]
	}
	return paint("38;5;75", "•"), rest, indent, true
}

// orderedItem parses an ordered list item ("1. foo" or "1) foo").
func orderedItem(line string) (num, rest, indent string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	indent = line[:len(line)-len(trimmed)]
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i == 0 || i+1 >= len(trimmed) {
		return "", "", "", false
	}
	if trimmed[i] != '.' && trimmed[i] != ')' {
		return "", "", "", false
	}
	if trimmed[i+1] != ' ' && trimmed[i+1] != '\t' {
		return "", "", "", false
	}
	rest = strings.TrimLeft(trimmed[i+1:], " \t")
	return trimmed[:i+1], rest, indent, true
}

// fenceStart parses an opening code fence (``` or ~~~) and its info string.
func fenceStart(line string) (marker, lang string, ok bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 {
		return "", "", false
	}
	c := trimmed[0]
	if c != '`' && c != '~' {
		return "", "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == c {
		n++
	}
	if n < 3 {
		return "", "", false
	}
	return trimmed[:n], strings.TrimSpace(trimmed[n:]), true
}

// fenceEnd reports whether line closes the fence opened with marker.
func fenceEnd(line, marker string) bool {
	t := strings.TrimSpace(line)
	if len(t) < len(marker) || t[0] != marker[0] {
		return false
	}
	n := 0
	for n < len(t) && t[n] == marker[0] {
		n++
	}
	return n >= len(marker) && strings.TrimSpace(t[n:]) == ""
}

// isTableStart reports whether lines[i] starts a pipe table, i.e. it is a row
// followed by a delimiter row.
func isTableStart(lines []string, i int) bool {
	if i+1 >= len(lines) || !strings.Contains(lines[i], "|") {
		return false
	}
	cells, ok := splitRow(lines[i+1])
	if !ok || len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		if !isDelimCell(c) {
			return false
		}
	}
	return true
}

// isDelimCell reports whether c is a table delimiter cell such as --- or :--:.
func isDelimCell(c string) bool {
	c = strings.TrimSpace(c)
	if c == "" {
		return false
	}
	if c[0] == ':' {
		c = c[1:]
	}
	if strings.HasSuffix(c, ":") {
		c = c[:len(c)-1]
	}
	if c == "" {
		return false
	}
	for i := 0; i < len(c); i++ {
		if c[i] != '-' {
			return false
		}
	}
	return true
}

// splitRow splits a pipe-table row into trimmed cells, honoring escaped \|.
func splitRow(line string) ([]string, bool) {
	t := strings.TrimSpace(line)
	if !strings.Contains(t, "|") {
		return nil, false
	}
	if strings.HasPrefix(t, "|") {
		t = t[1:]
	}
	if strings.HasSuffix(t, "|") {
		t = t[:len(t)-1]
	}
	var cells []string
	var cur strings.Builder
	for i := 0; i < len(t); i++ {
		if t[i] == '\\' && i+1 < len(t) && t[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if t[i] == '|' {
			cells = append(cells, strings.TrimSpace(cur.String()))
			cur.Reset()
			continue
		}
		cur.WriteByte(t[i])
	}
	cells = append(cells, strings.TrimSpace(cur.String()))
	return cells, true
}

// table renders the table starting at lines[i] and returns the rendered rows
// plus the index of the first line after it.
func (r Renderer) table(lines []string, i int) ([]string, int) {
	header, _ := splitRow(lines[i])
	ncols := len(header)
	delim, _ := splitRow(lines[i+1])
	if len(delim) > ncols {
		ncols = len(delim)
	}
	aligns := make([]int, ncols) // -1 left, 0 center, 1 right
	for c := 0; c < ncols; c++ {
		if c < len(delim) {
			left := strings.HasPrefix(strings.TrimSpace(delim[c]), ":")
			right := strings.HasSuffix(strings.TrimSpace(delim[c]), ":")
			switch {
			case right && !left:
				aligns[c] = 1
			case right && left:
				aligns[c] = 0
			default:
				aligns[c] = -1
			}
		} else {
			aligns[c] = -1
		}
	}

	var body [][]string
	j := i + 2
	for j < len(lines) {
		if strings.TrimSpace(lines[j]) == "" || !strings.Contains(lines[j], "|") {
			break
		}
		if _, _, ok := fenceStart(lines[j]); ok {
			break
		}
		cells, ok := splitRow(lines[j])
		if !ok {
			break
		}
		body = append(body, cells)
		j++
	}

	widths := make([]int, ncols)
	measure := func(cells []string) {
		for c := 0; c < ncols; c++ {
			if c < len(cells) {
				if w := runeLen(stripInline(cells[c])); w > widths[c] {
					widths[c] = w
				}
			}
		}
	}
	measure(header)
	for _, row := range body {
		measure(row)
	}
	for c := range widths {
		if widths[c] < 3 {
			widths[c] = 3
		}
	}

	pad := func(cells []string, st style) string {
		parts := make([]string, ncols)
		for c := 0; c < ncols; c++ {
			raw := ""
			if c < len(cells) {
				raw = cells[c]
			}
			parts[c] = r.cell(raw, widths[c], aligns[c], st)
		}
		return "  " + strings.Join(parts, " "+paint("38;5;240", "│")+" ")
	}

	rows := []string{pad(header, style{bold: true, fg: "38;5;81"})}
	var rule strings.Builder
	rule.WriteString("  ")
	for c := 0; c < ncols; c++ {
		rule.WriteString(paint("38;5;240", strings.Repeat("─", widths[c]+2)))
		if c+1 < ncols {
			rule.WriteString(paint("38;5;240", "┼"))
		}
	}
	rows = append(rows, rule.String())
	for _, row := range body {
		rows = append(rows, pad(row, style{}))
	}
	return rows, j
}

// cell renders and pads one table cell to width, honoring alignment.
func (r Renderer) cell(raw string, width, align int, st style) string {
	visible := runeLen(stripInline(raw))
	gap := width - visible
	if gap < 0 {
		gap = 0
	}
	text := r.inline(raw, st)
	switch align {
	case 1: // right
		return strings.Repeat(" ", gap) + text
	case 0: // center
		left := gap / 2
		return strings.Repeat(" ", left) + text + strings.Repeat(" ", gap-left)
	default:
		return text + strings.Repeat(" ", gap)
	}
}

// inline renders inline Markdown with base style st.
func (r Renderer) inline(s string, st style) string {
	var segs []segment
	scanSegments(s, st, &segs)
	var b strings.Builder
	for _, sg := range segs {
		b.WriteString(r.segment(sg))
	}
	return b.String()
}

// segment renders one styled run, including an OSC 8 hyperlink when set.
func (r Renderer) segment(sg segment) string {
	if sg.text == "" {
		return ""
	}
	code := sg.st.sgr()
	var b strings.Builder
	if sg.st.link != "" {
		b.WriteString("\x1b]8;;")
		b.WriteString(sanitizeLink(sg.st.link))
		b.WriteString("\x1b\\")
	}
	if code != "" {
		b.WriteString(code)
	}
	b.WriteString(sg.text)
	if code != "" {
		b.WriteString(reset)
	}
	if sg.st.link != "" {
		b.WriteString("\x1b]8;;\x1b\\")
	}
	return b.String()
}

// scanSegments splits s into styled runs. It recognizes escapes, code spans,
// emphasis, strikethrough, links and images.
func scanSegments(s string, st style, out *[]segment) {
	plain := 0
	flush := func(end int) {
		if end > plain {
			*out = append(*out, segment{text: s[plain:end], st: st})
		}
	}
	for i := 0; i < len(s); {
		switch {
		case s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			flush(i)
			*out = append(*out, segment{text: string(s[i+1]), st: st})
			i += 2
			plain = i
		case s[i] == '`':
			n := runLen(s, i, '`')
			if j := closeRun(s, i+n, n, '`'); j >= 0 {
				flush(i)
				code := st
				code.bold, code.italic, code.strike = false, false, false
				code.fg = "38;5;81"
				*out = append(*out, segment{text: s[i+n : j], st: code})
				i = j + n
				plain = i
			} else {
				i++
			}
		case strings.HasPrefix(s[i:], "***") || strings.HasPrefix(s[i:], "___"):
			delim := s[i : i+3]
			if j := strings.Index(s[i+3:], delim); j >= 0 && emphasisOK(s, i, i+3+j+3) {
				flush(i)
				inner := st
				inner.bold, inner.italic = true, true
				scanSegments(s[i+3:i+3+j], inner, out)
				i += 3 + j + 3
				plain = i
			} else {
				i++
			}
		case strings.HasPrefix(s[i:], "**") || strings.HasPrefix(s[i:], "__"):
			delim := s[i : i+2]
			if j := strings.Index(s[i+2:], delim); j >= 0 && emphasisOK(s, i, i+2+j+2) {
				flush(i)
				inner := st
				inner.bold = true
				scanSegments(s[i+2:i+2+j], inner, out)
				i += 2 + j + 2
				plain = i
			} else {
				i++
			}
		case s[i] == '*' || s[i] == '_':
			c := s[i]
			if j := indexByteAfter(s, i+1, c); j >= 0 && emphasisOK(s, i, j+1) {
				flush(i)
				inner := st
				inner.italic = true
				scanSegments(s[i+1:j], inner, out)
				i = j + 1
				plain = i
			} else {
				i++
			}
		case strings.HasPrefix(s[i:], "~~"):
			if j := strings.Index(s[i+2:], "~~"); j >= 0 {
				flush(i)
				inner := st
				inner.strike = true
				scanSegments(s[i+2:i+2+j], inner, out)
				i += 2 + j + 2
				plain = i
			} else {
				i++
			}
		case s[i] == '!' && i+1 < len(s) && s[i+1] == '[':
			if text, url, end, ok := parseLink(s, i+1); ok {
				flush(i)
				alt := text
				if alt == "" {
					alt = "image"
				}
				inner := st
				inner.fg = "38;5;75"
				inner.link = url
				*out = append(*out, segment{text: alt, st: inner})
				i = end
				plain = i
			} else {
				i++
			}
		case s[i] == '[':
			if text, url, end, ok := parseLink(s, i); ok {
				flush(i)
				inner := st
				inner.underline = true
				inner.fg = "38;5;75"
				inner.link = url
				scanSegments(text, inner, out)
				if url != "" && url != text {
					sub := st
					sub.dim = true
					sub.fg = "38;5;240"
					scanSegments(" ("+url+")", sub, out)
				}
				i = end
				plain = i
			} else {
				i++
			}
		case s[i] == '<':
			if text, url, end, ok := parseAutolink(s, i); ok {
				flush(i)
				inner := st
				inner.underline = true
				inner.fg = "38;5;75"
				inner.link = url
				*out = append(*out, segment{text: text, st: inner})
				i = end
				plain = i
			} else {
				i++
			}
		default:
			i++
		}
	}
	flush(len(s))
}

// parseLink parses a "[text](url)" link starting at the '[' at s[i]. It
// returns the closing index (one past the ')').
func parseLink(s string, i int) (text, url string, end int, ok bool) {
	if i >= len(s) || s[i] != '[' {
		return "", "", 0, false
	}
	depth := 0
	j := i
	for ; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				goto textEnd
			}
		}
	}
	return "", "", 0, false

textEnd:
	if j+1 >= len(s) || s[j+1] != '(' {
		return "", "", 0, false
	}
	depth = 1
	k := j + 2
	for ; k < len(s); k++ {
		switch s[k] {
		case '\\':
			k++
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				goto urlEnd
			}
		}
	}
	return "", "", 0, false

urlEnd:
	text = s[i+1 : j]
	url = strings.TrimSpace(s[j+2 : k])
	if sp := strings.IndexAny(url, " \t"); sp >= 0 {
		url = url[:sp] // drop an optional link title
	}
	return text, url, k + 1, true
}

// parseAutolink parses "<https://example.com>" at s[i].
func parseAutolink(s string, i int) (text, url string, end int, ok bool) {
	j := strings.IndexByte(s[i:], '>')
	if j < 0 {
		return "", "", 0, false
	}
	url = s[i+1 : i+j]
	if url == "" || strings.ContainsAny(url, " \t\n") {
		return "", "", 0, false
	}
	if !strings.Contains(url, "://") && !strings.HasPrefix(url, "mailto:") {
		return "", "", 0, false
	}
	return url, url, i + j + 1, true
}

// emphasisOK reports whether an emphasis delimiter spanning [start,end) is a
// valid opener/closer pair: no space just inside it, and (for underscores)
// word boundaries so identifiers like snake_case_name are left alone.
func emphasisOK(s string, start, end int) bool {
	c := s[start]
	n := 1
	for n < 3 && start+n < len(s) && s[start+n] == c {
		n++
	}
	if start+n >= len(s) || end-n <= start {
		return false
	}
	if unicode.IsSpace(runeAt(s, start+n)) || unicode.IsSpace(runeBefore(s, end-n)) {
		return false
	}
	if c == '_' {
		if start > 0 && isWordRune(runeBefore(s, start)) {
			return false
		}
		if end < len(s) && isWordRune(runeAt(s, end)) {
			return false
		}
	}
	return true
}

// runeAt decodes the rune at byte offset i, or returns a space at the end.
func runeAt(s string, i int) rune {
	if i >= len(s) {
		return ' '
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

// runeBefore decodes the rune ending at byte offset i, or returns a space at
// the start.
func runeBefore(s string, i int) rune {
	if i <= 0 {
		return ' '
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

// isWordRune reports whether r is an identifier character.
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// runLen counts the run of c starting at i.
func runLen(s string, i int, c byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == c {
		n++
	}
	return n
}

// closeRun finds the next run of exactly c repeated n times at or after i.
func closeRun(s string, i, n int, c byte) int {
	for j := i; j < len(s); {
		if s[j] != c {
			j++
			continue
		}
		m := runLen(s, j, c)
		if m == n {
			return j
		}
		j += m
	}
	return -1
}

// indexByteAfter returns the index of the next c at or after i.
func indexByteAfter(s string, i int, c byte) int {
	for j := i; j < len(s); j++ {
		if s[j] == c {
			return j
		}
	}
	return -1
}

// isASCIIPunct reports whether c is a backslash-escapable ASCII punctuation.
func isASCIIPunct(c byte) bool {
	switch {
	case c >= '!' && c <= '/':
		return true
	case c >= ':' && c <= '@':
		return true
	case c >= '[' && c <= '`':
		return true
	case c >= '{' && c <= '~':
		return true
	}
	return false
}

// paint wraps s in the given foreground SGR parameters.
func paint(sgr, s string) string {
	if s == "" {
		return ""
	}
	return "\x1b[" + sgr + "m" + s + reset
}

// stripInline returns s with inline Markdown markers removed.
func stripInline(s string) string {
	var segs []segment
	scanSegments(s, style{}, &segs)
	var b strings.Builder
	for _, sg := range segs {
		b.WriteString(sg.text)
	}
	return b.String()
}

// runeLen is the display width approximation: one per rune. Combining marks
// are ignored; this is good enough for terminal alignment.
func runeLen(s string) int {
	return len([]rune(s))
}

// sanitizeLink keeps control characters out of an OSC 8 sequence.
func sanitizeLink(url string) string {
	var b strings.Builder
	for _, r := range url {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
