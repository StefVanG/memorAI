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
	// The thought part is recognized but carries no say: skipped; the
	// system-provenance user entry is harness text, never the user's words.
	want := []Kind{User, Meta, Assistant, ToolCall, ToolResult}
	if len(s.Turns) != len(want) {
		t.Fatalf("got %d turns, want %d: %v", len(s.Turns), len(want), kinds(s.Turns))
	}
	for i, k := range want {
		if s.Turns[i].Kind != k {
			t.Errorf("turn %d kind = %q, want %q (all: %v)", i, s.Turns[i].Kind, k, kinds(s.Turns))
		}
	}
	if got := s.Turns[1].Text; got != "<task-notification>background task finished</task-notification>" {
		t.Errorf("turn 1 Text = %q, want the system-provenance harness text", got)
	}
	if got := s.Turns[2].Text; got != "let me run the tests" {
		t.Errorf("turn 2 Text = %q, want the text part (the thought part is skipped)", got)
	}
	if got := s.Turns[3].Tool; got != "run_shell_command" {
		t.Errorf("turn 3 Tool = %q, want run_shell_command", got)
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

func TestQwenProvenance(t *testing.T) {
	// A user entry's provenance decides whose words its text is
	// (docs/history-formats.md, Qwen Code): real_user is the person,
	// system is the harness (task notifications, …); any other value,
	// or a missing one, fails the session visibly.
	t.Run("real_user and system", func(t *testing.T) {
		s, err := parseQwenReader(strings.NewReader(
			`{"type":"user","sessionId":"s","provenance":"real_user","message":{"role":"user","parts":[{"text":"typed"}]}}` + "\n" +
				`{"type":"user","sessionId":"s","provenance":"system","message":{"role":"user","parts":[{"text":"harness"}]}}` + "\n"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if len(s.Turns) != 2 {
			t.Fatalf("got %d turns, want 2: %v", len(s.Turns), kinds(s.Turns))
		}
		if s.Turns[0].Kind != User {
			t.Errorf("turn 0 kind = %q, want user (provenance real_user)", s.Turns[0].Kind)
		}
		if s.Turns[1].Kind != Meta {
			t.Errorf("turn 1 kind = %q, want meta (provenance system)", s.Turns[1].Kind)
		}
	})
	t.Run("unknown value fails", func(t *testing.T) {
		_, err := parseQwenReader(strings.NewReader(
			`{"type":"user","sessionId":"s","provenance":"delegated","message":{"role":"user","parts":[{"text":"x"}]}}` + "\n"))
		if err == nil || err.Error() != `unknown provenance "delegated" at line 1` {
			t.Fatalf("err = %v, want unknown provenance \"delegated\" at line 1", err)
		}
	})
	t.Run("missing fails", func(t *testing.T) {
		// A missing provenance is an empty value: not identifier-
		// shaped, so the error quotes <unprintable>, never file
		// text.
		_, err := parseQwenReader(strings.NewReader(
			`{"type":"user","sessionId":"s","message":{"role":"user","parts":[{"text":"x"}]}}` + "\n"))
		if err == nil || err.Error() != `unknown provenance "<unprintable>" at line 1` {
			t.Fatalf("err = %v, want unknown provenance \"<unprintable>\" at line 1", err)
		}
	})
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

func TestQwenToolResultOnlyFunctionResponse(t *testing.T) {
	// A tool_result entry carries only functionResponse parts
	// (docs/history-formats.md): a text part would record tool
	// output as the user's words, so any other part kind fails
	// visibly (design §7).
	_, err := parseQwenReader(strings.NewReader(
		`{"type":"tool_result","sessionId":"s","message":{"parts":[{"text":"the tool output"}]}}` + "\n"))
	if err == nil || err.Error() != "unknown part at line 1" {
		t.Fatalf("err = %v, want 'unknown part at line 1'", err)
	}
	// A functionResponse part parses as before.
	s, err := parseQwenReader(strings.NewReader(
		`{"type":"tool_result","sessionId":"s","message":{"parts":[{"functionResponse":{"id":"c1","name":"run","response":{"output":"ok"}}}]}}` + "\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(s.Turns) != 1 || s.Turns[0].Kind != ToolResult {
		t.Fatalf("turns = %v, want one tool_result", kinds(s.Turns))
	}
}

func TestQwenMissingPartsFails(t *testing.T) {
	// A user/assistant/tool_result message whose parts are missing
	// or null fails the session visibly: a release that moves the
	// text to another field must not lose it silently (design §7).
	_, err := parseQwenReader(strings.NewReader(
		`{"type":"user","sessionId":"s","provenance":"real_user","message":{"role":"user"}}` + "\n"))
	if err == nil || err.Error() != "missing parts at line 1" {
		t.Fatalf("err = %v, want 'missing parts at line 1'", err)
	}
	_, err = parseQwenReader(strings.NewReader(
		`{"type":"assistant","sessionId":"s","message":{"role":"model","parts":null}}` + "\n"))
	if err == nil || err.Error() != "missing parts at line 1" {
		t.Fatalf("err = %v, want 'missing parts at line 1'", err)
	}
	_, err = parseQwenReader(strings.NewReader(
		`{"type":"tool_result","sessionId":"s","message":{"parts":null}}` + "\n"))
	if err == nil || err.Error() != "missing parts at line 1" {
		t.Fatalf("err = %v, want 'missing parts at line 1'", err)
	}
	// An explicitly empty parts array stays allowed: zero turns.
	s, err := parseQwenReader(strings.NewReader(
		`{"type":"user","sessionId":"s","provenance":"real_user","message":{"role":"user","parts":[]}}` + "\n"))
	if err != nil || len(s.Turns) != 0 {
		t.Fatalf("err = %v, turns = %d, want nil, 0", err, len(s.Turns))
	}
}

func TestQwenMissingMessageFails(t *testing.T) {
	_, err := parseQwenReader(strings.NewReader(
		`{"type":"user","sessionId":"s","provenance":"real_user","message":{"role":"user","parts":[{"text":"hello"}]}}` + "\n" +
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
