package history

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const codexFixtureID = "codex-synthetic-0001"

func codexFixture(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("testdata", "codex", "2026", "01", "02", name)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	return p
}

func TestCodexParsesTurns(t *testing.T) {
	s, err := Codex().Parse(codexFixture(t, "rollout-a.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// developer and reasoning are recognized but carry no say: skipped.
	want := []Kind{Meta, Meta, User, Assistant, ToolCall, ToolResult, ToolCall, ToolResult}
	if len(s.Turns) != len(want) {
		t.Fatalf("got %d turns, want %d: %v", len(s.Turns), len(want), kinds(s.Turns))
	}
	for i, k := range want {
		if s.Turns[i].Kind != k {
			t.Errorf("turn %d kind = %q, want %q (all: %v)", i, s.Turns[i].Kind, k, kinds(s.Turns))
		}
	}
	if got := s.Turns[4].Tool; got != "shell" {
		t.Errorf("function_call turn Tool = %q, want %q", got, "shell")
	}
	if got := s.Turns[6].Tool; got != "apply_patch" {
		t.Errorf("custom_tool_call turn Tool = %q, want %q", got, "apply_patch")
	}
	if s.ID != codexFixtureID {
		t.Errorf("ID = %q, want %q", s.ID, codexFixtureID)
	}
	if s.CWD != "/tmp/proj" {
		t.Errorf("CWD = %q, want /tmp/proj", s.CWD)
	}
	if s.GitBranch != "main" {
		t.Errorf("GitBranch = %q, want main", s.GitBranch)
	}
	if s.AgentVersion != "0.169.0" {
		t.Errorf("AgentVersion = %q, want 0.169.0", s.AgentVersion)
	}
	if s.Started != "2026-01-02T08:00:00.000Z" {
		t.Errorf("Started = %q, want the first timestamp", s.Started)
	}
	if s.Adapter != "codex" {
		t.Errorf("Adapter = %q, want codex", s.Adapter)
	}
	if s.Incomplete {
		t.Error("Incomplete = true, want false")
	}
	for typ, want := range map[string]int{
		"turn_context":       1,
		"event_msg":          2,
		"token_usage_record": 1,
		// The first session_meta is the identity carrier, not ignored.
		"session_meta": 0,
	} {
		if n := s.Ignored[typ]; n != want {
			t.Errorf("Ignored[%q] = %d, want %d", typ, n, want)
		}
	}
}

func TestCodexNewEntryTypes(t *testing.T) {
	s, err := Codex().Parse(codexFixture(t, "rollout-newtypes.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// compacted's empty message writes no turn; the five new harness
	// tags are meta; <task> stays user text.
	want := []Kind{ToolCall, ToolCall, ToolResult, Summary, Meta, Meta, Meta, Meta, Meta, User}
	if len(s.Turns) != len(want) {
		t.Fatalf("got %d turns, want %d: %v", len(s.Turns), len(want), kinds(s.Turns))
	}
	for i, k := range want {
		if s.Turns[i].Kind != k {
			t.Errorf("turn %d kind = %q, want %q (all: %v)", i, s.Turns[i].Kind, k, kinds(s.Turns))
		}
	}
	if got := s.Turns[0].Tool; got != "web_search" {
		t.Errorf("web_search_call turn Tool = %q, want web_search", got)
	}
	if got := s.Turns[1].Tool; got != "tool_search" {
		t.Errorf("tool_search_call turn Tool = %q, want tool_search", got)
	}
	if got := s.Turns[3].Text; got != "synthetic compaction summary" {
		t.Errorf("summary turn Text = %q, want the compacted payload.message", got)
	}
	if got := s.Turns[9].Text; got != "<task>summarize the repo</task>" {
		t.Errorf("<task> turn Text = %q, want the task text (a <task> is user text, not meta)", got)
	}
	for typ, wantN := range map[string]int{
		"inter_agent_communication_metadata": 1,
		"response_item/additional_tools":     1,
		"response_item/compaction":           1,
		// A configuration change (reasoning effort): metadata,
		// counted like the other response_item metadata.
		"response_item/configuration_update": 1,
		// The first session_meta is the identity carrier, not ignored.
		"session_meta": 0,
	} {
		if n := s.Ignored[typ]; n != wantN {
			t.Errorf("Ignored[%q] = %d, want %d", typ, n, wantN)
		}
	}
	if s.Origin != Interactive {
		t.Errorf("Origin = %q, want interactive (no source, no delegated originator)", s.Origin)
	}
}

func TestCodexAgentMessage(t *testing.T) {
	s, err := Codex().Parse(codexFixture(t, "rollout-agentmsg.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// An agent_message is text between Codex agents: one meta turn
	// per input_text block, never the user's words; the
	// encrypted_content block is skipped.
	want := []Kind{Meta, Meta}
	if len(s.Turns) != len(want) {
		t.Fatalf("got %d turns, want %d: %v", len(s.Turns), len(want), kinds(s.Turns))
	}
	for i, k := range want {
		if s.Turns[i].Kind != k {
			t.Errorf("turn %d kind = %q, want %q (all: %v)", i, s.Turns[i].Kind, k, kinds(s.Turns))
		}
	}
	if got := s.Turns[0].Text; got != "check the flaky test before rerunning" {
		t.Errorf("turn 0 Text = %q, want the first input_text", got)
	}
	if got := s.Turns[1].Text; got != "rerun with -count=1" {
		t.Errorf("turn 1 Text = %q, want the second input_text", got)
	}
	if s.ID != "codex-synthetic-agentmsg" {
		t.Errorf("ID = %q, want codex-synthetic-agentmsg", s.ID)
	}

	// Any other block type inside an agent_message fails as usual.
	metaLine := `{"timestamp":"2026-01-02T12:00:00.000Z","type":"session_meta","payload":{"id":"codex-synthetic-agentmsg-bad"}}`
	badLine := `{"timestamp":"2026-01-02T12:00:01.000Z","type":"response_item","payload":{"type":"agent_message","author":"agent-a","recipient":"agent-b","content":[{"type":"hologram"}]}}`
	_, err = parseCodexReader(strings.NewReader(metaLine + "\n" + badLine + "\n"))
	if err == nil || err.Error() != `unknown block type "hologram" at line 2` {
		t.Fatalf("err = %v, want %q", err, `unknown block type "hologram" at line 2`)
	}
}

func TestCodexOrigin(t *testing.T) {
	cases := []struct {
		name string
		meta string
		want Origin
	}{
		{"subagent source object", `{"id":"c1","source":{"subagent":{"agent_id":"a1"}}}`, Subagent},
		{"exec source", `{"id":"c2","source":"exec"}`, Delegated},
		{"claude code originator", `{"id":"c3","originator":"Claude Code"}`, Delegated},
		{"plain cli", `{"id":"c4","source":"cli"}`, Interactive},
		// The rules are ordered: a subagent object source wins over a
		// delegated originator.
		{"subagent object wins over originator", `{"id":"c5","source":{"subagent":{"agent_id":"a1"}},"originator":"Claude Code"}`, Subagent},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			line := `{"timestamp":"2026-01-02T08:00:00.000Z","type":"session_meta","payload":` + c.meta + `}`
			s, err := parseCodexReader(strings.NewReader(line + "\n"))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if s.Origin != c.want {
				t.Errorf("Origin = %q, want %q", s.Origin, c.want)
			}
		})
	}
}

func TestCodexIsSession(t *testing.T) {
	a := Codex()
	for _, name := range []string{"rollout-2026-01-02T08-00-00-00000000-0000.jsonl", "rollout-2026-01-02T08-00-00-00000000-0000.jsonl.zst"} {
		if !a.IsSession(filepath.Join("/any/root", name)) {
			t.Errorf("IsSession(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"rollout-a.json", "notes.md", "other-rollout.jsonl", "rollout-a.jsonl.zstx"} {
		if a.IsSession(filepath.Join("/any/root", name)) {
			t.Errorf("IsSession(%q) = true, want false", name)
		}
	}
}

func TestCodexZstdMatchesPlain(t *testing.T) {
	a := Codex()
	plain, err := a.Parse(codexFixture(t, "rollout-a.jsonl"))
	if err != nil {
		t.Fatalf("Parse plain: %v", err)
	}
	// The compressed copy: same content, zstd-compressed in a temp dir
	// (binary fixtures are not committed).
	data, err := os.ReadFile(codexFixture(t, "rollout-a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	zst := filepath.Join(t.TempDir(), "rollout-b.jsonl.zst")
	if err := os.WriteFile(zst, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	comp, err := a.Parse(zst)
	if err != nil {
		t.Fatalf("Parse zstd: %v", err)
	}
	if len(comp.Turns) != len(plain.Turns) {
		t.Fatalf("got %d turns, want %d: %v", len(comp.Turns), len(plain.Turns), kinds(comp.Turns))
	}
	for i := range plain.Turns {
		p, c := plain.Turns[i], comp.Turns[i]
		if p.Line != c.Line || p.Time != c.Time || p.Kind != c.Kind || p.Text != c.Text || p.Tool != c.Tool || p.IsError != c.IsError {
			t.Errorf("turn %d differs: plain = %+v, zstd = %+v", i, p, c)
		}
	}
	if comp.ID != plain.ID {
		t.Errorf("ID = %q, want %q", comp.ID, plain.ID)
	}
	if comp.Digest != plain.Digest {
		t.Errorf("Digest = %q, want the plain file's %q (digest is over decoded bytes)", comp.Digest, plain.Digest)
	}
}

func TestCodexUnknownRoleFails(t *testing.T) {
	_, err := Codex().Parse(codexFixture(t, "rollout-badrole.jsonl"))
	if err == nil || err.Error() != `unknown role "oracle" at line 2` {
		t.Fatalf("err = %v, want %q", err, `unknown role "oracle" at line 2`)
	}
}

func TestCodexUnknownItemFails(t *testing.T) {
	_, err := Codex().Parse(codexFixture(t, "rollout-unknown.jsonl"))
	if err == nil || err.Error() != `unknown entry type "response_item/brand-new-item" at line 3` {
		t.Fatalf("err = %v, want %q", err, `unknown entry type "response_item/brand-new-item" at line 3`)
	}
}

func TestCodexDecodedSizeCap(t *testing.T) {
	old := maxDecodedBytes
	maxDecodedBytes = 1 << 20
	t.Cleanup(func() { maxDecodedBytes = old })

	// A zstd stream whose decoded size (about 1.4 MiB) exceeds the
	// lowered 1 MiB cap; zstd compresses the repetition well.
	var plain bytes.Buffer
	pad := strings.Repeat("x", 400)
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&plain, `{"timestamp":"2026-01-02T08:00:00.000Z","type":"turn_context","payload":{"pad":%q}}`+"\n", pad)
	}
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	zst := filepath.Join(t.TempDir(), "rollout-cap.jsonl.zst")
	if err := os.WriteFile(zst, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Codex().Parse(zst)
	if err == nil || err.Error() != "session over size limit" {
		t.Fatalf("err = %v, want 'session over size limit'", err)
	}
}

func TestCodexMissingContentFails(t *testing.T) {
	// A message (or agent_message) whose content is missing or null
	// fails the session visibly: a release that moves the text to
	// another field must not lose it silently (design §7).
	meta := `{"timestamp":"2026-01-02T08:00:00.000Z","type":"session_meta","payload":{"id":"c-missing"}}`
	_, err := parseCodexReader(strings.NewReader(meta + "\n" +
		`{"timestamp":"2026-01-02T08:00:01.000Z","type":"response_item","payload":{"type":"message","role":"user","content":null}}` + "\n"))
	if err == nil || err.Error() != "missing content at line 2" {
		t.Fatalf("err = %v, want 'missing content at line 2'", err)
	}
	_, err = parseCodexReader(strings.NewReader(meta + "\n" +
		`{"timestamp":"2026-01-02T08:00:01.000Z","type":"response_item","payload":{"type":"agent_message","author":"a","recipient":"b"}}` + "\n"))
	if err == nil || err.Error() != "missing content at line 2" {
		t.Fatalf("err = %v, want 'missing content at line 2'", err)
	}
	// An explicitly empty content array stays allowed: zero turns.
	s, err := parseCodexReader(strings.NewReader(meta + "\n" +
		`{"timestamp":"2026-01-02T08:00:01.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[]}}` + "\n"))
	if err != nil || len(s.Turns) != 0 {
		t.Fatalf("err = %v, turns = %d, want nil, 0", err, len(s.Turns))
	}
}

func TestCodexNoSessionMeta(t *testing.T) {
	_, err := parseCodexReader(strings.NewReader(`{"timestamp":"2026-01-02T08:00:00.000Z","type":"turn_context","payload":{}}` + "\n"))
	if err == nil || err.Error() != "no session id" {
		t.Fatalf("err = %v, want 'no session id'", err)
	}
}
