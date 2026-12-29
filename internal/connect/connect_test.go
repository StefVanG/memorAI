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
// would keep: claude and qwen rewrites the tool's own config file
// (.claude.json, .qwen/settings.json) on add/remove — the file
// connect now reads for the registration — codex keeps its state in
// the mcp map, which its get query reports.
type testEnv struct {
	home     string
	dataHome string
	bin      string
	calls    [][]string
	known    map[string]bool
	mcp      map[string]map[string]bool
	// codexGet, when set, overrides what the fake codex mcp get
	// returns: the 4d tests exercise the lookup's failure forms.
	codexGet func() ([]byte, error)
	t        *testing.T
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	f := &testEnv{
		home:     t.TempDir(),
		dataHome: t.TempDir(),
		bin:      "/opt/memorai",
		known:    map[string]bool{"claude": true, "codex": true, "qwen": true},
		mcp:      map[string]map[string]bool{},
		t:        t,
	}
	// The tool config-dir overrides are pinned to unset, so the
	// tools resolve under the temp user home no matter what the
	// machine has set.
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME",
		"OPENCODE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "VIBE_HOME"} {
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
// registration state the real CLIs keep. For claude and qwen that
// state is the tool's own config file, which the add/remove rewrites
// (setRegistration); codex keeps it in the mcp map, which its get
// reports. The server name of an add/remove call is the "memorai"
// token (the path argument is "/opt/memorai", a different token).
func (f *testEnv) run(name string, args ...string) ([]byte, error) {
	full := append([]string{name}, args...)
	f.calls = append(f.calls, full)
	if len(full) < 3 || full[1] != "mcp" {
		return nil, errors.New("unexpected call: " + strings.Join(full, " "))
	}
	switch full[2] {
	case "get":
		// codex mcp get <srv> (claude and qwen are queried by
		// reading their config file, never through their CLI)
		if name != "codex" {
			return nil, errors.New("no get for: " + strings.Join(full, " "))
		}
		if len(full) < 4 {
			return nil, errors.New("no server name in: " + strings.Join(full, " "))
		}
		if f.codexGet != nil {
			return f.codexGet()
		}
		srv := full[3]
		if f.mcp[name] != nil && f.mcp[name][srv] {
			return []byte(srv + "\n"), nil
		}
		// The real codex output for a missing server (codex-cli
		// 0.177.4): the only failure the lookup reads as
		// "not registered".
		return []byte("Error: No MCP server named '" + srv + "' found.\n"), errors.New("exit status 1")
	case "add":
		for _, a := range full[3:] {
			if a == "memorai" {
				if f.mcp[name] == nil {
					f.mcp[name] = map[string]bool{}
				}
				f.mcp[name]["memorai"] = true
				if file, ok := f.registrationFile(name); ok {
					f.writeRegistration(name, file, true)
				}
				return []byte("added"), nil
			}
		}
		return nil, errors.New("no server name in: " + strings.Join(full, " "))
	case "remove":
		for _, a := range full[3:] {
			if a == "memorai" {
				delete(f.mcp[name], "memorai")
				if file, ok := f.registrationFile(name); ok {
					f.writeRegistration(name, file, false)
				}
				return []byte("removed"), nil
			}
		}
		return nil, errors.New("no server name in: " + strings.Join(full, " "))
	}
	return nil, errors.New("unexpected mcp call: " + strings.Join(full, " "))
}

// registrationFile is the file the fake tool CLI rewrites on an mcp
// add/remove, the registration state connect reads: claude's
// .claude.json in the user home, qwen's settings.json in its config
// dir, pi's mcp.json in its agent dir, vibe's config.toml in its
// home. Codex and opencode have none here: connect still asks the
// codex CLI, and opencode is registered by a file patch, never a CLI
// call.
func (f *testEnv) registrationFile(name string) (string, bool) {
	switch name {
	case "claude":
		return filepath.Join(f.home, ".claude.json"), true
	case "qwen":
		return filepath.Join(f.home, ".qwen", "settings.json"), true
	case "pi":
		return filepath.Join(f.home, ".pi", "agent", "mcp.json"), true
	case "vibe":
		return filepath.Join(f.home, ".vibe", "config.toml"), true
	}
	return "", false
}

// writeRegistration keeps the fake CLI's registration state in its
// own file: the JSON mcpServers form for claude, qwen and pi (the
// shared setRegistration), the TOML [[mcp_servers]] table for vibe
// (its config is TOML, not JSON).
func (f *testEnv) writeRegistration(name, file string, on bool) {
	if name == "vibe" {
		f.setVibeRegistration(file, on)
		return
	}
	f.setRegistration(file, on)
}

// setVibeRegistration adds or removes the fake vibe CLI's memorai
// [[mcp_servers]] table in config.toml, creating the file and its
// folder like the real CLI and keeping every other line.
func (f *testEnv) setVibeRegistration(file string, on bool) {
	t := f.t
	data, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("the fake CLI cannot read %s: %v", file, err)
	}
	s := string(data)
	if on {
		if strings.Contains(s, `name = "memorai"`) {
			return
		}
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		s += "\n[[mcp_servers]]\nname = \"memorai\"\ncommand = \"" + f.bin + "\"\nargs = [\"mcp\"]\n"
	} else {
		s = removeVibeMemoraiTable(s)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatalf("the fake CLI cannot make %s: %v", filepath.Dir(file), err)
	}
	if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
		t.Fatalf("the fake CLI cannot write %s: %v", file, err)
	}
}

// removeVibeMemoraiTable drops the [[mcp_servers]] table whose name
// is memorai, the way the real vibe mcp remove does: a table runs to
// the next header line, and every other table stays.
func removeVibeMemoraiTable(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	i := 0
	for i < len(lines) {
		if strings.TrimSpace(lines[i]) == "[[mcp_servers]]" {
			j := i
			for j+1 < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[j+1]), "[") {
				j++
			}
			isMemorai := false
			for k := i; k <= j; k++ {
				if strings.TrimSpace(lines[k]) == `name = "memorai"` {
					isMemorai = true
				}
			}
			if !isMemorai {
				out = append(out, lines[i:j+1]...)
			}
			i = j + 1
			continue
		}
		out = append(out, lines[i])
		i++
	}
	return strings.Join(out, "\n")
}

// setRegistration adds or removes the fake CLI's memorai entry in
// the registration file, creating the file and its folder like the
// real CLI and keeping every other key it holds.
func (f *testEnv) setRegistration(file string, on bool) {
	t := f.t
	var doc map[string]any
	if data, err := os.ReadFile(file); err == nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("the fake CLI cannot read its own config %s: %v", file, err)
		}
	}
	if doc == nil {
		doc = map[string]any{}
	}
	servers, _ := doc["mcpServers"].(map[string]any)
	if on {
		if servers == nil {
			servers = map[string]any{}
		}
		servers["memorai"] = map[string]any{}
	} else if servers != nil {
		delete(servers, "memorai")
		if len(servers) == 0 {
			// The last server is gone: the empty section goes too,
			// like the real CLIs' own remove.
			servers = nil
			delete(doc, "mcpServers")
		}
	}
	if servers != nil {
		doc["mcpServers"] = servers
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("the fake CLI cannot write %s: %v", file, err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatalf("the fake CLI cannot make %s: %v", filepath.Dir(file), err)
	}
	if err := os.WriteFile(file, append(out, '\n'), 0o600); err != nil {
		t.Fatalf("the fake CLI cannot write %s: %v", file, err)
	}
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

// hookCommandsSoft is hookCommands without the fatal: it returns nil
// when the document has no hooks at all, as after a clean undo drops
// the key.
func hookCommandsSoft(t *testing.T, doc map[string]any) []string {
	t.Helper()
	hooks, _ := doc["hooks"].(map[string]any)
	if hooks == nil {
		return nil
	}
	list, _ := hooks["SessionStart"].([]any)
	var out []string
	for _, e := range list {
		entry, _ := e.(map[string]any)
		if entry == nil {
			continue
		}
		inner, _ := entry["hooks"].([]any)
		for _, h := range inner {
			hook, _ := h.(map[string]any)
			if hook == nil {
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
// is exactly the mcp add command (with its undo command), the
// settings.json hook patch and the skill install, in that order.
func TestPlanClaudeCodeFresh(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 3 {
		t.Fatalf("Plan returns %d actions, want 3: %#v", len(acts), acts)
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
	// The skill install is the whole-file action at the tool's user
	// skills folder.
	if !acts[2].Skill {
		t.Errorf("action 2 is not the skill action: %#v", acts[2])
	}
	wantSkill := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	if acts[2].File != wantSkill {
		t.Errorf("action 2 file = %q, want %q", acts[2].File, wantSkill)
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
	if len(acts) != 3 {
		t.Fatalf("first Plan returns %d actions, want 3", len(acts))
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
	if len(acts) != 3 {
		t.Fatalf("Plan returns %d actions, want 3", len(acts))
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// The backup equals the original bytes, under the file's path
	// relative to the home with the separator made __.
	backup := filepath.Join(backupDir(t, f, "claude-code"), "home__.claude__settings.json")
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
			Touches  []string `json:"touches"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(mData, &m); err != nil {
		t.Fatalf("the manifest is not valid JSON: %v\n%s", err, mData)
	}
	if m.Tool != "claude-code" {
		t.Errorf("the manifest tool = %q, want claude-code", m.Tool)
	}
	if len(m.Actions) != 3 {
		t.Fatalf("the manifest lists %d actions, want 3: %#v", len(m.Actions), m.Actions)
	}
	if m.Actions[0].Command == nil || m.Actions[0].File != "" {
		t.Errorf("the manifest's first action is not the command action: %#v", m.Actions[0])
	}
	if len(m.Actions[0].Touches) != 1 || m.Actions[0].Touches[0] != filepath.Join(f.home, ".claude.json") {
		t.Errorf("the manifest's command action does not record the file the add rewrites: %#v", m.Actions[0])
	}
	if m.Actions[1].File != settings {
		t.Errorf("the manifest's second action file = %q, want %q", m.Actions[1].File, settings)
	}
	if wantSkill := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md"); m.Actions[2].File != wantSkill {
		t.Errorf("the manifest's third action file = %q, want the skill %q", m.Actions[2].File, wantSkill)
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
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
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

	lines, err := connect.Undo(f.env(), "claude-code", now)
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
// valid JSON is an error for the plan (the file stays untouched, the
// error says why) while the other tools still plan and apply.
func TestConnectRefusesMalformedConfig(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, "{bad")

	cc := toolWithID(t, "claude-code")
	cd := toolWithID(t, "codex")
	_, err := connect.Plan(f.env(), cc)
	if err == nil {
		t.Fatal("Plan claude-code succeeded, want the malformed file to refuse the plan")
	}
	if !strings.Contains(err.Error(), "not edited") {
		t.Errorf("the plan error does not say the file was not edited: %v", err)
	}
	got, err := os.ReadFile(settings)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if string(got) != "{bad" {
		t.Errorf("the malformed file was clobbered: %q", got)
	}

	// Codex is a different file: it still plans and applies.
	cdActs, err := connect.Plan(f.env(), cd)
	if err != nil {
		t.Fatalf("Plan codex: %v", err)
	}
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

// mustRead reads a file, failing the test on any error.
func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// manifestActionForTest is the manifest shape the tests read back,
// including the replaced field that records an upgraded hook.
type manifestActionForTest struct {
	Describe string   `json:"describe"`
	Command  []string `json:"command"`
	UndoCmd  []string `json:"undo_command"`
	File     string   `json:"file"`
	Replaced string   `json:"replaced"`
}

// mustReadManifest reads the newest connect manifest's actions.
func mustReadManifest(t *testing.T, f *testEnv, tool string) []manifestActionForTest {
	t.Helper()
	data := mustRead(t, filepath.Join(backupDir(t, f, tool), "manifest.json"))
	var m struct {
		Tool    string                  `json:"tool"`
		Actions []manifestActionForTest `json:"actions"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("the manifest is not valid JSON: %v\n%s", err, data)
	}
	return m.Actions
}

// orderFixture is a settings file in the tools' two-space form: an
// out-of-alphabetical key order, a number with a literal decimal
// (1.0), an empty object, an empty array and a string carrying the
// characters Go's HTML escaping would mangle (& and >).
const orderFixture = `{
  "zeta": {
    "cmd": "a && b > c"
  },
  "price": 1.0,
  "empty": {},
  "list": [],
  "alpha": true
}
`

// TestPatchKeepsFileOrderAndText pins the order-preserving edit: a
// file in the two-space form changes only inside hooks.SessionStart —
// the key order, the number text (1.0 stays 1.0), the string text
// (& and > are not HTML-escaped) and the trailing newline all come
// back byte-identical.
func TestPatchKeepsFileOrderAndText(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, orderFixture)

	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got := mustRead(t, settings)
	wantHook := f.bin + " session-start --client claude-code"
	wantAfterApply := `{
  "zeta": {
    "cmd": "a && b > c"
  },
  "price": 1.0,
  "empty": {},
  "list": [],
  "alpha": true,
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {
            "type": "command",
            "command": "` + wantHook + `"
          }
        ]
      }
    ]
  }
}
`
	if string(got) != wantAfterApply {
		t.Errorf("Apply changed more than hooks.SessionStart:\n--- got ---\n%s\n--- want ---\n%s", got, wantAfterApply)
	}

	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("Undo: %v (lines: %q)", err, lines)
	}
	got = mustRead(t, settings)
	if string(got) != orderFixture {
		t.Errorf("Undo did not restore the file byte-for-byte:\n--- got ---\n%s\n--- want ---\n%s", got, orderFixture)
	}
}

// TestPatchKeepsMissingTrailingNewline: a file without a trailing
// newline stays without one after the edit and after the undo.
func TestPatchKeepsMissingTrailingNewline(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	fixture := strings.TrimSuffix(orderFixture, "\n")
	mustSeed(t, settings, fixture)

	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got := mustRead(t, settings)
	if bytes.HasSuffix(got, []byte("\n")) {
		t.Errorf("Apply added a trailing newline the original lacked:\n%s", got)
	}
	doc := mustParse(t, got)
	cmds := hookCommands(t, doc)
	wantHook := f.bin + " session-start --client claude-code"
	if len(cmds) != 1 || cmds[0] != wantHook {
		t.Errorf("the edit is not the hook: %q", cmds)
	}

	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("Undo: %v (lines: %q)", err, lines)
	}
	got = mustRead(t, settings)
	if string(got) != fixture {
		t.Errorf("Undo did not restore the bytes (the original had no trailing newline):\n--- got ---\n%q\n--- want ---\n%q", got, fixture)
	}
}

// TestUndoRestoresUpgradedHook: connect upgrades a pre-v1 memorAI hook
// (a session-start command without --client) in place; undo puts that
// old command back where the --client command is, leaving the other
// commands in the entry untouched and the file byte-identical.
func TestUndoRestoresUpgradedHook(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	original := `{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "/x/cc-status"
          },
          {
            "type": "command",
            "command": "/y/memorai session-start"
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
	// The upgrade replaced the old command in place: one entry, the
	// first command untouched, the second now the --client form.
	got := mustRead(t, settings)
	doc := mustParse(t, got)
	cmds := hookCommands(t, doc)
	wantHook := f.bin + " session-start --client claude-code"
	if len(cmds) != 2 || cmds[0] != "/x/cc-status" || cmds[1] != wantHook {
		t.Errorf("the upgrade is wrong: %q (want [/x/cc-status, %s])", cmds, wantHook)
	}
	if list := doc["hooks"].(map[string]any)["SessionStart"].([]any); len(list) != 1 {
		t.Errorf("the upgrade left %d entries, want 1: %#v", len(list), list)
	}
	// The manifest's file action records the old command.
	acts2 := mustReadManifest(t, f, "claude-code")
	if len(acts2) != 3 {
		t.Fatalf("the manifest lists %d actions, want 3: %#v", len(acts2), acts2)
	}
	if acts2[1].File != settings {
		t.Fatalf("the manifest's second action is not the file action: %#v", acts2[1])
	}
	if acts2[1].Replaced != "/y/memorai session-start" {
		t.Errorf("the manifest action replaced = %q, want %q", acts2[1].Replaced, "/y/memorai session-start")
	}

	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("Undo: %v (lines: %q)", err, lines)
	}
	got = mustRead(t, settings)
	if string(got) != original {
		t.Errorf("Undo did not restore the upgraded hook to the original bytes:\n--- got ---\n%s\n--- want ---\n%s", got, original)
	}
}

// TestUndoTwiceIsNoop: a clean undo marks the manifest undone, so a
// second --undo reports nothing to undo and runs no tool command.
func TestUndoTwiceIsNoop(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	original := "{\n  \"alpha\": true\n}\n"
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
	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("first Undo: %v (lines: %q)", err, lines)
	}
	if got := string(mustRead(t, settings)); got != original {
		t.Errorf("the first Undo did not restore the file:\n--- got ---\n%s\n--- want ---\n%s", got, original)
	}
	// The connect's own folder (named by the connect stamp) carries the
	// renamed manifest; the undo's backup is a different, suffixed folder.
	stamp := now.UTC().Format("20060102T150405Z0700")
	undone := filepath.Join(f.dataHome, "connect-backups", "claude-code", stamp, "manifest.undone.json")
	if _, err := os.Stat(undone); err != nil {
		t.Fatalf("the manifest was not marked undone: %v", err)
	}
	// The second undo: no error, one line, and no tool command run.
	before := len(f.calls)
	lines, err = connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("second Undo: %v (lines: %q)", err, lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "nothing to undo") {
		t.Errorf("second Undo lines = %#v, want one line containing 'nothing to undo'", lines)
	}
	if after := f.calls[before:]; len(after) != 0 {
		t.Errorf("second Undo ran %d tool commands, want none: %#v", len(after), after)
	}
}

// TestUndoAlreadyRemovedRegistration: the user removed the MCP
// registration themselves; the undo does not run the remove command
// again — it reports the registration already removed and still
// unpatches the hook file.
func TestUndoAlreadyRemovedRegistration(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	mustSeed(t, settings, "{\n  \"alpha\": true\n}\n")

	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 14, 10, 2, 3, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// The user removes the registration through their own CLI.
	if _, err := f.run("claude", "mcp", "remove", "memorai", "-s", "user"); err != nil {
		t.Fatalf("the user's remove: %v", err)
	}

	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("Undo: %v (lines: %q)", err, lines)
	}
	foundAlreadyRemoved := false
	for _, l := range lines {
		if strings.Contains(l, "already removed") {
			foundAlreadyRemoved = true
		}
	}
	if !foundAlreadyRemoved {
		t.Errorf("Undo lines lack 'already removed': %#v", lines)
	}
	// The undo did not run the remove command: the only mcp calls are
	// the registration query.
	for _, c := range f.calls {
		if strings.Join(c, "\x00") == strings.Join([]string{"claude", "mcp", "remove", "memorai", "-s", "user"}, "\x00") {
			// The user's own remove (above) is the only remove call.
		}
	}
	removes := 0
	for _, c := range f.calls {
		if len(c) >= 3 && c[1] == "mcp" && c[2] == "remove" {
			removes++
		}
	}
	if removes != 1 {
		t.Errorf("Undo ran %d remove commands, want 1 (the user's own): calls %#v", removes, f.calls)
	}
	// The hook file is unpatched: a clean undo drops the hooks key.
	doc := mustParse(t, mustRead(t, settings))
	if cmds := hookCommandsSoft(t, doc); len(cmds) != 0 {
		t.Errorf("the hook survived the undo: %q", cmds)
	}
}

// TestConnectUndoSameSecond: a connect and an undo in the same second
// write their backups to different folders — the connect keeps the
// original bytes and the undo goes to <stamp>-2, so neither clobbers
// the other.
func TestConnectUndoSameSecond(t *testing.T) {
	f := newTestEnv(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	original := "{\n  \"alpha\": true\n}\n"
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
	base := filepath.Join(f.dataHome, "connect-backups", "claude-code")
	stamp := now.UTC().Format("20060102T150405Z0700")
	// The connect backup keeps the original bytes.
	connectBackup := filepath.Join(base, stamp, "home__.claude__settings.json")
	got, err := os.ReadFile(connectBackup)
	if err != nil {
		t.Fatalf("read the connect backup: %v", err)
	}
	if !bytes.Equal(got, []byte(original)) {
		t.Errorf("the connect backup was clobbered by the undo:\n--- got ---\n%s\n--- want ---\n%s", got, original)
	}
	// The undo backup is in a different folder, and holds the patched
	// file, not the original.
	undoBackup := filepath.Join(base, stamp+"-2", "home__.claude__settings.json")
	undoGot, err := os.ReadFile(undoBackup)
	if err != nil {
		t.Fatalf("the undo backup is not in %s-2: %v", stamp, err)
	}
	if bytes.Equal(undoGot, []byte(original)) {
		t.Errorf("the undo backup equals the original; it should hold the patched file:\n%s", undoGot)
	}
}
