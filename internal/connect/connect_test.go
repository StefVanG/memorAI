// Package connect_test: the connect plan/apply/undo mechanics on
// hermetic fakes — a temp user home, a temp data home, and fake
// LookPath/Run that record every tool CLI call and keep the mcp
// registration state the real CLIs would keep.
package connect_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/connect"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/sightings"
)

// testEnv is the hermetic connect environment: a temp user home and
// a temp data home, three fake tool CLIs on PATH, and Run recording
// every call and keeping the mcp registration state the real CLIs
// would keep (add registers, remove unregisters, get/list report).
type testEnv struct {
	home     string
	dataHome string
	bin      string
	calls    [][]string
	known    map[string]bool
	mcp      map[string]map[string]bool
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	f := &testEnv{
		home:     t.TempDir(),
		dataHome: t.TempDir(),
		bin:      "/opt/memorai",
		known:    map[string]bool{"claude": true, "codex": true, "qwen": true},
		mcp:      map[string]map[string]bool{},
	}
	// The tool config-dir overrides are pinned to unset, so the
	// tools resolve under the temp user home no matter what the
	// machine has set.
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME"} {
		t.Setenv(k, "")
	}
	return f
}

func (f *testEnv) lookPath(name string) (string, error) {
	if f.known[name] {
		return "/usr/bin/" + name, nil
	}
	return "", errors.New(name + " not found")
}

// run is the fake tool CLI: it records the call and keeps the mcp
// registration state. The server name of an add/remove call is the
// "memorai" token (the path argument is "/opt/memorai", a different
// token).
func (f *testEnv) run(name string, args ...string) ([]byte, error) {
	full := append([]string{name}, args...)
	f.calls = append(f.calls, full)
	if len(full) < 3 || full[1] != "mcp" {
		return nil, errors.New("unexpected call: " + strings.Join(full, " "))
	}
	switch full[2] {
	case "get":
		// claude mcp get <srv> / codex mcp get <srv>
		srv := full[3]
		if f.mcp[name] != nil && f.mcp[name][srv] {
			return []byte(srv + "\n"), nil
		}
		return []byte("no MCP server named " + srv), errors.New("exit status 1")
	case "list":
		// qwen mcp list: one "● <srv>: …" line per registered server
		var b strings.Builder
		b.WriteString("Configured MCP servers:\n")
		for srv := range f.mcp[name] {
			fmt.Fprintf(&b, "● %s: fake (stdio)\n", srv)
		}
		return []byte(b.String()), nil
	case "add":
		for _, a := range full[3:] {
			if a == "memorai" {
				if f.mcp[name] == nil {
					f.mcp[name] = map[string]bool{}
				}
				f.mcp[name]["memorai"] = true
				return []byte("added"), nil
			}
		}
		return nil, errors.New("no server name in: " + strings.Join(full, " "))
	case "remove":
		for _, a := range full[3:] {
			if a == "memorai" {
				delete(f.mcp[name], "memorai")
				return []byte("removed"), nil
			}
		}
		return nil, errors.New("no server name in: " + strings.Join(full, " "))
	}
	return nil, errors.New("unexpected mcp call: " + strings.Join(full, " "))
}

func (f *testEnv) env() connect.Env {
	return connect.Env{Home: f.home, DataHome: f.dataHome, Bin: f.bin, LookPath: f.lookPath, Run: f.run}
}

func (f *testEnv) called(args ...string) bool {
	for _, c := range f.calls {
		if strings.Join(c, "\x00") == strings.Join(args, "\x00") {
			return true
		}
	}
	return false
}

func toolWithID(t *testing.T, id string) connect.Tool {
	t.Helper()
	for _, tool := range connect.Tools() {
		if tool.ID == id {
			return tool
		}
	}
	t.Fatalf("no tool %q in connect.Tools()", id)
	return connect.Tool{}
}

func mustSeed(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("seed %s: %v", path, err)
	}
}

func readJSONDoc(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("%s is not a JSON object: %v\n%s", path, err, data)
	}
	return doc
}

// hookCommands returns the commands of every SessionStart entry of
// the settings document.
func hookCommands(t *testing.T, doc map[string]any) []string {
	t.Helper()
	hooks, _ := doc["hooks"].(map[string]any)
	if hooks == nil {
		t.Fatalf("no hooks in the document: %#v", doc)
		return nil
	}
	list, ok := hooks["SessionStart"].([]any)
	if !ok {
		t.Fatalf("no hooks.SessionStart list in the document: %#v", doc)
		return nil
	}
	var out []string
	for _, e := range list {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		inner, _ := entry["hooks"].([]any)
		for _, h := range inner {
			hook, ok := h.(map[string]any)
			if !ok {
				continue
			}
			if cmd, ok := hook["command"].(string); ok {
				out = append(out, cmd)
			}
		}
	}
	return out
}

// backupDir is the newest connect-backups/<tool>/<ts>/ folder.
func backupDir(t *testing.T, f *testEnv, tool string) string {
	t.Helper()
	base := filepath.Join(f.dataHome, "connect-backups", tool)
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatalf("read the backup base: %v", err)
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].IsDir() {
			return filepath.Join(base, entries[i].Name())
		}
	}
	t.Fatalf("no backup folder under %s", base)
	return ""
}

// TestPlanClaudeCodeFresh: on a fresh user home, the claude-code plan
// is exactly the mcp add command (with its undo command) and the
// settings.json hook patch, in that order.
func TestPlanClaudeCodeFresh(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 2 {
		t.Fatalf("Plan returns %d actions, want 2: %#v", len(acts), acts)
	}
	wantAdd := []string{"claude", "mcp", "add", "-s", "user", "memorai", "--", f.bin, "mcp"}
	if strings.Join(acts[0].Command, " ") != strings.Join(wantAdd, " ") {
		t.Errorf("action 0 command = %q, want %q", acts[0].Command, wantAdd)
	}
	wantRemove := []string{"claude", "mcp", "remove", "memorai", "-s", "user"}
	if strings.Join(acts[0].UndoCmd, " ") != strings.Join(wantRemove, " ") {
		t.Errorf("action 0 undo = %q, want %q", acts[0].UndoCmd, wantRemove)
	}
	if acts[0].Tool != "claude-code" {
		t.Errorf("action 0 tool = %q, want claude-code", acts[0].Tool)
	}
	if acts[1].File != filepath.Join(f.home, ".claude", "settings.json") {
		t.Errorf("action 1 file = %q, want the temp home's .claude/settings.json", acts[1].File)
	}
	// The hook patch on a fresh file creates the expected entry.
	neu, err := acts[1].Patch(nil)
	if err != nil {
		t.Fatalf("Patch on a fresh file: %v", err)
	}
	doc := mustParse(t, neu)
	cmds := hookCommands(t, doc)
	wantHook := f.bin + " session-start --client claude-code"
	if len(cmds) != 1 || cmds[0] != wantHook {
		t.Errorf("the fresh patch carries hook commands %q, want exactly %q", cmds, wantHook)
	}
}

func mustParse(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("patch output is not a JSON object: %v\n%s", err, data)
	}
	return doc
}

// TestConnectIdempotent: after Apply, Plan returns zero actions — the
// second connect plans nothing, so no duplicate hook or registration.
func TestConnectIdempotent(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("first Plan: %v", err)
	}
	if len(acts) != 2 {
		t.Fatalf("first Plan returns %d actions, want 2", len(acts))
	}
	if err := connect.Apply(f.env(), acts, time.Now()); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	again, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second Plan returns %d actions, want 0: %#v", len(again), again)
	}
	// The hook file carries exactly one memorAI hook.
	doc := readJSONDoc(t, filepath.Join(f.home, ".claude", "settings.json"))
	cmds := hookCommands(t, doc)
	wantHook := f.bin + " session-start --client claude-code"
	if len(cmds) != 1 || cmds[0] != wantHook {
		t.Errorf("settings.json carries hook commands %q, want exactly %q", cmds, wantHook)
	}
}

// TestApplyBacksUpAndWritesManifest: before the first edit, the
// original settings.json is backed up byte-identical under
// $MEMORAI_HOME/connect-backups/claude-code/<ts>/, and the manifest
// in the same folder lists the two applied actions.
func TestApplyBacksUpAndWritesManifest(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	original := "{\"existing\":\"value\"}\n"
	mustSeed(t, settings, original)

	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 2 {
		t.Fatalf("Plan returns %d actions, want 2", len(acts))
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// The backup equals the original bytes.
	backup := filepath.Join(backupDir(t, f, "claude-code"), "settings.json")
	got, err := os.ReadFile(backup)
	if err != nil {
		t.Fatalf("read the backup: %v", err)
	}
	if !bytes.Equal(got, []byte(original)) {
		t.Errorf("the backup differs from the original:\n--- backup ---\n%s\n--- original ---\n%s", got, original)
	}

	// The manifest lists the two actions.
	mData, err := os.ReadFile(filepath.Join(backupDir(t, f, "claude-code"), "manifest.json"))
	if err != nil {
		t.Fatalf("read the manifest: %v", err)
	}
	var m struct {
		Tool    string `json:"tool"`
		Actions []struct {
			Describe string   `json:"describe"`
			Command  []string `json:"command"`
			File     string   `json:"file"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(mData, &m); err != nil {
		t.Fatalf("the manifest is not valid JSON: %v\n%s", err, mData)
	}
	if m.Tool != "claude-code" {
		t.Errorf("the manifest tool = %q, want claude-code", m.Tool)
	}
	if len(m.Actions) != 2 {
		t.Fatalf("the manifest lists %d actions, want 2: %#v", len(m.Actions), m.Actions)
	}
	if m.Actions[0].Command == nil || m.Actions[0].File != "" {
		t.Errorf("the manifest's first action is not the command action: %#v", m.Actions[0])
	}
	if m.Actions[1].File != settings {
		t.Errorf("the manifest's second action file = %q, want %q", m.Actions[1].File, settings)
	}

	// The edited file keeps the user's key and carries the hook.
	doc := readJSONDoc(t, settings)
	if doc["existing"] != "value" {
		t.Errorf("the user's key was clobbered: %#v", doc)
	}
	cmds := hookCommands(t, doc)
	if len(cmds) != 1 {
		t.Errorf("settings.json carries %d hooks, want 1: %q", len(cmds), cmds)
	}
}

// TestUndoKeepsLaterUserChanges: the user edits the settings after
// connect; Undo removes only memorAI's hook and runs the undo
// command, and the user's later key and hook stay.
func TestUndoKeepsLaterUserChanges(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, "{\"existing\":\"value\"}\n")

	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := connect.Apply(f.env(), acts, time.Now()); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// The user's later edits: a new top-level key and a new
	// SessionStart hook, on top of what connect wrote.
	doc := readJSONDoc(t, settings)
	doc["theme"] = "dark"
	hooks := doc["hooks"].(map[string]any)
	list := hooks["SessionStart"].([]any)
	list = append(list, map[string]any{
		"matcher": "startup",
		"hooks":   []any{map[string]any{"type": "command", "command": "/bin/user-hook"}},
	})
	hooks["SessionStart"] = list
	neu, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal the user edit: %v", err)
	}
	mustSeed(t, settings, string(neu)+"\n")

	lines, err := connect.Undo(f.env(), "claude-code")
	if err != nil {
		t.Fatalf("Undo: %v (lines: %q)", err, lines)
	}
	if !f.called("claude", "mcp", "remove", "memorai", "-s", "user") {
		t.Errorf("Undo did not run the claude mcp remove command; calls: %#v", f.calls)
	}

	doc = readJSONDoc(t, settings)
	if doc["existing"] != "value" {
		t.Errorf("the original user key is gone: %#v", doc)
	}
	if doc["theme"] != "dark" {
		t.Errorf("the user's later key is gone: %#v", doc)
	}
	cmds := hookCommands(t, doc)
	foundUser, foundMemorai := false, false
	for _, c := range cmds {
		if c == "/bin/user-hook" {
			foundUser = true
		}
		if strings.Contains(c, "session-start --client claude-code") {
			foundMemorai = true
		}
	}
	if !foundUser {
		t.Errorf("the user's later hook is gone: %q", cmds)
	}
	if foundMemorai {
		t.Errorf("memorAI's hook survived the undo: %q", cmds)
	}
}

// TestConnectRefusesMalformedConfig: a settings.json that is not
// valid JSON is refused (the file stays untouched, the apply error
// says why) while the other tools still apply.
func TestConnectRefusesMalformedConfig(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, "{bad")

	cc := toolWithID(t, "claude-code")
	cd := toolWithID(t, "codex")
	ccActs, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan claude-code: %v", err)
	}
	cdActs, err := connect.Plan(f.env(), cd)
	if err != nil {
		t.Fatalf("Plan codex: %v", err)
	}

	err = connect.Apply(f.env(), ccActs, time.Now())
	if err == nil {
		t.Fatal("Apply claude-code succeeded, want the malformed file to refuse the edit")
	}
	if !strings.Contains(err.Error(), "not edited") {
		t.Errorf("the apply error does not say the file was not edited: %v", err)
	}
	got, err := os.ReadFile(settings)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if string(got) != "{bad" {
		t.Errorf("the malformed file was clobbered: %q", got)
	}

	// Codex is a different file: it still applies.
	if err := connect.Apply(f.env(), cdActs, time.Now()); err != nil {
		t.Fatalf("Apply codex: %v", err)
	}
	doc := readJSONDoc(t, filepath.Join(f.home, ".codex", "hooks.json"))
	cmds := hookCommands(t, doc)
	wantHook := f.bin + " session-start --client codex"
	if len(cmds) != 1 || cmds[0] != wantHook {
		t.Errorf("the codex hook is missing: %q", cmds)
	}
}

// TestInstructionBlockRoundTrip: the instruction-file entry — the
// recall preamble between the two markers — is added by the patch and
// removed exactly (marker line to marker line) by the unpatch, with
// the user text before and after byte-identical.
func TestInstructionBlockRoundTrip(t *testing.T) {
	patch, unpatch := connect.InstructionBlock()
	original := []byte("user line one\nuser line two\n")

	p1, err := patch(original)
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	s := string(p1)
	for _, want := range []string{"<!-- memorai:start -->", recall.Preamble, "<!-- memorai:end -->", "user line one", "user line two"} {
		if !strings.Contains(s, want) {
			t.Errorf("the patched file lacks %q:\n%s", want, s)
		}
	}

	// The patch is idempotent.
	p2, err := patch(p1)
	if err != nil {
		t.Fatalf("second patch: %v", err)
	}
	if !bytes.Equal(p2, p1) {
		t.Errorf("the patch is not idempotent:\n--- once ---\n%s\n--- twice ---\n%s", p1, p2)
	}

	// The user adds a line after the block; the unpatch removes
	// exactly the block's lines and keeps everything around it.
	p3 := append(append([]byte{}, p1...), "user line three\n"...)
	back, err := unpatch(p3)
	if err != nil {
		t.Fatalf("unpatch: %v", err)
	}
	if want := "user line one\nuser line two\nuser line three\n"; string(back) != want {
		t.Errorf("the unpatch with text after the block = %q, want %q", back, want)
	}

	// Without the later line, the round trip is byte-identical.
	back2, err := unpatch(p1)
	if err != nil {
		t.Fatalf("unpatch again: %v", err)
	}
	if !bytes.Equal(back2, original) {
		t.Errorf("the round trip differs from the original:\n--- back ---\n%s\n--- original ---\n%s", back2, original)
	}
}

// TestStatusFromSightings: a receiving sighting for claude-code sets
// Receiving for claude-code and nothing for codex; a connected
// sighting of an instruction-injecting client also counts as
// receiving.
func TestStatusFromSightings(t *testing.T) {
	home := t.TempDir()
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer d.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		client, kind, repo string
		at                 time.Time
	}{
		{"claude-code", sightings.Receiving, "r1", now},
		{"codex-mcp-client", sightings.Connected, "r2", now},
		{"qwen-cli-mcp-client-memorai", sightings.Connected, "r3", now},
	} {
		if err := d.WriteSighting(ctx, row.client, row.kind, row.repo, row.at.Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("WriteSighting (%s, %s, %s): %v", row.client, row.kind, row.repo, err)
		}
	}

	cc := toolWithID(t, "claude-code")
	cd := toolWithID(t, "codex")
	qc := toolWithID(t, "qwen-code")
	sts, err := connect.StatusOf(d, []connect.Tool{cc, cd, qc})
	if err != nil {
		t.Fatalf("StatusOf: %v", err)
	}
	if len(sts) != 3 {
		t.Fatalf("StatusOf returns %d statuses, want 3", len(sts))
	}
	// claude-code: the receiving sighting is seen, nothing else.
	if sts[0].Receiving == nil {
		t.Fatalf("claude-code Receiving is nil, want the r1 sighting")
	}
	if sts[0].Receiving.Client != "claude-code" || sts[0].Receiving.Repo != "r1" {
		t.Errorf("claude-code Receiving = (%s, %s), want (claude-code, r1)", sts[0].Receiving.Client, sts[0].Receiving.Repo)
	}
	if sts[0].Connected != nil {
		t.Errorf("claude-code Connected = %v, want nil", *sts[0].Connected)
	}
	// codex: the connected sighting is seen, but codex does not
	// inject instructions, so Receiving stays nil.
	if sts[1].Connected == nil || sts[1].Connected.Repo != "r2" {
		t.Fatalf("codex Connected = %v, want the r2 sighting", sts[1].Connected)
	}
	if sts[1].Receiving != nil {
		t.Errorf("codex Receiving = %v, want nil (no instruction injection)", *sts[1].Receiving)
	}
	// qwen-code: the client injects the MCP instructions, so the
	// connected sighting also counts as receiving.
	if sts[2].Connected == nil || sts[2].Connected.Repo != "r3" {
		t.Fatalf("qwen-code Connected = %v, want the r3 sighting", sts[2].Connected)
	}
	if sts[2].Receiving == nil || sts[2].Receiving.Repo != "r3" {
		t.Errorf("qwen-code Receiving = %v, want the connected r3 sighting (instructions injected)", sts[2].Receiving)
	}
}
