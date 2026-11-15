package history

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

const qwenAdapterName = "qwen-code"

// qwenIgnored are the entry types Qwen Code writes as metadata,
// carried verbatim from docs/history-formats.md. A release that adds
// a type absent from both the turn carriers and this list fails the
// session visibly (design §7): it is neither skipped nor indexed
// half. system is ignored as a whole; its subtypes (ui_telemetry,
// chat_compression, …) are recorded in the doc and need no learning.
var qwenIgnored = map[string]bool{
	"system": true,
}

type qwenAdapter struct{}

// QwenCode returns the Qwen Code adapter (files:
// ~/.qwen/projects/<project-dir>/chats/<session-uuid>.jsonl,
// docs/history-formats.md).
func QwenCode() Adapter { return qwenAdapter{} }

func (qwenAdapter) Name() string { return qwenAdapterName }

// IsSession is a .jsonl file whose parent dir is chats; the other
// files in and around that tree (*.runtime.json, *.worktree.json,
// meta.json) are not sessions (docs/history-formats.md).
func (qwenAdapter) IsSession(path string) bool {
	b := filepath.Base(path)
	return strings.HasSuffix(b, ".jsonl") && filepath.Base(filepath.Dir(path)) == "chats"
}

func (qwenAdapter) Parse(path string) (Session, error) {
	f, err := openSession(path)
	if err != nil {
		return Session{}, err
	}
	defer f.Close()
	return parseQwenReaderAt(f, path)
}

// parseQwenReader normalizes one Qwen Code session stream; the
// reader seam lets tests parse from in-memory strings.
func parseQwenReader(r io.Reader) (Session, error) {
	return parseQwenReaderAt(r, "")
}

func parseQwenReaderAt(r io.Reader, path string) (Session, error) {
	p := qwenParse{
		session: Session{Adapter: qwenAdapterName, Path: path, Ignored: map[string]int{}},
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
	p.session.ID = p.sessionID
	// Qwen Code has no origin marker (docs/history-formats.md,
	// "Session origin"): every session is interactive.
	p.session.Origin = Interactive
	return p.session, nil
}

// qwenEntry is the per-line envelope (docs/history-formats.md):
// only the fields the doc names are decoded. Unknown extra fields
// are fine; unknown entry types are not.
type qwenEntry struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	Timestamp string `json:"timestamp"`
	CWD       string `json:"cwd"`
	GitBranch string `json:"gitBranch"`
	Version   string `json:"version"`
	// Provenance is a user entry's origin: real_user (the person
	// typed or pasted it) or system (harness text such as
	// <task-notification> blocks). It is user-entry-only.
	Provenance string           `json:"provenance"`
	Message    *json.RawMessage `json:"message"`
}

// qwenMessage is a carrier's required message field.
type qwenMessage struct {
	Role  string            `json:"role"`
	Parts []json.RawMessage `json:"parts"`
}

// qwenPart carries only the fields the adapter reads. The pointers
// mark which of the three part kinds the part has — text,
// functionCall, functionResponse; a part with none of them fails
// the session (design §7).
type qwenPart struct {
	Text             *string           `json:"text"`
	Thought          bool              `json:"thought"`
	FunctionCall     *qwenFunctionCall `json:"functionCall"`
	FunctionResponse *json.RawMessage  `json:"functionResponse"`
}

// qwenFunctionCall is a part's functionCall: only the tool name is
// read (id and args are not).
type qwenFunctionCall struct {
	Name string `json:"name"`
}

type qwenParse struct {
	session   Session
	sessionID string
}

func (p *qwenParse) line(n int, raw []byte) error {
	var e qwenEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return fmt.Errorf("invalid JSON at line %d", n)
	}
	p.envelope(e)
	switch e.Type {
	case "user":
		return p.user(n, e)
	case "assistant":
		return p.assistant(n, e)
	case "tool_result":
		return p.toolResult(n, e)
	}
	if qwenIgnored[e.Type] {
		p.session.Ignored[e.Type]++
		return nil
	}
	return fmt.Errorf("unknown entry type %q at line %d", safeValue(e.Type), n)
}

// envelope fills the session's identity and envelope fields from the
// first entry that carries them.
func (p *qwenParse) envelope(e qwenEntry) {
	if p.sessionID == "" {
		p.sessionID = e.SessionID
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

// decodeQwenMessage decodes the carrier's required message field.
func decodeQwenMessage(raw *json.RawMessage, n int) (qwenMessage, error) {
	if raw == nil {
		return qwenMessage{}, fmt.Errorf("missing message at line %d", n)
	}
	var m qwenMessage
	if err := json.Unmarshal(*raw, &m); err != nil {
		return qwenMessage{}, fmt.Errorf("invalid JSON at line %d", n)
	}
	return m, nil
}

// user normalizes a user entry: its provenance decides whose words
// its text parts are (docs/history-formats.md, Qwen Code) —
// real_user is the person's, system is harness text (task
// notifications, …) and so meta; any other value, or a missing
// provenance, fails the session (design §7).
func (p *qwenParse) user(n int, e qwenEntry) error {
	m, err := decodeQwenMessage(e.Message, n)
	if err != nil {
		return err
	}
	if m.Role != "user" {
		return fmt.Errorf("unknown role %q at line %d", safeValue(m.Role), n)
	}
	var kind Kind
	switch e.Provenance {
	case "real_user":
		kind = User
	case "system":
		kind = Meta
	default:
		return fmt.Errorf("unknown provenance %q at line %d", safeValue(e.Provenance), n)
	}
	return p.parts(n, e.Timestamp, m, kind)
}

func (p *qwenParse) assistant(n int, e qwenEntry) error {
	m, err := decodeQwenMessage(e.Message, n)
	if err != nil {
		return err
	}
	if m.Role != "model" {
		return fmt.Errorf("unknown role %q at line %d", safeValue(m.Role), n)
	}
	return p.parts(n, e.Timestamp, m, Assistant)
}

// toolResult reads a tool_result entry's parts. Only functionResponse
// parts are named in the doc; any other part kind (a text part
// included) would record tool output as the user's words, so it
// fails the session visibly (design §7).
func (p *qwenParse) toolResult(n int, e qwenEntry) error {
	m, err := decodeQwenMessage(e.Message, n)
	if err != nil {
		return err
	}
	if m.Parts == nil {
		return fmt.Errorf("missing parts at line %d", n)
	}
	for i := range m.Parts {
		var part qwenPart
		if err := json.Unmarshal(m.Parts[i], &part); err != nil {
			return fmt.Errorf("invalid JSON at line %d", n)
		}
		if part.FunctionResponse == nil {
			return fmt.Errorf("unknown part at line %d", n)
		}
		p.session.Turns = append(p.session.Turns, Turn{
			Line: n, Time: e.Timestamp, Kind: ToolResult,
		})
	}
	return nil
}

// parts normalizes one Qwen message's parts: a text part is a turn
// of textKind (a part with thought: true is not what was said and is
// skipped), a functionCall part a tool_call, a functionResponse part
// a tool_result. A part with none of the three keys fails the
// session (design §7).
func (p *qwenParse) parts(n int, ts string, m qwenMessage, textKind Kind) error {
	if m.Parts == nil {
		return fmt.Errorf("missing parts at line %d", n)
	}
	for i := range m.Parts {
		var part qwenPart
		if err := json.Unmarshal(m.Parts[i], &part); err != nil {
			return fmt.Errorf("invalid JSON at line %d", n)
		}
		switch {
		case part.Text != nil:
			if part.Thought {
				// Recognized, not what was said: skipped.
				continue
			}
			p.turn(n, ts, textKind, *part.Text)
		case part.FunctionCall != nil:
			p.session.Turns = append(p.session.Turns, Turn{
				Line: n, Time: ts, Kind: ToolCall, Tool: part.FunctionCall.Name,
			})
		case part.FunctionResponse != nil:
			p.session.Turns = append(p.session.Turns, Turn{
				Line: n, Time: ts, Kind: ToolResult,
			})
		default:
			return fmt.Errorf("unknown part at line %d", n)
		}
	}
	return nil
}

func (p *qwenParse) turn(lineNo int, time string, kind Kind, text string) {
	p.session.Turns = append(p.session.Turns, Turn{
		Line: lineNo, Time: time, Kind: kind, Text: text,
	})
}
