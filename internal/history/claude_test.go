package history

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const claudeFixtureSessionID = "c8f1a2b4-3d5e-4f6a-8b7c-9d0e1f2a3b4c"

func TestClaudeParsesTurns(t *testing.T) {
	s, err := ClaudeCode().Parse(claudeFixture(t, "s1.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := []Kind{User, Meta, Meta, User, ToolResult, Meta, Assistant, ToolCall, Summary}
	if len(s.Turns) != len(want) {
		t.Fatalf("got %d turns, want %d: %v", len(s.Turns), len(want), kinds(s.Turns))
	}
	for i, k := range want {
		if s.Turns[i].Kind != k {
			t.Errorf("turn %d kind = %q, want %q (all: %v)", i, s.Turns[i].Kind, k, kinds(s.Turns))
			break
		}
	}
	if !s.Turns[4].IsError {
		t.Error("tool_result turn IsError = false, want true")
	}
	if got := s.Turns[7].Tool; got != "shell" {
		t.Errorf("tool_call turn Tool = %q, want %q", got, "shell")
	}
	for _, typ := range []string{"attachment", "system", "last-prompt", "file-history-snapshot"} {
		if n := s.Ignored[typ]; n != 1 {
			t.Errorf("Ignored[%q] = %d, want 1", typ, n)
		}
	}
	if s.ID != claudeFixtureSessionID {
		t.Errorf("ID = %q, want %q", s.ID, claudeFixtureSessionID)
	}
	if s.CWD != "/tmp/proj" {
		t.Errorf("CWD = %q, want /tmp/proj", s.CWD)
	}
	if s.GitBranch != "main" {
		t.Errorf("GitBranch = %q, want main", s.GitBranch)
	}
	if s.AgentVersion != "2.1.325" {
		t.Errorf("AgentVersion = %q, want 2.1.325", s.AgentVersion)
	}
	if s.Started != "2026-01-02T09:00:00.000Z" {
		t.Errorf("Started = %q, want the first timestamp", s.Started)
	}
	if s.Incomplete {
		t.Error("Incomplete = true, want false")
	}
	if s.Adapter != "claude-code" {
		t.Errorf("Adapter = %q, want claude-code", s.Adapter)
	}
}

func TestClaudeSubagentIdentity(t *testing.T) {
	a := ClaudeCode()
	parent, err := a.Parse(claudeFixture(t, "s1.jsonl"))
	if err != nil {
		t.Fatalf("Parse parent: %v", err)
	}
	sub, err := a.Parse(claudeFixture(t, "s1/subagents/agent-a1.jsonl"))
	if err != nil {
		t.Fatalf("Parse subagent: %v", err)
	}
	wantID := claudeFixtureSessionID + "/a1"
	if sub.ID != wantID {
		t.Fatalf("subagent ID = %q, want %q", sub.ID, wantID)
	}
	if sub.Fingerprint() != "claude-code:"+wantID {
		t.Errorf("subagent Fingerprint = %q, want %q", sub.Fingerprint(), "claude-code:"+wantID)
	}
	if sub.Fingerprint() == parent.Fingerprint() {
		t.Error("subagent fingerprint equals the parent's: coverage would treat them as one session")
	}
}

func TestClaudeSubagentRequiresAgentID(t *testing.T) {
	// A file under a subagents/ dir is a subagent session: without
	// an agentId it would parse with the parent's identity and
	// interactive origin, so it fails visibly.
	data, err := os.ReadFile(claudeFixture(t, "s1/subagents/agent-a1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	stripped := bytes.ReplaceAll(data, []byte(`"agentId":"a1",`), nil)
	if bytes.Equal(stripped, data) {
		t.Fatal("fixture copy still carries agentId")
	}
	subdir := filepath.Join(t.TempDir(), "subagents")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	subpath := filepath.Join(subdir, "agent-a1.jsonl")
	if err := os.WriteFile(subpath, stripped, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ClaudeCode().Parse(subpath)
	if err == nil || err.Error() != "missing agentId" {
		t.Fatalf("err = %v, want 'missing agentId'", err)
	}
}

func TestClaudeMissingContentFails(t *testing.T) {
	// A user/assistant message whose content is missing or null
	// fails the session visibly: a release that moves the text to
	// another field must not lose it silently (design §7).
	_, err := parseClaudeReader(strings.NewReader(
		`{"type":"user","sessionId":"s","message":{"role":"user"}}` + "\n"))
	if err == nil || err.Error() != "missing content at line 1" {
		t.Fatalf("err = %v, want 'missing content at line 1'", err)
	}
	_, err = parseClaudeReader(strings.NewReader(
		`{"type":"assistant","sessionId":"s","message":{"role":"assistant","content":null}}` + "\n"))
	if err == nil || err.Error() != "missing content at line 1" {
		t.Fatalf("err = %v, want 'missing content at line 1'", err)
	}
	// An explicitly empty content array stays allowed: zero turns.
	s, err := parseClaudeReader(strings.NewReader(
		`{"type":"assistant","sessionId":"s","message":{"role":"assistant","content":[]}}` + "\n"))
	if err != nil || len(s.Turns) != 0 {
		t.Fatalf("err = %v, turns = %d, want nil, 0", err, len(s.Turns))
	}
}

func TestClaudeOrigin(t *testing.T) {
	a := ClaudeCode()
	// A subagent file carries the parent's sessionId plus an agentId.
	sub, err := a.Parse(claudeFixture(t, "s1/subagents/agent-a1.jsonl"))
	if err != nil {
		t.Fatalf("Parse subagent: %v", err)
	}
	if sub.Origin != Subagent {
		t.Errorf("subagent Origin = %q, want subagent", sub.Origin)
	}
	// A program-started session: the envelope's entrypoint starts with sdk-.
	sdk, err := a.Parse(claudeFixture(t, "sdk.jsonl"))
	if err != nil {
		t.Fatalf("Parse sdk: %v", err)
	}
	if sdk.Origin != Delegated {
		t.Errorf("sdk Origin = %q, want delegated", sdk.Origin)
	}
	// A plain interactive session: no agentId, no sdk- entrypoint.
	s1, err := a.Parse(claudeFixture(t, "s1.jsonl"))
	if err != nil {
		t.Fatalf("Parse s1: %v", err)
	}
	if s1.Origin != Interactive {
		t.Errorf("s1 Origin = %q, want interactive", s1.Origin)
	}
}

func TestClaudeForkBoilerplateIsMeta(t *testing.T) {
	// Claude Code injects <fork-boilerplate> as a forked subagent's
	// first user turn: harness text, never the user's words.
	s, err := ClaudeCode().Parse(claudeFixture(t, "s1/subagents/agent-a1.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := []Kind{Meta, User, Assistant}
	if len(s.Turns) != len(want) {
		t.Fatalf("got %d turns, want %d: %v", len(s.Turns), len(want), kinds(s.Turns))
	}
	for i, k := range want {
		if s.Turns[i].Kind != k {
			t.Errorf("turn %d kind = %q, want %q (all: %v)", i, s.Turns[i].Kind, k, kinds(s.Turns))
		}
	}
}

func TestClaudeUnknownTypeFails(t *testing.T) {
	_, err := ClaudeCode().Parse(claudeFixture(t, "unknown.jsonl"))
	if err == nil || err.Error() != `unknown entry type "brand-new-type" at line 2` {
		t.Fatalf("err = %v, want %q", err, `unknown entry type "brand-new-type" at line 2`)
	}
}

func TestClaudeIncompleteTail(t *testing.T) {
	s, err := ClaudeCode().Parse(claudeFixture(t, "tail.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(s.Turns) != 2 {
		t.Fatalf("got %d turns, want 2 (the cut tail is dropped, not a failure)", len(s.Turns))
	}
	if !s.Incomplete {
		t.Error("Incomplete = false, want true")
	}

	// From strings:
	userLine := `{"type":"user","sessionId":"s","message":{"role":"user","content":"hello"}}`
	cutLine := `{"type":"user","sessionId":"s","message":{"role":"user","content":"cut`

	// A cut line that is not the last line fails.
	_, err = parseClaudeReader(strings.NewReader(userLine + "\n" + cutLine + "\n" + userLine + "\n"))
	if err == nil || err.Error() != "invalid JSON at line 2" {
		t.Fatalf("err = %v, want 'invalid JSON at line 2'", err)
	}
	// A valid last line without a newline is kept and the session is complete.
	s, err = parseClaudeReader(strings.NewReader(userLine + "\n" + userLine))
	if err != nil || s.Incomplete || len(s.Turns) != 2 {
		t.Fatalf("err = %v, Incomplete = %v, turns = %d, want nil, false, 2", err, s.Incomplete, len(s.Turns))
	}
	// An invalid last line with a trailing newline fails.
	_, err = parseClaudeReader(strings.NewReader(userLine + "\n" + cutLine + "\n"))
	if err == nil || err.Error() != "invalid JSON at line 2" {
		t.Fatalf("err = %v, want 'invalid JSON at line 2'", err)
	}
}

func TestClaudeUnknownBlockFails(t *testing.T) {
	_, err := ClaudeCode().Parse(claudeFixture(t, "badblock.jsonl"))
	if err == nil || err.Error() != `unknown block type "hologram" at line 1` {
		t.Fatalf("err = %v, want %q", err, `unknown block type "hologram" at line 1`)
	}
}

func TestClaudeNoSessionID(t *testing.T) {
	_, err := parseClaudeReader(strings.NewReader(`{"type":"user","message":{"role":"user","content":"hello"}}` + "\n"))
	if err == nil || err.Error() != "no session id" {
		t.Fatalf("err = %v, want 'no session id'", err)
	}
}

func TestDigest(t *testing.T) {
	a := ClaudeCode()
	first, err := a.Parse(claudeFixture(t, "s1.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	again, err := a.Parse(claudeFixture(t, "s1.jsonl"))
	if err != nil {
		t.Fatalf("Parse again: %v", err)
	}
	if first.Digest == "" {
		t.Fatal("Digest is empty")
	}
	if first.Digest != again.Digest {
		t.Errorf("Digest differs across parses: %q vs %q", first.Digest, again.Digest)
	}

	// A copy that grew a valid turn: different Digest, same Fingerprint.
	grown := filepath.Join(t.TempDir(), "s1.jsonl")
	data, err := os.ReadFile(claudeFixture(t, "s1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	extra := `{"type":"user","sessionId":"c8f1a2b4-3d5e-4f6a-8b7c-9d0e1f2a3b4c","uuid":"66666666-0000-4000-8000-000000000012","timestamp":"2026-01-02T09:02:00.000Z","cwd":"/tmp/proj","gitBranch":"main","version":"2.1.325","message":{"role":"user","content":"one more turn"}}`
	// The fixture ends with a newline: append the extra line directly.
	if err := os.WriteFile(grown, append(data, []byte(extra+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	more, err := a.Parse(grown)
	if err != nil {
		t.Fatalf("Parse grown: %v", err)
	}
	if more.Digest == first.Digest {
		t.Error("Digest unchanged after a turn was appended")
	}
	if more.Fingerprint() != first.Fingerprint() {
		t.Errorf("Fingerprint changed: %q vs %q", more.Fingerprint(), first.Fingerprint())
	}
}

func claudeFixture(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("testdata", "claude", "proj", name)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	return p
}

func kinds(turns []Turn) []Kind {
	out := make([]Kind, len(turns))
	for i, tr := range turns {
		out[i] = tr.Kind
	}
	return out
}
