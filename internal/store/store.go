// Package store implements the memorAI data home: a private directory
// holding config.json and the SQLite database. The home is not a git
// repo and has no file lock: memorAI is read-only over the world, and
// every write goes to the data home's database through db.Write,
// where SQLite's WAL locking serialises the writers (docs/design.md
// §2, §3, phase 0).
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
)

// Config holds the user-tunable settings stored in config.json.
type Config struct {
	Roots []string `json:"roots"`
	// Skip is the list of folders repos scan must not enter: a
	// folder and everything below it (whole path components: skipping
	// /a/b keeps /a/bc in scope). The default is empty.
	Skip                []string `json:"skip"`
	LiveConfigDirs      []string `json:"live_config_dirs"`
	GraduationThreshold int      `json:"graduation_threshold"`
	PrivateTerms        []string `json:"private_terms"`
	// GuardIgnoreTerms are the public words the guard's derived
	// terms (fact values, tracked repo names) must not become: a
	// derived term equal to one of them (case-insensitive) is
	// dropped. A word private_terms names is never dropped, whatever
	// this list says (phase 6, task 1). The default is empty.
	GuardIgnoreTerms []string      `json:"guard_ignore_terms"`
	History          []HistoryRoot `json:"history"`
	// ReviewerAgent is the MCP client name that may decide review
	// items as a backup while the user is away (unattended mode or
	// the fallback age); empty (the default) means only the user,
	// through the CLI, decides them (design §6).
	ReviewerAgent string `json:"reviewer_agent"`
	// ReviewFallbackMinutes is how long an item may have been open
	// (counted from its created_at) before the configured reviewer
	// agent may decide it without unattended mode; 0 turns the
	// fallback off. The default is 15 (design §6).
	ReviewFallbackMinutes int `json:"review_fallback_minutes"`
	// ReviewMaxAgeDays is the age at which an open review item moves
	// to the summary's "Needs your eye" list: the queue must not pile
	// up silently (design §6). Zero disables the aging; the default
	// is 7.
	ReviewMaxAgeDays int `json:"review_max_age_days"`
	// RepoNames maps a repo folder (~/ expanded like roots) to a
	// name that joins the repo's identity: the identity of the repo
	// whose top folder matches a key is <root-commit>-<name>, so two
	// projects that share a root commit (one started as a copy of
	// the other, no remote) keep separate memory (design 2026-11-02,
	// round 3). The default is empty; a name that breaks the name
	// syntax is a config error.
	RepoNames map[string]string `json:"repo_names"`
	// MiningMarkers maps a marker kind (rule, decision, correction,
	// note) to a list of lowercase phrases: a user sentence carrying
	// one of them becomes a mined candidate of that kind (phase 2,
	// task 3). A kind the config does not carry keeps the built-in
	// list, which the extractor applies; an unknown kind or an empty
	// phrase is a config error.
	MiningMarkers map[string][]string `json:"mining_markers"`
	// MiningMaxTurnChars is the longest user turn the miner reads,
	// in characters: a longer one is probably pasted and is skipped
	// under long_turn. Zero keeps the built-in default (2000).
	MiningMaxTurnChars int `json:"mining_max_turn_chars"`
	// MiningSkipPrefixes are user-turn prefixes the miner never
	// reads (program-driven prompts); a turn starting with one is
	// skipped under skip_prefix. The default is empty.
	MiningSkipPrefixes []string `json:"mining_skip_prefixes"`
	// MiningQueueMax is the most open mined review items at once:
	// with the queue at the cap the backfill stops proposing and
	// leaves the remaining sources pending (reason queue full) until
	// a decision frees a slot (phase 2, task 3). Zero keeps the
	// built-in default (200).
	MiningQueueMax int `json:"mining_queue_max"`
	// Pass2AgentMarkers are the lowercase phrases an agent turn must
	// carry to be sent to the model alongside the user turns (phase 3,
	// task 2, design §7 pass 2): the pass-2 pre-filter includes every
	// user turn and only the agent turns that carry one of them. A
	// config without the key (or a null one) keeps the built-in list;
	// an explicit list replaces it (an empty one sends no agent
	// turn). An empty or non-lowercase phrase is a config error: the
	// matching is case-insensitive, so an uppercase phrase would never
	// match.
	Pass2AgentMarkers []string `json:"pass2_agent_markers"`
	// Pass2MinDecided is the number of decided items (approved or
	// rejected) a mine batch needs before its reject rate can flag
	// it (phase 3, task 5, design §7): below this many decisions the
	// rate is too coarse to act on. Zero keeps the built-in default
	// (10); a negative value is a config error.
	Pass2MinDecided int `json:"pass2_min_decided"`
	// Pass2MaxRejectRate is the reject rate above which a decided
	// mine batch is flagged: its open items wait for the user (the
	// reviewer agent is refused) and a new mine run refuses to start
	// until the user reviews the batch and clears the flag
	// (memorai mine clear, phase 3, task 5, design §7). Zero keeps
	// the built-in default (0.3); a value outside (0,1] is a config
	// error.
	Pass2MaxRejectRate float64 `json:"pass2_max_reject_rate"`
	// InstructionFiles are the paths or globs of the instruction
	// files the user writes (source class S2), under the user's
	// home: ~ allowed, * matching within one path component
	// (phase 2, task 4). The backfill reads them as sources after
	// the sessions (design §2, phase 2). Default: the three agent
	// instruction files.
	InstructionFiles []string `json:"instruction_files"`
	// MemoryFiles are the paths or globs of the agents' native
	// memory files (source class S3: written by a model, not the
	// user), same syntax and rules as instruction_files. Default:
	// the claude projects' memories, the codex memory files and
	// the qwen memories; the codex rollout summaries are not a
	// source — the next phase (chat summaries) reads them.
	MemoryFiles []string `json:"memory_files"`
	// Probes is the allowlist of machine commands `memorai verify`
	// runs (phase 2, task 6, design §4): the exact executable
	// (absolute), fixed args, no shell, a fixed environment, a
	// 1-30 second timeout, a capped, secret-cleaned output. Nothing
	// but a listed probe is ever run. Default: empty — no probe,
	// no verification.
	Probes []Probe `json:"probes"`
	// MachineKinds are the fact kinds the restore demotes on a new
	// machine: every current fact of these kinds whose status is
	// verified becomes stated-unverified (keeping last_checked)
	// until a probe confirms it there (phase 2, task 6, design
	// §8). Default: version, port, path.
	MachineKinds []string `json:"machine_kinds"`
	// CleanWindowDays is the length, in days, of the window after an
	// approval in which an undo of it still counts against the
	// bucket's clean-approval count (phase 4, task 1): a bucket
	// graduates on clean approvals, and an undo inside the window
	// makes the approval not clean. Zero turns the window off — an
	// approval counts as clean at once (phase 4, review round 1,
	// F2); the default 7 days is applied by LoadConfig for an
	// absent key. A negative value is a config error.
	CleanWindowDays int `json:"clean_window_days"`
	// CooldownDays is how long, in days, a bucket stays at ask level
	// after one of its auto-approved changes is undone (phase 4,
	// task 1): the undo costs the bucket its autonomy for the
	// cooldown, it does not erase its history. Zero means no
	// cooldown — the bucket's approvals count at once (phase 4,
	// review round 1, F2); the default 7 days is applied by
	// LoadConfig for an absent key. A negative value is a config
	// error.
	CooldownDays int `json:"cooldown_days"`
	// AutonomyFloors are the buckets the ledger never moves to auto:
	// each entry is field=value, field one of the seven bucket
	// fields (op, kind, source, scope, repo_class, sensitivity,
	// proposer), and a bucket matching any entry is floored at the
	// level the entry names it (phase 4, task 1). Default:
	// kind=rule — a rule is never auto-approved. An entry without a
	// =value, with an empty value or with a field outside the seven
	// is a config error (phase 4, review round 1, C8).
	AutonomyFloors []string `json:"autonomy_floors"`
	// Model is the optional local-model block the mining job reads
	// (phase 3, task 1, design §7 pass 2). It is off by default
	// (Enabled false): with it disabled, or with base_url or model
	// empty, no command makes a model request. When enabled it is
	// validated at config read — the URL scheme, the numeric ranges
	// and the loopback rule — but a disabled block is never an
	// error, so a config without the key loads exactly as before.
	// The endpoint key is never stored: KeyEnv names the environment
	// variable read at request time (design §8).
	Model ModelConfig `json:"model"`
}

// Probe is one entry of the config's probes list: an allowlisted
// command that observes the machine fact it is named for (phase 2,
// task 6, design §4). Exec is the absolute path of the executable
// (never a shell), Args its fixed arguments, Pattern a Go regexp
// whose group v is the observed value, TimeoutSeconds the kill
// deadline (1-30). The syntax is checked at config read; whether
// Exec exists on this machine is not — verify and the restore
// report say what is missing.
type Probe struct {
	Fact           string   `json:"fact"`
	Exec           string   `json:"exec"`
	Args           []string `json:"args"`
	Pattern        string   `json:"pattern"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

// HistoryRoot is one entry of the config's history key: the adapter
// that reads the root, and the root's path. Root keeps the path
// exactly as written in config.json (what the CLI prints); Path is
// its ~ expansion at read time (what is opened), so a ~/ root stays
// portable to another machine (docs/design.md §8).
type HistoryRoot struct {
	Adapter string `json:"adapter"`
	Root    string `json:"root"`
	Path    string `json:"-"`
}

// ModelConfig is the config's model block (key model, phase 3,
// task 1): the local, OpenAI-compatible endpoint the mining job may
// send bounded, secret-cleaned windows to — or, with Agent set, the
// agent CLI that carries them (phase 5b). Every field is optional;
// a zero value is a disabled block, so a config without the key is
// unchanged. The key is never a stored field: KeyEnv names the
// environment variable read at request time, and KeyCommand names
// the command whose first stdout line is the key, so the key itself
// is neither stored in the config nor printable.
//
// Defaults (applied at config read, only when enabled):
// TimeoutSeconds 300, WindowChars 24000, MaxWindows 12. The ranges
// are limits, not defaults: an out-of-range value is a config error,
// a zero value keeps the default. MaxWindows bounds the windows one
// session may use; a longer session is skipped (reason too long),
// counted and shown, never cut silently.
type ModelConfig struct {
	Enabled bool   `json:"enabled"`
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
	KeyEnv  string `json:"key_env"`
	// Agent names the agent CLI that carries the windows when there
	// is no endpoint (phase 5b): "claude" or "codex" — the verified
	// ones only, each added by an addendum after a real-run
	// lockdown check. Empty (the default) means the endpoint.
	Agent string `json:"agent"`
	// KeyCommand is the command (an argument list, run without a
	// shell) whose first stdout line is the endpoint key (phase
	// 5b): it is run once per client, bounded, and any failure — a
	// missing binary, a non-zero exit, an empty first line — is the
	// fixed error "key command failed", never its output. An
	// argument that looks like a credential is a config error: the
	// key the command prints is not a key the config stores.
	KeyCommand     []string `json:"key_command"`
	AllowRemote    bool     `json:"allow_remote"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	WindowChars    int      `json:"window_chars"`
	MaxWindows     int      `json:"max_windows"`
}

// AgentRunDir is the folder under the data home the agent transport
// runs the CLI in (phase 5b): one fixed working folder, emptied
// before every call, so no repo instruction files are in reach and
// the run's own sessions are recognisable and skipped by pass 1.
func AgentRunDir(home string) string {
	return filepath.Join(home, "agent-run")
}

// defaultPass2AgentMarkers are the built-in pass-2 agent-turn markers
// (phase 3, task 2): the lowercase phrases the agent's turn must
// carry to be sent to the model as context for the user turns around
// it — the decision, correction and failure markers design §7 pass 2
// names.
var defaultPass2AgentMarkers = []string{
	"decided", "decision", "instead", "because", "the reason",
	"failed", "fails", "doesn't work", "does not work", "didn't work",
	"reverted", "revert", "wrong", "mistake", "root cause", "fixed by",
	"abbiamo deciso", "perché", "non funziona", "sbagliato",
}

// defaultConfig returns the config a fresh data home carries.
func defaultConfig() Config {
	return Config{
		GraduationThreshold:   10,
		ReviewFallbackMinutes: 15,
		ReviewMaxAgeDays:      7,
		// The default history roots (docs/history-formats.md): one
		// per installed agent, codex in its two locations.
		History: []HistoryRoot{
			{Adapter: "claude-code", Root: "~/.claude/projects"},
			{Adapter: "codex", Root: "~/.codex/sessions"},
			{Adapter: "codex", Root: "~/.codex/archived_sessions"},
			{Adapter: "qwen-code", Root: "~/.qwen/projects"},
		},
		// The default file sources (phase 2, task 4): a config that
		// does not list either key keeps these — the backfill
		// applies them, so a missing root shows up as a no-match
		// coverage row, never silently absent. Copies, as the
		// markers list below: the strict decode runs over this
		// value, and a shorter JSON list reuses the slice's
		// backing array in place — the shared vars would be
		// clobbered.
		InstructionFiles: slices.Clone(DefaultInstructionFiles),
		MemoryFiles:      slices.Clone(DefaultMemoryFiles),
		// The default machine kinds (phase 2, task 6, design §8):
		// the kinds the restore demotes on a new machine. A config
		// that lists machine_kinds replaces the list.
		MachineKinds: []string{"version", "port", "path"},
		// The default pass-2 agent-turn markers (phase 3, task 2):
		// a config that lists pass2_agent_markers replaces the list
		// (LoadConfig restores it for an absent or null key). A copy:
		// the strict decode runs over this value, and a shorter JSON
		// list reuses the slice's backing array in place — the shared
		// var would be clobbered.
		Pass2AgentMarkers: append([]string(nil), defaultPass2AgentMarkers...),
		// The default ledger keys (phase 4, task 1): a clean window
		// and a cooldown of 7 days each, and a floor on rules — a
		// rule is never auto-approved, whatever its history. A
		// config that lists autonomy_floors replaces the list
		// (LoadConfig restores it for an absent or null key, like
		// machine_kinds).
		CleanWindowDays: 7,
		CooldownDays:    7,
		AutonomyFloors:  []string{"kind=rule"},
	}
}

// DefaultInstructionFiles and DefaultMemoryFiles are the file source
// patterns of a fresh config (phase 2, task 4): the instruction
// files the user writes (S2) and the agents' native memory files
// (S3), under the user's home, ~ allowed, * matching within one path
// component. The codex rollout summaries are deliberately not a
// source: they are per-session summaries, and the next phase (chat
// summaries) reads them.
var (
	DefaultInstructionFiles = []string{
		"~/.claude/CLAUDE.md",
		"~/.codex/AGENTS.md",
		"~/.qwen/QWEN.md",
	}
	DefaultMemoryFiles = []string{
		"~/.claude/projects/*/memory/*.md",
		"~/.codex/memories/MEMORY.md",
		"~/.codex/memories/memory_summary.md",
		"~/.codex/memories/raw_memories.md",
		"~/.qwen/memories/*.md",
		"~/.qwen/memories/*/*.md",
	}
)

// configKeys is the complete set of keys config.json may carry.
// Anything else — including the keys the phase-0 rework removed — is
// an error, so a stale config fails loudly instead of being silently
// ignored (docs/design.md §10).
var configKeys = map[string]bool{
	"roots":                   true,
	"skip":                    true,
	"live_config_dirs":        true,
	"graduation_threshold":    true,
	"private_terms":           true,
	"guard_ignore_terms":      true,
	"history":                 true,
	"reviewer_agent":          true,
	"review_fallback_minutes": true,
	"review_max_age_days":     true,
	"repo_names":              true,
	"mining_markers":          true,
	"mining_max_turn_chars":   true,
	"mining_skip_prefixes":    true,
	"mining_queue_max":        true,
	"pass2_agent_markers":     true,
	"pass2_min_decided":       true,
	"pass2_max_reject_rate":   true,
	"instruction_files":       true,
	"memory_files":            true,
	"probes":                  true,
	"machine_kinds":           true,
	"clean_window_days":       true,
	"cooldown_days":           true,
	"autonomy_floors":         true,
	"model":                   true,
}

// miningMarkerKinds are the marker kinds mining_markers may carry
// (phase 2, task 3): the kinds the extractor matches in a user
// sentence.
var miningMarkerKinds = map[string]bool{
	"rule": true, "decision": true, "correction": true, "note": true,
}

// autonomyFloorFields are the fields an autonomy_floors entry may
// match (phase 4, task 1): the seven bucket fields, nothing else.
var autonomyFloorFields = map[string]bool{
	"op": true, "kind": true, "source": true, "scope": true,
	"repo_class": true, "sensitivity": true, "proposer": true,
}

// removedConfigKeys are named in the unknown-key error so a user with
// a phase-1 config knows the key is gone on purpose, not by accident.
const removedConfigKeys = "quiet_minutes, global_rule_files, repo_rule_files"

// Home returns the data home directory: $MEMORAI_HOME when set
// (resolved to an absolute path — a relative value is read against
// the caller's working directory, and the lock, the database and
// the config must mean the same folder no matter where the command
// is run from), otherwise ~/.memorai.
func Home() string {
	if h := os.Getenv("MEMORAI_HOME"); h != "" {
		if abs, err := filepath.Abs(h); err == nil {
			return abs
		}
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.Getenv("HOME")
	}
	return filepath.Join(home, ".memorai")
}

// RequireInitialized reports an error when home has never been
// initialized: it has no config.json, and init alone writes that file.
// Every command except init must pass it before opening the database:
// refusing the uninitialized home at the open makes init's inside-a-
// repo and phase-1 checks unavoidable — a command that created
// memorai.db in a folder never init'd would bypass both.
func RequireInitialized(home string) error {
	if _, err := os.Stat(filepath.Join(home, "config.json")); err != nil {
		return fmt.Errorf("memorai: %s is not initialized; run memorai init", home)
	}
	return nil
}

// Init prepares the data home at home for use. It first refuses the
// two layouts it cannot adopt — a home that carries the phase-1
// layout (a .git directory or facts/ from the git-backed era) and a
// home that would sit inside a git work tree — and only then creates
// the directory with mode 0700 (an existing one is chmodded to 0700),
// writes a default config.json with mode 0600 when missing, and opens
// the database.
//
// It is idempotent: an existing config.json is never overwritten and
// an existing database is left otherwise untouched. No
// subdirectories are created: the home holds only config.json and
// memorai.db (plus its -wal/-shm sidecars).
func Init(home string) error {
	// The refusals run before anything is created or chmodded, so a
	// refused init leaves the disk exactly as it was.
	if hasPhase1Layout(home) {
		return fmt.Errorf("memorai: %s is a phase-1 data home (git-backed); move it away and run init again", home)
	}
	inside, err := insideGitWorkTree(home)
	if err != nil {
		return err
	}
	if inside {
		return fmt.Errorf("memorai: the data home %s is inside a git work tree; choose a folder outside every repo", home)
	}
	if err := ensureHomeDir(home); err != nil {
		return err
	}
	if err := ensureConfig(home); err != nil {
		return err
	}
	diag, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		return fmt.Errorf("memorai: open memorai.db: %w", err)
	}
	if err := diag.Close(); err != nil {
		return fmt.Errorf("memorai: open memorai.db: %w", err)
	}
	return nil
}

// hasPhase1Layout reports whether home still carries the phase-1
// layout: a home of that era was a git repo with a facts/ directory
// (docs/design.md §10). Either marker is enough to refuse: the data
// must be moved away, not merged into the new home.
func hasPhase1Layout(home string) bool {
	for _, name := range []string{".git", "facts"} {
		if _, err := os.Stat(filepath.Join(home, name)); err == nil {
			return true
		}
	}
	return false
}

// insideGitWorkTree reports whether the data home at home would sit
// inside a git work tree (docs/design.md §2: the home is private
// state, never repo content). It runs the read-only check
// `git -C <dir> rev-parse --is-inside-work-tree` with
// GIT_OPTIONAL_LOCKS=0, in the nearest existing ancestor of home: a
// path is inside a work tree iff one of its existing ancestors is,
// and a not-yet-created home has no state of its own.
//
// A missing git binary or git's "not a git repository" answer means
// "not inside a repo"; any other git failure is an error, because a
// home whose git state cannot be determined must not be used.
func insideGitWorkTree(home string) (bool, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return false, nil
	}
	dir := home
	for {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil // nothing exists up to the root: no repo in the chain
		}
		dir = parent
	}
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "not a git repository") {
			return false, nil
		}
		return false, fmt.Errorf("memorai: git check of %s: %w: %s", dir, err, msg)
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// ensureHomeDir creates home with mode 0700 and tightens an existing
// home to 0700.
func ensureHomeDir(home string) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return fmt.Errorf("memorai: mkdir %s: %w", home, err)
	}
	fi, err := os.Stat(home)
	if err != nil {
		return fmt.Errorf("memorai: stat %s: %w", home, err)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(home, 0o700); err != nil {
			return fmt.Errorf("memorai: chmod %s: %w", home, err)
		}
	}
	return nil
}

// ensureConfig writes a default config.json (mode 0600) when missing
// and tightens an existing one that carries broader permissions. An
// existing config is never overwritten: the user's choices — including
// ~-style portable paths — survive every init.
func ensureConfig(home string) error {
	path := filepath.Join(home, "config.json")
	fi, err := os.Stat(path)
	switch {
	case err == nil:
		if fi.Mode().Perm()&^0o600 != 0 {
			if err := os.Chmod(path, 0o600); err != nil {
				return fmt.Errorf("memorai: chmod %s: %w", path, err)
			}
		}
		return nil
	case errors.Is(err, os.ErrNotExist):
		if err := writeConfig(path, defaultConfig()); err != nil {
			return fmt.Errorf("memorai: write config.json: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("memorai: stat config.json: %w", err)
	}
}

// writeConfig writes v as indented JSON to path atomically — the
// config's encoding: two-space indent, trailing newline.
func writeConfig(path string, v any) error {
	buf := new(bytes.Buffer)
	enc := json.NewEncoder(buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("memorai: encode JSON: %w", err)
	}
	return writeConfigBytes(path, buf.Bytes())
}

// writeConfigBytes writes data to path atomically: a temp file in the
// same directory, mode 0600, renamed into place, so a crash never
// leaves a half-written config behind.
func writeConfigBytes(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("memorai: create temp file: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op once the rename succeeded
	if err := os.Chmod(name, 0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("memorai: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("memorai: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("memorai: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("memorai: close temp file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("memorai: rename into place: %w", err)
	}
	return nil
}

// SaveConfig writes cfg to the home's config.json, replacing what is
// there: atomic, mode 0600, the same encoding Init writes it with.
// The proposed bytes pass the same strict parser (parseConfig)
// LoadConfig uses BEFORE anything is written, so an invalid config
// never lands in the home (the rule SetModelTransport applies).
// It replaces an existing config.json; it does not create the home.
func SaveConfig(home string, cfg Config) error {
	buf := new(bytes.Buffer)
	enc := json.NewEncoder(buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		return fmt.Errorf("memorai: encode config.json: %w", err)
	}
	if _, err := parseConfig(buf.Bytes()); err != nil {
		return err
	}
	return writeConfigBytes(filepath.Join(home, "config.json"), buf.Bytes())
}

// SetModelTransport writes the transport fields of t into the
// home's config.json: enabled true, plus base_url, agent, model,
// key_env and key_command — an empty field removed. Every other
// config key, and the model block's tuning fields (timeout_seconds,
// window_chars, max_windows, allow_remote), are kept as the stored
// raw JSON, untouched. The proposed bytes are validated with the
// same strict parser LoadConfig uses (parseConfig) BEFORE anything
// is written: an invalid result is an error and nothing changes —
// no new bytes, no backup. Then it writes config.json.bak-
// <YYYYMMDD-HHMMSS> (the old bytes, mode 0600) and replaces
// config.json atomically (temp file + rename, mode kept). It
// returns the backup path.
func SetModelTransport(home string, t ModelConfig, now time.Time) (string, error) {
	cfgPath := filepath.Join(home, "config.json")
	old, err := os.ReadFile(cfgPath)
	if err != nil {
		return "", fmt.Errorf("memorai: read config.json: %w", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(old, &top); err != nil {
		return "", fmt.Errorf("memorai: parse config.json: %w", err)
	}
	// The old model block as raw JSON: its tuning fields (and every
	// field this write does not name) survive the replace. A
	// missing, null or non-object block starts empty (null
	// unmarshals to a nil map, which the writes below would panic
	// on).
	block := map[string]json.RawMessage{}
	if raw, ok := top["model"]; ok {
		var b map[string]json.RawMessage
		if err := json.Unmarshal(raw, &b); err == nil && b != nil {
			block = b
		}
	}
	for _, key := range []string{"enabled", "base_url", "agent", "model", "key_env", "key_command"} {
		delete(block, key)
	}
	block["enabled"] = json.RawMessage("true")
	add := func(key string, v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("memorai: encode model.%s: %w", key, err)
		}
		block[key] = raw
		return nil
	}
	if t.BaseURL != "" {
		if err := add("base_url", t.BaseURL); err != nil {
			return "", err
		}
	}
	if t.Agent != "" {
		if err := add("agent", t.Agent); err != nil {
			return "", err
		}
	}
	if t.Model != "" {
		if err := add("model", t.Model); err != nil {
			return "", err
		}
	}
	if t.KeyEnv != "" {
		if err := add("key_env", t.KeyEnv); err != nil {
			return "", err
		}
	}
	if len(t.KeyCommand) > 0 {
		if err := add("key_command", t.KeyCommand); err != nil {
			return "", err
		}
	}
	rawBlock, err := json.Marshal(block)
	if err != nil {
		return "", fmt.Errorf("memorai: encode model: %w", err)
	}
	top["model"] = rawBlock
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(top); err != nil {
		return "", fmt.Errorf("memorai: encode config.json: %w", err)
	}
	// The validation gate: the same strict parser as the read. A
	// result that would not load is not written.
	if _, err := parseConfig(buf.Bytes()); err != nil {
		return "", err
	}
	// The backup, then the atomic replace. The backup is created
	// exclusively (O_EXCL): two writes in the same second must
	// keep both old states, and a symlink at the name is never
	// written through (the file is created, not opened). A name
	// collision moves on to -2, -3, ... up to 100 attempts.
	bak, err := writeBackup(home, old, now)
	if err != nil {
		return "", err
	}
	// json.RawMessage marshals as its exact bytes: the validated
	// content goes in, not a re-marshal.
	if err := writeConfig(cfgPath, json.RawMessage(buf.Bytes())); err != nil {
		return "", err
	}
	return bak, nil
}

// writeBackup writes old to an exclusive config backup:
// config.json.bak-<stamp>, then the same name with -2, -3, ... on
// a collision, up to 100 attempts (a long-lived home with a backup
// for every write of a second must fail, not overwrite). O_EXCL
// creates the file: a pre-placed symlink at the name is refused,
// never followed, and nothing existing is ever overwritten.
func writeBackup(home string, old []byte, now time.Time) (string, error) {
	stamp := "config.json.bak-" + now.Format("20060102-150405")
	for i := 0; i < 100; i++ {
		name := stamp
		if i > 0 {
			name = fmt.Sprintf("%s-%d", stamp, i+1)
		}
		path := filepath.Join(home, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", fmt.Errorf("memorai: write config backup: %w", err)
		}
		if _, err := f.Write(old); err != nil {
			f.Close()
			return "", fmt.Errorf("memorai: write config backup: %w", err)
		}
		if err := f.Close(); err != nil {
			return "", fmt.Errorf("memorai: write config backup: %w", err)
		}
		return path, nil
	}
	return "", fmt.Errorf("memorai: write config backup: 100 backups already exist for this second")
}

// LoadConfig reads config.json from the data home. Fields absent from
// the file keep their defaults. Decoding is strict: an unknown or
// removed key is an error naming the key (and the keys the phase-0
// rework removed), so a stale phase-1 config fails loudly instead of
// being silently ignored.
//
// Paths in roots, skip, live_config_dirs and the history roots
// starting with ~/ (or a bare ~) are expanded against the user's home
// directory here, at read time: the stored config keeps ~ and stays
// portable across machines (a different home folder needs no edit,
// docs/design.md §8). ~user/ is left as is. Each history entry keeps
// the root as written (Root) and the expanded one (Path), and its
// adapter name is checked against the known adapters.
func LoadConfig(home string) (Config, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		return cfg, fmt.Errorf("memorai: read config.json: %w", err)
	}
	return parseConfig(data)
}

// parseConfig runs the strict parse and every validation of
// config.json's bytes: the unknown-key check, the strict decode
// over the defaults, the path expansions, the adapter, marker and
// caps checks, the model block's normalization, the probe syntax
// and the file-source patterns. LoadConfig reads the home's file
// and hands its bytes here; SetModelTransport validates its
// proposed bytes with the same parser before anything is written.
func parseConfig(data []byte) (Config, error) {
	cfg := defaultConfig()
	// The key set is checked before the strict decode so the error
	// can name the offending key and the removed keys it may be.
	var keySet map[string]json.RawMessage
	if err := json.Unmarshal(data, &keySet); err != nil {
		return cfg, fmt.Errorf("memorai: parse config.json: %w", err)
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !configKeys[k] {
			return cfg, fmt.Errorf("memorai: config.json: unknown key %q (removed keys: %s)", k, removedConfigKeys)
		}
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("memorai: parse config.json: %w", err)
	}
	// machine_kinds: the decode above ran over the default, and a
	// JSON null (a hand-written config, or one the tooling wrote
	// with the list unset) clobbered it — restore the default when
	// the key is absent or null: only an explicit list replaces it,
	// and an explicit [] demotes nothing.
	if raw, ok := keySet["machine_kinds"]; !ok || string(raw) == "null" {
		cfg.MachineKinds = defaultConfig().MachineKinds
	}
	// pass2_agent_markers: the same null-clobber as machine_kinds —
	// the decode ran over the default, and a JSON null (a hand-written
	// config, or one the tooling wrote with the list unset) would
	// wipe the built-in list. Only an explicit list replaces it.
	if raw, ok := keySet["pass2_agent_markers"]; !ok || string(raw) == "null" {
		cfg.Pass2AgentMarkers = defaultConfig().Pass2AgentMarkers
	}
	// autonomy_floors: the same null-clobber as machine_kinds — only
	// an explicit list replaces the built-in floor (phase 4, task 1).
	if raw, ok := keySet["autonomy_floors"]; !ok || string(raw) == "null" {
		cfg.AutonomyFloors = defaultConfig().AutonomyFloors
	}
	for i, p := range cfg.Roots {
		expanded, err := expandHome(p)
		if err != nil {
			return cfg, fmt.Errorf("memorai: config.json: roots: %w", err)
		}
		cfg.Roots[i] = expanded
	}
	for i, p := range cfg.Skip {
		expanded, err := expandHome(p)
		if err != nil {
			return cfg, fmt.Errorf("memorai: config.json: skip: %w", err)
		}
		cfg.Skip[i] = expanded
	}
	for i, p := range cfg.LiveConfigDirs {
		expanded, err := expandHome(p)
		if err != nil {
			return cfg, fmt.Errorf("memorai: config.json: live_config_dirs: %w", err)
		}
		cfg.LiveConfigDirs[i] = expanded
	}
	// repo_names: the keys are ~-expanded like roots, and every name
	// must carry the name syntax (it joins the repo identity and the
	// record scope syntax). The keys are sorted so the error names a
	// deterministic key.
	if cfg.RepoNames != nil {
		keys := make([]string, 0, len(cfg.RepoNames))
		for k := range cfg.RepoNames {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		expanded := make(map[string]string, len(cfg.RepoNames))
		for _, key := range keys {
			name := cfg.RepoNames[key]
			if !repos.NameRe.MatchString(name) {
				return cfg, fmt.Errorf("memorai: config.json: repo_names: %s: invalid name %q (must match %s)", key, name, repos.NameRe)
			}
			exp, err := expandHome(key)
			if err != nil {
				return cfg, fmt.Errorf("memorai: config.json: repo_names: %w", err)
			}
			expanded[exp] = name
		}
		cfg.RepoNames = expanded
	}
	for i := range cfg.History {
		if _, ok := history.ByName(cfg.History[i].Adapter); !ok {
			return cfg, fmt.Errorf("memorai: config.json: unknown history adapter %q", cfg.History[i].Adapter)
		}
		expanded, err := expandHome(cfg.History[i].Root)
		if err != nil {
			return cfg, fmt.Errorf("memorai: config.json: history: %w", err)
		}
		cfg.History[i].Path = expanded
	}
	// The fallback age is a duration: a negative value is a config
	// error, not a zero (0 already means "fallback off").
	if cfg.ReviewFallbackMinutes < 0 {
		return cfg, fmt.Errorf("memorai: config.json: review_fallback_minutes must not be negative (0 turns the fallback off)")
	}
	// The mining caps are limits: a negative value is a config
	// error, a zero keeps the built-in default (applied by the
	// miner, not here).
	if cfg.MiningMaxTurnChars < 0 {
		return cfg, fmt.Errorf("memorai: config.json: mining_max_turn_chars must not be negative (0 keeps the default)")
	}
	if cfg.MiningQueueMax < 0 {
		return cfg, fmt.Errorf("memorai: config.json: mining_queue_max must not be negative (0 keeps the default)")
	}
	// mining_markers: every kind is one the extractor matches, and
	// no phrase is empty. The kinds are sorted so the error names a
	// deterministic kind.
	if cfg.MiningMarkers != nil {
		kinds := make([]string, 0, len(cfg.MiningMarkers))
		for k := range cfg.MiningMarkers {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		for _, kind := range kinds {
			if !miningMarkerKinds[kind] {
				return cfg, fmt.Errorf("memorai: config.json: mining_markers: unknown marker kind %q (want rule, decision, correction or note)", kind)
			}
			for _, phrase := range cfg.MiningMarkers[kind] {
				if phrase == "" {
					return cfg, fmt.Errorf("memorai: config.json: mining_markers: kind %s carries an empty phrase", kind)
				}
			}
		}
	}
	for _, prefix := range cfg.MiningSkipPrefixes {
		if prefix == "" {
			return cfg, fmt.Errorf("memorai: config.json: mining_skip_prefixes carries an empty prefix")
		}
	}
	// guard_ignore_terms (phase 6, task 1): the list's strictness
	// matches private_terms — the strict decode above refuses a
	// non-string entry, and an empty entry is refused here: an empty
	// word would ignore nothing and only obscure the config.
	for _, term := range cfg.GuardIgnoreTerms {
		if term == "" {
			return cfg, fmt.Errorf("memorai: config.json: guard_ignore_terms carries an empty term")
		}
	}
	// pass2_agent_markers (phase 3, task 2): the matching is
	// case-insensitive, so an uppercase phrase would never match: an
	// empty or a non-lowercase phrase is a config error naming it.
	for _, m := range cfg.Pass2AgentMarkers {
		if m == "" {
			return cfg, fmt.Errorf("memorai: config.json: pass2_agent_markers carries an empty phrase")
		}
		if m != strings.ToLower(m) {
			return cfg, fmt.Errorf("memorai: config.json: pass2_agent_markers phrase %q must be lowercase (the matching is case-insensitive)", m)
		}
	}
	// pass2_min_decided (phase 3, task 5): a negative value is a
	// config error; zero keeps the built-in default (applied by
	// Pass2Quality).
	if cfg.Pass2MinDecided < 0 {
		return cfg, fmt.Errorf("memorai: config.json: pass2_min_decided must not be negative (0 keeps the default)")
	}
	// pass2_max_reject_rate (phase 3, task 5): zero keeps the
	// built-in default; a non-zero value must be in (0,1].
	if cfg.Pass2MaxRejectRate < 0 || cfg.Pass2MaxRejectRate > 1 {
		return cfg, fmt.Errorf("memorai: config.json: pass2_max_reject_rate must be in (0,1] (0 keeps the default)")
	}
	// The ledger day counts (phase 4, task 1): a negative value is a
	// config error naming the key; zero is a value (window off, no
	// cooldown) — the default 7 days is applied below, for an
	// absent key only (phase 4, review round 1, F2).
	if cfg.CleanWindowDays < 0 {
		return cfg, fmt.Errorf("memorai: config.json: clean_window_days must not be negative (0 turns the window off: an approval counts as clean at once)")
	}
	if cfg.CooldownDays < 0 {
		return cfg, fmt.Errorf("memorai: config.json: cooldown_days must not be negative (0 means no cooldown)")
	}
	// autonomy_floors (phase 4, task 1): each entry is field=value,
	// field one of the seven bucket fields, value non-empty; a
	// malformed entry (a field outside the seven, or no =value, or
	// an empty value) is a config error, so the floor list can
	// never be silently weakened — an empty value used to drop the
	// floor from the list while validating (phase 4, review round
	// 1, C8). The error names the entry by index and never echoes
	// its content: a value may carry anything.
	for i, f := range cfg.AutonomyFloors {
		eq := strings.IndexByte(f, '=')
		if eq <= 0 || !autonomyFloorFields[f[:eq]] || f[eq+1:] == "" {
			return cfg, fmt.Errorf("memorai: config.json: autonomy_floors[%d] must be field=value with the field one of the seven bucket fields and a non-empty value", i)
		}
	}
	// The model block (phase 3, task 1): validated and defaulted only
	// when enabled — a disabled (or absent) block is never an error,
	// so a config without the key loads exactly as before.
	nm, err := normalizeModel(cfg.Model)
	if err != nil {
		return cfg, err
	}
	cfg.Model = nm
	// probes: the syntax of the allowlist (phase 2, task 6) is
	// checked at config read, and every error names the fact.
	// Whether the exec exists is not checked here: a config from
	// another machine must still load (design §8) — verify and the
	// restore report say what is missing on this one.
	for i, p := range cfg.Probes {
		if p.Fact == "" {
			return cfg, fmt.Errorf("memorai: config.json: probes: entry %d has no fact", i)
		}
		if !filepath.IsAbs(p.Exec) {
			return cfg, fmt.Errorf("memorai: config.json: probes: %s: exec must be an absolute path", p.Fact)
		}
		if p.TimeoutSeconds < 1 || p.TimeoutSeconds > 30 {
			return cfg, fmt.Errorf("memorai: config.json: probes: %s: timeout_seconds must be between 1 and 30", p.Fact)
		}
		re, err := regexp.Compile(p.Pattern)
		if err != nil {
			return cfg, fmt.Errorf("memorai: config.json: probes: %s: pattern: %v", p.Fact, err)
		}
		// SubexpNames is indexed by capture group; entry 0 is the
		// whole match and is always "".
		hasV := false
		for _, name := range re.SubexpNames()[1:] {
			if name == "v" {
				hasV = true
			}
		}
		if !hasV {
			return cfg, fmt.Errorf("memorai: config.json: probes: %s: pattern has no group v", p.Fact)
		}
	}
	// instruction_files and memory_files: patterns under the
	// user's home, ~ allowed, * within one component (phase 2,
	// task 4). An empty pattern, a ~user/ style one, or one that
	// leaves the home is a config error naming the key — the
	// files are read under the ingest boundary's rules (design §8).
	userHome, herr := os.UserHomeDir()
	if herr != nil {
		return cfg, herr
	}
	userHome = filepath.Clean(userHome)
	for _, list := range []struct {
		name string
		pats []string
	}{
		{"instruction_files", cfg.InstructionFiles},
		{"memory_files", cfg.MemoryFiles},
	} {
		for _, p := range list.pats {
			if p == "" {
				return cfg, fmt.Errorf("memorai: config.json: %s carries an empty pattern", list.name)
			}
			if p == "~" || strings.HasPrefix(p, "~/") {
				continue
			}
			if strings.HasPrefix(p, "~") {
				return cfg, fmt.Errorf("memorai: config.json: %s: %q must start with ~ or ~/", list.name, p)
			}
			expanded := p
			if !filepath.IsAbs(expanded) {
				expanded = filepath.Join(userHome, expanded)
			}
			if cleaned := filepath.Clean(expanded); cleaned != userHome && !strings.HasPrefix(cleaned, userHome+string(filepath.Separator)) {
				return cfg, fmt.Errorf("memorai: config.json: %s: %q is not under the user's home", list.name, p)
			}
		}
	}
	return cfg, nil
}

// normalizeModel applies the model block's defaults and validates it
// (phase 3, task 1; agent and key_command, phase 5b). The exclusions
// — agent with base_url, key_env with key_command — and a key_command
// argument that looks like a credential are refused whether the block
// is enabled or not: the block carries one transport and one way to
// the key, and the key the command prints is not a key the config
// stores. Everything else is checked only when enabled, so an absent
// or off block keeps the config loading exactly as before. When
// enabled: a zero numeric field keeps its built-in default; an
// out-of-range one, a non-http(s) base_url, or a base_url whose host
// is not loopback without allow_remote, is a config error naming the
// key (design §8: a remote endpoint would receive private chat
// content, so it is an explicit opt-in, never a default). An agent
// block (agent set) skips the URL checks: the CLI is looked up on
// PATH at request time, and the model name is optional (the CLI's
// default is used).
func normalizeModel(m ModelConfig) (ModelConfig, error) {
	// The exclusions and the credential check run enabled or not.
	if m.Agent != "" && m.BaseURL != "" {
		return m, fmt.Errorf("memorai: config.json: model.agent and model.base_url cannot both be set")
	}
	if m.KeyEnv != "" && m.KeyCommand != nil && len(m.KeyCommand) > 0 {
		return m, fmt.Errorf("memorai: config.json: model.key_env and model.key_command cannot both be set")
	}
	for _, a := range m.KeyCommand {
		if secrets.Contains(a) {
			return m, fmt.Errorf("memorai: config.json: model.key_command must not hold a credential")
		}
	}
	if !m.Enabled {
		return m, nil
	}
	// Zero keeps the built-in default (the value is used at request
	// time); a non-zero out-of-range value is a config error.
	if m.TimeoutSeconds == 0 {
		m.TimeoutSeconds = 300
	}
	if m.WindowChars == 0 {
		m.WindowChars = 24000
	}
	if m.MaxWindows == 0 {
		m.MaxWindows = 12
	}
	if m.TimeoutSeconds < 10 || m.TimeoutSeconds > 1800 {
		return m, fmt.Errorf("memorai: config.json: model.timeout_seconds must be between 10 and 1800")
	}
	if m.WindowChars < 4000 || m.WindowChars > 200000 {
		return m, fmt.Errorf("memorai: config.json: model.window_chars must be between 4000 and 200000")
	}
	if m.MaxWindows < 1 || m.MaxWindows > 100 {
		return m, fmt.Errorf("memorai: config.json: model.max_windows must be between 1 and 100")
	}
	if m.Agent != "" {
		// The agent path: the verified CLIs only (each is added by
		// an addendum after a real-run lockdown check), and the
		// agent takes no key — its login is the subscription's.
		if m.Agent != "claude" && m.Agent != "codex" {
			return m, fmt.Errorf("memorai: config.json: model.agent must be claude or codex")
		}
		if m.KeyEnv != "" || (m.KeyCommand != nil && len(m.KeyCommand) > 0) {
			return m, fmt.Errorf("memorai: config.json: model.agent takes no key")
		}
		return m, nil
	}
	// The endpoint path: today's checks plus the key rules. An
	// explicit key_command must name a command: an empty list (or a
	// blank first argument) would resolve no key at request time.
	if m.KeyCommand != nil && (len(m.KeyCommand) == 0 || m.KeyCommand[0] == "") {
		return m, fmt.Errorf("memorai: config.json: model.key_command must name a command")
	}
	u, err := url.Parse(m.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return m, fmt.Errorf("memorai: config.json: model.base_url must be an http or https URL")
	}
	if !m.AllowRemote {
		host := u.Hostname()
		if host != "127.0.0.1" && host != "::1" && host != "localhost" {
			return m, fmt.Errorf("memorai: config.json: model.base_url host must be loopback (127.0.0.1, ::1, localhost) unless model.allow_remote is true")
		}
	}
	return m, nil
}

// Pass2Quality resolves the pass-2 batch-quality thresholds
// (phase 3, task 5, design §7): minDecided, the number of decided
// (approved or rejected) items a mine batch needs before its reject
// rate can flag it (default 10), and maxRejectRate, the reject rate
// above which a flagged batch holds its open items for the user and
// a new mine run (default 0.3). A zero config value keeps the
// default; the range checks run at config read.
func (c Config) Pass2Quality() (minDecided int, maxRejectRate float64) {
	minDecided, maxRejectRate = c.Pass2MinDecided, c.Pass2MaxRejectRate
	if minDecided <= 0 {
		minDecided = 10
	}
	if maxRejectRate <= 0 {
		maxRejectRate = 0.3
	}
	return minDecided, maxRejectRate
}

// expandHome applies the config's ~ expansion (docs/design.md §8) to
// p: a bare ~ or a leading ~/ becomes the user's home directory;
// anything else — including ~user/ — is left as is.
func expandHome(p string) (string, error) {
	if p == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
