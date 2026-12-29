// connect_d1_cli_test.go: v1 plan D1 task 2 — the connect CLI with
// the six tools: --status lists them all, a tool with no sightings
// says "waiting for first session" (review focus 5), a connected
// sighting of pi's client shows connected ✓, and a tool without a
// skill action prints no skill part.
package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/sightings"
)

// TestCLIConnectStatusSixTools (D1 task 2): --status reports every
// detected tool: the waiting line for a tool that never ran, the
// connected ✓ for pi's sighting, and no skill part for the tools
// without a skill action.
func TestCLIConnectStatusSixTools(t *testing.T) {
	now := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	// One connected sighting under pi's client name.
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	if err := d.WriteSighting(context.Background(), "pi", sightings.Connected, "global",
		now.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("WriteSighting: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close the store: %v", err)
	}
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME",
		"OPENCODE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "VIBE_HOME"} {
		t.Setenv(k, "")
	}
	defer statusEnv(t, home, fhome)()

	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "--status"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("connect --status exited %d: %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	for _, tool := range []string{"claude-code", "codex", "qwen-code", "opencode", "pi", "mistral-vibe"} {
		if _, ok := findStatusLine(s, tool); !ok {
			t.Errorf("status has no line for %s:\n%s", tool, s)
		}
	}
	// pi: the connected sighting shows ✓; pi does not inject the
	// instructions, so receiving still waits.
	pi := findStatusLineOrFatal(t, s, "pi")
	if !strings.Contains(pi, "connected ✓") {
		t.Errorf("pi status line lacks 'connected ✓':\n%s", pi)
	}
	if !strings.Contains(pi, "receiving: waiting for first session") {
		t.Errorf("pi status line lacks the waiting receiving line:\n%s", pi)
	}
	// opencode: never ran — both checks wait, no error.
	oc := findStatusLineOrFatal(t, s, "opencode")
	if !strings.Contains(oc, "connected: waiting for first session") {
		t.Errorf("opencode status line lacks 'connected: waiting for first session':\n%s", oc)
	}
	if !strings.Contains(oc, "receiving: waiting for first session") {
		t.Errorf("opencode status line lacks 'receiving: waiting for first session':\n%s", oc)
	}
	// The tools without a skill action print no skill part at all —
	// not the state, not an error.
	for _, tool := range []string{"opencode", "pi", "mistral-vibe"} {
		line := findStatusLineOrFatal(t, s, tool)
		if strings.Contains(line, "skill") {
			t.Errorf("%s status line carries a skill part, want none:\n%s", tool, line)
		}
	}
	// The second line of a no-skill tool is the indented used part
	// only.
	// The column fits the longest id printed (mistral-vibe, 12), so
	// every tool's lines line up: the first part starts at 14, the
	// second line is indented 14.
	_, ocSecond, _ := cutStatusLine(oc)
	if want := strings.Repeat(" ", 14) + "used: no calls in 7 days"; ocSecond != want {
		t.Errorf("opencode second line = %q, want %q", ocSecond, want)
	}
	for _, tool := range []string{"claude-code", "opencode", "mistral-vibe"} {
		first, second, _ := cutStatusLine(findStatusLineOrFatal(t, s, tool))
		if len(first) < 14 || first[12:14] != "  " || first[14] == ' ' {
			t.Errorf("%s first line is not aligned at column 14: %q", tool, first)
		}
		if !strings.HasPrefix(second, strings.Repeat(" ", 14)) || second[14] == ' ' {
			t.Errorf("%s second line is not indented 14: %q", tool, second)
		}
	}
	if strings.Contains(s, "no skill action") {
		t.Errorf("the status leaks the no-skill-action error:\n%s", s)
	}
}

// findStatusLine returns the two status lines of one tool, joined by
// a newline. Unlike statusLine it reports absence instead of failing:
// the caller wants to assert the absence line by line.
func findStatusLine(output, tool string) (string, bool) {
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, tool) && i+1 < len(lines) {
			return line + "\n" + lines[i+1], true
		}
	}
	return "", false
}

func findStatusLineOrFatal(t *testing.T, output, tool string) string {
	t.Helper()
	line, ok := findStatusLine(output, tool)
	if !ok {
		t.Fatalf("status output has no line for %s:\n%s", tool, output)
	}
	return line
}

func cutStatusLine(block string) (first, second, rest string) {
	first, rest, _ = strings.Cut(block, "\n")
	second, rest, _ = strings.Cut(rest, "\n")
	return first, second, rest
}

// TestCLIConnectUnknownToolNamesSix (D1 task 2): the unknown-tool
// message and the usage line list all six ids, and memorai setup
// keeps its three.
func TestCLIConnectUnknownToolNamesSix(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME",
		"OPENCODE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "VIBE_HOME"} {
		t.Setenv(k, "")
	}
	defer statusEnv(t, home, fhome)()

	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "nope"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("connect nope exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	wantList := "claude-code|codex|qwen-code|opencode|pi|mistral-vibe"
	if s := errOut.String(); !strings.Contains(s, wantList) {
		t.Errorf("the unknown-tool message lacks the six ids %q:\n%s", wantList, s)
	}

	// A bad flag prints the usage line with the six ids (the usage
	// exit code).
	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "--wat"}, &out, &errOut, now); rc != 2 {
		t.Fatalf("connect --wat exited %d, want 2 (usage): %s%s", rc, out.String(), errOut.String())
	}
	if s := errOut.String(); !strings.Contains(s, wantList) {
		t.Errorf("the usage line lacks the six ids %q:\n%s", wantList, s)
	}

	// memorai setup keeps the first three (a usage exit code).
	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"setup"}, &out, &errOut, now); rc != 2 {
		t.Fatalf("setup exited %d, want 2 (usage): %s%s", rc, out.String(), errOut.String())
	}
	if s := errOut.String(); !strings.Contains(s, "usage: memorai setup <claude-code|codex|qwen-code|model>") {
		t.Errorf("the setup usage line changed:\n%s", s)
	}
}
