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

	"github.com/klauspost/compress/zstd"
)

const codexAdapterName = "codex"

// maxDecodedBytes caps the decoded size of a zstd-compressed session
// at the ingest boundary (design §8): a stream decoding more fails
// the session as "decoded size over limit". Tests lower it and
// restore it with t.Cleanup.
var maxDecodedBytes int64 = 1 << 30

// codexIgnored are the entry types Codex CLI writes as metadata,
// carried verbatim from docs/history-formats.md. A release that adds
// a type absent from both the turn carriers and this list fails the
// session visibly (design §7). session_meta is not here: the first
// one carries the identity, later ones are counted in
// Ignored["session_meta"].
var codexIgnored = map[string]bool{
	"turn_context":                       true,
	"event_msg":                          true,
	"token_usage_record":                 true,
	"world_state":                        true,
	"inter_agent_communication_metadata": true,
}

// codexMetaPrefixes mark harness-injected text in a user message
// (docs/history-formats.md). An input_text starting with one is meta
// and is never attributed to the user. A <task> block is user text,
// not harness text: it is not a prefix here.
var codexMetaPrefixes = []string{
	"# AGENTS.md instructions",
	"<environment_context>",
	"<recommended_plugins>",
	"<guardian_tool_descriptions>",
	"<subagent_notification>",
	"<turn_aborted>",
	"<skill>",
	"<external_codex_apps_open_page>",
}

type codexAdapter struct{}

// Codex returns the Codex CLI adapter (files:
// ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl, most of them
// compressed as rollout-*.jsonl.zst, and ~/.codex/archived_sessions/,
// docs/history-formats.md).
func Codex() Adapter { return codexAdapter{} }

func (codexAdapter) Name() string { return codexAdapterName }

func (codexAdapter) IsSession(path string) bool {
	b := filepath.Base(path)
	return strings.HasPrefix(b, "rollout-") &&
		(strings.HasSuffix(b, ".jsonl") || strings.HasSuffix(b, ".jsonl.zst"))
}

func (codexAdapter) Parse(path string) (Session, error) {
	f, err := openSession(path)
	if err != nil {
		return Session{}, err
	}
	defer f.Close()
	if strings.HasSuffix(path, ".zst") {
		d, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return Session{}, err
		}
		defer d.Close()
		// The cap is on decoded bytes; plain files are capped
		// per line by readLines.
		return parseCodexReaderAt(&cappedReader{r: d, limit: maxDecodedBytes}, path)
	}
	return parseCodexReaderAt(f, path)
}

// cappedReader counts the bytes read from r and fails once the
// decoded size exceeds limit (design §8).
type cappedReader struct {
	r     io.Reader
	read  int64
	limit int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read > c.limit {
		return 0, errors.New("decoded size over limit")
	}
	return n, err
}

// parseCodexReader normalizes one Codex CLI session stream; the
// reader seam lets tests parse from in-memory strings.
func parseCodexReader(r io.Reader) (Session, error) {
	return parseCodexReaderAt(r, "")
}

func parseCodexReaderAt(r io.Reader, path string) (Session, error) {
	p := codexParse{
		session: Session{Adapter: codexAdapterName, Path: path, Ignored: map[string]int{}},
	}
	h := sha256.New()
	incomplete, err := readLines(r, func(n int, line []byte) error {
		// Every accepted decoded line, plus its newline, feeds the
		// digest; a dropped incomplete tail never reaches here. The
		// compressed copy of the same content yields the same bytes.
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
	return p.session, nil
}

// codexEntry is the per-line envelope (docs/history-formats.md):
// timestamp, type, payload. Only the fields the doc names are
// decoded.
type codexEntry struct {
	Timestamp string           `json:"timestamp"`
	Type      string           `json:"type"`
	Payload   *json.RawMessage `json:"payload"`
}

// codexSessionMeta carries the session's identity, envelope fields
// and origin markers (docs/history-formats.md). Source is a string
// in most files and a JSON object in some, so it stays raw.
type codexSessionMeta struct {
	ID         string          `json:"id"`
	CWD        string          `json:"cwd"`
	CLIVersion string          `json:"cli_version"`
	Originator string          `json:"originator"`
	Source     json.RawMessage `json:"source"`
	Git        struct {
		Branch string `json:"branch"`
	} `json:"git"`
}

// codexItem is a response_item payload: only the fields the
// adapters read.
type codexItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	Name    string          `json:"name"`
}

// codexBlock carries only the fields the adapters read: type, text.
type codexBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexParse struct {
	session   Session
	sessionID string
	metaSeen  bool
}

func (p *codexParse) line(n int, raw []byte) error {
	var e codexEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return fmt.Errorf("invalid JSON at line %d", n)
	}
	if p.session.Started == "" && e.Timestamp != "" {
		p.session.Started = e.Timestamp
	}
	switch e.Type {
	case "session_meta":
		return p.sessionMeta(n, e)
	case "response_item":
		return p.responseItem(n, e.Payload, e.Timestamp)
	case "compacted":
		return p.compacted(n, e.Payload, e.Timestamp)
	}
	if codexIgnored[e.Type] {
		p.session.Ignored[e.Type]++
		return nil
	}
	return fmt.Errorf("unknown entry type %q at line %d", e.Type, n)
}

// sessionMeta reads the identity, envelope fields and origin from
// the first session_meta; a resumed session appends later ones,
// which are ignored and counted.
func (p *codexParse) sessionMeta(n int, e codexEntry) error {
	if e.Payload == nil {
		return fmt.Errorf("missing payload at line %d", n)
	}
	if p.metaSeen {
		p.session.Ignored["session_meta"]++
		return nil
	}
	p.metaSeen = true
	var m codexSessionMeta
	if err := json.Unmarshal(*e.Payload, &m); err != nil {
		return fmt.Errorf("invalid JSON at line %d", n)
	}
	p.sessionID = m.ID
	if p.session.CWD == "" {
		p.session.CWD = m.CWD
	}
	if p.session.AgentVersion == "" {
		p.session.AgentVersion = m.CLIVersion
	}
	if p.session.GitBranch == "" {
		p.session.GitBranch = m.Git.Branch
	}
	p.session.Origin = codexOrigin(m.Source, m.Originator)
	return nil
}

// codexOrigin derives the session origin from the first
// session_meta (docs/history-formats.md, "Session origin"): a
// subagent object source is a subagent session, an "exec" source or
// a "Claude Code" originator a delegated one, everything else
// interactive.
func codexOrigin(source json.RawMessage, originator string) Origin {
	var obj map[string]json.RawMessage
	if json.Unmarshal(source, &obj) == nil {
		if _, ok := obj["subagent"]; ok {
			return Subagent
		}
	}
	var s string
	if json.Unmarshal(source, &s) == nil && s == "exec" {
		return Delegated
	}
	if originator == "Claude Code" {
		return Delegated
	}
	return Interactive
}

// compacted is a compaction written by the Codex harness
// (docs/history-formats.md): payload.message is the summary text;
// payload.replacement_history repeats earlier turns and is ignored,
// window_id is optional. An empty message writes no turn.
func (p *codexParse) compacted(n int, raw *json.RawMessage, ts string) error {
	if raw == nil {
		return fmt.Errorf("missing payload at line %d", n)
	}
	var c struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(*raw, &c); err != nil {
		return fmt.Errorf("invalid JSON at line %d", n)
	}
	if c.Message != "" {
		p.turn(n, ts, Summary, c.Message)
	}
	return nil
}

func (p *codexParse) responseItem(n int, raw *json.RawMessage, ts string) error {
	if raw == nil {
		return fmt.Errorf("missing payload at line %d", n)
	}
	var item codexItem
	if err := json.Unmarshal(*raw, &item); err != nil {
		return fmt.Errorf("invalid JSON at line %d", n)
	}
	switch item.Type {
	case "message":
		return p.message(n, item, ts)
	case "agent_message":
		return p.agentMessage(n, item, ts)
	case "function_call", "custom_tool_call":
		p.session.Turns = append(p.session.Turns, Turn{
			Line: n, Time: ts, Kind: ToolCall, Tool: item.Name,
		})
		return nil
	case "function_call_output", "custom_tool_call_output":
		p.session.Turns = append(p.session.Turns, Turn{
			Line: n, Time: ts, Kind: ToolResult,
		})
		return nil
	case "web_search_call":
		p.session.Turns = append(p.session.Turns, Turn{
			Line: n, Time: ts, Kind: ToolCall, Tool: "web_search",
		})
		return nil
	case "tool_search_call":
		p.session.Turns = append(p.session.Turns, Turn{
			Line: n, Time: ts, Kind: ToolCall, Tool: "tool_search",
		})
		return nil
	case "tool_search_output":
		p.session.Turns = append(p.session.Turns, Turn{
			Line: n, Time: ts, Kind: ToolResult,
		})
		return nil
	case "additional_tools", "compaction":
		// Tool definitions and encrypted compaction state: metadata.
		p.session.Ignored["response_item/"+item.Type]++
		return nil
	case "reasoning":
		// Recognized, not what was said: skipped.
		return nil
	}
	return fmt.Errorf("unknown entry type %q at line %d", "response_item/"+item.Type, n)
}

func (p *codexParse) message(n int, item codexItem, ts string) error {
	switch item.Role {
	case "developer":
		// Harness system instructions: skipped.
		return nil
	case "user":
		blocks, err := codexContent(item.Content, n)
		if err != nil {
			return err
		}
		for _, b := range blocks {
			switch b.Type {
			case "input_text":
				kind := User
				if hasCodexMetaPrefix(b.Text) {
					kind = Meta
				}
				p.turn(n, ts, kind, b.Text)
			case "input_image":
				// Recognized block that carries no say: skipped.
			default:
				return fmt.Errorf("unknown block type %q at line %d", b.Type, n)
			}
		}
		return nil
	case "assistant":
		blocks, err := codexContent(item.Content, n)
		if err != nil {
			return err
		}
		for _, b := range blocks {
			switch b.Type {
			case "output_text":
				p.turn(n, ts, Assistant, b.Text)
			default:
				return fmt.Errorf("unknown block type %q at line %d", b.Type, n)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown role %q at line %d", item.Role, n)
}

// agentMessage is a response_item carrying a message between Codex
// agents (docs/history-formats.md): one meta turn per input_text
// block (another agent's text, never the user's); encrypted_content
// blocks are skipped; any other block type fails as usual.
func (p *codexParse) agentMessage(n int, item codexItem, ts string) error {
	blocks, err := codexContent(item.Content, n)
	if err != nil {
		return err
	}
	for _, b := range blocks {
		switch b.Type {
		case "input_text":
			p.turn(n, ts, Meta, b.Text)
		case "encrypted_content":
			// Encrypted inter-agent state: skipped.
		default:
			return fmt.Errorf("unknown block type %q at line %d", b.Type, n)
		}
	}
	return nil
}

// codexContent decodes a message or agent_message content: an array
// of blocks (docs/history-formats.md).
func codexContent(raw json.RawMessage, n int) ([]codexBlock, error) {
	var blocks []codexBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, fmt.Errorf("unknown content at line %d", n)
	}
	return blocks, nil
}

func (p *codexParse) turn(lineNo int, time string, kind Kind, text string) {
	p.session.Turns = append(p.session.Turns, Turn{
		Line: lineNo, Time: time, Kind: kind, Text: text,
	})
}

func hasCodexMetaPrefix(s string) bool {
	for _, p := range codexMetaPrefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
