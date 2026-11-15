package history

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

const claudeAdapterName = "claude-code"

// claudeIgnored are the entry types Claude Code writes as metadata,
// carried verbatim from docs/history-formats.md. A release that adds
// a type absent from both the turn carriers and this list fails the
// session visibly (design §7): it is neither skipped nor indexed half.
var claudeIgnored = map[string]bool{
	"attachment":            true,
	"system":                true,
	"api-request":           true,
	"api-request-blob":      true,
	"api-request-shape":     true,
	"atis-latch":            true,
	"mode":                  true,
	"permission-mode":       true,
	"last-prompt":           true,
	"session-owner":         true,
	"queue-operation":       true,
	"file-history-snapshot": true,
	"file-history-delta":    true,
	"ai-title":              true,
	"agent-name":            true,
	"tools-used":            true,
	"pr-link":               true,
	"isolation-latch":       true,
	"bridge-session":        true,
	"cost-state":            true,
	"continued-in":          true,
	"history-suppression":   true,
	"summary":               true,
}

// claudeMetaPrefixes mark harness-injected text in a user turn
// (docs/history-formats.md). Text starting with one is meta and is
// never attributed to the user.
var claudeMetaPrefixes = []string{
	"<system-reminder>",
	"<task-notification>",
	"<local-command-caveat>",
	"<local-command-stdout>",
	"<command-name>",
	"<command-message>",
	"<fork-boilerplate>",
}

type claudeAdapter struct{}

// ClaudeCode returns the Claude Code adapter (files:
// ~/.claude/projects/<dir>/<sessionId>.jsonl and the subagent files
// under <sessionId>/subagents/, docs/history-formats.md).
func ClaudeCode() Adapter { return claudeAdapter{} }

func (claudeAdapter) Name() string { return claudeAdapterName }

func (claudeAdapter) IsSession(path string) bool {
	return strings.HasSuffix(path, ".jsonl")
}

// claudeEntry is the per-line envelope (docs/history-formats.md):
// only the fields the doc names are decoded. Unknown extra fields
// are fine; unknown entry types are not.
type claudeEntry struct {
	Type             string           `json:"type"`
	SessionID        string           `json:"sessionId"`
	AgentID          string           `json:"agentId"`
	Timestamp        string           `json:"timestamp"`
	CWD              string           `json:"cwd"`
	GitBranch        string           `json:"gitBranch"`
	Version          string           `json:"version"`
	Entrypoint       string           `json:"entrypoint"`
	IsMeta           bool             `json:"isMeta"`
	IsCompactSummary bool             `json:"isCompactSummary"`
	Message          *json.RawMessage `json:"message"`
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// claudeBlock carries only the fields the adapters read: type, text,
// tool_use's name, tool_result's is_error.
type claudeBlock struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Name    string `json:"name"`
	IsError bool   `json:"is_error"`
}

func (claudeAdapter) Parse(path string) (Session, error) {
	f, err := openSession(path)
	if err != nil {
		return Session{}, err
	}
	defer f.Close()
	return parseClaudeReaderAt(f, path)
}

// parseClaudeReader normalizes one Claude Code session stream; the
// reader seam lets tests parse from in-memory strings.
func parseClaudeReader(r io.Reader) (Session, error) {
	return parseClaudeReaderAt(r, "")
}

func parseClaudeReaderAt(r io.Reader, path string) (Session, error) {
	p := claudeParse{
		session:   Session{Adapter: claudeAdapterName, Path: path, Ignored: map[string]int{}},
		sessionID: "",
	}
	h := sha256.New()
	incomplete, err := readLines(r, func(n int, line []byte) error {
		// Every accepted line, plus its newline, feeds the digest;
		// a dropped incomplete tail never reaches here.
		h.Write(line)
		h.Write([]byte{'\n'})
		return p.line(n, line)
	})
	if err != nil {
		return Session{}, err
	}
	p.session.Incomplete = incomplete
	p.session.Digest = hex.EncodeToString(h.Sum(nil))
	if p.sessionID == "" {
		return Session{}, errNoSessionID
	}
	// A file under a subagents/ dir is a subagent session: without
	// an agentId it would parse with the parent's identity and
	// interactive origin, so it fails visibly.
	if filepath.Base(filepath.Dir(path)) == "subagents" && p.agentID == "" {
		return Session{}, errors.New("missing agentId")
	}
	// A subagent file carries the parent's sessionId plus an
	// agentId; the identity must differ, or coverage would treat
	// subagent and parent as one session.
	if p.agentID != "" {
		p.sessionID += "/" + p.agentID
	}
	p.session.ID = p.sessionID
	// Session origin (docs/history-formats.md, "Session origin"):
	// a subagent file is subagent, a session started through the SDK
	// (entrypoint sdk-*) is delegated, everything else interactive.
	switch {
	case p.agentID != "":
		p.session.Origin = Subagent
	case strings.HasPrefix(p.entrypoint, "sdk-"):
		p.session.Origin = Delegated
	default:
		p.session.Origin = Interactive
	}
	return p.session, nil
}

type claudeParse struct {
	session    Session
	sessionID  string
	agentID    string
	entrypoint string
}

func (p *claudeParse) line(n int, raw []byte) error {
	var e claudeEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return fmt.Errorf("invalid JSON at line %d", n)
	}
	p.envelope(e)
	switch e.Type {
	case "user":
		return p.user(n, e)
	case "assistant":
		return p.assistant(n, e)
	}
	if claudeIgnored[e.Type] {
		p.session.Ignored[e.Type]++
		return nil
	}
	return fmt.Errorf("unknown entry type %q at line %d", safeValue(e.Type), n)
}

// envelope fills the session's identity and envelope fields from the
// first entry that carries them.
func (p *claudeParse) envelope(e claudeEntry) {
	if p.sessionID == "" {
		p.sessionID = e.SessionID
	}
	if p.agentID == "" {
		p.agentID = e.AgentID
	}
	if p.entrypoint == "" {
		p.entrypoint = e.Entrypoint
	}
	if p.session.CWD == "" {
		p.session.CWD = e.CWD
	}
	if p.session.GitBranch == "" {
		p.session.GitBranch = e.GitBranch
	}
	if p.session.AgentVersion == "" {
		p.session.AgentVersion = e.Version
	}
	if p.session.Started == "" {
		p.session.Started = e.Timestamp
	}
}

// message decodes the carrier's required message field.
func message(raw *json.RawMessage, n int) (claudeMessage, error) {
	if raw == nil {
		return claudeMessage{}, fmt.Errorf("missing message at line %d", n)
	}
	var m claudeMessage
	if err := json.Unmarshal(*raw, &m); err != nil {
		return claudeMessage{}, fmt.Errorf("invalid JSON at line %d", n)
	}
	return m, nil
}

// splitContent splits a message.content, a string or an array of
// blocks (docs/history-formats.md). A missing or null content fails
// the session: an explicitly empty array is allowed (zero turns).
func splitContent(raw json.RawMessage, n int) (string, []claudeBlock, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil, fmt.Errorf("missing content at line %d", n)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil, nil
	}
	var blocks []claudeBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return "", blocks, nil
	}
	return "", nil, fmt.Errorf("unknown content at line %d", n)
}

func (p *claudeParse) user(n int, e claudeEntry) error {
	m, err := message(e.Message, n)
	if err != nil {
		return err
	}
	if m.Role != "user" {
		return fmt.Errorf("unknown role %q at line %d", safeValue(m.Role), n)
	}
	text, blocks, err := splitContent(m.Content, n)
	if err != nil {
		return err
	}
	if e.IsCompactSummary {
		p.turn(n, e.Timestamp, Summary, summaryText(text, blocks))
		return nil
	}
	if len(blocks) == 0 {
		kind := User
		if e.IsMeta || hasMetaPrefix(text) {
			kind = Meta
		}
		p.turn(n, e.Timestamp, kind, text)
		return nil
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			kind := User
			if e.IsMeta || hasMetaPrefix(b.Text) {
				kind = Meta
			}
			p.turn(n, e.Timestamp, kind, b.Text)
		case "tool_result":
			p.session.Turns = append(p.session.Turns, Turn{
				Line: n, Time: e.Timestamp, Kind: ToolResult, IsError: b.IsError,
			})
		case "image", "document":
			// Recognized blocks that carry no say: skipped, like thinking.
		default:
			return fmt.Errorf("unknown block type %q at line %d", safeValue(b.Type), n)
		}
	}
	return nil
}

func (p *claudeParse) assistant(n int, e claudeEntry) error {
	m, err := message(e.Message, n)
	if err != nil {
		return err
	}
	if m.Role != "assistant" {
		return fmt.Errorf("unknown role %q at line %d", safeValue(m.Role), n)
	}
	_, blocks, err := splitContent(m.Content, n)
	if err != nil {
		return err
	}
	if blocks == nil {
		// The doc gives assistant content as an array of blocks.
		return fmt.Errorf("unknown content at line %d", n)
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			p.turn(n, e.Timestamp, Assistant, b.Text)
		case "tool_use":
			p.session.Turns = append(p.session.Turns, Turn{
				Line: n, Time: e.Timestamp, Kind: ToolCall, Tool: b.Name,
			})
		case "thinking", "tool_addition":
			// Recognized, not what was said: skipped.
		default:
			return fmt.Errorf("unknown block type %q at line %d", safeValue(b.Type), n)
		}
	}
	return nil
}

func (p *claudeParse) turn(lineNo int, time string, kind Kind, text string) {
	p.session.Turns = append(p.session.Turns, Turn{
		Line: lineNo, Time: time, Kind: kind, Text: text,
	})
}

// summaryText returns a compact-summary entry's text: the string
// content as is, or the text blocks joined.
func summaryText(s string, blocks []claudeBlock) string {
	if s != "" {
		return s
	}
	var texts []string
	for _, b := range blocks {
		if b.Type == "text" {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func hasMetaPrefix(s string) bool {
	for _, p := range claudeMetaPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
