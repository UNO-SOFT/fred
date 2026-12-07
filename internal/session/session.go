// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// Package session persists chat conversations as JSONL files under
// ~/.local/share/fred/sessions (or $XDG_DATA_HOME/fred/sessions).
//
// A session file is append-only: the first line is a header (id, creation
// time, model) and every following line is one normalized message. This
// makes sessions robust to crashes (a torn last line is detectable) and
// cheap to append (one Write per message, no rewrite).
package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/UNO-SOFT/fred/internal/provider"
)

// defaultDir is the session directory, honoring XDG_DATA_HOME.
func defaultDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "fred", "sessions")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "fred", "sessions")
}

// Store is a directory of session files.
type Store struct {
	dir string
}

// NewStore returns a Store rooted at dir, creating it if needed. Pass an
// empty dir to use the default data location.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		dir = defaultDir()
	}
	if dir == "" {
		return nil, fmt.Errorf("session: cannot determine session directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("session: create %s: %v", dir, err)
	}
	return &Store{dir: dir}, nil
}

// DefaultDir reports the default session directory ("" if undeterminable).
func DefaultDir() string { return defaultDir() }

// Dir returns the store's directory.
func (s *Store) Dir() string { return s.dir }

// path is the session file for id.
func (s *Store) path(id string) string {
	return filepath.Join(s.dir, id+".jsonl")
}

// validID checks a session id is safe to use as a file name.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// header is the first JSONL line of a session file.
type header struct {
	T       string    `json:"t"` // "header"
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Model   string    `json:"model,omitempty"`
}

// wireMessage is one JSONL message line.
type wireMessage struct {
	T          string         `json:"t"` // "msg"
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
}

type wireToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Create starts a new empty session and writes its header.
func (s *Store) Create(model string) (*Session, error) {
	id := newID()
	se := &Session{
		store: s,
		ID:    id,
		path:  s.path(id),
		model: model,
	}
	if err := se.writeHeader(); err != nil {
		return nil, err
	}
	return se, nil
}

// newID builds a sortable, file-safe session id: s-<unix-ts>-<rand>.
func newID() string {
	var b [3]byte
	_, _ = readRand(b[:])
	return fmt.Sprintf("s-%d-%02x%02x%02x", time.Now().Unix(), b[0], b[1], b[2])
}

// readRand fills buf with random bytes, preferring /dev/urandom. The id only
// needs to be unique, not cryptographically strong, so a clock mix is an
// acceptable fallback.
func readRand(buf []byte) (int, error) {
	if f, err := os.OpenFile("/dev/urandom", os.O_RDONLY, 0); err == nil {
		n, rerr := io.ReadFull(f, buf)
		f.Close()
		if rerr == nil {
			return n, nil
		}
	}
	t := time.Now().UnixNano()
	for i := range buf {
		buf[i] = byte(t >> (8 * (i % 8)))
	}
	return len(buf), nil
}

// Open loads an existing session by id.
func (s *Store) Open(id string) (*Session, error) {
	if !validID(id) {
		return nil, fmt.Errorf("session: invalid id %q", id)
	}
	p := s.path(id)
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("session: %v", err)
	}
	defer f.Close()

	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("session: read %s: %v", id, err)
	}
	lines := strings.Split(string(raw), "\n")

	se := &Session{store: s, ID: id, path: p}
	var sawHeader bool
	for i, rawline := range lines {
		line := strings.TrimSpace(rawline)
		if line == "" {
			continue
		}
		var m struct {
			T string `json:"t"`
		}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			// A torn append (the last line cut off by a crash) is tolerated:
			// no valid line can follow it. Any other corrupt line is a real
			// error and rejects the session.
			if !hasNonEmptyAfter(lines, i) {
				break
			}
			return nil, fmt.Errorf("session %s: corrupt line %d: %v", id, i+1, err)
		}
		if !sawHeader {
			if m.T != "header" {
				return nil, fmt.Errorf("session %s: first line is not a header", id)
			}
			var h header
			if err := json.Unmarshal([]byte(line), &h); err != nil {
				return nil, fmt.Errorf("session %s: bad header: %v", id, err)
			}
			se.Created = h.Created
			se.model = h.Model
			sawHeader = true
			continue
		}
		var wm wireMessage
		if err := json.Unmarshal([]byte(line), &wm); err != nil {
			return nil, fmt.Errorf("session %s: corrupt message line %d: %v", id, i+1, err)
		}
		se.msgs = append(se.msgs, toMessage(wm))
	}
	if !sawHeader {
		return nil, fmt.Errorf("session %s: empty or missing header", id)
	}
	if err := se.loadTodo(); err != nil {
		return nil, err
	}
	return se, nil
}

// hasNonEmptyAfter reports whether any line after index i is non-empty
// (ignoring whitespace). Used to distinguish a torn trailing line from a
// genuinely corrupt one in the middle of the file.
func hasNonEmptyAfter(lines []string, i int) bool {
	for j := i + 1; j < len(lines); j++ {
		if strings.TrimSpace(lines[j]) != "" {
			return true
		}
	}
	return false
}

// List returns summaries of all sessions, most recent first.
func (s *Store) List() ([]Summary, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("session: list: %v", err)
	}
	var out []Summary
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		if !validID(id) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Summary{
			ID:      id,
			Created: fi.ModTime(),
			Model:   s.peekModel(id),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// peekModel reads just the header of a session for its model name.
func (s *Store) peekModel(id string) string {
	f, err := os.Open(s.path(id))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return ""
	}
	var h header
	if err := json.Unmarshal(sc.Bytes(), &h); err != nil {
		return ""
	}
	return h.Model
}

// Summary is a short description of one session (for /resume listings).
type Summary struct {
	ID      string
	Created time.Time
	Model   string
}

// TodoItem is one entry of the session's task checklist. Status is
// "pending", "in_progress" or "completed".
type TodoItem struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

// Session is one open conversation.
type Session struct {
	Created time.Time
	store   *Store
	ID      string
	model   string
	path    string
	msgs    []provider.Message
	todo    []TodoItem
}

// NewEphemeral returns an in-memory session for a subagent: nothing is
// written to disk and the id is not resumable.
func NewEphemeral(model string) *Session {
	return &Session{
		Created: time.Now(),
		ID:      fmt.Sprintf("sub-%d", time.Now().UnixNano()),
		model:   model,
	}
}

// Messages returns the session's messages so far.
func (se *Session) Messages() []provider.Message { return se.msgs }

// Todo returns the session's task checklist.
func (se *Session) Todo() []TodoItem { return append([]TodoItem(nil), se.todo...) }

// FormatTodo renders a checklist for the model and the user.
func FormatTodo(items []TodoItem) string {
	if len(items) == 0 {
		return "(no todo items)"
	}
	var b strings.Builder
	for i, it := range items {
		mark := " "
		switch it.Status {
		case "completed":
			mark = "x"
		case "in_progress":
			mark = "~"
		}
		fmt.Fprintf(&b, "%d. [%s] %s\n", i+1, mark, it.Text)
	}
	return b.String()
}

// todoPath is the checklist file next to the session file.
func (se *Session) todoPath() string {
	return strings.TrimSuffix(se.path, ".jsonl") + ".todo.json"
}

// SetTodo replaces the task checklist and persists it next to the session
// (in memory only for an ephemeral session).
func (se *Session) SetTodo(items []TodoItem) error {
	if se.path == "" {
		se.todo = append([]TodoItem(nil), items...)
		return nil
	}
	b, err := json.Marshal(items)
	if err != nil {
		return fmt.Errorf("session: encode todo: %v", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(se.path), ".todo-*.json")
	if err != nil {
		return fmt.Errorf("session: write todo: %v", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("session: write todo: %v", err)
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return fmt.Errorf("session: write todo: %v", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("session: write todo: %v", err)
	}
	if err := os.Rename(name, se.todoPath()); err != nil {
		return fmt.Errorf("session: write todo: %v", err)
	}
	se.todo = append([]TodoItem(nil), items...)
	return nil
}

// loadTodo reads the persisted checklist, if any. A missing file is fine; a
// corrupt one is an error so the user notices rather than silently losing it.
func (se *Session) loadTodo() error {
	b, err := os.ReadFile(se.todoPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("session %s: read todo: %v", se.ID, err)
	}
	var items []TodoItem
	if err := json.Unmarshal(b, &items); err != nil {
		return fmt.Errorf("session %s: corrupt todo: %v", se.ID, err)
	}
	se.todo = items
	return nil
}

// Model reports the model recorded in the header.
func (se *Session) Model() string { return se.model }

// writeHeader (re)creates the file with just the header line.
func (se *Session) writeHeader() error {
	se.Created = time.Now()
	h := header{T: "header", ID: se.ID, Created: se.Created, Model: se.model}
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return os.WriteFile(se.path, append(b, '\n'), 0o600)
}

// toWire converts a message to its persisted form.
func toWire(m provider.Message) wireMessage {
	wm := wireMessage{
		T:          "msg",
		Role:       string(m.Role),
		Content:    m.Content,
		ToolCallID: m.ToolCallID,
	}
	for _, tc := range m.ToolCalls {
		wm.ToolCalls = append(wm.ToolCalls, wireToolCall{ID: tc.ID, Name: tc.Name, Arguments: tc.Arguments})
	}
	return wm
}

// Append records one message in memory and persists it (ephemeral sessions
// keep it in memory only).
func (se *Session) Append(m provider.Message) error {
	if se.path == "" {
		se.msgs = append(se.msgs, m)
		return nil
	}
	b, err := json.Marshal(toWire(m))
	if err != nil {
		return fmt.Errorf("session: encode message: %v", err)
	}
	f, err := os.OpenFile(se.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("session: append %s: %v", se.ID, err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("session: append %s: %v", se.ID, err)
	}
	se.msgs = append(se.msgs, m)
	return nil
}

// Clear wipes the conversation and the task checklist (the agent starts a
// fresh context), keeping the same session id.
func (se *Session) Clear() error {
	se.msgs = nil
	se.todo = nil
	if se.path == "" {
		return nil
	}
	if err := os.Remove(se.todoPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("session: clear todo: %v", err)
	}
	return se.writeHeader()
}

// Replace rewrites the conversation, keeping the same session id, creation
// time and model. It is used for compaction. The rewrite is atomic (temp file
// + rename), so a crash cannot leave a half-written session.
func (se *Session) Replace(msgs []provider.Message) error {
	if se.path == "" {
		se.msgs = append([]provider.Message(nil), msgs...)
		return nil
	}
	var b strings.Builder
	h, err := json.Marshal(header{T: "header", ID: se.ID, Created: se.Created, Model: se.model})
	if err != nil {
		return fmt.Errorf("session: encode header: %v", err)
	}
	b.Write(h)
	b.WriteByte('\n')
	for _, m := range msgs {
		wm, err := json.Marshal(toWire(m))
		if err != nil {
			return fmt.Errorf("session: encode message: %v", err)
		}
		b.Write(wm)
		b.WriteByte('\n')
	}

	tmp, err := os.CreateTemp(filepath.Dir(se.path), ".rewrite-*.jsonl")
	if err != nil {
		return fmt.Errorf("session: rewrite %s: %v", se.ID, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("session: rewrite %s: %v", se.ID, err)
	}
	if _, err := tmp.WriteString(b.String()); err != nil {
		tmp.Close()
		return fmt.Errorf("session: rewrite %s: %v", se.ID, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("session: rewrite %s: %v", se.ID, err)
	}
	if err := os.Rename(tmpName, se.path); err != nil {
		return fmt.Errorf("session: rewrite %s: %v", se.ID, err)
	}
	se.msgs = append([]provider.Message(nil), msgs...)
	return nil
}

func toMessage(wm wireMessage) provider.Message {
	m := provider.Message{
		Role:       provider.Role(wm.Role),
		Content:    wm.Content,
		ToolCallID: wm.ToolCallID,
	}
	for _, tc := range wm.ToolCalls {
		m.ToolCalls = append(m.ToolCalls, provider.ToolCall{ID: tc.ID, Name: tc.Name, Arguments: tc.Arguments})
	}
	return m
}
