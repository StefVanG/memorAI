package store

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runGit runs git in dir with the system config disabled. It is test
// setup only: the store itself must not run git to create or manage
// the data home (the phase-0 home holds no git repo).
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
}

// newPhase1Home creates a directory carrying the phase-1 layout: a
// .git directory and a facts/ with one fact file.
func newPhase1Home(t *testing.T, base string) string {
	t.Helper()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(filepath.Join(home, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(home, "facts"), 0o755); err != nil {
		t.Fatalf("mkdir facts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "facts", "x.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write facts/x.json: %v", err)
	}
	return home
}

func TestInitModes(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	fi, err := os.Stat(home)
	if err != nil {
		t.Fatalf("stat home: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("home perm = %o, want 0700", perm)
	}
	cfg, err := os.Stat(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatalf("stat config.json: %v", err)
	}
	if perm := cfg.Mode().Perm(); perm != 0o600 {
		t.Errorf("config.json perm = %o, want 0600", perm)
	}
	dbFile, err := os.Stat(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("stat memorai.db: %v", err)
	}
	if perm := dbFile.Mode().Perm(); perm != 0o600 {
		t.Errorf("memorai.db perm = %o, want 0600", perm)
	}
	if _, err := os.Stat(filepath.Join(home, ".git")); !os.IsNotExist(err) {
		t.Errorf(".git exists in the home (the data home is not a git repo): stat err = %v", err)
	}
}

// TestInitRefusesHomeInsideRepo (Review Focus 5): a home inside a git
// work tree is refused, and a refused init leaves the disk exactly as
// it was — nothing created.
func TestInitRefusesHomeInsideRepo(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit(t, repo, "init")
	home := filepath.Join(repo, "data")
	err := Init(home)
	if err == nil {
		t.Fatal("Init succeeded for a home inside a git work tree; want refusal")
	}
	if !strings.Contains(err.Error(), "is inside a git work tree") {
		t.Fatalf("error %q does not name the work tree refusal", err)
	}
	if _, statErr := os.Stat(home); !os.IsNotExist(statErr) {
		t.Fatalf("refused init left %s behind (stat err = %v); nothing may be created", home, statErr)
	}
}

// TestInitRefusesPhase1Home (Review Focus 3): a phase-1 data home —
// git-backed, with facts/ — is refused with an error that says what it
// is and what to do; no config or database is created in it.
func TestInitRefusesPhase1Home(t *testing.T) {
	home := newPhase1Home(t, t.TempDir())
	err := Init(home)
	if err == nil {
		t.Fatal("Init succeeded for a phase-1 home; want refusal")
	}
	if !strings.Contains(err.Error(), "is a phase-1 data home") {
		t.Fatalf("error %q does not name the phase-1 home", err)
	}
	for _, name := range []string{"config.json", "memorai.db"} {
		if _, statErr := os.Stat(filepath.Join(home, name)); !os.IsNotExist(statErr) {
			t.Errorf("refused init created %s in the phase-1 home", name)
		}
	}
}

func TestInitIsIdempotent(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := Init(home); err != nil {
		t.Fatalf("first Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"graduation_threshold\": 42\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	if err := Init(home); err != nil {
		t.Fatalf("second Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig after second Init: %v", err)
	}
	if cfg.GraduationThreshold != 42 {
		t.Errorf("GraduationThreshold = %d after second Init, want 42 (edited config must be preserved)", cfg.GraduationThreshold)
	}
}

// TestInitTightensExistingHome: an existing home directory and config
// are adopted, not replaced — the directory is chmodded to 0700, the
// config's broader mode to 0600, its content kept byte for byte.
func TestInitTightensExistingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	content := []byte("{\n  \"private_terms\": [\"synthetic-term\"]\n}\n")
	if err := os.WriteFile(filepath.Join(home, "config.json"), content, 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	fi, err := os.Stat(home)
	if err != nil {
		t.Fatalf("stat home: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("existing home perm = %o, want 0700 (tightened by init)", perm)
	}
	cfg, err := os.Stat(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatalf("stat config.json: %v", err)
	}
	if perm := cfg.Mode().Perm(); perm != 0o600 {
		t.Errorf("existing config.json perm = %o, want 0600 (tightened by init)", perm)
	}
	got, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("config.json content = %q, want it untouched: %q", got, content)
	}
	cfgLoaded, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfgLoaded.PrivateTerms) != 1 || cfgLoaded.PrivateTerms[0] != "synthetic-term" {
		t.Errorf("PrivateTerms = %v, want [synthetic-term]", cfgLoaded.PrivateTerms)
	}
}

func TestLoadConfigRejectsRemovedKey(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"quiet_minutes\": 10\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	_, err := LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted a removed key; want an error")
	}
	if !strings.Contains(err.Error(), `unknown key "quiet_minutes"`) {
		t.Fatalf("error %q does not name the removed key", err)
	}
}

// TestConfigGuardIgnoreTerms: guard_ignore_terms is a list of strings
// that is empty when absent, and an empty string entry or a
// non-string is refused at config read (the same strictness as
// private_terms).
func TestConfigGuardIgnoreTerms(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
	}
	// Absent: empty.
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.GuardIgnoreTerms) != 0 {
		t.Errorf("GuardIgnoreTerms = %v, want empty when the key is absent", cfg.GuardIgnoreTerms)
	}
	// A well-formed list loads.
	write(`{"guard_ignore_terms": ["home"]}`)
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.GuardIgnoreTerms) != 1 || cfg.GuardIgnoreTerms[0] != "home" {
		t.Errorf("GuardIgnoreTerms = %v, want [home]", cfg.GuardIgnoreTerms)
	}
	// An empty string entry or a non-string is refused at config read.
	for name, body := range map[string]string{
		"empty entry": `{"guard_ignore_terms": ["home", ""]}`,
		"non-string":  `{"guard_ignore_terms": ["home", 1]}`,
	} {
		write(body)
		_, err := LoadConfig(home)
		if err == nil {
			t.Errorf("%s: LoadConfig accepted the list", name)
			continue
		}
		if !strings.Contains(err.Error(), "guard_ignore_terms") {
			t.Errorf("%s: error %q does not name guard_ignore_terms", name, err)
		}
	}
}

// TestLedgerConfigKeys: the phase-4 ledger keys (clean_window_days,
// cooldown_days, autonomy_floors) carry their defaults (7, 7,
// ["kind=rule"]) when absent, accept a well-formed autonomy_floors
// entry ("scope=global"), and refuse a malformed one (a name that is
// not one of the seven bucket fields, or a bare field with no =value)
// with an error naming the key. A negative day count is refused too.
func TestLedgerConfigKeys(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (defaults): %v", err)
	}
	if cfg.CleanWindowDays != 7 {
		t.Errorf("CleanWindowDays = %d, want default 7", cfg.CleanWindowDays)
	}
	if cfg.CooldownDays != 7 {
		t.Errorf("CooldownDays = %d, want default 7", cfg.CooldownDays)
	}
	if len(cfg.AutonomyFloors) != 1 || cfg.AutonomyFloors[0] != "kind=rule" {
		t.Errorf("AutonomyFloors = %v, want default [kind=rule]", cfg.AutonomyFloors)
	}

	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
	}

	// A well-formed entry is accepted and read back.
	write("{\n  \"autonomy_floors\": [\"scope=global\"]\n}\n")
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (scope=global): %v", err)
	}
	if len(cfg.AutonomyFloors) != 1 || cfg.AutonomyFloors[0] != "scope=global" {
		t.Errorf("AutonomyFloors = %v, want [scope=global]", cfg.AutonomyFloors)
	}

	// A name that is not one of the seven bucket fields is refused.
	write("{\n  \"autonomy_floors\": [\"nofield=x\"]\n}\n")
	_, err = LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted an unknown floor field; want an error")
	}
	if !strings.Contains(err.Error(), "autonomy_floors") {
		t.Fatalf("error %q does not name the key", err)
	}

	// A bare field with no =value is refused.
	write("{\n  \"autonomy_floors\": [\"kind\"]\n}\n")
	_, err = LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted a floor entry without =value; want an error")
	}
	if !strings.Contains(err.Error(), "autonomy_floors") {
		t.Fatalf("error %q does not name the key", err)
	}

	// An empty value is refused (phase 4, review round 1, C8): the
	// entry is named by index only, and the error does not echo its
	// content — the content is config text the user can write, and
	// the error reaches MCP output.
	write("{\n  \"autonomy_floors\": [\"kind=\"]\n}\n")
	_, err = LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted an empty floor value; want an error")
	}
	if !strings.Contains(err.Error(), "autonomy_floors[0]") {
		t.Fatalf("error %q does not name the entry by index", err)
	}
	if strings.Contains(err.Error(), "kind=") {
		t.Fatalf("error %q echoes the entry's content", err)
	}

	// A negative day count is refused, naming the key.
	write("{\n  \"clean_window_days\": -1\n}\n")
	_, err = LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted a negative clean_window_days; want an error")
	}
	if !strings.Contains(err.Error(), "clean_window_days") {
		t.Fatalf("error %q does not name the key", err)
	}
}

// TestLoadConfigHistoryDefaults: init writes the default history
// roots into config.json, and a config without the key (written by an
// older init) gets the same defaults at read time. Each entry keeps
// the root as written (Root) plus its ~ expansion (Path), expanded
// against the user's home at read time.
func TestLoadConfigHistoryDefaults(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	want := []HistoryRoot{
		{Adapter: "claude-code", Root: "~/.claude/projects", Path: filepath.Join(userHome, ".claude", "projects")},
		{Adapter: "codex", Root: "~/.codex/sessions", Path: filepath.Join(userHome, ".codex", "sessions")},
		{Adapter: "codex", Root: "~/.codex/archived_sessions", Path: filepath.Join(userHome, ".codex", "archived_sessions")},
		{Adapter: "qwen-code", Root: "~/.qwen/projects", Path: filepath.Join(userHome, ".qwen", "projects")},
	}
	check := func(cfg Config) {
		if len(cfg.History) != len(want) {
			t.Fatalf("History = %v, want %v", cfg.History, want)
		}
		for i := range want {
			if cfg.History[i] != want[i] {
				t.Errorf("History[%d] = %+v, want %+v", i, cfg.History[i], want[i])
			}
		}
	}

	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (init defaults): %v", err)
	}
	check(cfg)

	// A config written by an older init carries no history key: the
	// defaults apply when it is loaded.
	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, "config.json"),
		[]byte("{\n  \"graduation_threshold\": 5\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfgOld, err := LoadConfig(old)
	if err != nil {
		t.Fatalf("LoadConfig (no history key): %v", err)
	}
	check(cfgOld)
}

// TestLoadConfigRejectsUnknownAdapter: an adapter name the history
// key does not know is a config error naming it.
func TestLoadConfigRejectsUnknownAdapter(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"history\": [\n    {\"adapter\": \"nope\", \"root\": \"~/x\"}\n  ]\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	_, err := LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted an unknown history adapter; want an error")
	}
	if !strings.Contains(err.Error(), `unknown history adapter "nope"`) {
		t.Fatalf("error %q does not name the unknown adapter", err)
	}
}

// TestLoadConfigExpandsTilde (design §8): ~ in a config path is
// expanded at read time against the user's home directory, so the
// stored config keeps ~ and stays portable. A leading ~/ and a bare ~
// expand; ~user/ is left as is.
func TestLoadConfigExpandsTilde(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"roots\": [\"~/code\", \"~\", \"~user/code\"]\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	want := []string{filepath.Join(userHome, "code"), userHome, "~user/code"}
	if len(cfg.Roots) != len(want) {
		t.Fatalf("Roots = %v, want %v", cfg.Roots, want)
	}
	for i := range want {
		if cfg.Roots[i] != want[i] {
			t.Errorf("Roots[%d] = %q, want %q", i, cfg.Roots[i], want[i])
		}
	}
}

// TestLoadConfigSkip: skip is a list of folders repos scan must not
// enter (a folder and everything below it), default empty, ~-expanded
// like roots, and accepted by the strict key list.
func TestLoadConfigSkip(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Skip) != 0 {
		t.Errorf("Skip = %v, want empty by default", cfg.Skip)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"skip\": [\"~/junk\", \"/abs/scratch\"]\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (skip): %v", err)
	}
	want := []string{filepath.Join(userHome, "junk"), "/abs/scratch"}
	if len(cfg.Skip) != len(want) {
		t.Fatalf("Skip = %v, want %v", cfg.Skip, want)
	}
	for i := range want {
		if cfg.Skip[i] != want[i] {
			t.Errorf("Skip[%d] = %q, want %q", i, cfg.Skip[i], want[i])
		}
	}
}

// TestLoadConfigRepoNames: repo_names maps a repo folder (~/ expanded
// like roots) to a name that joins the repo's identity, so two
// projects sharing a root commit keep separate memory. The default is
// empty, the key is in the strict key list, and an invalid name is a
// config error naming the key and the name.
func TestLoadConfigRepoNames(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.RepoNames) != 0 {
		t.Errorf("RepoNames = %v, want empty by default", cfg.RepoNames)
	}

	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"repo_names\": {\"~/Sites/site-a\": \"site-a\"}\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (repo_names): %v", err)
	}
	wantKey := filepath.Join(userHome, "Sites", "site-a")
	if cfg.RepoNames[wantKey] != "site-a" {
		t.Errorf("RepoNames = %v, want %q -> site-a (~/ expanded like roots)", cfg.RepoNames, wantKey)
	}
	if len(cfg.RepoNames) != 1 {
		t.Errorf("RepoNames has %d entries, want 1: %v", len(cfg.RepoNames), cfg.RepoNames)
	}

	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"repo_names\": {\"~/Sites/site-a\": \"Bad!\"}\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	_, err = LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted an invalid repo name; want a config error")
	}
	for _, part := range []string{"repo_names", "~/Sites/site-a", "Bad!"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not name %s", err.Error(), part)
		}
	}
}

// TestLoadConfigReviewerAgentDefault: reviewer_agent is absent from
// the default config (empty: only the user approves global items),
// and a config that carries it is read back unchanged.
func TestLoadConfigReviewerAgentDefault(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ReviewerAgent != "" {
		t.Errorf("ReviewerAgent = %q, want empty by default", cfg.ReviewerAgent)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"reviewer_agent\": \"reviewer\"\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (reviewer_agent): %v", err)
	}
	if cfg.ReviewerAgent != "reviewer" {
		t.Errorf("ReviewerAgent = %q, want \"reviewer\"", cfg.ReviewerAgent)
	}
}

// TestLoadConfigReviewFallbackMinutesDefault: review_fallback_minutes
// is 15 by default (an item open at least that long may be decided by
// the configured reviewer agent, design §6), 0 turns the fallback off,
// a config that carries it is read back unchanged, and a negative
// value is a config error naming the key.
func TestLoadConfigReviewFallbackMinutesDefault(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ReviewFallbackMinutes != 15 {
		t.Errorf("ReviewFallbackMinutes = %d, want 15 by default", cfg.ReviewFallbackMinutes)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"review_fallback_minutes\": 30\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (review_fallback_minutes): %v", err)
	}
	if cfg.ReviewFallbackMinutes != 30 {
		t.Errorf("ReviewFallbackMinutes = %d, want 30", cfg.ReviewFallbackMinutes)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"review_fallback_minutes\": -1\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	_, err = LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted a negative review_fallback_minutes; want a config error")
	}
	if !strings.Contains(err.Error(), "review_fallback_minutes") {
		t.Fatalf("error %q does not name the key", err)
	}
}

// TestLoadConfigReviewMaxAgeDaysDefault: review_max_age_days is 7 by
// default (an open review item older than that moves to the
// summary's "Needs your eye" list, design §6), and a config that
// carries it is read back unchanged.
func TestLoadConfigReviewMaxAgeDaysDefault(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ReviewMaxAgeDays != 7 {
		t.Errorf("ReviewMaxAgeDays = %d, want 7 by default", cfg.ReviewMaxAgeDays)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"review_max_age_days\": 14\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (review_max_age_days): %v", err)
	}
	if cfg.ReviewMaxAgeDays != 14 {
		t.Errorf("ReviewMaxAgeDays = %d, want 14", cfg.ReviewMaxAgeDays)
	}
}

// TestLoadConfigFileSourcesDoNotAliasDefaults (Codex review E.12):
// the strict decode runs over defaultConfig's value, and a shorter
// JSON list reuses the slice's backing array in place — without a
// copy, one load clobbers the package var the next defaultConfig
// reads.
func TestLoadConfigFileSourcesDoNotAliasDefaults(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"instruction_files\": [\"~/one.md\"],\n  \"memory_files\": [\"~/two.md\"]\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.InstructionFiles) != 1 || cfg.InstructionFiles[0] != "~/one.md" {
		t.Errorf("InstructionFiles = %v, want the single ~/one.md entry", cfg.InstructionFiles)
	}
	if len(cfg.MemoryFiles) != 1 || cfg.MemoryFiles[0] != "~/two.md" {
		t.Errorf("MemoryFiles = %v, want the single ~/two.md entry", cfg.MemoryFiles)
	}
	// The package vars must survive the load untouched: the next
	// defaultConfig() reads them, and a shorter decode that reused
	// their backing array clobbered entry 0 in place.
	if len(DefaultInstructionFiles) != 3 || DefaultInstructionFiles[0] != "~/.claude/CLAUDE.md" {
		t.Errorf("DefaultInstructionFiles = %v after the load, want the untouched 3-entry default", DefaultInstructionFiles)
	}
	if len(DefaultMemoryFiles) != 6 || DefaultMemoryFiles[0] != "~/.claude/projects/*/memory/*.md" {
		t.Errorf("DefaultMemoryFiles = %v after the load, want the untouched 6-entry default", DefaultMemoryFiles)
	}
}

// TestModelConfigAgentRules (phase 5b, task 1): agent names the CLI
// that carries the windows (the verified ones: claude, codex) and the
// key rules — agent with base_url, and key_env with key_command, are
// refused even when the block is disabled; a disabled block is
// otherwise never an error; a key_command argument that looks like a
// credential is refused at read, enabled or not.
func TestModelConfigAgentRules(t *testing.T) {
	home := t.TempDir()
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
	}

	// Accepted: the two verified agents; the model name is optional
	// for an agent block, and the numeric defaults still apply.
	for name, body := range map[string]string{
		"claude":        `{"model":{"enabled":true,"agent":"claude"}}`,
		"codex + model": `{"model":{"enabled":true,"agent":"codex","model":"x"}}`,
	} {
		write(body)
		cfg, err := LoadConfig(home)
		if err != nil {
			t.Errorf("%s: LoadConfig: %v, want it to load", name, err)
			continue
		}
		if !cfg.Model.Enabled || cfg.Model.BaseURL != "" {
			t.Errorf("%s: Model = %+v, want the enabled agent block as written", name, cfg.Model)
		}
		if cfg.Model.TimeoutSeconds != 300 || cfg.Model.WindowChars != 24000 || cfg.Model.MaxWindows != 12 {
			t.Errorf("%s: defaults = %d/%d/%d, want 300/24000/12", name,
				cfg.Model.TimeoutSeconds, cfg.Model.WindowChars, cfg.Model.MaxWindows)
		}
	}

	// Refused, each error naming the rule it breaks.
	for _, tc := range []struct{ name, body, want string }{
		{"agent not claude or codex",
			`{"model":{"enabled":true,"agent":"gemini"}}`,
			"model.agent must be claude or codex"},
		{"agent and base_url",
			`{"model":{"enabled":true,"agent":"claude","base_url":"http://127.0.0.1:8080/v1"}}`,
			"model.agent and model.base_url cannot both be set"},
		{"agent and key_env",
			`{"model":{"enabled":true,"agent":"claude","key_env":"MY_KEY"}}`,
			"model.agent takes no key"},
		{"agent and key_command",
			`{"model":{"enabled":true,"agent":"claude","key_command":["security"]}}`,
			"model.agent takes no key"},
		{"key_env and key_command",
			`{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m","key_env":"MY_KEY","key_command":["security"]}}`,
			"model.key_env and model.key_command cannot both be set"},
		{"key_command is an empty list",
			`{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m","key_command":[]}}`,
			"model.key_command must name a command"},
		{"key_command names no command",
			`{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m","key_command":[""]}}`,
			"model.key_command must name a command"},
	} {
		write(tc.body)
		_, err := LoadConfig(home)
		if err == nil {
			t.Errorf("%s: LoadConfig accepted the block", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not name the rule %q", tc.name, err.Error(), tc.want)
		}
	}

	// A key_command argument that looks like a credential is refused
	// at read, enabled or not: the key the command prints is not a
	// key the config stores.
	cred := "sk-" + "synthetic1234567890abcdef"
	for name, body := range map[string]string{
		"enabled key_command credential":  `{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m","key_command":["security","-w","` + cred + `"]}}`,
		"disabled key_command credential": `{"model":{"enabled":false,"key_command":["` + cred + `"]}}`,
	} {
		write(body)
		_, err := LoadConfig(home)
		if err == nil {
			t.Errorf("%s: LoadConfig accepted a key_command holding a credential", name)
			continue
		}
		if !strings.Contains(err.Error(), "model.key_command must not hold a credential") {
			t.Errorf("%s: error %q does not name the credential rule", name, err.Error())
		}
	}

	// A disabled block is checked only for the two exclusions, which
	// are refused even when disabled; the rest is never an error.
	for _, tc := range []struct{ name, body, want string }{
		{"disabled: agent and base_url",
			`{"model":{"enabled":false,"agent":"claude","base_url":"http://127.0.0.1:8080/v1"}}`,
			"model.agent and model.base_url cannot both be set"},
		{"disabled: key_env and key_command",
			`{"model":{"enabled":false,"key_env":"MY_KEY","key_command":["security"]}}`,
			"model.key_env and model.key_command cannot both be set"},
	} {
		write(tc.body)
		_, err := LoadConfig(home)
		if err == nil {
			t.Errorf("%s: LoadConfig accepted the block", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not name the rule %q", tc.name, err.Error(), tc.want)
		}
	}
	for name, body := range map[string]string{
		"disabled: unknown agent":     `{"model":{"enabled":false,"agent":"gemini"}}`,
		"disabled: agent and key_env": `{"model":{"enabled":false,"agent":"claude","key_env":"MY_KEY"}}`,
		"disabled: key_command empty": `{"model":{"enabled":false,"key_command":[]}}`,
		"disabled: bogus values":      `{"model":{"enabled":false,"base_url":"nope","timeout_seconds":5}}`,
	} {
		write(body)
		if _, err := LoadConfig(home); err != nil {
			t.Errorf("%s: LoadConfig: %v, want it to load", name, err)
		}
	}
}

// TestSetupModelKeepsOtherKeys pins what `setup model` may touch:
// the transport fields of the model block. Every other config key
// (here roots, repo_names, private_terms) and the block's tuning
// fields (timeout_seconds, max_windows) survive the replace, the
// old transport is gone, and the backup file holds the old bytes.
func TestSetupModelKeepsOtherKeys(t *testing.T) {
	home := t.TempDir()
	old := []byte(`{
  "roots": ["~/code"],
  "repo_names": {"~/Sites": "sites"},
  "private_terms": ["acme"],
  "model": {
    "enabled": true,
    "base_url": "http://127.0.0.1:9999/v1",
    "model": "old-model",
    "key_env": "OLD_KEY",
    "timeout_seconds": 600,
    "max_windows": 20
  }
}
`)
	if err := os.WriteFile(filepath.Join(home, "config.json"), old, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	bak, err := SetModelTransport(home, ModelConfig{Enabled: true, Agent: "claude"}, time.Now())
	if err != nil {
		t.Fatalf("SetModelTransport: %v", err)
	}

	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig after the replace: %v", err)
	}
	// The other keys, unchanged.
	userHome, _ := os.UserHomeDir()
	wantRoots := []string{filepath.Join(userHome, "code")}
	if len(cfg.Roots) != 1 || cfg.Roots[0] != wantRoots[0] {
		t.Errorf("Roots = %v, want %v (unchanged)", cfg.Roots, wantRoots)
	}
	wantName := filepath.Join(userHome, "Sites")
	if len(cfg.RepoNames) != 1 || cfg.RepoNames[wantName] != "sites" {
		t.Errorf("RepoNames = %v, want %s -> sites (unchanged)", cfg.RepoNames, wantName)
	}
	if len(cfg.PrivateTerms) != 1 || cfg.PrivateTerms[0] != "acme" {
		t.Errorf("PrivateTerms = %v, want [acme] (unchanged)", cfg.PrivateTerms)
	}
	// The transport fields: the new agent written, the old endpoint
	// gone.
	if !cfg.Model.Enabled || cfg.Model.Agent != "claude" {
		t.Errorf("Model = %+v, want the enabled claude agent block", cfg.Model)
	}
	if cfg.Model.BaseURL != "" || cfg.Model.Model != "" || cfg.Model.KeyEnv != "" {
		t.Errorf("Model = %+v, want the old endpoint transport removed", cfg.Model)
	}
	// The block's tuning fields, kept.
	if cfg.Model.TimeoutSeconds != 600 {
		t.Errorf("TimeoutSeconds = %d, want 600 (the tuning survived)", cfg.Model.TimeoutSeconds)
	}
	if cfg.Model.MaxWindows != 20 {
		t.Errorf("MaxWindows = %d, want 20 (the tuning survived)", cfg.Model.MaxWindows)
	}
	if cfg.Model.WindowChars != 24000 {
		t.Errorf("WindowChars = %d, want the 24000 default", cfg.Model.WindowChars)
	}
	// The backup holds the old bytes, key by key.
	b, err := os.ReadFile(bak)
	if err != nil {
		t.Fatalf("read the backup %s: %v", bak, err)
	}
	if !bytes.Equal(b, old) {
		t.Errorf("the backup differs from the old config:\n--- backup ---\n%s\n--- old ---\n%s", b, old)
	}
}

// TestSetupModelRejectsInvalid pins the order of operations: the
// proposed bytes are validated with the same strict parser LoadConfig
// uses before anything is written, so an invalid transport is an
// error and the home is untouched — no new bytes, no new mtime, no
// backup.
func TestSetupModelRejectsInvalid(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.json")
	old := []byte(`{"model":{"enabled":true,"base_url":"http://127.0.0.1:9999/v1","model":"m"}}
`)
	if err := os.WriteFile(cfgPath, old, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	fiBefore, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat config.json: %v", err)
	}

	_, err = SetModelTransport(home, ModelConfig{Enabled: true, Agent: "gemini"}, time.Now())
	if err == nil {
		t.Fatal("SetModelTransport accepted agent gemini")
	}
	if !strings.Contains(err.Error(), "model.agent must be claude or codex") {
		t.Errorf("error %q does not name the rule", err)
	}

	b, rerr := os.ReadFile(cfgPath)
	if rerr != nil {
		t.Fatalf("read config.json: %v", rerr)
	}
	if !bytes.Equal(b, old) {
		t.Errorf("config.json changed:\n%s", b)
	}
	fiAfter, serr := os.Stat(cfgPath)
	if serr != nil {
		t.Fatalf("stat config.json: %v", serr)
	}
	if !fiBefore.ModTime().Equal(fiAfter.ModTime()) {
		t.Errorf("config.json mtime changed (%s -> %s)", fiBefore.ModTime(), fiAfter.ModTime())
	}
	entries, derr := os.ReadDir(home)
	if derr != nil {
		t.Fatalf("read the home: %v", derr)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "config.json.bak-") {
			t.Errorf("a backup was created: %s", e.Name())
		}
	}
}

// TestSetModelTransportNullModelBlock (Codex review round 1): a
// config whose model key is null (or another non-object) does not
// panic the write: the block starts empty and the transport is
// written over it.
func TestSetModelTransportNullModelBlock(t *testing.T) {
	for name, body := range map[string]string{
		"null":   `{"model":null}`,
		"string": `{"model":"old"}`,
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
				t.Fatalf("write config.json: %v", err)
			}
			bak, err := SetModelTransport(home, ModelConfig{Enabled: true, Agent: "claude"}, time.Now())
			if err != nil {
				t.Fatalf("SetModelTransport: %v", err)
			}
			cfg, err := LoadConfig(home)
			if err != nil {
				t.Fatalf("LoadConfig after the replace: %v", err)
			}
			if !cfg.Model.Enabled || cfg.Model.Agent != "claude" {
				t.Errorf("Model = %+v, want the enabled claude block", cfg.Model)
			}
			if _, err := os.Stat(bak); err != nil {
				t.Errorf("the backup is missing: %v", err)
			}
		})
	}
}

// TestSetModelTransportBackupExclusive (Codex review round 1): the
// config backup is created exclusively — two writes in the same
// second keep both old states (distinct backup names, the first
// holds the original bytes), and a pre-placed symlink at the name
// is refused, never written through.
func TestSetModelTransportBackupExclusive(t *testing.T) {
	t.Run("two writes, one second", func(t *testing.T) {
		home := t.TempDir()
		first := []byte(`{"model":{"enabled":false}}`)
		if err := os.WriteFile(filepath.Join(home, "config.json"), first, 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
		bak1, err := SetModelTransport(home, ModelConfig{Enabled: true, Agent: "claude"}, now)
		if err != nil {
			t.Fatalf("first SetModelTransport: %v", err)
		}
		bak2, err := SetModelTransport(home, ModelConfig{Enabled: true, BaseURL: "http://127.0.0.1:8000/v1", Model: "m"}, now)
		if err != nil {
			t.Fatalf("second SetModelTransport: %v", err)
		}
		if bak1 == bak2 {
			t.Fatalf("both backups are %s, want distinct names", bak1)
		}
		b, err := os.ReadFile(bak1)
		if err != nil {
			t.Fatalf("read the first backup: %v", err)
		}
		if !bytes.Equal(b, first) {
			t.Errorf("the first backup = %s, want the original bytes", b)
		}
		cfg, err := LoadConfig(home)
		if err != nil {
			t.Fatalf("LoadConfig after the replace: %v", err)
		}
		if cfg.Model.Agent != "" || cfg.Model.BaseURL != "http://127.0.0.1:8000/v1" {
			t.Errorf("Model = %+v, want the second write", cfg.Model)
		}
	})

	t.Run("symlink at the name is not followed", func(t *testing.T) {
		home := t.TempDir()
		target := filepath.Join(t.TempDir(), "target.txt")
		if err := os.WriteFile(target, []byte("target bytes"), 0o600); err != nil {
			t.Fatalf("write the target: %v", err)
		}
		now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
		name := "config.json.bak-" + now.Format("20060102-150405")
		if err := os.Symlink(target, filepath.Join(home, name)); err != nil {
			t.Fatalf("symlink the backup name: %v", err)
		}
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"model":{"enabled":false}}`), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		bak, err := SetModelTransport(home, ModelConfig{Enabled: true, Agent: "claude"}, now)
		if err != nil {
			t.Fatalf("SetModelTransport: %v", err)
		}
		if filepath.Base(bak) == name {
			t.Fatalf("the backup took the symlink's name %s", name)
		}
		fi, err := os.Lstat(filepath.Join(home, name))
		if err != nil {
			t.Fatalf("the symlink is gone: %v", err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the name %s is no longer a symlink (mode %v)", name, fi.Mode())
		}
		b, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read the target: %v", err)
		}
		if string(b) != "target bytes" {
			t.Errorf("the symlink target changed: %s", b)
		}
	})
}

// TestHomeRelativeToCWD (Codex review round 1): a relative
// MEMORAI_HOME is resolved against the working directory: Home()
// is absolute and names the same folder no matter where the command
// runs from.
func TestHomeRelativeToCWD(t *testing.T) {
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "rel")
	if err := os.MkdirAll(rel, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Chdir(tmp)
	t.Setenv("MEMORAI_HOME", "rel")
	got := Home()
	if !filepath.IsAbs(got) {
		t.Fatalf("Home() = %q, want an absolute path", got)
	}
	gotRes, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatalf("resolve Home(): %v", err)
	}
	tmpRes, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("resolve the temp dir: %v", err)
	}
	if gotRes != filepath.Join(tmpRes, "rel") {
		t.Errorf("Home() resolves to %s, want %s", gotRes, filepath.Join(tmpRes, "rel"))
	}
}
