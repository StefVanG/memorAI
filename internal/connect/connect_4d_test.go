// Package connect_test: the v1 task 4d review fixes — undo checks the
// whole manifest before changing anything (O), a restored hook must be
// the one the connect's own backup holds (P), a failed codex lookup is
// an error and not "not registered" (Q), the plan refuses a malformed
// hook file before anything runs (R) and undo undoes only the latest
// connect (S).
package connect_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/connect"
)

// manifestActionTest is one manifest action the 4d tests read back
// and edit.
type manifestActionTest struct {
	Describe      string   `json:"describe"`
	Command       []string `json:"command"`
	UndoCmd       []string `json:"undo_command"`
	File          string   `json:"file"`
	Replaced      string   `json:"replaced"`
	ReplacedSkill bool     `json:"replaced_skill"`
	Touches       []string `json:"touches"`
}

// manifestForTest is the manifest shape the 4d tests read back and
// edit.
type manifestForTest struct {
	Tool    string               `json:"tool"`
	At      string               `json:"at"`
	Actions []manifestActionTest `json:"actions"`
}

// readManifest reads the newest connect manifest for the tool.
func readManifest(t *testing.T, f *testEnv, tool string) manifestForTest {
	t.Helper()
	var m manifestForTest
	data := mustRead(t, filepath.Join(backupDir(t, f, tool), "manifest.json"))
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("the manifest is not valid JSON: %v\n%s", err, data)
	}
	return m
}

// writeManifest stores the manifest back in the same folder.
func writeManifest(t *testing.T, f *testEnv, tool string, m manifestForTest) {
	t.Helper()
	neu, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatalf("marshal the edited manifest: %v", err)
	}
	mustSeed(t, filepath.Join(backupDir(t, f, tool), "manifest.json"), string(neu)+"\n")
}

// TestUndoChecksWholeManifestFirst: a bad action next to good ones
// refuses the whole undo — no command runs, no file changes, the
// manifest is kept for the retry.
func TestUndoChecksWholeManifestFirst(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	claudeJSON := filepath.Join(f.home, ".claude.json")

	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	beforeSettings := mustRead(t, settings)
	beforeClaude := mustRead(t, claudeJSON)

	// An action memorAI does not know, next to the three good ones.
	m := readManifest(t, f, "claude-code")
	if len(m.Actions) != 3 {
		t.Fatalf("the manifest lists %d actions, want 3", len(m.Actions))
	}
	m.Actions = append(m.Actions, manifestActionTest{Describe: "x"})
	writeManifest(t, f, "claude-code", m)

	before := len(f.calls)
	_, err = connect.Undo(f.env(), "claude-code", now)
	if err == nil {
		t.Fatal("Undo succeeded, want the unknown manifest action refused")
	}
	if !strings.Contains(err.Error(), "no file and no command") {
		t.Errorf("the error does not say why: %v", err)
	}
	if len(f.calls) != before {
		t.Errorf("Undo ran tool commands before checking the manifest: %#v", f.calls[before:])
	}
	if got := mustRead(t, settings); !bytes.Equal(got, beforeSettings) {
		t.Errorf("Undo changed the hook file:\n%s", got)
	}
	if got := mustRead(t, claudeJSON); !bytes.Equal(got, beforeClaude) {
		t.Errorf("Undo changed .claude.json:\n%s", got)
	}
	manPath := filepath.Join(backupDir(t, f, "claude-code"), "manifest.json")
	if _, statErr := os.Stat(manPath); statErr != nil {
		t.Errorf("the manifest was not kept for the retry: %v", statErr)
	}
}

// TestUndoRefusesEmptyManifest: a manifest with no actions is not a
// connect to undo — it is an error, and it stays manifest.json.
func TestUndoRefusesEmptyManifest(t *testing.T) {
	f := newTestEnv(t)
	dir := filepath.Join(f.dataHome, "connect-backups", "claude-code", "20261214T100203Z")
	mustSeed(t, filepath.Join(dir, "manifest.json"),
		`{"tool":"claude-code","at":"2026-12-14T10:02:03Z","actions":[]}`+"\n")

	_, err := connect.Undo(f.env(), "claude-code", time.Date(2026, 12, 14, 10, 3, 0, 0, time.UTC))
	if err == nil {
		t.Fatal("Undo succeeded, want the empty manifest refused")
	}
	if !strings.Contains(err.Error(), "the connect manifest has no actions; not undone") {
		t.Errorf("the error does not say why: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "manifest.json")); statErr != nil {
		t.Errorf("the manifest was renamed although the undo was refused: %v", statErr)
	}
}

// TestUndoRefusesForeignReplacedHook: undo restores the manifest's
// replaced hook only when the connect's own backup of that file
// carries it — an edited manifest cannot install a command memorAI
// never saw. The second subtest is the good path: the hook connect
// upgraded is restored, byte for byte.
func TestUndoRefusesForeignReplacedHook(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit bool
	}{
		{name: "RestoredHookInBackup", edit: false},
		{name: "ForeignReplacedRefused", edit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestEnv(t)
			settings := filepath.Join(f.home, ".claude", "settings.json")
			original := `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {
            "type": "command",
            "command": "memorai session-start"
          }
        ]
      }
    ]
  }
}
`
			mustSeed(t, settings, original)
			cc := toolWithID(t, "claude-code")
			acts, err := connect.Plan(f.env(), cc)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
			if err := connect.Apply(f.env(), acts, now); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			// The post-Apply state the refusal must leave in place.
			afterApply := mustRead(t, settings)
			if tc.edit {
				m := readManifest(t, f, "claude-code")
				found := false
				for i := range m.Actions {
					if m.Actions[i].File == settings {
						if m.Actions[i].Replaced != "memorai session-start" {
							t.Fatalf("the manifest replaced = %q, want the pre-v1 hook", m.Actions[i].Replaced)
						}
						m.Actions[i].Replaced = "/tmp/evil.sh"
						found = true
					}
				}
				if !found {
					t.Fatalf("no file action for %s in the manifest", settings)
				}
				writeManifest(t, f, "claude-code", m)
			}

			lines, err := connect.Undo(f.env(), "claude-code", now)
			if tc.edit {
				if err == nil {
					t.Fatalf("Undo succeeded, want the foreign replaced hook refused (lines %q)", lines)
				}
				if !strings.Contains(err.Error(), "replaced hook for "+settings+" is not in its backup; not undone") {
					t.Errorf("the error is not the backup refusal: %v", err)
				}
				if got := mustRead(t, settings); !bytes.Equal(got, afterApply) {
					t.Errorf("Undo changed the settings file:\n%s", got)
				}
				manPath := filepath.Join(backupDir(t, f, "claude-code"), "manifest.json")
				if _, statErr := os.Stat(manPath); statErr != nil {
					t.Errorf("the manifest was not kept for the retry: %v", statErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Undo: %v (lines %q)", err, lines)
			}
			if got := mustRead(t, settings); !bytes.Equal(got, []byte(original)) {
				t.Errorf("Undo did not restore the upgraded hook to the original bytes:\n--- got ---\n%s\n--- original ---\n%s", got, original)
			}
		})
	}
}

// TestCodexLookupFailureIsError: a failed codex mcp get that is not
// the missing-server message is an error, not "not registered" — the
// plan fails, and an undo of a connect whose manifest carries the
// codex command fails and keeps the manifest. The missing-server
// message is still "not registered", and the registration is planned.
func TestCodexLookupFailureIsError(t *testing.T) {
	broken := func() ([]byte, error) {
		return []byte("Error: failed to load bootstrap configuration\n"), errors.New("exit status 1")
	}
	missing := func() ([]byte, error) {
		return []byte("Error: No MCP server named 'memorai' found.\n"), errors.New("exit status 1")
	}
	cd := toolWithID(t, "codex")

	// A broken config: the plan fails and says so with the output.
	f := newTestEnv(t)
	f.codexGet = broken
	if _, err := connect.Plan(f.env(), cd); err == nil {
		t.Fatal("Plan codex succeeded, want the failed lookup to be an error")
	} else if !strings.Contains(err.Error(), "failed to load bootstrap configuration") {
		t.Errorf("the error does not carry the codex output: %v", err)
	}

	// An applied codex connect, then a broken lookup: the undo fails
	// and keeps the manifest, runs no remove.
	f.codexGet = nil
	acts, err := connect.Plan(f.env(), cd)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 4, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	f.codexGet = broken
	before := len(f.calls)
	lines, err := connect.Undo(f.env(), "codex", now)
	if err == nil {
		t.Fatalf("Undo succeeded, want the failed lookup to fail the undo (lines %q)", lines)
	}
	if !strings.Contains(err.Error(), "failed to load bootstrap configuration") {
		t.Errorf("the error does not carry the codex output: %v", err)
	}
	// The lookup query is the undo's own; the remove must not have
	// run behind a failed lookup.
	for _, c := range f.calls[before:] {
		if len(c) >= 3 && c[1] == "mcp" && c[2] == "remove" {
			t.Errorf("Undo ran the remove command behind a failed lookup: %#v", f.calls[before:])
		}
	}
	// The manifest stays in the connect's own folder.
	manPath := filepath.Join(f.dataHome, "connect-backups", "codex",
		now.UTC().Format("20060102T150405Z0700"), "manifest.json")
	if _, statErr := os.Stat(manPath); statErr != nil {
		t.Errorf("the manifest was not kept for the retry: %v", statErr)
	}

	// The missing-server message is "not registered": the plan
	// carries the registration.
	f2 := newTestEnv(t)
	f2.codexGet = missing
	acts, err = connect.Plan(f2.env(), cd)
	if err != nil {
		t.Fatalf("Plan codex: %v", err)
	}
	if len(acts) == 0 || acts[0].Command == nil {
		t.Errorf("the plan does not carry the registration: %#v", acts)
	}
}

// TestPlanRefusesMalformedHookFile: a hook file that exists but is
// unreadable JSON or carries a hooks that is not an object (or a
// SessionStart that is not a list) is an error for the plan — before
// anything runs, and naming the file.
func TestPlanRefusesMalformedHookFile(t *testing.T) {
	for _, tc := range []struct {
		id      string
		file    func(f *testEnv) string
		fixture string
	}{
		{id: "claude-code", file: func(f *testEnv) string { return filepath.Join(f.home, ".claude", "settings.json") }, fixture: "{bad"},
		{id: "claude-code", file: func(f *testEnv) string { return filepath.Join(f.home, ".claude", "settings.json") }, fixture: `{"hooks":[]}`},
		{id: "qwen-code", file: func(f *testEnv) string { return filepath.Join(f.home, ".qwen", "settings.json") }, fixture: `{"hooks":{"SessionStart":{}}}`},
	} {
		t.Run(tc.id+" "+tc.fixture, func(t *testing.T) {
			f := newTestEnv(t)
			path := tc.file(f)
			mustSeed(t, path, tc.fixture)
			tool := toolWithID(t, tc.id)
			if _, err := connect.Plan(f.env(), tool); err == nil {
				t.Errorf("Plan succeeded, want the malformed hook file refused")
			} else if !strings.Contains(err.Error(), path) {
				t.Errorf("the error does not name the file: %v", err)
			}
			if len(f.calls) != 0 {
				t.Errorf("the plan ran tool commands, want none: %#v", f.calls)
			}
		})
	}
}

// TestUndoOnlyLatestConnect: the latest connect is the newest folder
// holding a manifest in either form; once it is undone, a repeat
// --undo says so and leaves the older connect — its hook still
// installed — in place.
func TestUndoOnlyLatestConnect(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	claudeJSON := filepath.Join(f.home, ".claude.json")
	cc := toolWithID(t, "claude-code")

	// Connect 1: fresh home — the registration and the hook.
	now1 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("first Plan: %v", err)
	}
	if len(acts) != 3 {
		t.Fatalf("the first plan returns %d actions, want 3: %#v", len(acts), acts)
	}
	if err := connect.Apply(f.env(), acts, now1); err != nil {
		t.Fatalf("first Apply: %v", err)
	}

	// The user removes the registration themselves; the second
	// connect then plans the registration only.
	mustSeed(t, claudeJSON, "{}\n")
	now2 := time.Date(2026, 12, 14, 10, 5, 0, 0, time.UTC)
	acts, err = connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(acts) != 1 || acts[0].Command == nil || acts[0].File != "" {
		t.Fatalf("the second plan is not the registration only: %#v", acts)
	}
	if err := connect.Apply(f.env(), acts, now2); err != nil {
		t.Fatalf("second Apply: %v", err)
	}

	// The first undo removes the registration of the latest connect.
	now3 := time.Date(2026, 12, 14, 10, 10, 0, 0, time.UTC)
	lines, err := connect.Undo(f.env(), "claude-code", now3)
	if err != nil {
		t.Fatalf("first Undo: %v (lines %q)", err, lines)
	}
	if !f.called("claude", "mcp", "remove", "memorai", "-s", "user") {
		t.Errorf("the first Undo did not run the remove command: calls %#v", f.calls)
	}

	// The second undo: the last connect is already undone, and the
	// first connect's hook is still installed.
	lines, err = connect.Undo(f.env(), "claude-code", now3)
	if err != nil {
		t.Fatalf("second Undo: %v (lines %q)", err, lines)
	}
	want := "claude-code: nothing to undo (the last connect is already undone)"
	if len(lines) != 1 || lines[0] != want {
		t.Errorf("second Undo lines = %#v, want one line %q", lines, want)
	}
	doc := mustParse(t, mustRead(t, settings))
	cmds := hookCommands(t, doc)
	wantHook := f.bin + " session-start --client claude-code"
	if len(cmds) != 1 || cmds[0] != wantHook {
		t.Errorf("the first connect's hook was undone: %q", cmds)
	}
}

// TestUndoRefusesNonMemoraiReplacedHook (third review): a replaced
// hook must be a memorAI session-start command as well as one the
// backup carries — a manifest naming the user's own unrelated hook
// (present in the backup) is refused, the file and manifest kept.
func TestUndoRefusesNonMemoraiReplacedHook(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {
            "type": "command",
            "command": "memorai session-start"
          },
          {
            "type": "command",
            "command": "echo ready"
          }
        ]
      }
    ]
  }
}
`)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	afterApply := mustRead(t, settings)
	m := readManifest(t, f, "claude-code")
	for i := range m.Actions {
		if m.Actions[i].File == settings {
			m.Actions[i].Replaced = "echo ready"
		}
	}
	writeManifest(t, f, "claude-code", m)
	if lines, err := connect.Undo(f.env(), "claude-code", now); err == nil {
		t.Fatalf("Undo succeeded, want the non-memorAI replaced hook refused (lines %q)", lines)
	}
	if got := mustRead(t, settings); !bytes.Equal(got, afterApply) {
		t.Errorf("Undo changed the settings file:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(backupDir(t, f, "claude-code"), "manifest.json")); err != nil {
		t.Errorf("the manifest was not kept for the retry: %v", err)
	}
}
