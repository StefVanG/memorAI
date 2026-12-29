// connect_cli_test.go: the memorai connect CLI on the hermetic seam
// — no TTY and no --yes prints the plan and changes nothing.
package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/connect"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/skill"
	toolusage "github.com/StefVanG/memorai/internal/usage"
)

// TestCLIConnectNoTTYNoYes: without a TTY and without --yes, connect
// prints the planned actions and exits 0 without writing any file.
func TestCLIConnectNoTTYNoYes(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME"} {
		t.Setenv(k, "")
	}
	oldEnv, oldTTY := connectBuildEnv, connectTTY
	connectBuildEnv = func() (connect.Env, error) {
		return connect.Env{
			Home:     fhome,
			DataHome: home,
			Bin:      "/opt/memorai",
			LookPath: func(string) (string, error) { return "/usr/bin/tool", nil },
			Run: func(name string, args ...string) ([]byte, error) {
				// The codex lookup answers with its real
				// missing-server message, which the plan reads as
				// "not registered".
				if name == "codex" && len(args) >= 3 && args[0] == "mcp" && args[1] == "get" {
					return []byte("Error: No MCP server named 'memorai' found.\n"), errors.New("exit status 1")
				}
				return nil, errors.New("no such server")
			},
		}, nil
	}
	connectTTY = func(io.Reader) bool { return false }
	defer func() { connectBuildEnv, connectTTY = oldEnv, oldTTY }()

	if rc := Run([]string{"connect"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("connect exited %d, want 0 (no TTY, no --yes): %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	for _, want := range []string{
		"claude-code:",
		"codex:",
		"qwen-code:",
		"settings.json",
		"nothing changed (run again with --yes to apply)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("connect output lacks %q:\n%s", want, s)
		}
	}
	// No file of any tool was written or created.
	for _, p := range []string{
		filepath.Join(fhome, ".claude", "settings.json"),
		filepath.Join(fhome, ".codex", "hooks.json"),
		filepath.Join(fhome, ".qwen", "settings.json"),
		filepath.Join(fhome, ".claude"),
		filepath.Join(fhome, ".codex"),
		filepath.Join(fhome, ".qwen"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("connect (no TTY, no --yes) created %s", p)
		}
	}
}

// TestCLIConnectUndoPlumbsNow: connect --undo drives the package Undo
// with the run's now, so a same-second apply and undo never collide
// and a repeat undo reports nothing to undo and exits 0.
func TestCLIConnectUndoPlumbsNow(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME"} {
		t.Setenv(k, "")
	}
	mcp := map[string]map[string]bool{}
	run := func(name string, args ...string) ([]byte, error) {
		if len(args) < 3 || args[0] != "mcp" {
			return nil, errors.New("unexpected: " + name + " " + strings.Join(args, " "))
		}
		switch args[1] {
		case "get":
			if mcp[name] != nil && mcp[name]["memorai"] {
				return []byte("memorai\n"), nil
			}
			// The codex missing-server message, not an opaque
			// failure: the plan reads it as "not registered".
			return []byte("Error: No MCP server named 'memorai' found.\n"), errors.New("exit status 1")
		case "add":
			if mcp[name] == nil {
				mcp[name] = map[string]bool{}
			}
			mcp[name]["memorai"] = true
			return []byte("added"), nil
		case "remove":
			delete(mcp[name], "memorai")
			return []byte("removed"), nil
		case "list":
			return []byte(""), nil
		}
		return nil, errors.New("unexpected mcp call: " + strings.Join(args, " "))
	}
	oldEnv, oldTTY := connectBuildEnv, connectTTY
	connectBuildEnv = func() (connect.Env, error) {
		return connect.Env{
			Home:     fhome,
			DataHome: home,
			Bin:      "/opt/memorai",
			LookPath: func(string) (string, error) { return "/usr/bin/tool", nil },
			Run:      run,
		}, nil
	}
	connectTTY = func(io.Reader) bool { return false }
	defer func() { connectBuildEnv, connectTTY = oldEnv, oldTTY }()

	// Apply all three tools in the same second.
	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "--yes"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("connect --yes exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(fhome, ".claude", "settings.json")); err != nil {
		t.Fatalf("connect --yes did not write the claude settings: %v", err)
	}
	// First undo: succeeds.
	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "claude-code", "--undo"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("connect --undo exited %d: %s%s", rc, out.String(), errOut.String())
	}
	// Second undo: nothing to undo, exit 0.
	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "claude-code", "--undo"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("second connect --undo exited %d, want 0: %s%s", rc, out.String(), errOut.String())
	}
	if s := out.String(); !strings.Contains(s, "nothing to undo") {
		t.Errorf("second undo output lacks 'nothing to undo':\n%s", s)
	}
}

// TestCLIConnectPlanErrorExitsOne: a tool whose plan fails (here a
// malformed claude hook file) is printed on stderr and makes the run
// exit 1 — stdout never says nothing to do.
func TestCLIConnectPlanErrorExitsOne(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME"} {
		t.Setenv(k, "")
	}
	settings := filepath.Join(fhome, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatalf("mkdir for the hook file: %v", err)
	}
	if err := os.WriteFile(settings, []byte("{bad"), 0o600); err != nil {
		t.Fatalf("seed the malformed hook file: %v", err)
	}
	oldEnv, oldTTY := connectBuildEnv, connectTTY
	connectBuildEnv = func() (connect.Env, error) {
		return connect.Env{
			Home:     fhome,
			DataHome: home,
			Bin:      "/opt/memorai",
			LookPath: func(string) (string, error) { return "/usr/bin/tool", nil },
			Run:      func(string, ...string) ([]byte, error) { return nil, errors.New("no such server") },
		}, nil
	}
	connectTTY = func(io.Reader) bool { return false }
	defer func() { connectBuildEnv, connectTTY = oldEnv, oldTTY }()

	if rc := Run([]string{"connect", "claude-code"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("connect exited %d, want 1 (the plan failed): %s%s", rc, out.String(), errOut.String())
	}
	if s := errOut.String(); !strings.Contains(s, settings) {
		t.Errorf("stderr does not name the malformed file:\n%s", s)
	}
	if s := out.String(); strings.Contains(s, "nothing to do") {
		t.Errorf("stdout says nothing to do after a failed plan:\n%s", s)
	}
}

// statusLine returns the two connect --status lines of the tool id,
// joined by a newline: the connection checks, then the indented
// skill and use line under them.
func statusLine(t *testing.T, output, tool string) string {
	t.Helper()
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, tool) && i+1 < len(lines) {
			return line + "\n" + lines[i+1]
		}
	}
	t.Fatalf("status output has no line for %s:\n%s", tool, output)
	return ""
}

// statusStatusEnv is the hermetic connect env the --status tests
// share: the agent home is a temp dir, every tool is found on PATH,
// and no tool CLI is ever run (the status reads files and the store
// only).
func statusEnv(t *testing.T, home, fhome string) func() {
	t.Helper()
	oldEnv, oldTTY := connectBuildEnv, connectTTY
	connectBuildEnv = func() (connect.Env, error) {
		return connect.Env{
			Home:     fhome,
			DataHome: home,
			Bin:      "/opt/memorai",
			LookPath: func(string) (string, error) { return "/usr/bin/tool", nil },
			Run:      func(string, ...string) ([]byte, error) { return nil, errors.New("no such server") },
		}, nil
	}
	connectTTY = func(io.Reader) bool { return false }
	return func() { connectBuildEnv, connectTTY = oldEnv, oldTTY }
}

// TestConnectStatusShowsSkillAndUse: --status reports the skill state
// and the 7-day tool use per tool: the current skill says skill ✓,
// the outdated one says run memorai connect, the used list is by
// count descending, names without the memorai_ prefix, and never
// lists the unused skill-table tools in table order.
func TestConnectStatusShowsSkillAndUse(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	// Seed the 7-day counts for codex's client.
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := toolusage.Record(d, "codex-mcp-client", "global", "memorai_query", now); err != nil {
			t.Fatalf("record the query call: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := toolusage.Record(d, "codex-mcp-client", "global", "memorai_brief", now); err != nil {
			t.Fatalf("record the brief call: %v", err)
		}
	}
	// One call for claude's client: the singular "1 call".
	if err := toolusage.Record(d, "claude-code", "global", "memorai_brief", now); err != nil {
		t.Fatalf("record claude's brief call: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close the store: %v", err)
	}
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME"} {
		t.Setenv(k, "")
	}
	// codex's skill is current; claude's is an older memorAI one.
	for _, dir := range []string{".codex", ".claude"} {
		p := filepath.Join(fhome, dir, "skills", "memorai", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir the skill folder: %v", err)
		}
		data := skill.Text()
		if dir == ".claude" {
			data = []byte(skill.Marker + "\nolder memorai skill text\n")
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write the %s skill: %v", dir, err)
		}
	}
	defer statusEnv(t, home, fhome)()

	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "--status"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("connect --status exited %d: %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	codex := statusLine(t, s, "codex")
	for _, want := range []string{
		"skill ✓",
		"used: 5 calls in 7 days (query 3, brief 2)",
		"never: picture, picture_update, impact, note, decision, lesson, rule, find",
	} {
		if !strings.Contains(codex, want) {
			t.Errorf("codex status line lacks %q:\n%s", want, codex)
		}
	}
	// The layout: the connection checks on the tool's line, the
	// skill and the use on the next one, indented under the checks.
	first, second, _ := strings.Cut(codex, "\n")
	if strings.Contains(first, "skill") || strings.Contains(first, "used:") {
		t.Errorf("the codex connection line carries the skill or use part:\n%s", first)
	}
	// Indented under the checks: the status prints all six tools
	// here (the fake PATH finds every binary), so the column fits
	// mistral-vibe (12) and the indent is 14.
	if !strings.HasPrefix(second, strings.Repeat(" ", 14)+"skill ✓ · used: ") {
		t.Errorf("the codex second line is not the indented skill and use line:\n%q", second)
	}
	claude := statusLine(t, s, "claude-code")
	if !strings.Contains(claude, "skill outdated: run memorai connect") {
		t.Errorf("claude status line lacks the outdated skill line:\n%s", claude)
	}
	if !strings.Contains(claude, "used: 1 call in 7 days (brief 1)") {
		t.Errorf("claude status line lacks the singular used part:\n%s", claude)
	}
}

// TestConnectStatusNoCalls: a store with no counts at all (review
// focus 5) prints used: no calls in 7 days for every tool and no
// never line, exit 0 — a fresh migration store never errors here.
func TestConnectStatusNoCalls(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME"} {
		t.Setenv(k, "")
	}
	defer statusEnv(t, home, fhome)()

	out.Reset()
	errOut.Reset()
	if rc := Run([]string{"connect", "--status"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("connect --status exited %d: %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	for _, tool := range []string{"claude-code", "codex", "qwen-code"} {
		line := statusLine(t, s, tool)
		if !strings.Contains(line, "used: no calls in 7 days") {
			t.Errorf("%s status line lacks 'used: no calls in 7 days':\n%s", tool, line)
		}
	}
	if strings.Contains(s, "never:") {
		t.Errorf("status prints a never line with no calls:\n%s", s)
	}
}
