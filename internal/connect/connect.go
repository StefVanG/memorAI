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
// patch (File, with Patch adding memorAI's entry, Unpatch removing it
// and Restore putting back a hook it upgraded). A Patch must be
// idempotent: applying it to a file that already carries the entry
// leaves the file unchanged. HookCommand names the session-start
// command a file action installs; Apply uses it to record the older
// command it upgraded, so undo can restore it.
type Action struct {
	Tool        string
	Describe    string // one line shown to the user before confirmation
	Command     []string
	File        string
	Patch       func(old []byte) (new []byte, err error)
	Unpatch     func(cur []byte) (new []byte, err error)
	Restore     func(cur []byte, old string) (new []byte, err error)
	HookCommand string
	UndoCmd     []string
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
	base := filepath.Join(env.DataHome, "connect-backups", tool)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return fmt.Errorf("%s: %v", tool, err)
	}
	dir, err := newBackupDir(base, now.UTC().Format(backupTimeFormat))
	if err != nil {
		return fmt.Errorf("%s: %v", tool, err)
	}
	var applied []manifestAction
	for _, a := range acts {
		replaced := ""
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
			// Detect the upgrade before patching: the older memorAI
			// command the patch will replace in place, so undo can
			// restore it.
			if a.HookCommand != "" {
				replaced = upgradedCommand(cur, a.HookCommand)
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
			Replaced: replaced,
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
// only; later edits by the user or the tool stay) — or, when connect
// upgraded an older memorAI hook, with Restore, which puts that old
// command back in place of the --client one — and each registration
// with its undo command. A registration the tool no longer has is
// reported already removed, not run and not failed, so a repeat undo
// is a no-op. Files are backed up before the undo edit, like the
// connect itself, into a folder that never reuses the connect's own
// (newBackupDir). On a clean undo the manifest is renamed to
// manifest.undone.json, so the next --undo says nothing to undo; a
// failed one keeps manifest.json so the user can retry. It returns one
// line per action describing what was removed, and the first error
// when any action did not go through.
func Undo(env Env, toolID string, now time.Time) ([]string, error) {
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
	// backup folders and undone connects (manifest.undone.json)
	// carry no manifest.json and are skipped.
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
	stamp := now.UTC().Format(backupTimeFormat)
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
				backupDir, err = newBackupDir(base, stamp)
				if err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
					continue
				}
			}
			if err := writeAtomic(filepath.Join(backupDir, filepath.Base(ma.File)), cur, 0o600); err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			// A hook connect upgraded is restored to its old command,
			// not deleted; a fresh entry is removed.
			var neu []byte
			if ma.Replaced != "" && a.Restore != nil {
				neu, err = a.Restore(cur, ma.Replaced)
			} else {
				neu, err = a.Unpatch(cur)
			}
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
			// The tool's own CLI is the source of truth: when the
			// registration is already gone, the remove is a no-op, not
			// a failure.
			reg, err := registrationQuery(env, tool)
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.Describe, err), err)
				continue
			}
			if !reg {
				lines = append(lines, ma.Describe+": already removed")
				continue
			}
			out, err := env.Run(ma.UndoCmd[0], ma.UndoCmd[1:]...)
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %s failed: %v: %s", ma.Describe,
					strings.Join(ma.UndoCmd, " "), err, strings.TrimSpace(string(out))), err)
				continue
			}
			lines = append(lines, ma.Describe+": removed")
		}
	}
	// A clean undo marks the connect done; a failed one keeps the
	// manifest so the user can retry.
	if firstErr == nil {
		if err := os.Rename(filepath.Join(base, latest, "manifest.json"),
			filepath.Join(base, latest, "manifest.undone.json")); err != nil {
			return lines, fmt.Errorf("%s: %v", toolID, err)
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

// newBackupDir creates a unique backup folder under base for the given
// UTC stamp: it takes stamp, then stamp-2 … stamp-9, so a connect and
// an undo in the same second — or two connects in one second — never
// write into the same folder and clobber each other's backups. It
// fails once all nine names are taken. It uses Mkdir, not MkdirAll:
// base must already exist, and a stray parent would hide that.
func newBackupDir(base, stamp string) (string, error) {
	for i := 1; i <= 9; i++ {
		name := stamp
		if i > 1 {
			name = fmt.Sprintf("%s-%d", stamp, i)
		}
		dir := filepath.Join(base, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", err
		}
		return dir, nil
	}
	return "", fmt.Errorf("backup folder %s already exists in all nine forms", stamp)
}

// manifestAction is one applied action in the connect manifest.
// Replaced records the older memorAI hook command a file action
// upgraded in place, so undo restores it instead of deleting it; it is
// empty when the action added a fresh entry.
type manifestAction struct {
	Describe string   `json:"describe"`
	Command  []string `json:"command,omitempty"`
	UndoCmd  []string `json:"undo_command,omitempty"`
	File     string   `json:"file,omitempty"`
	Replaced string   `json:"replaced,omitempty"`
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

// jsonDoc decodes a tool settings file into an order-preserving
// document. A missing or empty file (nil) is an empty document:
// connect creates the file. Anything that is not a JSON object is
// refused: a file that is not valid JSON is never written.
func jsonDoc(old []byte) (*jobj, error) {
	if len(bytes.TrimSpace(old)) == 0 {
		return &jobj{}, nil
	}
	v, err := parseJSON(old)
	if err != nil {
		return nil, fmt.Errorf("invalid JSON (%v)", err)
	}
	doc, ok := v.(*jobj)
	if !ok {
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
func hookState(doc *jobj, newCommand string) (present, oldForm bool) {
	hooksObj, _ := doc.get("hooks").(*jobj)
	if hooksObj == nil {
		return false, false
	}
	listArr, _ := hooksObj.get("SessionStart").(*jarr)
	if listArr == nil {
		return false, false
	}
	for _, e := range listArr.items {
		entry, ok := e.(*jobj)
		if !ok {
			continue
		}
		innerArr, _ := entry.get("hooks").(*jarr)
		if innerArr == nil {
			continue
		}
		for _, h := range innerArr.items {
			hook, ok := h.(*jobj)
			if !ok {
				continue
			}
			cmd, _ := hook.get("command").(jstr)
			if memoraiHook(cmd.s) {
				if cmd.s == newCommand {
					present = true
				} else {
					oldForm = true
				}
			}
		}
	}
	return present, oldForm
}

// oldMemoraiCommand returns the command of an older memorAI hook the
// document carries (one that names memorai session-start but is not
// the current command), or "" when it does not: the patch upgrades it
// in place, and undo must restore exactly that command.
func oldMemoraiCommand(doc *jobj, command string) string {
	hooksObj, _ := doc.get("hooks").(*jobj)
	if hooksObj == nil {
		return ""
	}
	listArr, _ := hooksObj.get("SessionStart").(*jarr)
	if listArr == nil {
		return ""
	}
	for _, e := range listArr.items {
		entry, ok := e.(*jobj)
		if !ok {
			continue
		}
		innerArr, _ := entry.get("hooks").(*jarr)
		if innerArr == nil {
			continue
		}
		for _, h := range innerArr.items {
			hook, ok := h.(*jobj)
			if !ok {
				continue
			}
			cmd, _ := hook.get("command").(jstr)
			if memoraiHook(cmd.s) && cmd.s != command {
				return cmd.s
			}
		}
	}
	return ""
}

// upgradedCommand reports the older memorAI session-start command cur
// carries, which the patch will upgrade in place, or "" when cur
// does not carry one (the patch adds a fresh entry).
func upgradedCommand(cur []byte, command string) string {
	doc, err := jsonDoc(cur)
	if err != nil {
		return ""
	}
	return oldMemoraiCommand(doc, command)
}

// sessionStartPatch builds the Patch/Unpatch/Restore triple for one
// tool's session-start hook file. The hook is one entry of the file's
// hooks.SessionStart list. Patch adds the entry — or, when the file
// carries an older memorAI hook form, replaces its command in place,
// keeping the entry's matcher and any other commands — and is
// idempotent. Unpatch removes only the hooks whose command carries
// the tool's --client suffix, and nothing else; an emptied entry or
// list is dropped. Restore puts back an old command in place of the
// --client one, for a hook connect upgraded. Only hooks.SessionStart
// is touched, and the edit is order-preserving: a file in the tools'
// two-space form changes only inside that list, byte for byte — key
// order, number text, string text and the trailing newline stay.
func sessionStartPatch(file, matcher, command, clientSuffix string) (
	patch func(old []byte) ([]byte, error),
	unpatch func(cur []byte) ([]byte, error),
	restore func(cur []byte, old string) ([]byte, error),
) {
	// sessionStartList finds (creating them, appended at the end of
	// their parent) the file's hooks object and its SessionStart
	// array, so the callers edit the real nodes in place.
	sessionStartList := func(doc *jobj) *jarr {
		hooksObj, _ := doc.get("hooks").(*jobj)
		if hooksObj == nil {
			hooksObj = &jobj{}
			doc.set("hooks", hooksObj)
		}
		listArr, _ := hooksObj.get("SessionStart").(*jarr)
		if listArr == nil {
			listArr = &jarr{}
			hooksObj.set("SessionStart", listArr)
		}
		return listArr
	}
	patch = func(old []byte) ([]byte, error) {
		doc, err := jsonDoc(old)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		list := sessionStartList(doc)
		present := false
		for _, e := range list.items {
			entry, ok := e.(*jobj)
			if !ok {
				continue
			}
			innerArr, _ := entry.get("hooks").(*jarr)
			if innerArr == nil {
				continue
			}
			for _, h := range innerArr.items {
				hook, ok := h.(*jobj)
				if !ok {
					continue
				}
				cmd, _ := hook.get("command").(jstr)
				if memoraiHook(cmd.s) {
					if cmd.s != command {
						hook.set("command", jstr{s: command})
					}
					present = true
				}
			}
		}
		if !present {
			// A fresh entry: matcher first, then hooks; the hook is
			// type first, then command.
			list.items = append(list.items, &jobj{pairs: []jkv{
				{key: "matcher", v: jstr{s: matcher}},
				{key: "hooks", v: &jarr{items: []jval{
					&jobj{pairs: []jkv{
						{key: "type", v: jstr{s: "command"}},
						{key: "command", v: jstr{s: command}},
					}},
				}}},
			}})
		}
		return encodeOrdered(file, doc, old)
	}
	unpatch = func(cur []byte) ([]byte, error) {
		doc, err := jsonDoc(cur)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		hooksObj, _ := doc.get("hooks").(*jobj)
		if hooksObj == nil {
			return encodeOrdered(file, doc, cur)
		}
		listArr, ok := hooksObj.get("SessionStart").(*jarr)
		if !ok {
			return encodeOrdered(file, doc, cur)
		}
		var kept []jval
		for _, e := range listArr.items {
			entry, isEntry := e.(*jobj)
			if !isEntry {
				kept = append(kept, e)
				continue
			}
			innerArr, _ := entry.get("hooks").(*jarr)
			var keptInner []jval
			if innerArr != nil {
				for _, h := range innerArr.items {
					hook, isHook := h.(*jobj)
					if isHook {
						cmd, _ := hook.get("command").(jstr)
						if strings.Contains(cmd.s, clientSuffix) {
							continue
						}
					}
					keptInner = append(keptInner, h)
				}
			}
			if len(keptInner) == 0 {
				continue // an emptied entry is dropped
			}
			entry.set("hooks", &jarr{items: keptInner})
			kept = append(kept, entry)
		}
		if len(kept) == 0 {
			hooksObj.remove("SessionStart")
		} else {
			hooksObj.set("SessionStart", &jarr{items: kept})
		}
		if hooksObj.empty() {
			doc.remove("hooks")
		}
		return encodeOrdered(file, doc, cur)
	}
	restore = func(cur []byte, old string) ([]byte, error) {
		doc, err := jsonDoc(cur)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		hooksObj, _ := doc.get("hooks").(*jobj)
		if hooksObj == nil {
			return encodeOrdered(file, doc, cur)
		}
		listArr, _ := hooksObj.get("SessionStart").(*jarr)
		if listArr == nil {
			return encodeOrdered(file, doc, cur)
		}
		for _, e := range listArr.items {
			entry, ok := e.(*jobj)
			if !ok {
				continue
			}
			innerArr, _ := entry.get("hooks").(*jarr)
			if innerArr == nil {
				continue
			}
			for _, h := range innerArr.items {
				hook, ok := h.(*jobj)
				if !ok {
					continue
				}
				cmd, _ := hook.get("command").(jstr)
				if cmd.s == command {
					hook.set("command", jstr{s: old})
				}
			}
		}
		return encodeOrdered(file, doc, cur)
	}
	return patch, unpatch, restore
}

// encodeOrdered re-encodes the document in the tools' two-space form
// and keeps the original's trailing newline: a newline is added only
// when the original had one, or when the file is new (old is nil).
func encodeOrdered(file string, doc *jobj, old []byte) ([]byte, error) {
	var sb strings.Builder
	doc.encode(&sb, 0)
	out := []byte(sb.String())
	if old == nil || bytes.HasSuffix(old, []byte("\n")) {
		out = append(out, '\n')
	}
	return out, nil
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
