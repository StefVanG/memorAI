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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/sightings"
	"github.com/StefVanG/memorai/internal/skill"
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
// leaves the file unchanged. A Skill action is a whole file instead
// of a patch: the tool's memorai skill, written as a unit, never
// edited in place. HookCommand names the session-start
// command a file action installs; Apply uses it to record the older
// command it upgraded, so undo can restore it. Touches names the
// files a command action's CLI call itself rewrites (the tool's own
// registration file): Apply and Undo back them up like any edited
// file, before the command runs.
type Action struct {
	Tool        string
	Describe    string // one line shown to the user before confirmation
	Command     []string
	File        string
	Patch       func(old []byte) (new []byte, err error)
	Unpatch     func(cur []byte) (new []byte, err error)
	Restore     func(cur []byte, old string) (new []byte, err error)
	HookCommand string
	Skill       bool
	UndoCmd     []string
	Touches     []string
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
// claude-code, codex, qwen-code, opencode, pi and mistral-vibe
// (the first three the ids memorai setup uses).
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
	return Tool{}, fmt.Errorf("unknown tool %q (want claude-code|codex|qwen-code|opencode|pi|mistral-vibe)", id)
}

// Plan returns the actions still needed to connect t: the
// registration when the tool does not have it, the hook patch when
// the file does not carry the current memorAI hook, and the other
// file patches (the MCP registration in a JSON config, the
// instruction block, the marked TOML block) when the file does not
// carry their entry yet — the patch itself decides, and one that
// would change nothing is skipped. An existing memorAI hook without
// the --client flag counts as present: it is proposed for
// replacement as one action, never duplicated. Plan is empty when
// the tool is already connected. A file that exists but is
// unreadable, a symlink, not valid JSON, or carries a shape the patch
// cannot edit (a hooks that is not an object or a
// hooks.SessionStart that is not a list, a node on the path that is
// not an object, a marked block without its end marker), is an error
// with the patch's own message — the refusal the apply used to make,
// moved here so the plan fails before anything runs. A missing file
// is still fine: the patch creates it.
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
			return nil, err
		}
		// The skill is a whole file: install, update or the refusal
		// of a foreign skill, decided by the marker, before any of
		// the JSON hook code below.
		if a.Skill {
			if cur == nil {
				out = append(out, a)
				continue
			}
			if bytes.Equal(cur, skill.Text()) {
				// The installed skill is current: nothing to do.
				continue
			}
			if !skill.Owned(cur) {
				return nil, fmt.Errorf("not edited: %s: a skill memorAI did not write", a.File)
			}
			a.Describe = "update the memorai skill: " + a.File
			out = append(out, a)
			continue
		}
		if a.HookCommand == "" {
			// A file patch that is not a session-start hook: the MCP
			// registration in a JSON config, the instruction block,
			// the marked TOML block. The patch itself decides — one
			// that would change nothing means the file already
			// carries the current entry; an error (a broken file, a
			// node on the path that is not an object, an unterminated
			// block) is the plan's own refusal, naming the file,
			// before anything runs.
			if cur != nil {
				neu, err := a.Patch(cur)
				if err != nil {
					return nil, err
				}
				if bytes.Equal(neu, cur) {
					continue
				}
			}
			out = append(out, a)
			continue
		}
		if cur != nil {
			doc, err := jsonDoc(cur)
			if err != nil {
				return nil, fmt.Errorf("not edited: %s: %v", a.File, err)
			}
			if err := hookShape(doc, a.File); err != nil {
				return nil, err
			}
			// The hook file carries the shell-quoted command; the
			// present check compares against exactly that form.
			newCommand := shellWord(env.Bin) + " session-start --client " + t.ID
			present, oldForm := hookState(doc, newCommand)
			if present {
				continue
			}
			if oldForm {
				a.Describe = "replace the memorAI SessionStart hook in " + a.File + " with: " + newCommand
			}
		}
		out = append(out, a)
	}
	return out, nil
}

// hookShape is the refusal the patch makes for a hook file whose
// structure the patch cannot edit: a hooks that is not an object, or
// a hooks.SessionStart that is not a list. Plan runs it before
// anything runs, so a malformed file fails the plan, not the apply.
func hookShape(doc *jobj, file string) error {
	v := doc.get("hooks")
	if v == nil {
		return nil
	}
	hooksObj, ok := v.(*jobj)
	if !ok {
		return fmt.Errorf("not edited: %s: \"hooks\" is not an object", file)
	}
	if v := hooksObj.get("SessionStart"); v != nil {
		if _, ok := v.(*jarr); !ok {
			return fmt.Errorf("not edited: %s: \"hooks.SessionStart\" is not a list", file)
		}
	}
	return nil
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
		replacedSkill := false
		created := false
		if a.File != "" {
			cur, err := readExistingFile(a.File)
			if err != nil {
				return applyErr(tool, applied, len(acts), err)
			}
			// The plan refused a foreign skill, but one can appear
			// between the preview and the confirm: refuse it here
			// too, or the undo would delete it as memorAI's.
			if a.Skill && cur != nil && !skill.Owned(cur) {
				return applyErr(tool, applied, len(acts), fmt.Errorf("not edited: %s: a skill memorAI did not write", a.File))
			}
			if cur != nil {
				if err := backupFile(dir, a.File, env.Home, cur); err != nil {
					return applyErr(tool, applied, len(acts), err)
				}
			}
			if a.Skill {
				// The whole-file action: the older memorAI skill it
				// replaces, so undo can restore it instead of
				// deleting it.
				if cur != nil && skill.Owned(cur) {
					replacedSkill = true
				}
				if !bytes.Equal(cur, skill.Text()) {
					if err := os.MkdirAll(filepath.Dir(a.File), 0o755); err != nil {
						return applyErr(tool, applied, len(acts), err)
					}
					if err := writeAtomic(a.File, skill.Text(), 0o644); err != nil {
						return applyErr(tool, applied, len(acts), err)
					}
				}
			} else {
				// Detect the upgrade before patching: the older
				// memorAI command the patch will replace in place,
				// so undo can restore it.
				if a.HookCommand != "" {
					replaced = upgradedCommand(cur, a.HookCommand)
				}
				// A file that did not exist is recorded as created:
				// only then may the undo remove it.
				created = cur == nil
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
			}
		} else if a.Command != nil {
			// The registration command rewrites the tool's own config
			// file: back up its current state before it runs, so the
			// undo of the registration restores what was there before
			// memorAI.
			for _, tf := range a.Touches {
				cur, err := readExistingFile(tf)
				if err != nil {
					return applyErr(tool, applied, len(acts), err)
				}
				if cur != nil {
					if err := backupFile(dir, tf, env.Home, cur); err != nil {
						return applyErr(tool, applied, len(acts), err)
					}
				}
			}
			out, err := env.Run(a.Command[0], a.Command[1:]...)
			if err != nil {
				return applyErr(tool, applied, len(acts),
					fmt.Errorf("%s failed: %v: %s", strings.Join(a.Command, " "), err,
						strings.TrimSpace(string(out))))
			}
		}
		applied = append(applied, manifestAction{
			Describe:      a.Describe,
			Command:       a.Command,
			UndoCmd:       a.UndoCmd,
			File:          a.File,
			Replaced:      replaced,
			ReplacedSkill: replacedSkill,
			Created:       created,
			Touches:       a.Touches,
		})
		if err := writeAtomic(filepath.Join(dir, "manifest.json"),
			manifestJSON(tool, env.Bin, now, applied), 0o600); err != nil {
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
// only; later edits by the user or the tool stay) — a file the
// connect created is removed when the Unpatch empties it, so a file
// that did not exist before the connect is gone again — or, when
// connect upgraded an older memorAI hook, with Restore, which puts
// that old command back in place of the --client one — and each
// registration with the tool spec's own undo command: the manifest's undo_command
// is for the human reader, never executed, so an edited manifest
// cannot run a command memorAI does not know. The whole manifest is
// checked before the first backup, write or command — at least one
// action, an undo rule for every file action, the tool's own undo
// command for every command action, and a replaced hook that is in
// the connect's own backup of that file — so a bad action next to a
// good one never leaves a half-done undo; on a refusal nothing is
// written, nothing runs and the manifest is kept for the retry. A
// registration the tool no longer has is reported already removed,
// not run and not failed, so a repeat undo is a no-op. Files are
// backed up before the undo edit — including the file the undo
// command rewrites — like the connect itself, into a folder that never
// reuses the connect's own (newBackupDir). Undo reverses only the
// last connect: the latest connect is the newest folder holding a
// manifest in either form, and once it is undone the next --undo says
// the last connect is already undone, leaving the older connects in
// place. On a clean undo the manifest is renamed to
// manifest.undone.json; a failed one keeps manifest.json so the user
// can retry. It returns one line per action describing what was
// removed, and the first error when any action did not go through.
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
	// last connect is the newest folder holding a manifest in either
	// form. Undo's own backup folders hold neither and are skipped.
	latest := ""
	undone := false
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		d := filepath.Join(base, e.Name())
		if _, err := os.Stat(filepath.Join(d, "manifest.json")); err == nil {
			latest, undone = e.Name(), false
		} else if _, err := os.Stat(filepath.Join(d, "manifest.undone.json")); err == nil {
			latest, undone = e.Name(), true
		}
	}
	if latest == "" {
		return []string{toolID + ": nothing to undo (no connect backup)"}, nil
	}
	if undone {
		// The last connect is already undone: a repeated --undo is a
		// no-op, and the older connects stay in place.
		return []string{toolID + ": nothing to undo (the last connect is already undone)"}, nil
	}
	latestDir := filepath.Join(base, latest)
	data, err := os.ReadFile(filepath.Join(latestDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("%s: read the connect manifest: %v", toolID, err)
	}
	var m struct {
		Bin     string           `json:"bin"`
		Actions []manifestAction `json:"actions"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: read the connect manifest: %v", toolID, err)
	}
	tool, err := toolByID(toolID)
	if err != nil {
		return nil, err
	}
	// The actions are built with the binary the connect ran from (the
	// manifest records it): an undo run from another memorai binary —
	// a source build, then brew — still recognises the entries connect
	// wrote, and an entry the user re-pointed is still theirs.
	actEnv := env
	if m.Bin != "" {
		actEnv.Bin = m.Bin
	}
	acts, err := tool.Actions(actEnv)
	if err != nil {
		return nil, err
	}
	// The whole manifest is checked before anything changes (O): a
	// bad action next to a good one must not leave a half-done undo.
	if err := checkManifest(toolID, latestDir, env, acts, m.Actions); err != nil {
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
	// ensureBackupDir returns the undo's backup folder, creating it on
	// first need: a connect and an undo in the same second never write
	// into the same folder.
	ensureBackupDir := func() (string, error) {
		if backupDir == "" {
			d, err := newBackupDir(base, stamp)
			if err != nil {
				return "", err
			}
			backupDir = d
		}
		return backupDir, nil
	}
	// Every action is known-good: checkManifest ran before the first
	// backup, write or command.
	for _, ma := range m.Actions {
		if ma.File != "" {
			// checkManifest found the undo rule for this file.
			a, _ := fileAction(acts, ma.File)
			cur, err := readExistingFile(ma.File)
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			if a.Skill {
				if cur == nil {
					lines = append(lines, ma.File+": no skill to remove (file missing)")
					continue
				}
				if !skill.Owned(cur) {
					// The user rewrote the skill without the
					// marker: it is no longer memorAI's, so the
					// undo leaves it exactly in place, whether
					// the connect installed or upgraded it.
					lines = append(lines, ma.File+": left in place (no longer memorAI's)")
					continue
				}
				if ma.ReplacedSkill {
					// checkManifest verified the connect's own
					// backup carries the marker: the earlier
					// memorAI skill goes back, byte for byte.
					data, err := os.ReadFile(filepath.Join(latestDir, backupName(ma.File, env.Home)))
					if err != nil {
						fail(fmt.Sprintf("%s: not restored: %v", ma.File, err), err)
						continue
					}
					d, err := ensureBackupDir()
					if err != nil {
						fail(fmt.Sprintf("%s: not restored: %v", ma.File, err), err)
						continue
					}
					if err := backupFile(d, ma.File, env.Home, cur); err != nil {
						fail(fmt.Sprintf("%s: not restored: %v", ma.File, err), err)
						continue
					}
					if err := writeAtomic(ma.File, data, 0o644); err != nil {
						fail(fmt.Sprintf("%s: not restored: %v", ma.File, err), err)
						continue
					}
					lines = append(lines, ma.File+": restored the earlier memorai skill")
					continue
				}
				d, err := ensureBackupDir()
				if err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
					continue
				}
				if err := backupFile(d, ma.File, env.Home, cur); err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
					continue
				}
				if err := os.Remove(ma.File); err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
					continue
				}
				// The folder is removed only when the undo emptied
				// it: files the user put next to the SKILL.md keep
				// it. Never RemoveAll.
				if err := removeDirIfEmpty(filepath.Dir(ma.File)); err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
					continue
				}
				lines = append(lines, ma.File+": removed the memorai skill")
				continue
			}
			if cur == nil {
				lines = append(lines, ma.File+": no entry to remove (file missing)")
				continue
			}
			d, err := ensureBackupDir()
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			if err := backupFile(d, ma.File, env.Home, cur); err != nil {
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
			// A file the connect recorded as created (the manifest
			// says so, and the connect's own folder holds no backup
			// of it) is removed when the unpatch empties it — no
			// text, or, for a JSON file, an empty object: writing it
			// would leave a file that did not exist before the
			// connect. Without the record the file stays.
			t := bytes.TrimSpace(neu)
			if ma.Created && (len(t) == 0 || (strings.HasSuffix(ma.File, ".json") && string(t) == "{}")) {
				if _, err := os.Stat(filepath.Join(latestDir, backupName(ma.File, env.Home))); os.IsNotExist(err) {
					if err := os.Remove(ma.File); err != nil {
						fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
						continue
					}
					lines = append(lines, ma.File+": removed (it did not exist before the connect)")
					continue
				}
			}
			if err := writeAtomic(ma.File, neu, fileMode(ma.File)); err != nil {
				fail(fmt.Sprintf("%s: not removed: %v", ma.File, err), err)
				continue
			}
			lines = append(lines, ma.File+": removed memorAI's entry")
			continue
		}
		if ma.Command != nil {
			// The undo runs the tool spec's own undo command, never
			// the manifest's: an edited manifest cannot run a command
			// memorAI does not know. checkManifest found it.
			sa, _ := specCommandAction(acts)
			// The tool's own state is the source of truth: when the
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
			// The undo command rewrites the tool's own config file:
			// back up its current state before it runs, like the
			// connect did.
			backed := true
			for _, tf := range sa.Touches {
				cur, err := readExistingFile(tf)
				if err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.Describe, err), err)
					backed = false
					break
				}
				if cur == nil {
					continue
				}
				d, err := ensureBackupDir()
				if err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.Describe, err), err)
					backed = false
					break
				}
				if err := backupFile(d, tf, env.Home, cur); err != nil {
					fail(fmt.Sprintf("%s: not removed: %v", ma.Describe, err), err)
					backed = false
					break
				}
			}
			if !backed {
				continue
			}
			out, err := env.Run(sa.UndoCmd[0], sa.UndoCmd[1:]...)
			if err != nil {
				fail(fmt.Sprintf("%s: not removed: %s failed: %v: %s", ma.Describe,
					strings.Join(sa.UndoCmd, " "), err, strings.TrimSpace(string(out))), err)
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

// specCommandAction returns the tool spec's command action — the one
// whose undo command undo runs: the manifest's own undo_command is
// for the human reader, never executed.
func specCommandAction(acts []Action) (Action, bool) {
	for _, a := range acts {
		if a.Command != nil {
			return a, true
		}
	}
	return Action{}, false
}

// checkManifest checks the whole manifest before undo changes
// anything (O): at least one action, an undo rule for every file
// action, the tool's own undo command for every command action, and
// a replaced hook that the connect's own backup of that file carries
// (P) — an edited manifest cannot install a command memorAI never
// saw. Any failure refuses the undo with the manifest kept.
func checkManifest(toolID, dir string, env Env, acts []Action, mas []manifestAction) error {
	if len(mas) == 0 {
		return fmt.Errorf("%s: the connect manifest has no actions; not undone", toolID)
	}
	for _, ma := range mas {
		// An action with neither file nor command is not one
		// memorAI knows.
		if ma.File == "" && ma.Command == nil {
			return fmt.Errorf("%s: the connect manifest has an action with no file and no command; not undone", toolID)
		}
		if ma.File != "" {
			if _, ok := fileAction(acts, ma.File); !ok {
				return fmt.Errorf("%s: no undo rule for %s", toolID, ma.File)
			}
			// The restored hook must be memorAI's own older form,
			// not just any command the backup carries (third review).
			if ma.Replaced != "" && (!memoraiHook(ma.Replaced) ||
				!replacedInBackup(dir, ma.File, ma.Replaced, env.Home)) {
				return fmt.Errorf("%s: the connect manifest's replaced hook for %s is not in its backup; not undone", toolID, ma.File)
			}
			// The restored skill must be memorAI's own older text:
			// the connect's own backup of the file must carry the
			// marker, so an edited manifest or a lost backup cannot
			// make the undo restore text memorAI never saw.
			if ma.ReplacedSkill && !replacedSkillInBackup(dir, ma.File, env.Home) {
				return fmt.Errorf("%s: the replaced skill for %s is not in its backup; not undone", toolID, ma.File)
			}
		}
		if ma.Command != nil {
			sa, ok := specCommandAction(acts)
			if !ok || sa.UndoCmd == nil {
				return fmt.Errorf("%s: the connect manifest has a command action but the tool has no known undo command; not undone", toolID)
			}
		}
	}
	return nil
}

// replacedInBackup reports whether the connect's own backup of the
// file — in the connect's backup folder dir, named by backupName —
// carries a SessionStart hook whose command is exactly command (P).
// The backup is the connect's account of the file, so it alone
// decides whether a restored hook is the one the connect replaced.
func replacedInBackup(dir, file, command, home string) bool {
	data, err := os.ReadFile(filepath.Join(dir, backupName(file, home)))
	if err != nil {
		return false
	}
	doc, err := jsonDoc(data)
	if err != nil {
		return false
	}
	hooksObj, _ := doc.get("hooks").(*jobj)
	if hooksObj == nil {
		return false
	}
	listArr, _ := hooksObj.get("SessionStart").(*jarr)
	if listArr == nil {
		return false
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
			if cmd, _ := hook.get("command").(jstr); cmd.s == command {
				return true
			}
		}
	}
	return false
}

// replacedSkillInBackup reports whether the connect's own backup of
// the file — in the connect's backup folder dir, named by backupName —
// carries the skill marker: it alone decides whether a replaced_skill
// undo can restore the backup's text (the skill's counterpart of
// replacedInBackup).
func replacedSkillInBackup(dir, file, home string) bool {
	data, err := os.ReadFile(filepath.Join(dir, backupName(file, home)))
	if err != nil {
		return false
	}
	return skill.Owned(data)
}

// removeDirIfEmpty removes dir when it holds no entries: the skill
// undo removes the memorai folder only when the undo emptied it, and
// a folder with the user's own files stays. A missing dir is not an
// error.
func removeDirIfEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(entries) != 0 {
		return nil
	}
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ErrNoSkill reports that a tool has no skill action (opencode, pi
// and mistral-vibe in v1 plan D1): the status prints no skill part
// for it, not an error.
var ErrNoSkill = errors.New("no skill action")

// SkillState reports one tool's installed skill: "installed" — the
// file holds the current text, "outdated" — it holds an older memorAI
// text (the marker is there), "missing" — no file at the path, "not
// memorAI's" — a file without the marker. A tool without a skill
// action is ErrNoSkill; a symlink or an unreadable file is the
// readExistingFile refusal. The status line of
// `memorai connect --status` prints it.
func SkillState(env Env, t Tool) (string, error) {
	acts, err := t.Actions(env)
	if err != nil {
		return "", err
	}
	var file string
	for _, a := range acts {
		if a.Skill {
			file = a.File
			break
		}
	}
	if file == "" {
		return "", fmt.Errorf("the tool %s: %w", t.ID, ErrNoSkill)
	}
	cur, err := readExistingFile(file)
	if err != nil {
		return "", err
	}
	switch {
	case cur == nil:
		return "missing", nil
	case bytes.Equal(cur, skill.Text()):
		return "installed", nil
	case skill.Owned(cur):
		return "outdated", nil
	}
	return "not memorAI's", nil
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

// backupName is a backup file's name inside the run's backup folder:
// home__ plus the file's path relative to the user home, with the
// separators made __ (home__.claude__settings.json,
// home__.claude.json, home__.codex__config.toml). The home__ prefix
// keeps the name from starting with a dot: Finder hides dot files, and
// a backup folder that looks empty reads as a missing backup. A file
// outside the home uses its absolute path the same way, without the
// leading /: two files with the same base name never collide.
func backupName(path, home string) string {
	if home != "" {
		if r, err := filepath.Rel(home, path); err == nil && !strings.HasPrefix(r, "..") {
			return "home__" + strings.ReplaceAll(filepath.ToSlash(r), "/", "__")
		}
	}
	return strings.ReplaceAll(strings.TrimPrefix(filepath.ToSlash(path), "/"), "/", "__")
}

// backupFile copies one original file state into the run's backup
// folder under its backup name. A backup that already exists is never
// overwritten: within one run the first copy is the original state —
// for Qwen the registration and the hook touch the same settings.json,
// and the registration's pre-add copy must survive the hook's step.
func backupFile(dir, path, home string, cur []byte) error {
	dst := filepath.Join(dir, backupName(path, home))
	if _, err := os.Stat(dst); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeAtomic(dst, cur, 0o600)
}

// manifestAction is one applied action in the connect manifest.
// Replaced records the older memorAI hook command a file action
// upgraded in place, so undo restores it instead of deleting it; it is
// empty when the action added a fresh entry. ReplacedSkill marks a
// skill action that replaced an older memorAI skill, so undo restores
// the backup's text instead of removing the file. Touches records the
// files a command action's CLI call rewrites.
type manifestAction struct {
	Describe      string   `json:"describe"`
	Command       []string `json:"command,omitempty"`
	UndoCmd       []string `json:"undo_command,omitempty"`
	File          string   `json:"file,omitempty"`
	Replaced      string   `json:"replaced,omitempty"`
	ReplacedSkill bool     `json:"replaced_skill,omitempty"`
	Created       bool     `json:"created,omitempty"`
	Touches       []string `json:"touches,omitempty"`
}

// manifestJSON is the manifest of one connect run, written after
// every applied action so a partially applied run is still undoable.
func manifestJSON(tool, bin string, now time.Time, applied []manifestAction) []byte {
	m := struct {
		Tool    string           `json:"tool"`
		At      string           `json:"at"`
		Bin     string           `json:"bin,omitempty"`
		Actions []manifestAction `json:"actions"`
	}{Tool: tool, At: now.UTC().Format(time.RFC3339), Bin: bin, Actions: applied}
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
// idempotent; a hooks that is not an object, or a hooks.SessionStart
// that is not a list, is refused with an error, never replaced.
// Unpatch removes only the hooks whose command carries the tool's
// --client suffix, and nothing else: every entry it did not remove a
// hook from stays exactly as it was — hooks missing, not a list or
// empty included — and an entry is dropped only when the removal
// emptied it, with an emptied list or hooks object dropped too.
// Restore puts back an old command in place of the --client one, for
// a hook connect upgraded. Only hooks.SessionStart is touched, and
// the edit is order-preserving: a file in the tools' two-space form
// changes only inside that list, byte for byte — key order, number
// text, string text and the trailing newline stay.
func sessionStartPatch(file, matcher, command, clientSuffix string) (
	patch func(old []byte) ([]byte, error),
	unpatch func(cur []byte) ([]byte, error),
	restore func(cur []byte, old string) ([]byte, error),
) {
	// sessionStartList finds (creating them, appended at the end of
	// their parent) the file's hooks object and its SessionStart
	// array, so the callers edit the real nodes in place. A hooks
	// that is not an object, or a SessionStart that is not a list, is
	// refused, never replaced: replacing it would drop the user's
	// content.
	sessionStartList := func(doc *jobj) (*jarr, error) {
		// The same shape refusal the plan makes (hookShape): a hooks
		// that is not an object, or a SessionStart that is not a
		// list, is refused, never replaced — replacing it would drop
		// the user's content.
		if err := hookShape(doc, file); err != nil {
			return nil, err
		}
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
		return listArr, nil
	}
	patch = func(old []byte) ([]byte, error) {
		doc, err := jsonDoc(old)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		list, err := sessionStartList(doc)
		if err != nil {
			return nil, err
		}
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
			innerArr, isList := entry.get("hooks").(*jarr)
			if !isList {
				// An entry whose hooks is missing or not a list was
				// not edited: it stays exactly as it was.
				kept = append(kept, entry)
				continue
			}
			var keptInner []jval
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
			if len(keptInner) == len(innerArr.items) {
				// No hook was removed from this entry — the list
				// empty or not: it stays exactly as it was.
				kept = append(kept, entry)
				continue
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

// sessionStartLine is the first line of the instruction block: what
// the agent must do before its first reply.
const sessionStartLine = "Before your first reply in every session, call memorai_session_start and follow the rules it returns."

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
	// The block opens with a direct session-start line: the preamble
	// alone did not make a model call memorAI before a simple reply
	// in a real session (Pi, 2026-12-29).
	block := "<!-- memorai:start -->\n" + sessionStartLine + "\n" + recall.Preamble + "\n<!-- memorai:end -->"
	patch = func(old []byte) ([]byte, error) {
		s := string(old)
		present, err := instructionMarkers(s)
		if err != nil {
			return nil, err
		}
		if present {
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
		present, err := instructionMarkers(s)
		if err != nil {
			return nil, err
		}
		if !present {
			return cur, nil
		}
		i := strings.Index(s, "<!-- memorai:start -->")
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

// instructionMarkers reports whether s holds memorAI's instruction
// block: exactly one start marker followed by exactly one end marker.
// No marker at all is "not present"; anything else — a start without
// an end, two starts, an end before the start — is an error: appending
// a fresh pair, or cutting from the first start to the last end, could
// delete the user's own instructions in between.
func instructionMarkers(s string) (bool, error) {
	starts := strings.Count(s, "<!-- memorai:start -->")
	ends := strings.Count(s, "<!-- memorai:end -->")
	switch {
	case starts == 0 && ends == 0:
		return false, nil
	case starts == 1 && ends == 1 && strings.Index(s, "<!-- memorai:start -->") < strings.Index(s, "<!-- memorai:end -->"):
		return true, nil
	}
	return false, fmt.Errorf("unmatched memorAI markers (<!-- memorai:start --> / <!-- memorai:end -->): fix or remove them by hand")
}

// registrationQuery reports whether the tool has memorai registered,
// without starting anything — a read must start nothing: it reads
// the tool's own registration state (the config files for
// claude-code, qwen-code, opencode, pi and mistral-vibe, the tool's
// own read-only CLI call for codex, whose registration lives in a
// TOML file), so the preview can run before the user said yes and
// record no false sighting. A missing file means not registered. A
// file that exists but cannot be read, or is not valid JSON, is an
// error: unreadable is not the same as absent. For codex a failed
// lookup is an error the same way, except for its own missing-server
// message — a broken config.toml is neither registered nor not
// registered, so the caller must see the failure.
func registrationQuery(env Env, t Tool) (bool, error) {
	var path string
	switch t.ID {
	case "claude-code":
		path = claudeJSONPath(env)
	case "qwen-code":
		path = filepath.Join(agentConfigDir(env, "QWEN_HOME", ".qwen"), "settings.json")
	case "opencode":
		path = filepath.Join(agentConfigDir(env, "OPENCODE_CONFIG_DIR",
			filepath.Join(".config", "opencode")), "opencode.json")
	case "pi":
		path = filepath.Join(agentConfigDir(env, "PI_CODING_AGENT_DIR",
			filepath.Join(".pi", "agent")), "mcp.json")
	case "mistral-vibe":
		// config.toml is TOML, not JSON: the check is the text of
		// the [[mcp_servers]] table the add command wrote.
		path = filepath.Join(agentConfigDir(env, "VIBE_HOME", ".vibe"), "config.toml")
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, fmt.Errorf("cannot read the %s registration file %s: %v", t.ID, path, err)
		}
		return vibeMCPRegistered(data), nil
	case "codex":
		out, err := env.Run("codex", "mcp", "get", serverName)
		if err == nil {
			return true, nil
		}
		// A failed lookup is not "not registered": only codex's own
		// missing-server message says that. A broken config.toml
		// fails the query — the plan refuses instead of planning an
		// add, the undo keeps its manifest instead of archiving it.
		if strings.Contains(string(out), "No MCP server named '"+serverName+"' found") {
			return false, nil
		}
		return false, fmt.Errorf("cannot read the %s registration: %s", t.ID,
			strings.TrimSpace(string(out)))
	default:
		return false, fmt.Errorf("unknown tool %q", t.ID)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("cannot read the %s registration file %s: %v", t.ID, path, err)
	}
	doc, err := jsonDoc(data)
	if err != nil {
		return false, fmt.Errorf("cannot read the %s registration file %s: %v", t.ID, path, err)
	}
	if t.ID == "opencode" {
		// opencode keeps its MCP servers under mcp.servers, not
		// under mcpServers.
		mcp, _ := doc.get("mcp").(*jobj)
		if mcp == nil {
			return false, nil
		}
		servers, _ := mcp.get("servers").(*jobj)
		if servers == nil {
			return false, nil
		}
		return servers.get(serverName) != nil, nil
	}
	servers, _ := doc.get("mcpServers").(*jobj)
	if servers == nil {
		return false, nil
	}
	return servers.get(serverName) != nil, nil
}

// vibeMCPRegistered reports whether the TOML text carries a
// [[mcp_servers]] table whose name is memorai — the table `vibe mcp
// add` writes. No TOML library: the check is text over the lines, a
// table runs to the next header line, and the name value is a quoted
// string.
func vibeMCPRegistered(data []byte) bool {
	inTable := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			head, _, _ := strings.Cut(line, "#")
			inTable = strings.TrimSpace(head) == "[[mcp_servers]]"
			continue
		}
		if !inTable {
			continue
		}
		key, rest, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "name" {
			continue
		}
		val := strings.TrimSpace(rest)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') {
			// The string runs to its closing quote; a comment may
			// follow it.
			if end := strings.IndexByte(val[1:], val[0]); end >= 0 {
				inner := val[1 : 1+end]
				val = inner
			}
		} else if head, _, ok := strings.Cut(val, "#"); ok {
			val = strings.TrimSpace(head)
		}
		if val == serverName {
			return true
		}
	}
	return false
}

// claudeJSONPath is the file claude-code keeps its MCP registrations
// in: $CLAUDE_CONFIG_DIR/.claude.json when the override is set, else
// the user home's .claude.json.
func claudeJSONPath(env Env) string {
	if o := os.Getenv("CLAUDE_CONFIG_DIR"); o != "" {
		return filepath.Join(o, ".claude.json")
	}
	return filepath.Join(env.Home, ".claude.json")
}

// shellWord quotes one word of the hook's shell command: a path that
// holds a character outside A-Za-z0-9/._+- is wrapped in single
// quotes, an inner ' written as '\'. The registration commands pass
// argv to the tool CLI and are never quoted; only the hook, which the
// tool runs through a shell, is.
func shellWord(word string) string {
	for i := 0; i < len(word); i++ {
		c := word[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case strings.IndexByte("/._+-", c) >= 0:
		default:
			return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
		}
	}
	return word
}
