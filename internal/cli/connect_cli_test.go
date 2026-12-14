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
