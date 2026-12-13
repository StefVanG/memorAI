// Package connect wires memorAI into the agent tools the user runs
// (docs/superpowers/specs/2026-12-13-v1-design.md, goal 3): it
// detects which supported tools are installed, shows the exact
// changes each connection makes — the MCP registration and the
// session-start hook — applies them only after the user confirms,
// backs up every file it edits, and removes only memorAI's own
// entries on undo. This is the one place memorAI writes outside the
// data home, after confirmation: agent tool configs and a tool's
// global instruction file, never into repos.
package connect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/sightings"
)

// Env carries everything connect needs from the outside. Home is the
// user's home directory: the agent configs live below it, unless a
// tool's own override (CLAUDE_CONFIG_DIR, CODEX_HOME, QWEN_HOME) is
// set. DataHome is the memorAI data home: the backups and manifests
// live below it. Bin is the absolute path of the memorai binary the
// registrations and hooks point at. LookPath and Run are injectable
// so the tests run hermetically.
type Env struct {
	Home, DataHome, Bin string
	LookPath            func(string) (string, error)
	Run                 func(name string, args ...string) ([]byte, error)
}

// Action is one unit of a connection: either a tool CLI call (the
// MCP registration — Command — and its reversal UndoCmd) or a file
// patch (File, with Patch adding memorAI's entry and Unpatch
// removing it). A Patch must be idempotent: applying it to a file
// that already carries the entry leaves the file unchanged.
type Action struct {
	Tool     string
	Describe string // one line shown to the user before confirmation
	Command  []string
	File     string
	Patch    func(old []byte) (new []byte, err error)
	Unpatch  func(cur []byte) (new []byte, err error)
	UndoCmd  []string
}

// Tool is one supported agent tool: how to find it on PATH (Binary),
// which MCP client names and hook client identify its sessions
// (ClientNames plus the tool id), whether its client puts the MCP
// server instructions into the model context (a connected sighting
// then also proves receiving), the one step only the user can take
// (the tool's own trust prompt — connect never writes it), and the
// actions a full connection needs.
type Tool struct {
	ID                  string
	Binary              string
	ClientNames         []string
	InjectsInstructions bool
	TrustStep           string
	Actions             func(Env) ([]Action, error)
}

// Tools lists the tools connect supports, in stable order:
// claude-code, codex and qwen-code (the ids memorai setup uses).
func Tools() []Tool {
	return toolSpecs
}

// Detect returns the tools whose binary is on PATH.
func Detect(env Env) []Tool {
	var out []Tool
	for _, t := range Tools() {
		if _, err := env.LookPath(t.Binary); err == nil {
			out = append(out, t)
		}
	}
	return out
}

// toolByID finds one tool spec by its id.
func toolByID(id string) (Tool, error) {
	for _, t := range Tools() {
		if t.ID == id {
			return t, nil
		}
	}
	return Tool{}, fmt.Errorf("unknown tool %q (want claude-code, codex or qwen-code)", id)
}

// Plan returns the actions still needed to connect t: the
// registration when the tool does not have it, the hook patch when
// the file does not carry the current memorAI hook. An existing
// memorAI hook without the --client flag counts as present: it is
// proposed for replacement as one action, never duplicated. Plan is
// empty when the tool is already connected.
func Plan(env Env, t Tool) ([]Action, error) {
	all, err := t.Actions(env)
	if err != nil {
		return nil, err
	}
	var out []Action
	for _, a := range all {
		if a.Command != nil {
			reg, err := registrationQuery(env, t)
			if err != nil {
				return nil, err
			}
			if !reg {
				out = append(out, a)
			}
			continue
		}
		if a.File == "" {
			continue
		}
		cur, err := readExistingFile(a.File)
		if err != nil {
			// Unreadable or a symlink: the hook cannot be verified
			// to be there, so the action is still needed — apply
			// refuses the file and says why.
			out = append(out, a)
			continue
		}
		doc, err := jsonDoc(cur)
		if err != nil {
			out = append(out, a)
			continue
		}
		present, oldForm := hookState(doc, env.Bin+" session-start --client "+t.ID)
		if present {
			continue
		}
		if oldForm {
			a.Describe = "replace the memorAI SessionStart hook in " + a.File + " with the --client form"
		}
		out = append(out, a)
	}
	return out, nil
}

// Apply backs up every file it edits, under
// $MEMORAI_HOME/connect-backups/<tool>/<utc yyyymmddThhmmssZ>/,
// writes the manifest of the actions it applies (after each one, so
// a partially applied run is still undoable), and runs each action
// in order. It stops at the first error and reports what was done.
func Apply(env Env, acts []Action, now time.Time) error {
	if len(acts) == 0 {
		return nil
	}
	tool := acts[0].Tool
	dir := filepath.Join(env.DataHome, "connect-backups", tool,
		now.UTC().Format(backupTimeFormat))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("%s: %v", tool, err)
	}
	var applied []manifestAction
	for _, a := range acts {
		if a.File != "" {
			cur, err := readExistingFile(a.File)
			if err != nil {
				return applyErr(tool, applied, len(acts), err)
			}
			if cur != nil {
				if err := writeAtomic(filepath.Join(dir, filepath.Base(a.File)), cur, 0o600); err != nil {
					return applyErr(tool, applied, len(acts), err)
				}
			}
			neu, err := a.Patch(cur)
			if err != nil {
				return applyErr(tool, applied, len(acts), err)
			}
			if !bytes.Equal(neu, cur) {
				if err := os.MkdirAll(filepath.Dir(a.File), 0o755); err != nil {
					return applyErr(tool, applied, len(acts), err)
				}
				if err := writeAtomic(a.File, neu, fileMode(a.File)); err != nil {
					return applyErr(tool, applied, len(acts), err)
				}
			}
		} else if a.Command != nil {
			out, err := env.Run(a.Command[0], a.Command[1:]...)
			if err != nil {
				return applyErr(tool, applied, len(acts),
					fmt.Errorf("%s failed: %v: %s", strings.Join(a.Command, " "), err,
						strings.TrimSpace(string(out))))
			}
		}
		applied = append(applied, manifestAction{
			Describe: a.Describe,
			Command:  a.Command,
			UndoCmd:  a.UndoCmd,
			File:     a.File,
		})
		if err := writeAtomic(filepath.Join(dir, "manifest.json"),
			manifestJSON(tool, now, applied), 0o600); err != nil {
			return applyErr(tool, applied, len(acts), err)
		}
	}
	return nil
}

// applyErr reports the failed action and what was done before it.
func applyErr(tool string, applied []manifestAction, total int, err error) error {
	if len(applied) == 0 {
		return fmt.Errorf("%s: %v", tool, err)
	}
	return fmt.Errorf("%s: applied %d of %d actions; %v", tool, len(applied), total, err)
}

// Undo reverses the latest connect of toolID from its manifest: each
// file patch is undone with the tool's Unpatch (memorAI's own entry
// only; later edits by the user or the tool stay), each registration
// with its undo command. Files are backed up before the undo edit,
// like the connect itself. It returns one line per action describing
// what was removed, and the first error when any action did not go
// through.
func Undo(env Env, toolID string) ([]string, error) {
	base := filepath.Join(env.DataHome, "connect-backups", toolID)
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{toolID + ": nothing to undo (no connect backup)"}, nil
		}
		return nil, fmt.Errorf("%s: %v", toolID, err)
	}
	// Folder names are UTC timestamps and ReadDir sorts them: the
	// last one with a manifest is the newest connect. Undo's own
	// backup folders carry no manifest and are skipped.
	var latest string
	for _, e := range entries {
		if e.IsDir() {
			if _, err := os.Stat(filepath.Join(base, e.Name(), "manifest.json")); err == nil {
				latest = e.Name()
			}
		}
	}
	if latest == "" {
		return []string{toolID + ": nothing to undo (no connect backup)"}, nil
	}
	data, err := os.ReadFile(filepath.Join(base, latest, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("%s: read the connect manifest: %v", toolID, err)
	}
	var m struct {
		Actions []manifestAction `json:"actions"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: read the connect manifest: %v", toolID, err)
	}
	tool, err := toolByID(toolID)
	if err != nil {
		return nil, err
	}
	acts, err := tool.Actions(env)
	if err != nil {
		return nil, err
	}
	var lines []string
	var firstErr error
	backupDir := ""
	fail := func(line string, err error) {
		lines = append(lines, line)
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, ma := range m.Actions {
		if ma.File != "" {
			a, ok := fileAction(acts, ma.File)
			if !ok {
				fail(fmt.Sprintf("%s: no undo rule for %s", ma.File, ma.File),
					fmt.Errorf("%s: no undo rule for %s", toolID, ma.File))
				continue
			}
			cur, err := readExistingFile(ma.File)
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			if cur == nil {
				lines = append(lines, ma.File+": no entry to remove (file missing)")
				continue
			}
			if backupDir == "" {
				backupDir = filepath.Join(base, time.Now().UTC().Format(backupTimeFormat))
				if err := os.MkdirAll(backupDir, 0o700); err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
					continue
				}
			}
			if err := writeAtomic(filepath.Join(backupDir, filepath.Base(ma.File)), cur, 0o600); err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			neu, err := a.Unpatch(cur)
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			if bytes.Equal(neu, cur) {
				lines = append(lines, ma.File+": already without memorAI's entry")
				continue
			}
			if err := writeAtomic(ma.File, neu, fileMode(ma.File)); err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			lines = append(lines, ma.File+": removed memorAI's entry")
			continue
		}
		if ma.Command != nil && ma.UndoCmd != nil {
			out, err := env.Run(ma.UndoCmd[0], ma.UndoCmd[1:]...)
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %s failed: %v: %s", ma.Describe,
					strings.Join(ma.UndoCmd, " "), err, strings.TrimSpace(string(out))), err)
				continue
			}
			lines = append(lines, ma.Describe+": removed")
		}
	}
	return lines, firstErr
}

// fileAction finds the spec action that patches the given file.
func fileAction(acts []Action, file string) (Action, bool) {
	for _, a := range acts {
		if a.File == file {
			return a, true
		}
	}
	return Action{}, false
}

// Status is the two checks of one tool, from the sightings:
// Connected — the tool reached memorAI's MCP server — and Receiving
// — a session of the tool received a repo's rules at start. A nil
// sighting means "waiting for first session".
type Status struct {
	Tool      string
	Connected *sightings.Sighting
	Receiving *sightings.Sighting
}

// StatusOf matches the sightings against each tool: a client matches
// when it is one of the tool's MCP client names or the tool id (the
// hook records its client). For a tool whose client injects the MCP
// server instructions, a connected sighting also counts as receiving:
// the initialize reply already carried the repo's rules.
func StatusOf(d *db.DB, tools []Tool) ([]Status, error) {
	all, err := sightings.List(d)
	if err != nil {
		return nil, err
	}
	var out []Status
	for _, t := range tools {
		names := map[string]bool{t.ID: true}
		for _, n := range t.ClientNames {
			names[n] = true
		}
		var conn, rec *sightings.Sighting
		for i := range all {
			s := all[i]
			if !names[s.Client] {
				continue
			}
			switch s.Kind {
			case sightings.Connected:
				if conn == nil || s.At.After(conn.At) {
					conn = &all[i]
				}
			case sightings.Receiving:
				if rec == nil || s.At.After(rec.At) {
					rec = &all[i]
				}
			}
		}
		if t.InjectsInstructions && conn != nil && (rec == nil || conn.At.After(rec.At)) {
			rec = conn
		}
		out = append(out, Status{Tool: t.ID, Connected: conn, Receiving: rec})
	}
	return out, nil
}

// backupTimeFormat names a backup folder: UTC yyyymmddThhmmssZ, so
// the folders sort chronologically.
const backupTimeFormat = "20060102T150405Z0700"

// manifestAction is one applied action in the connect manifest.
type manifestAction struct {
	Describe string   `json:"describe"`
	Command  []string `json:"command,omitempty"`
	UndoCmd  []string `json:"undo_command,omitempty"`
	File     string   `json:"file,omitempty"`
}

// manifestJSON is the manifest of one connect run, written after
// every applied action so a partially applied run is still undoable.
func manifestJSON(tool string, now time.Time, applied []manifestAction) []byte {
	m := struct {
		Tool    string           `json:"tool"`
		At      string           `json:"at"`
		Actions []manifestAction `json:"actions"`
	}{Tool: tool, At: now.UTC().Format(time.RFC3339), Actions: applied}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		// The fields are plain strings and string slices: this
		// cannot fail.
		panic(err)
	}
	return append(data, '\n')
}

// readExistingFile returns the file's bytes, or (nil, nil) when the
// file does not exist yet. A symlink is refused, not followed:
// editing through a link could rewrite a file the user did not name,
// and the action reports the refusal instead of clobbering.
func readExistingFile(path string) (cur []byte, err error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("not edited: %s: %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("not edited: %s is a symlink", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("not edited: %s: %v", path, err)
	}
	return b, nil
}

// fileMode is the mode an atomic write keeps: the file's own mode,
// or 0600 for a file that does not exist yet.
func fileMode(path string) os.FileMode {
	if fi, err := os.Stat(path); err == nil {
		return fi.Mode().Perm()
	}
	return 0o600
}

// writeAtomic writes data to path as a temp file in the same
// directory plus rename, with the given mode: a crash never leaves a
// half-written settings file.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".memorai-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // a no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// jsonDoc decodes a tool settings file into a generic document. A
// missing file (nil) is an empty document: connect creates the file.
// Anything that is not a JSON object is refused: a file that is not
// valid JSON is never written.
func jsonDoc(old []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(old)) == 0 {
		return map[string]any{}, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(old, &doc); err != nil {
		return nil, fmt.Errorf("invalid JSON (%v)", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("the top level is not a JSON object")
	}
	return doc, nil
}

// memoraiHook reports whether a hook command is memorAI's: it names
// memorai and session-start, with or without the --client flag. The
// owner's pre-v1 hooks carry the old form without --client.
func memoraiHook(command string) bool {
	return strings.Contains(command, "memorai") && strings.Contains(command, "session-start")
}

// hookState reports whether the document already carries the current
// memorAI hook (present) or an older memorAI hook form (oldForm):
// the plan replaces the old form as one action and never adds a
// second entry.
func hookState(doc map[string]any, newCommand string) (present, oldForm bool) {
	hooks, _ := doc["hooks"].(map[string]any)
	if hooks == nil {
		return false, false
	}
	list, _ := hooks["SessionStart"].([]any)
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
			cmd, _ := hook["command"].(string)
			if memoraiHook(cmd) {
				if cmd == newCommand {
					present = true
				} else {
					oldForm = true
				}
			}
		}
	}
	return present, oldForm
}

// sessionStartPatch builds the Patch/Unpatch pair for one tool's
// session-start hook file. The hook is one entry of the file's
// hooks.SessionStart list. Patch adds the entry — or, when the file
// carries an older memorAI hook form, replaces its command in place,
// keeping the entry's matcher and any other commands — and is
// idempotent. Unpatch removes only the entries whose command carries
// the tool's --client suffix, and nothing else; an emptied entry or
// list is dropped. The JSON is decoded into a generic document, only
// hooks.SessionStart is touched, and it is re-encoded with two-space
// indent: the key order may change, the backup holds the original.
func sessionStartPatch(file, matcher, command, clientSuffix string) (
	patch func(old []byte) ([]byte, error),
	unpatch func(cur []byte) ([]byte, error),
) {
	patch = func(old []byte) ([]byte, error) {
		doc, err := jsonDoc(old)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		hooks, _ := doc["hooks"].(map[string]any)
		if hooks == nil {
			hooks = map[string]any{}
			doc["hooks"] = hooks
		}
		list, _ := hooks["SessionStart"].([]any)
		present := false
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
				cmd, _ := hook["command"].(string)
				if memoraiHook(cmd) {
					if cmd != command {
						hook["command"] = command
					}
					present = true
				}
			}
		}
		if !present {
			list = append(list, map[string]any{
				"matcher": matcher,
				"hooks": []any{
					map[string]any{"type": "command", "command": command},
				},
			})
		}
		hooks["SessionStart"] = list
		return encodeDoc(file, doc)
	}
	unpatch = func(cur []byte) ([]byte, error) {
		doc, err := jsonDoc(cur)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		hooks, _ := doc["hooks"].(map[string]any)
		if hooks == nil {
			return encodeDoc(file, doc)
		}
		list, ok := hooks["SessionStart"].([]any)
		if !ok {
			return encodeDoc(file, doc)
		}
		var kept []any
		for _, e := range list {
			entry, isEntry := e.(map[string]any)
			if !isEntry {
				kept = append(kept, e)
				continue
			}
			inner, _ := entry["hooks"].([]any)
			var keptInner []any
			for _, h := range inner {
				hook, isHook := h.(map[string]any)
				if isHook {
					cmd, _ := hook["command"].(string)
					if strings.Contains(cmd, clientSuffix) {
						continue
					}
				}
				keptInner = append(keptInner, h)
			}
			if len(keptInner) == 0 {
				continue // an emptied entry is dropped
			}
			entry["hooks"] = keptInner
			kept = append(kept, entry)
		}
		if len(kept) == 0 {
			delete(hooks, "SessionStart")
		} else {
			hooks["SessionStart"] = kept
		}
		if len(hooks) == 0 {
			delete(doc, "hooks")
		}
		return encodeDoc(file, doc)
	}
	return patch, unpatch
}

// encodeDoc re-encodes the document with two-space indent and a
// trailing newline, the shape the tool configs use.
func encodeDoc(file string, doc map[string]any) ([]byte, error) {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("not edited: %s: %v", file, err)
	}
	return append(data, '\n'), nil
}

// InstructionBlock returns the Patch and Unpatch of the memorAI
// entry in a tool's global instruction file: the recall preamble
// between two markers, one line each. It is for the tools whose
// survey row has no hook (all three tools of this task use the
// session-start hook). Unpatch removes exactly the lines from the
// start to the end marker; everything written around the block stays
// byte-identical.
func InstructionBlock() (
	patch func(old []byte) (new []byte, err error),
	unpatch func(cur []byte) (new []byte, err error),
) {
	block := "<!-- memorai:start -->\n" + recall.Preamble + "\n<!-- memorai:end -->"
	patch = func(old []byte) ([]byte, error) {
		s := string(old)
		if strings.Contains(s, "<!-- memorai:start -->") && strings.Contains(s, "<!-- memorai:end -->") {
			return old, nil
		}
		if len(bytes.TrimSpace(old)) == 0 {
			return []byte(block + "\n"), nil
		}
		neu := append([]byte{}, old...)
		if !bytes.HasSuffix(neu, []byte("\n")) {
			neu = append(neu, '\n')
		}
		return append(neu, []byte(block+"\n")...), nil
	}
	unpatch = func(cur []byte) ([]byte, error) {
		s := string(cur)
		i := strings.Index(s, "<!-- memorai:start -->")
		if i < 0 {
			return cur, nil
		}
		j := strings.Index(s[i:], "<!-- memorai:end -->")
		if j < 0 {
			return nil, fmt.Errorf("the memorAI block has no end marker")
		}
		lineStart := i
		if k := strings.LastIndex(s[:i], "\n"); k >= 0 {
			lineStart = k + 1
		}
		lineEnd := i + j + len("<!-- memorai:end -->")
		if k := strings.Index(s[lineEnd:], "\n"); k >= 0 {
			lineEnd += k + 1
		}
		return []byte(s[:lineStart] + s[lineEnd:]), nil
	}
	return patch, unpatch
}

// qwenListMemoraiRE matches a "memorai:" server name in the output
// of qwen mcp list (one "<status> <name>: …" line per server).
var qwenListMemoraiRE = regexp.MustCompile(`\bmemorai:`)

// registrationQuery asks the tool's own CLI whether memorai is
// already registered: the tool CLI is the source of truth for its
// own config. A query that cannot run answers false (not
// registered): apply will try the add and report.
func registrationQuery(env Env, t Tool) (bool, error) {
	switch t.ID {
	case "claude-code":
		_, err := env.Run("claude", "mcp", "get", "memorai")
		return err == nil, nil
	case "codex":
		_, err := env.Run("codex", "mcp", "get", "memorai")
		return err == nil, nil
	case "qwen-code":
		out, err := env.Run("qwen", "mcp", "list")
		if err != nil {
			return false, nil
		}
		return qwenListMemoraiRE.Match(out), nil
	}
	return false, fmt.Errorf("unknown tool %q", t.ID)
}
