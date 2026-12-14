// Package connect_test: the v1 task 4c review fixes — the preview
// reads the tool's config without starting anything (E), undo runs
// only the commands it knows (F), the backup covers what the
// registration changes (G), malformed hook structures are refused,
// never replaced (H), the preview shows the exact, shell-quoted hook
// command (I) and the parser keeps the original text of every value
// it did not write (N).
package connect_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/connect"
)

// TestPlanRunsNoQueryForClaudeAndQwen: the registration of claude-code
// and qwen-code is read from the tool's own config file: the plan runs
// no tool command at all, and a memorai entry in the file means the
// registration is not planned.
func TestPlanRunsNoQueryForClaudeAndQwen(t *testing.T) {
	f := newTestEnv(t)
	mustSeed(t, filepath.Join(f.home, ".claude.json"), `{"mcpServers":{"memorai":{}}}`)
	mustSeed(t, filepath.Join(f.home, ".qwen", "settings.json"), `{"mcpServers":{"memorai":{}}}`)

	for _, id := range []string{"claude-code", "qwen-code"} {
		tool := toolWithID(t, id)
		acts, err := connect.Plan(f.env(), tool)
		if err != nil {
			t.Fatalf("%s: Plan: %v", id, err)
		}
		for _, a := range acts {
			if a.Command != nil {
				t.Errorf("%s: the plan still carries the registration: %#v", id, a)
			}
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("the plan ran tool commands, want none: %#v", f.calls)
	}
}

// TestPlanUnreadableRegistrationIsError: a registration file that
// exists but is not valid JSON is an error for the plan — unreadable
// is not the same as absent.
func TestPlanUnreadableRegistrationIsError(t *testing.T) {
	f := newTestEnv(t)
	mustSeed(t, filepath.Join(f.home, ".claude.json"), "{bad")
	cc := toolWithID(t, "claude-code")
	if _, err := connect.Plan(f.env(), cc); err == nil {
		t.Fatal("Plan succeeded, want the invalid .claude.json to be an error")
	} else if !strings.Contains(err.Error(), ".claude.json") {
		t.Errorf("the error does not name the registration file: %v", err)
	}
}

// TestUndoIgnoresManifestCommand: the manifest's undo_command is for
// the human reader: undo runs the tool spec's own undo command, never
// what the manifest says.
func TestUndoIgnoresManifestCommand(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, "{}\n")

	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// An edited manifest: the undo command points at an unknown binary.
	manPath := filepath.Join(backupDir(t, f, "claude-code"), "manifest.json")
	man := mustRead(t, manPath)
	var m struct {
		Tool    string `json:"tool"`
		At      string `json:"at"`
		Actions []struct {
			Describe string   `json:"describe"`
			Command  []string `json:"command"`
			UndoCmd  []string `json:"undo_command"`
			File     string   `json:"file"`
			Replaced string   `json:"replaced"`
			Touches  []string `json:"touches"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(man, &m); err != nil {
		t.Fatalf("read the manifest: %v", err)
	}
	for i := range m.Actions {
		if m.Actions[i].Command != nil {
			m.Actions[i].UndoCmd = []string{"/bin/echo", "x"}
		}
	}
	neu, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatalf("marshal the edited manifest: %v", err)
	}
	mustSeed(t, manPath, string(neu)+"\n")

	if _, err := connect.Undo(f.env(), "claude-code", now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if !f.called("claude", "mcp", "remove", "memorai", "-s", "user") {
		t.Errorf("Undo did not run the tool's own undo command: calls %#v", f.calls)
	}
	for _, c := range f.calls {
		if strings.Join(c, " ") == "/bin/echo x" {
			t.Errorf("Undo ran the manifest's undo_command: calls %#v", f.calls)
		}
	}
}

// TestUndoRefusesEmptyManifestAction: a manifest action with neither
// file nor command is refused with an error — no panic — and the
// manifest is kept for the retry.
func TestUndoRefusesEmptyManifestAction(t *testing.T) {
	f := newTestEnv(t)
	dir := filepath.Join(f.dataHome, "connect-backups", "claude-code", "20261214T100203Z")
	mustSeed(t, filepath.Join(dir, "manifest.json"),
		`{"tool":"claude-code","at":"2026-12-14T10:02:03Z","actions":[{"describe":"x"}]}`+"\n")

	_, err := connect.Undo(f.env(), "claude-code", time.Date(2026, 12, 14, 10, 3, 0, 0, time.UTC))
	if err == nil {
		t.Fatal("Undo succeeded, want the empty manifest action refused")
	}
	if !strings.Contains(err.Error(), "no file and no command") {
		t.Errorf("the error does not say why: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "manifest.json")); statErr != nil {
		t.Errorf("the manifest was not kept for the retry: %v", statErr)
	}
}

// TestApplyBacksUpRegistrationFile: the backup covers the files the
// registration command itself changes — copied before the command
// runs, so it holds the pre-registration state. For qwen-code the
// add lands in the same file the hook patches: the first copy is the
// original, never overwritten by the hook's step.
func TestApplyBacksUpRegistrationFile(t *testing.T) {
	// claude-code: .claude.json holds something before the add; the
	// fake claude mcp add rewrites it.
	f := newTestEnv(t)
	claudeOriginal := `{"projects":{}}` + "\n"
	mustSeed(t, filepath.Join(f.home, ".claude.json"), claudeOriginal)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := connect.Apply(f.env(), acts, time.Now()); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(backupDir(t, f, "claude-code"), ".claude.json"))
	if err != nil {
		t.Fatalf("read the .claude.json backup: %v", err)
	}
	if !bytes.Equal(got, []byte(claudeOriginal)) {
		t.Errorf("the .claude.json backup is not the pre-registration state:\n%s", got)
	}
	if _, ok := readJSONDoc(t, filepath.Join(f.home, ".claude.json"))["mcpServers"].(map[string]any)["memorai"]; !ok {
		t.Errorf("the fake add did not register memorai in .claude.json")
	}

	// qwen-code: the add lands in the settings.json the hook also
	// patches; the backup holds the pre-registration bytes.
	f2 := newTestEnv(t)
	qwenOriginal := `{"theme":"dark"}` + "\n"
	mustSeed(t, filepath.Join(f2.home, ".qwen", "settings.json"), qwenOriginal)
	qc := toolWithID(t, "qwen-code")
	qActs, err := connect.Plan(f2.env(), qc)
	if err != nil {
		t.Fatalf("qwen Plan: %v", err)
	}
	if err := connect.Apply(f2.env(), qActs, time.Now()); err != nil {
		t.Fatalf("qwen Apply: %v", err)
	}
	qGot, err := os.ReadFile(filepath.Join(backupDir(t, f2, "qwen-code"), ".qwen__settings.json"))
	if err != nil {
		t.Fatalf("read the qwen settings backup: %v", err)
	}
	if !bytes.Equal(qGot, []byte(qwenOriginal)) {
		t.Errorf("the qwen settings backup is not the pre-registration state:\n%s", qGot)
	}
}

// TestPatchRefusesMalformedHooks: a hooks that is not an object, or a
// hooks.SessionStart that is not a list, is refused with an error —
// the file stays byte-identical, never replaced.
func TestPatchRefusesMalformedHooks(t *testing.T) {
	for _, fixture := range []string{`{"hooks":[]}`, `{"hooks":{"SessionStart":{}}}` + "\n"} {
		f := newTestEnv(t)
		settings := filepath.Join(f.home, ".claude", "settings.json")
		mustSeed(t, settings, fixture)
		cc := toolWithID(t, "claude-code")
		acts, err := connect.Plan(f.env(), cc)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		err = connect.Apply(f.env(), acts, time.Now())
		if err == nil {
			t.Errorf("Apply on %s succeeded, want the malformed hooks refused", fixture)
			continue
		}
		got, err := os.ReadFile(settings)
		if err != nil {
			t.Fatalf("read settings: %v", err)
		}
		if !bytes.Equal(got, []byte(fixture)) {
			t.Errorf("Apply changed the malformed file:\n%s", got)
		}
	}
}

// TestUnpatchKeepsUntouchedEntries: undo removes only the hooks it
// added: an entry with no hooks at all stays exactly as it was, and
// the undo invents no hooks key of its own.
func TestUnpatchKeepsUntouchedEntries(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	original := `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "x"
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
	if _, err := connect.Undo(f.env(), "claude-code", now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	doc := readJSONDoc(t, settings)
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("the undo dropped the whole hooks object: %#v", doc)
	}
	list, ok := hooks["SessionStart"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("the undo left %d entries, want the user's one: %#v", len(list), doc)
	}
	entry, _ := list[0].(map[string]any)
	if entry["matcher"] != "x" {
		t.Errorf("the user's entry was changed: %#v", entry)
	}
	if _, hasHooks := entry["hooks"]; hasHooks {
		t.Errorf("the undo invented a hooks key: %#v", entry)
	}
}

// TestHookCommandQuotesBin: a binary path with a space is shell-quoted
// in the hook command, and the plan's present check compares against
// the quoted form, so the second plan is empty.
func TestHookCommandQuotesBin(t *testing.T) {
	f := newTestEnv(t)
	f.bin = "/tmp/my apps/memorai"
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var hook *connect.Action
	for i := range acts {
		if acts[i].File != "" {
			hook = &acts[i]
		}
	}
	if hook == nil {
		t.Fatalf("no hook action in the plan: %#v", acts)
	}
	neu, err := hook.Patch(nil)
	if err != nil {
		t.Fatalf("Patch: %v", err)
	}
	cmds := hookCommands(t, mustParse(t, neu))
	want := `'/tmp/my apps/memorai' session-start --client claude-code`
	if len(cmds) != 1 || cmds[0] != want {
		t.Errorf("the hook command = %q, want %q", cmds, want)
	}
	if err := connect.Apply(f.env(), acts, time.Now()); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	again, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("the second Plan is not empty: %#v", again)
	}
}

// TestDescribeShowsHookCommand: the preview shows the exact hook
// command — in the add case and in the upgrade case.
func TestDescribeShowsHookCommand(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var describe string
	for _, a := range acts {
		if a.File != "" {
			describe = a.Describe
		}
	}
	want := f.bin + " session-start --client claude-code"
	if !strings.Contains(describe, want) {
		t.Errorf("the describe lacks the hook command: %q", describe)
	}

	// The upgrade case shows the new command too.
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"/y/memorai session-start"}]}]}}`+"\n")
	acts, err = connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("upgrade Plan: %v", err)
	}
	describe = ""
	for _, a := range acts {
		if a.File != "" {
			describe = a.Describe
		}
	}
	if !strings.Contains(describe, want) {
		t.Errorf("the upgrade describe lacks the hook command: %q", describe)
	}
}

// TestPatchKeepsStringEscapes: the values memorAI did not write come
// back byte-identical — a \u escape stays an escape, a \/ stays a
// slash escape, a number keeps its text — and the undo restores the
// file byte for byte.
func TestPatchKeepsStringEscapes(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	original := "{\n  \"a\": \"x \\u2014 y\",\n  \"b\": \"c\\/d\",\n  \"n\": 1.50\n}\n"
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
	s := string(mustRead(t, settings))
	for _, want := range []string{
		`  "a": "x \u2014 y",`,
		`  "b": "c\/d",`,
		`  "n": 1.50,`,
		`"command": "` + f.bin + ` session-start --client claude-code"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the edited file lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "x \u2014 y") {
		t.Errorf("the \\u2014 escape was decoded to the literal character:\n%s", s)
	}
	if strings.Contains(s, `"c/d"`) {
		t.Errorf("the escaped slash was decoded to a plain slash:\n%s", s)
	}

	if _, err := connect.Undo(f.env(), "claude-code", now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	got := mustRead(t, settings)
	if !bytes.Equal(got, []byte(original)) {
		t.Errorf("Undo did not restore the original bytes:\n--- got ---\n%s\n--- original ---\n%s", got, original)
	}
}
