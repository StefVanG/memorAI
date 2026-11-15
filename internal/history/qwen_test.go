package history

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const qwenFixtureSessionID = "q1-synthetic-0001"

func qwenFixture(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("testdata", "qwen", "proj", "chats", name)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	return p
}

func TestQwenParsesTurns(t *testing.T) {
	s, err := QwenCode().Parse(qwenFixture(t, "q1.jsonl"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// The thought part is recognized but carries no say: skipped.
	want := []Kind{User, Assistant, ToolCall, ToolResult}
	if len(s.Turns) != len(want) {
		t.Fatalf("got %d turns, want %d: %v", len(s.Turns), len(want), kinds(s.Turns))
	}
	for i, k := range want {
		if s.Turns[i].Kind != k {
			t.Errorf("turn %d kind = %q, want %q (all: %v)", i, s.Turns[i].Kind, k, kinds(s.Turns))
		}
	}
	if got := s.Turns[1].Text; got != "let me run the tests" {
		t.Errorf("turn 1 Text = %q, want the text part (the thought part is skipped)", got)
	}
	if got := s.Turns[2].Tool; got != "run_shell_command" {
		t.Errorf("turn 2 Tool = %q, want run_shell_command", got)
	}
	if n := s.Ignored["system"]; n != 2 {
		t.Errorf("Ignored[\"system\"] = %d, want 2", n)
	}
	if s.ID != qwenFixtureSessionID {
		t.Errorf("ID = %q, want %q", s.ID, qwenFixtureSessionID)
	}
	// Qwen Code has no origin marker (docs/history-formats.md,
	// "Session origin"): always interactive.
	if s.Origin != Interactive {
		t.Errorf("Origin = %q, want interactive", s.Origin)
	}
	if s.CWD != "/tmp/proj" {
		t.Errorf("CWD = %q, want /tmp/proj", s.CWD)
	}
	if s.GitBranch != "main" {
		t.Errorf("GitBranch = %q, want main", s.GitBranch)
	}
	if s.AgentVersion != "0.27.3" {
		t.Errorf("AgentVersion = %q, want 0.27.3", s.AgentVersion)
	}
	if s.Started != "2026-01-02T11:00:00.000Z" {
		t.Errorf("Started = %q, want the first timestamp", s.Started)
	}
	if s.Incomplete {
		t.Error("Incomplete = true, want false")
	}
	if s.Adapter != "qwen-code" {
		t.Errorf("Adapter = %q, want qwen-code", s.Adapter)
	}
}

func TestQwenUnknownTypeFails(t *testing.T) {
	_, err := QwenCode().Parse(qwenFixture(t, "qx.jsonl"))
	if err == nil || err.Error() != `unknown entry type "brand-new-type" at line 2` {
		t.Fatalf("err = %v, want %q", err, `unknown entry type "brand-new-type" at line 2`)
	}
}

func TestQwenUnknownPartFails(t *testing.T) {
	_, err := QwenCode().Parse(qwenFixture(t, "qpart.jsonl"))
	if err == nil || err.Error() != `unknown part at line 2` {
		t.Fatalf("err = %v, want %q", err, `unknown part at line 2`)
	}
}

func TestQwenMissingMessageFails(t *testing.T) {
	_, err := parseQwenReader(strings.NewReader(
		`{"type":"user","sessionId":"s","message":{"role":"user","parts":[{"text":"hello"}]}}` + "\n" +
			`{"type":"assistant","sessionId":"s"}` + "\n"))
	if err == nil || err.Error() != "missing message at line 2" {
		t.Fatalf("err = %v, want 'missing message at line 2'", err)
	}
}

func TestQwenIsSession(t *testing.T) {
	a := QwenCode()
	// Only .jsonl files whose parent dir is chats are sessions.
	if !a.IsSession(filepath.Join("/any/root", "proj", "chats", "q1.jsonl")) {
		t.Errorf("IsSession(chats/q1.jsonl) = false, want true")
	}
	for _, name := range []string{
		filepath.Join("proj", "chats", "q1.runtime.json"),
		filepath.Join("proj", "chats", "q1.worktree.json"),
		filepath.Join("proj", "meta.json"),
		filepath.Join("proj", "q1.jsonl"),
	} {
		if a.IsSession(filepath.Join("/any/root", name)) {
			t.Errorf("IsSession(%q) = true, want false", name)
		}
	}
}
