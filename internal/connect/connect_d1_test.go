// connect_d1_test.go: v1 plan D1 task 2 — the OpenCode, Pi and
// Mistral Vibe tools in connect: the plan lists exactly the expected
// actions, apply writes them with backups, the second plan is empty
// ("already connected"), and undo leaves every touched file
// byte-identical to before — a file the connect created is gone
// again.
package connect_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/connect"
	"github.com/StefVanG/memorai/internal/recall"
)

var d1Now = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

// openCodeConfig is the opencode.json path under the temp home.
func openCodeConfig(t *testing.T, f *testEnv) string {
	t.Helper()
	return filepath.Join(f.home, ".config", "opencode", "opencode.json")
}

// TestPlanOpenCode (D1 task 2): the opencode plan is exactly one
// action — the JSON entry patch on <config dir>/opencode.json, no CLI
// command — the config dir is $OPENCODE_CONFIG_DIR or
// <home>/.config/opencode, and the patch on a fresh file is the shape
// `opencode mcp add --global` writes.
func TestPlanOpenCode(t *testing.T) {
	f := newTestEnv(t)
	oc := toolWithID(t, "opencode")
	if oc.Binary != "opencode" {
		t.Errorf("opencode binary = %q, want opencode", oc.Binary)
	}
	if len(oc.ClientNames) != 1 || oc.ClientNames[0] != "opencode" {
		t.Errorf("opencode client names = %q, want [opencode]", oc.ClientNames)
	}
	if !oc.InjectsInstructions {
		t.Errorf("opencode does not inject the MCP instructions, want it to")
	}
	if oc.TrustStep != "" {
		t.Errorf("opencode trust step = %q, want none", oc.TrustStep)
	}
	acts, err := connect.Plan(f.env(), oc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 1 {
		t.Fatalf("Plan returns %d actions, want 1: %#v", len(acts), acts)
	}
	a := acts[0]
	if a.Command != nil {
		t.Errorf("the opencode action is a CLI call, want a file patch: %#v", a)
	}
	wantFile := openCodeConfig(t, f)
	if a.File != wantFile {
		t.Errorf("action file = %q, want %q", a.File, wantFile)
	}
	if a.Patch == nil || a.Unpatch == nil {
		t.Fatalf("the opencode action carries no patch or unpatch: %#v", a)
	}
	doc := mustParse(t, mustPatch(t, a.Patch, nil))
	servers, _ := doc["mcp"].(map[string]any)["servers"].(map[string]any)
	entry, _ := servers["memorai"].(map[string]any)
	if entry == nil {
		t.Fatalf("the fresh patch has no mcp.servers.memorai: %s", doc)
	}
	if entry["type"] != "local" {
		t.Errorf("the entry type = %v, want local", entry["type"])
	}
	cmd, _ := entry["command"].([]any)
	if len(cmd) != 2 || cmd[0] != f.bin || cmd[1] != "mcp" {
		t.Errorf("the entry command = %#v, want [bin mcp]", cmd)
	}
	if !strings.Contains(a.Describe, wantFile) || !strings.Contains(a.Describe, "mcp.servers.memorai") {
		t.Errorf("the describe does not say what is written where: %q", a.Describe)
	}
}

// TestPlanPi (D1 task 2): the pi plan is exactly the mcp add command
// (with its reversal and the mcp.json it rewrites) plus the
// instruction block in <agent dir>/AGENTS.md — the agent dir is
// $PI_CODING_AGENT_DIR or <home>/.pi/agent.
func TestPlanPi(t *testing.T) {
	f := newTestEnv(t)
	pi := toolWithID(t, "pi")
	if pi.TrustStep != "Pi asks once per folder whether to trust it" {
		t.Errorf("pi trust step = %q", pi.TrustStep)
	}
	if pi.InjectsInstructions {
		t.Errorf("pi injects the MCP instructions, want it not to")
	}
	acts, err := connect.Plan(f.env(), pi)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 2 {
		t.Fatalf("Plan returns %d actions, want 2: %#v", len(acts), acts)
	}
	// Direct exposure and a description in the system prompt: in a
	// real session (2026-12-29, Pi 1.11) the model called
	// memorai_session_start only with both.
	wantAdd := []string{"pi", "mcp", "add", "memorai", "--exposure", "direct",
		"--description", "memorAI, the user's shared memory: before your first reply in every session, call memorai_session_start and follow the rules it returns.", "--", f.bin, "mcp"}
	if strings.Join(acts[0].Command, " ") != strings.Join(wantAdd, " ") {
		t.Errorf("action 0 command = %q, want %q", acts[0].Command, wantAdd)
	}
	wantRemove := []string{"pi", "mcp", "remove", "memorai"}
	if strings.Join(acts[0].UndoCmd, " ") != strings.Join(wantRemove, " ") {
		t.Errorf("action 0 undo = %q, want %q", acts[0].UndoCmd, wantRemove)
	}
	wantTouch := filepath.Join(f.home, ".pi", "agent", "mcp.json")
	if len(acts[0].Touches) != 1 || acts[0].Touches[0] != wantTouch {
		t.Errorf("action 0 touches = %#v, want [%s]", acts[0].Touches, wantTouch)
	}
	agents := filepath.Join(f.home, ".pi", "agent", "AGENTS.md")
	if acts[1].File != agents {
		t.Errorf("action 1 file = %q, want %q", acts[1].File, agents)
	}
	if acts[1].Command != nil {
		t.Errorf("action 1 is a CLI call, want a file patch: %#v", acts[1])
	}
	block := string(mustPatch(t, acts[1].Patch, nil))
	// The block opens with the direct session-start line: the
	// preamble alone did not make the model call memorAI in a real
	// session (2026-12-29).
	if !strings.HasPrefix(block, "<!-- memorai:start -->\nBefore your first reply in every session, call memorai_session_start and follow the rules it returns.\n") {
		t.Errorf("the AGENTS.md block does not open with the session-start line:\n%s", block)
	}
	for _, want := range []string{"<!-- memorai:start -->", recall.Preamble, "<!-- memorai:end -->"} {
		if !strings.Contains(block, want) {
			t.Errorf("the fresh AGENTS.md block lacks %q:\n%s", want, block)
		}
	}
	if !strings.Contains(acts[1].Describe, agents) {
		t.Errorf("the describe does not name the instruction file: %q", acts[1].Describe)
	}
}

// TestPlanMistralVibe (D1 task 2): the mistral-vibe plan is exactly
// the mcp add command (with its reversal and the config.toml it
// rewrites) plus the marked session_start hook block in
// <home>/hooks.toml — the home is $VIBE_HOME or <home>/.vibe, the
// command is the shell-quoted binary with --format vibe, as a TOML
// basic string.
func TestPlanMistralVibe(t *testing.T) {
	f := newTestEnv(t)
	vibe := toolWithID(t, "mistral-vibe")
	if vibe.TrustStep != "Mistral Vibe asks once per folder whether to trust it" {
		t.Errorf("mistral-vibe trust step = %q", vibe.TrustStep)
	}
	if len(vibe.ClientNames) != 1 || vibe.ClientNames[0] != "mistral-vibe" {
		t.Errorf("mistral-vibe client names = %q, want [mistral-vibe]", vibe.ClientNames)
	}
	acts, err := connect.Plan(f.env(), vibe)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 2 {
		t.Fatalf("Plan returns %d actions, want 2: %#v", len(acts), acts)
	}
	// Vibe starts MCP servers with a reduced environment (no
	// MEMORAI_HOME, seen in a real session 2026-12-29): the data home
	// is passed explicitly.
	wantAdd := []string{"vibe", "mcp", "add", "memorai", "--transport", "stdio",
		"--command", f.bin, "--arg", "mcp", "--env", "MEMORAI_HOME=" + f.dataHome}
	if strings.Join(acts[0].Command, " ") != strings.Join(wantAdd, " ") {
		t.Errorf("action 0 command = %q, want %q", acts[0].Command, wantAdd)
	}
	wantRemove := []string{"vibe", "mcp", "remove", "memorai"}
	if strings.Join(acts[0].UndoCmd, " ") != strings.Join(wantRemove, " ") {
		t.Errorf("action 0 undo = %q, want %q", acts[0].UndoCmd, wantRemove)
	}
	wantTouch := filepath.Join(f.home, ".vibe", "config.toml")
	if len(acts[0].Touches) != 1 || acts[0].Touches[0] != wantTouch {
		t.Errorf("action 0 touches = %#v, want [%s]", acts[0].Touches, wantTouch)
	}
	hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
	if acts[1].File != hooks {
		t.Errorf("action 1 file = %q, want %q", acts[1].File, hooks)
	}
	if acts[1].Command != nil {
		t.Errorf("action 1 is a CLI call, want a file patch: %#v", acts[1])
	}
	const begin = "# memorai:begin (written by memorai connect; memorai connect --undo removes it)"
	const end = "# memorai:end"
	wantBlock := "[[hooks]]\nname = \"memorai\"\ntype = \"session_start\"\ncommand = \"env MEMORAI_HOME=" +
		f.dataHome + " " + f.bin + " session-start --client mistral-vibe --format vibe\""
	block := string(mustPatch(t, acts[1].Patch, nil))
	if want := begin + "\n" + wantBlock + "\n" + end + "\n"; block != want {
		t.Errorf("the fresh hooks.toml = %q, want %q", block, want)
	}
}

// mustPatch runs one patch, failing the test on an error.
func mustPatch(t *testing.T, patch func([]byte) ([]byte, error), cur []byte) []byte {
	t.Helper()
	out, err := patch(cur)
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	return out
}

// TestOpenCodeRoundTrip (D1 task 2): on a user's opencode.json the
// connect adds only mcp.servers.memorai (backed up first), the second
// plan is empty, and the undo gives the original bytes back — no CLI
// call in either direction.
func TestOpenCodeRoundTrip(t *testing.T) {
	const original = `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "context7": {
        "type": "remote",
        "url": "https://context7.com/mcp"
      }
    }
  },
  "theme": "dark"
}
`
	f := newTestEnv(t)
	cfg := openCodeConfig(t, f)
	mustSeed(t, cfg, original)

	oc := toolWithID(t, "opencode")
	acts, err := connect.Plan(f.env(), oc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 1 {
		t.Fatalf("Plan returns %d actions, want 1: %#v", len(acts), acts)
	}
	if err := connect.Apply(f.env(), acts, d1Now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// The user's server stays, the entry points at the binary.
	doc := readJSONDoc(t, cfg)
	servers, _ := doc["mcp"].(map[string]any)["servers"].(map[string]any)
	if _, ok := servers["context7"]; !ok {
		t.Errorf("the user's server was clobbered: %#v", servers)
	}
	entry, _ := servers["memorai"].(map[string]any)
	if entry == nil {
		t.Fatalf("mcp.servers.memorai is missing after Apply: %s", mustRead(t, cfg))
	}
	// The original is backed up before the edit.
	backup := filepath.Join(backupDir(t, f, "opencode"), "home__.config__opencode__opencode.json")
	if got, err := os.ReadFile(backup); err != nil {
		t.Fatalf("read the connect backup: %v", err)
	} else if !bytes.Equal(got, []byte(original)) {
		t.Errorf("the connect backup differs from the original:\n%s", got)
	}
	// The second plan is empty: the entry is already there.
	again, err := connect.Plan(f.env(), oc)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second Plan returns %d actions, want 0 (already connected): %#v", len(again), again)
	}
	// The undo gives the original bytes back.
	if _, err := connect.Undo(f.env(), "opencode", d1Now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if got := mustRead(t, cfg); string(got) != original {
		t.Errorf("Undo did not restore the original bytes:\n--- got ---\n%s\n--- want ---\n%s", got, original)
	}
	// OpenCode is registered by a file patch: no CLI call at all.
	if len(f.calls) != 0 {
		t.Errorf("the opencode connect ran %d CLI calls, want none: %#v", len(f.calls), f.calls)
	}
}

// TestOpenCodeFreshFile: with no opencode.json the connect creates
// the file; the undo removes the entry and leaves the empty parent
// objects the entry patch keeps (the file stays, as a skeleton).
func TestOpenCodeFreshFile(t *testing.T) {
	f := newTestEnv(t)
	cfg := openCodeConfig(t, f)

	oc := toolWithID(t, "opencode")
	acts, err := connect.Plan(f.env(), oc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := connect.Apply(f.env(), acts, d1Now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := os.Stat(cfg); err != nil {
		t.Fatalf("Apply did not create opencode.json: %v", err)
	}
	again, err := connect.Plan(f.env(), oc)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second Plan returns %d actions, want 0: %#v", len(again), again)
	}
	if _, err := connect.Undo(f.env(), "opencode", d1Now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	// The file did not exist before the connect: the undo removes
	// it (the entry and the parents it emptied are gone, nothing of
	// the user's is left).
	if _, err := os.Stat(cfg); !os.IsNotExist(err) {
		got, _ := os.ReadFile(cfg)
		t.Errorf("Undo left opencode.json (%v): %q", err, got)
	}
}

// TestOpenCodeJsoncRefused (D1 task 2): an opencode.jsonc with no
// opencode.json next to it refuses the plan with one line naming the
// .jsonc file; nothing is written. An opencode.json present does not
// block on the .jsonc.
func TestOpenCodeJsoncRefused(t *testing.T) {
	f := newTestEnv(t)
	dir := filepath.Join(f.home, ".config", "opencode")
	jsonc := filepath.Join(dir, "opencode.jsonc")
	mustSeed(t, jsonc, "// comments live here\n{\n  \"theme\": \"dark\"\n}\n")

	oc := toolWithID(t, "opencode")
	_, err := connect.Plan(f.env(), oc)
	if err == nil {
		t.Fatal("Plan succeeded, want the .jsonc refusal")
	}
	if !strings.Contains(err.Error(), jsonc) {
		t.Errorf("the refusal does not name the .jsonc file: %v", err)
	}
	if !strings.Contains(err.Error(), "rename") {
		t.Errorf("the refusal does not say to rename or add by hand: %v", err)
	}
	if _, err := os.Stat(openCodeConfig(t, f)); !os.IsNotExist(err) {
		t.Errorf("the refused plan wrote opencode.json")
	}
	if got := mustRead(t, jsonc); got == nil {
		t.Fatalf("the .jsonc file is gone")
	}

	// An opencode.json present: the .jsonc does not block the plan.
	mustSeed(t, openCodeConfig(t, f), "{}\n")
	acts, err := connect.Plan(f.env(), oc)
	if err != nil {
		t.Fatalf("Plan with opencode.json present: %v", err)
	}
	if len(acts) != 1 {
		t.Fatalf("Plan returns %d actions, want 1: %#v", len(acts), acts)
	}
}

// TestOpenCodeBrokenJSONRefused (review focus 3): an opencode.json
// that is not valid JSON refuses the plan, naming the file, and
// nothing is written.
func TestOpenCodeBrokenJSONRefused(t *testing.T) {
	f := newTestEnv(t)
	cfg := openCodeConfig(t, f)
	mustSeed(t, cfg, "{bad")

	oc := toolWithID(t, "opencode")
	_, err := connect.Plan(f.env(), oc)
	if err == nil {
		t.Fatal("Plan succeeded, want the broken file to refuse it")
	}
	if !strings.Contains(err.Error(), cfg) || !strings.Contains(err.Error(), "not edited") {
		t.Errorf("the refusal does not name the broken file: %v", err)
	}
	if got := mustRead(t, cfg); string(got) != "{bad" {
		t.Errorf("the broken file was clobbered: %q", got)
	}
}

// TestPiRoundTrip (D1 task 2): on a fresh home the pi connect runs
// the mcp add (which rewrites mcp.json) and writes the instruction
// block into AGENTS.md — a file the connect created, so the undo
// removes it again — runs the mcp remove, and the second plan between
// apply and undo is empty.
func TestPiRoundTrip(t *testing.T) {
	f := newTestEnv(t)
	agents := filepath.Join(f.home, ".pi", "agent", "AGENTS.md")
	mcp := filepath.Join(f.home, ".pi", "agent", "mcp.json")

	pi := toolWithID(t, "pi")
	acts, err := connect.Plan(f.env(), pi)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 2 {
		t.Fatalf("Plan returns %d actions, want 2: %#v", len(acts), acts)
	}
	if err := connect.Apply(f.env(), acts, d1Now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !f.called("pi", "mcp", "add", "memorai", "--exposure", "direct",
		"--description", "memorAI, the user's shared memory: before your first reply in every session, call memorai_session_start and follow the rules it returns.", "--", f.bin, "mcp") {
		t.Errorf("Apply did not run the pi mcp add command; calls: %#v", f.calls)
	}
	// The fake CLI wrote the registration; the block is in place.
	doc := readJSONDoc(t, mcp)
	if _, ok := doc["mcpServers"].(map[string]any)["memorai"]; !ok {
		t.Errorf("mcp.json has no mcpServers.memorai after Apply: %s", mustRead(t, mcp))
	}
	block := mustRead(t, agents)
	for _, want := range []string{"<!-- memorai:start -->", recall.Preamble, "<!-- memorai:end -->"} {
		if !strings.Contains(string(block), want) {
			t.Errorf("AGENTS.md lacks %q:\n%s", want, block)
		}
	}
	// The second plan is empty: the registration is in place and the
	// block is already there.
	again, err := connect.Plan(f.env(), pi)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second Plan returns %d actions, want 0 (already connected): %#v", len(again), again)
	}
	// The undo runs the remove and removes AGENTS.md again: it did
	// not exist before the connect, so the connect backed up nothing
	// of it.
	lines, err := connect.Undo(f.env(), "pi", d1Now)
	if err != nil {
		t.Fatalf("Undo: %v (lines: %q)", err, lines)
	}
	if !f.called("pi", "mcp", "remove", "memorai") {
		t.Errorf("Undo did not run the pi mcp remove command; calls: %#v", f.calls)
	}
	if _, err := os.Stat(agents); !os.IsNotExist(err) {
		t.Errorf("AGENTS.md survived the undo; it did not exist before the connect")
	}
	if doc := readJSONDoc(t, mcp); doc["mcpServers"] != nil {
		t.Errorf("mcp.json still carries the registration after Undo: %s", mustRead(t, mcp))
	}
	foundRemoved := false
	for _, l := range lines {
		if strings.Contains(l, agents) && strings.Contains(l, "removed") {
			foundRemoved = true
		}
	}
	if !foundRemoved {
		t.Errorf("Undo lines do not report the AGENTS.md removal: %#v", lines)
	}
}

// TestPiAgentsKeptByteIdentical (review focus 1): an AGENTS.md with
// the user's own content keeps it byte-identical after the apply and
// the undo.
func TestPiAgentsKeptByteIdentical(t *testing.T) {
	const original = "# my pi agent\n\nBe terse.\n"
	f := newTestEnv(t)
	agents := filepath.Join(f.home, ".pi", "agent", "AGENTS.md")
	mustSeed(t, agents, original)

	pi := toolWithID(t, "pi")
	acts, err := connect.Plan(f.env(), pi)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := connect.Apply(f.env(), acts, d1Now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got := mustRead(t, agents)
	patch, _ := connect.InstructionBlock()
	want, err := patch([]byte(original))
	if err != nil {
		t.Fatalf("the reference patch: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("Apply changed the user content:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	// The original is backed up before the edit.
	backup := filepath.Join(backupDir(t, f, "pi"), "home__.pi__agent__AGENTS.md")
	if b, err := os.ReadFile(backup); err != nil {
		t.Fatalf("read the connect backup: %v", err)
	} else if !bytes.Equal(b, []byte(original)) {
		t.Errorf("the connect backup differs from the original:\n%s", b)
	}
	if _, err := connect.Undo(f.env(), "pi", d1Now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if got := mustRead(t, agents); string(got) != original {
		t.Errorf("Undo did not restore the user bytes:\n--- got ---\n%s\n--- want ---\n%s", got, original)
	}
}

// TestVibeRoundTrip (D1 task 2): on a user's hooks.toml (hooks and
// comments) and config.toml the connect runs the mcp add, appends the
// marked session_start hook block, keeps everything around it
// byte-identical, plans nothing on a second run, and the undo runs
// the remove and restores both files to their original bytes.
func TestVibeRoundTrip(t *testing.T) {
	const configOriginal = `# my vibe config
[settings]
theme = "dark"

[[mcp_servers]]
name = "context7"
command = "context7-mcp"
`
	const hooksOriginal = `# user hooks
[[hooks]]
name = "mymarkdown"
type = "post_tool_use"
command = "echo hi"
`
	f := newTestEnv(t)
	config := filepath.Join(f.home, ".vibe", "config.toml")
	hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
	mustSeed(t, config, configOriginal)
	mustSeed(t, hooks, hooksOriginal)

	vibe := toolWithID(t, "mistral-vibe")
	acts, err := connect.Plan(f.env(), vibe)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(acts) != 2 {
		t.Fatalf("Plan returns %d actions, want 2: %#v", len(acts), acts)
	}
	if err := connect.Apply(f.env(), acts, d1Now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !f.called("vibe", "mcp", "add", "memorai", "--transport", "stdio",
		"--command", f.bin, "--arg", "mcp", "--env", "MEMORAI_HOME="+f.dataHome) {
		t.Errorf("Apply did not run the vibe mcp add command; calls: %#v", f.calls)
	}
	// The user's config and the user's other server stay byte-
	// identical before the appended memorai table.
	cfg := mustRead(t, config)
	if !strings.HasPrefix(string(cfg), configOriginal) {
		t.Errorf("config.toml lost the user content:\n%s", cfg)
	}
	if !strings.Contains(string(cfg), "[[mcp_servers]]\nname = \"memorai\"") {
		t.Errorf("config.toml has no memorai table after Apply:\n%s", cfg)
	}
	// The user's hooks and comments stay byte-identical before the
	// marked block.
	hData := mustRead(t, hooks)
	if !strings.HasPrefix(string(hData), hooksOriginal) {
		t.Errorf("hooks.toml lost the user content:\n%s", hData)
	}
	const begin = "# memorai:begin (written by memorai connect; memorai connect --undo removes it)"
	const end = "# memorai:end"
	wantBlock := begin + "\n[[hooks]]\nname = \"memorai\"\ntype = \"session_start\"\ncommand = \"env MEMORAI_HOME=" +
		f.dataHome + " " + f.bin + " session-start --client mistral-vibe --format vibe\"\n" + end
	if !strings.Contains(string(hData), wantBlock) {
		t.Errorf("hooks.toml lacks the marked block:\n%s", hData)
	}
	if strings.Count(string(hData), begin) != 1 {
		t.Errorf("hooks.toml carries more than one marked block:\n%s", hData)
	}
	// The originals are backed up before the edits.
	for _, b := range []string{"home__.vibe__config.toml", "home__.vibe__hooks.toml"} {
		if _, err := os.Stat(filepath.Join(backupDir(t, f, "mistral-vibe"), b)); err != nil {
			t.Errorf("the connect backup %s is missing: %v", b, err)
		}
	}
	// The second plan is empty: the registration table is in place
	// and the hook block is already there.
	again, err := connect.Plan(f.env(), vibe)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second Plan returns %d actions, want 0 (already connected): %#v", len(again), again)
	}
	// The undo runs the remove and restores both files byte for byte.
	if _, err := connect.Undo(f.env(), "mistral-vibe", d1Now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if !f.called("vibe", "mcp", "remove", "memorai") {
		t.Errorf("Undo did not run the vibe mcp remove command; calls: %#v", f.calls)
	}
	if got := mustRead(t, config); string(got) != configOriginal {
		t.Errorf("config.toml after Undo:\n--- got ---\n%s\n--- want ---\n%s", got, configOriginal)
	}
	if got := mustRead(t, hooks); string(got) != hooksOriginal {
		t.Errorf("hooks.toml after Undo:\n--- got ---\n%s\n--- want ---\n%s", got, hooksOriginal)
	}
}

// TestVibeFreshFiles (D1 task 2): with no hooks.toml or config.toml
// the connect creates both; the undo removes hooks.toml again (the
// connect created it) and the memorai table is gone from
// config.toml.
func TestVibeFreshFiles(t *testing.T) {
	f := newTestEnv(t)
	hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
	config := filepath.Join(f.home, ".vibe", "config.toml")

	vibe := toolWithID(t, "mistral-vibe")
	acts, err := connect.Plan(f.env(), vibe)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := connect.Apply(f.env(), acts, d1Now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := os.Stat(hooks); err != nil {
		t.Fatalf("Apply did not create hooks.toml: %v", err)
	}
	again, err := connect.Plan(f.env(), vibe)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second Plan returns %d actions, want 0: %#v", len(again), again)
	}
	if _, err := connect.Undo(f.env(), "mistral-vibe", d1Now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if _, err := os.Stat(hooks); !os.IsNotExist(err) {
		t.Errorf("hooks.toml survived the undo; it did not exist before the connect")
	}
	if got := mustRead(t, config); strings.Contains(string(got), `name = "memorai"`) {
		t.Errorf("config.toml still carries the memorai table after Undo:\n%s", got)
	}
}

// TestVibeUnterminatedBlockRefused (review focus 3): a hooks.toml
// whose memorai begin marker has no end marker refuses the plan,
// naming the file, and nothing is written.
func TestVibeUnterminatedBlockRefused(t *testing.T) {
	f := newTestEnv(t)
	hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
	mustSeed(t, hooks, "# user hooks\n# memorai:begin (written by memorai connect; memorai connect --undo removes it)\n[[hooks]]\n")

	vibe := toolWithID(t, "mistral-vibe")
	_, err := connect.Plan(f.env(), vibe)
	if err == nil {
		t.Fatal("Plan succeeded, want the unterminated block to refuse it")
	}
	if !strings.Contains(err.Error(), hooks) {
		t.Errorf("the refusal does not name the file: %v", err)
	}
	if got := mustRead(t, hooks); strings.Contains(string(got), "memorai:end") {
		t.Errorf("the refused plan wrote into hooks.toml:\n%s", got)
	}
}

// TestPiUnmatchedMarkersRefused (Codex D1 review): an AGENTS.md that
// carries a memorAI start marker without its end marker is refused
// at the plan, naming the file: appending a fresh pair would let the
// undo cut from the old start to the new end, deleting the user's
// instructions in between.
func TestPiUnmatchedMarkersRefused(t *testing.T) {
	f := newTestEnv(t)
	agents := filepath.Join(f.home, ".pi", "agent", "AGENTS.md")
	original := "# my rules\n<!-- memorai:start -->\nkeep this\nand this\n"
	mustSeed(t, agents, original)
	if _, err := connect.Plan(f.env(), toolWithID(t, "pi")); err == nil || !strings.Contains(err.Error(), agents) {
		t.Fatalf("Plan = %v, want a refusal naming %s", err, agents)
	}
	if got := mustRead(t, agents); string(got) != original {
		t.Errorf("the refused plan changed AGENTS.md:\n%s", got)
	}
}

// TestUndoKeepsFilesItDidNotCreate (Codex D1 review): undo removes a
// file only when the connect recorded that it created it — a file
// that existed (even empty) stays when its backup is missing, and a
// connect-created AGENTS.md the user then wrote "{}" into keeps that
// text ({} counts as empty only for a JSON file).
func TestUndoKeepsFilesItDidNotCreate(t *testing.T) {
	t.Run("an existing empty file whose backup is gone", func(t *testing.T) {
		f := newTestEnv(t)
		agents := filepath.Join(f.home, ".pi", "agent", "AGENTS.md")
		mustSeed(t, agents, "")
		pi := toolWithID(t, "pi")
		acts, err := connect.Plan(f.env(), pi)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := connect.Apply(f.env(), acts, d1Now); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		dir := backupDir(t, f, "pi")
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.Contains(e.Name(), "AGENTS.md") {
				os.Remove(filepath.Join(dir, e.Name()))
			}
		}
		if _, err := connect.Undo(f.env(), "pi", d1Now); err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if _, err := os.Stat(agents); err != nil {
			t.Errorf("undo removed an AGENTS.md that existed before the connect: %v", err)
		}
	})
	t.Run("a created markdown file holding {}", func(t *testing.T) {
		f := newTestEnv(t)
		agents := filepath.Join(f.home, ".pi", "agent", "AGENTS.md")
		pi := toolWithID(t, "pi")
		acts, err := connect.Plan(f.env(), pi)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := connect.Apply(f.env(), acts, d1Now); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		cur := mustRead(t, agents)
		if err := os.WriteFile(agents, append(cur, []byte("{}\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := connect.Undo(f.env(), "pi", d1Now); err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if got, err := os.ReadFile(agents); err != nil || string(got) != "{}\n" {
			t.Errorf("undo lost the user's line: %q (%v), want \"{}\\n\"", got, err)
		}
	})
}

// TestOpenCodeKeepsUserEntry (Codex D1 review): a memorai entry the
// user configured (with an extra field) counts as registered — the
// plan leaves it alone; and after a connect, an entry the user
// changed is left in place by the undo.
func TestOpenCodeKeepsUserEntry(t *testing.T) {
	t.Run("an existing entry is left alone", func(t *testing.T) {
		f := newTestEnv(t)
		cfg := openCodeConfig(t, f)
		original := "{\n  \"mcp\": {\n    \"servers\": {\n      \"memorai\": {\n        \"type\": \"local\",\n        \"command\": [\"memorai\", \"mcp\"],\n        \"timeout\": 9000\n      }\n    }\n  }\n}\n"
		mustSeed(t, cfg, original)
		acts, err := connect.Plan(f.env(), toolWithID(t, "opencode"))
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if len(acts) != 0 {
			t.Fatalf("Plan returns %d actions for a user-configured entry, want 0: %#v", len(acts), acts)
		}
	})
	t.Run("an entry changed after connect survives undo", func(t *testing.T) {
		f := newTestEnv(t)
		cfg := openCodeConfig(t, f)
		mustSeed(t, cfg, "{\n  \"model\": \"m\"\n}\n")
		oc := toolWithID(t, "opencode")
		acts, err := connect.Plan(f.env(), oc)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := connect.Apply(f.env(), acts, d1Now); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		changed := "{\n  \"model\": \"m\",\n  \"mcp\": {\n    \"servers\": {\n      \"memorai\": {\n        \"type\": \"local\",\n        \"command\": [\"/elsewhere/memorai\", \"mcp\"]\n      }\n    }\n  }\n}\n"
		if err := os.WriteFile(cfg, []byte(changed), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := connect.Undo(f.env(), "opencode", d1Now); err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if got := mustRead(t, cfg); !strings.Contains(string(got), "/elsewhere/memorai") {
			t.Errorf("undo removed the entry the user changed:\n%s", got)
		}
	})
}

// TestVibeHookPinsDataHome (Codex D1 review): the session_start hook
// pins the same data home the MCP registration passes, so the hook
// and the server read one store even when connect ran with a
// MEMORAI_HOME the later Vibe launch does not have.
func TestVibeHookPinsDataHome(t *testing.T) {
	f := newTestEnv(t)
	acts, err := connect.Plan(f.env(), toolWithID(t, "mistral-vibe"))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	block := string(mustPatch(t, acts[1].Patch, nil))
	if !strings.Contains(block, "env MEMORAI_HOME="+f.dataHome+" ") {
		t.Errorf("the hook does not pin the data home %s:\n%s", f.dataHome, block)
	}
}

// TestVibeInlineHooksRefused (Codex D1 review): a hooks.toml that
// defines hooks inline (hooks = [...]) cannot take an appended
// [[hooks]] table — the result would not parse: the plan refuses,
// naming the file.
func TestVibeInlineHooksRefused(t *testing.T) {
	f := newTestEnv(t)
	hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
	mustSeed(t, hooks, "hooks = []\n")
	if _, err := connect.Plan(f.env(), toolWithID(t, "mistral-vibe")); err == nil || !strings.Contains(err.Error(), hooks) {
		t.Fatalf("Plan = %v, want a refusal naming %s", err, hooks)
	}
}

// TestOpenCodeUndoFromAnotherBinary (Codex D1 re-review): connect run
// from one memorai binary and undo from another (a source build, then
// brew) still removes the entry connect wrote: it is recognised by
// its shape, not by the undo's own binary path.
func TestOpenCodeUndoFromAnotherBinary(t *testing.T) {
	f := newTestEnv(t)
	cfg := openCodeConfig(t, f)
	original := "{\n  \"model\": \"m\"\n}\n"
	mustSeed(t, cfg, original)
	oc := toolWithID(t, "opencode")
	acts, err := connect.Plan(f.env(), oc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := connect.Apply(f.env(), acts, d1Now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	other := f.env()
	other.Bin = "/opt/homebrew/bin/memorai"
	if _, err := connect.Undo(other, "opencode", d1Now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if got := mustRead(t, cfg); string(got) != original {
		t.Errorf("undo from another binary left:\n%s\nwant the original:\n%s", got, original)
	}
}

// TestVibeInlineHooksQuotedAndAtApply (Codex D1 re-review): the quoted
// key form ("hooks" = []) is refused too; the check runs on the bytes
// the patch reads (so a file turned inline after the preview is
// refused at apply); and an inline file does not block the undo.
func TestVibeInlineHooksQuotedAndAtApply(t *testing.T) {
	t.Run("quoted key", func(t *testing.T) {
		f := newTestEnv(t)
		hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
		mustSeed(t, hooks, "\"hooks\" = []\n")
		if _, err := connect.Plan(f.env(), toolWithID(t, "mistral-vibe")); err == nil || !strings.Contains(err.Error(), hooks) {
			t.Fatalf("Plan = %v, want a refusal naming %s", err, hooks)
		}
	})
	t.Run("turned inline after the preview", func(t *testing.T) {
		f := newTestEnv(t)
		hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
		acts, err := connect.Plan(f.env(), toolWithID(t, "mistral-vibe"))
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		mustSeed(t, hooks, "hooks = []\n")
		if err := connect.Apply(f.env(), acts, d1Now); err == nil {
			t.Fatalf("Apply wrote into an inline hooks.toml")
		}
		if got := mustRead(t, hooks); string(got) != "hooks = []\n" {
			t.Errorf("apply changed the inline file: %q", got)
		}
	})
	t.Run("an inline file does not block the undo", func(t *testing.T) {
		f := newTestEnv(t)
		hooks := filepath.Join(f.home, ".vibe", "hooks.toml")
		vibe := toolWithID(t, "mistral-vibe")
		acts, err := connect.Plan(f.env(), vibe)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := connect.Apply(f.env(), acts, d1Now); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		mustSeed(t, hooks, "hooks = []\n")
		if _, err := connect.Undo(f.env(), "mistral-vibe", d1Now); err != nil {
			t.Fatalf("Undo blocked by an inline hooks.toml: %v", err)
		}
		if !f.called("vibe", "mcp", "remove", "memorai") {
			t.Errorf("undo did not remove the MCP registration; calls: %#v", f.calls)
		}
	})
}
