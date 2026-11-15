// Package store implements the memorAI data home: its directory layout,
// config, locking and atomic writes. Every command that writes to the
// data home must hold Lock for the duration of its writes.
package store

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/StefVanG/memorai/internal/db"
)

// Config holds the user-tunable settings stored in config.json.
type Config struct {
	Roots               []string `json:"roots"`
	LiveConfigDirs      []string `json:"live_config_dirs"`
	GraduationThreshold int      `json:"graduation_threshold"`
	PrivateTerms        []string `json:"private_terms"`
}

func defaultConfig() Config {
	return Config{
		GraduationThreshold: 10,
	}
}

// Home returns the data home directory: $MEMORAI_HOME when set,
// otherwise ~/.memorai.
func Home() string {
	if h := os.Getenv("MEMORAI_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.Getenv("HOME")
	}
	return filepath.Join(home, ".memorai")
}

// homeDirs are the directories Init creates, relative to the home.
var homeDirs = []string{
	"facts",
	"entities/repos",
	"rules",
	"rules/roles",
	"pending",
	"ledger",
}

// Init creates the data home layout, a default config.json, a .gitignore
// keeping the lock, temp files and the session-start timestamp out of
// git, and the home git repo with its first commit. It is idempotent: an
// existing home keeps its config.json, .gitignore, contents and history.
// A half-initialized home (a .git directory with no commits) gets its
// first commit here too.
func Init(home string) error {
	for _, d := range homeDirs {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			return fmt.Errorf("memorai: mkdir %s: %w", d, err)
		}
	}
	cfgPath := filepath.Join(home, "config.json")
	if _, err := os.Stat(cfgPath); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("memorai: stat config.json: %w", err)
		}
		if err := WriteJSON(cfgPath, defaultConfig()); err != nil {
			return fmt.Errorf("memorai: write config.json: %w", err)
		}
	}
	// The store: every fact, copy, repo record and audit event lives
	// in this one file (design §3). Opening it creates it with mode
	// 0600 when missing and runs any pending migrations.
	if _, err := db.Open(filepath.Join(home, "memorai.db")); err != nil {
		return fmt.Errorf("memorai: open memorai.db: %w", err)
	}
	gitignorePath := filepath.Join(home, ".gitignore")
	createdGitignore := false
	if _, err := os.Stat(gitignorePath); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("memorai: stat .gitignore: %w", err)
		}
		if err := os.WriteFile(gitignorePath, []byte(".lock\n*.tmp\nledger/last-session-start\n"), 0o644); err != nil {
			return fmt.Errorf("memorai: write .gitignore: %w", err)
		}
		createdGitignore = true
	}
	if _, err := os.Stat(filepath.Join(home, ".git")); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("memorai: stat .git: %w", err)
		}
		if err := git(home, "init"); err != nil {
			return fmt.Errorf("memorai: git init: %w", err)
		}
		return Commit(home, "chore: initialize memorAI home")
	}
	if !hasCommits(home) {
		return Commit(home, "chore: initialize memorAI home")
	}
	if createdGitignore {
		return Commit(home, "chore: ignore lock and temp files", ".gitignore")
	}
	return nil
}

// hasCommits reports whether the git repo in dir has at least one commit.
func hasCommits(dir string) bool {
	return git(dir, "rev-parse", "HEAD") == nil
}

// LoadConfig reads config.json from the data home. Fields absent from the
// file keep their defaults.
func LoadConfig(home string) (Config, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		return cfg, fmt.Errorf("memorai: read config.json: %w", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("memorai: parse config.json: %w", err)
	}
	return cfg, nil
}

// Lock takes an exclusive advisory lock (flock) on <home>/.lock and
// returns a function that releases it. It blocks until the lock is free.
func Lock(home string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(home, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("memorai: open .lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("memorai: flock: %w", err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// WriteJSON writes v as indented JSON to path atomically: it writes a
// temp file in the same directory and renames it into place, so readers
// never observe a half-written file and no *.tmp file remains on success.
func WriteJSON(path string, v any) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("memorai: create temp file: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op once the rename succeeded
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		tmp.Close()
		return fmt.Errorf("memorai: encode JSON: %w", err)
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

// Commit stages the given paths (relative to home) and commits them
// in the home repo. When no paths are given, all changes are staged
// and committed. With paths, ONLY those paths are staged and
// committed: git add -A -- <paths> stages their changes (add -A, not
// bare add, so a deleted file stages as a removal) and the commit is
// limited to the same pathspec, so an unrelated file that is already
// in the index (a concurrent operation's work) cannot be swept in and
// stays staged for its owner. Paths that exist neither in the
// worktree nor in the index are dropped; when nothing remains, or
// nothing is staged, the call is a no-op, not an error.
func Commit(home, msg string, paths ...string) error {
	if len(paths) == 0 {
		if err := git(home, "add", "-A"); err != nil {
			return fmt.Errorf("memorai: %w", err)
		}
		return commitMsg(home, msg)
	}
	rel, err := homePaths(home, paths)
	if err != nil {
		return err
	}
	var live []string
	for _, p := range rel {
		if pathLive(home, p) {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return nil
	}
	if err := git(home, append([]string{"add", "-A", "--"}, live...)...); err != nil {
		if strings.Contains(err.Error(), "did not match any files") {
			return nil
		}
		return fmt.Errorf("memorai: %w", err)
	}
	return commitMsg(home, msg, append([]string{"--"}, live...)...)
}

// homePaths resolves every path (relative to home, or absolute under
// it) to a home-relative slash path. A path outside the home is an
// error: a commit must never stage or limit itself to a file outside
// the data home.
func homePaths(home string, paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(home, p)
		}
		rel, err := filepath.Rel(home, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return nil, fmt.Errorf("memorai: commit path %q is outside the data home", p)
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out, nil
}

// commitMsg runs the home commit with the memorAI identity, extending
// the args (e.g. a "--" pathspec limit). A commit with nothing staged
// is a no-op, not an error.
func commitMsg(home, msg string, extra ...string) error {
	args := append([]string{"-c", "user.name=memorAI", "-c", "user.email=memorai@local", "commit", "-m", msg}, extra...)
	if err := git(home, args...); err != nil {
		if strings.Contains(err.Error(), "nothing to commit") {
			return nil
		}
		return fmt.Errorf("memorai: %w", err)
	}
	return nil
}

// pathLive reports whether p (relative to home) refers to a place this
// commit can own: a file present in the worktree, or a tracked file
// that has been deleted in the worktree (still in the index).
func pathLive(home, p string) bool {
	if _, err := os.Stat(filepath.Join(home, p)); err == nil {
		return true
	}
	return git(home, "ls-files", "--error-unmatch", p) == nil
}

// git runs git in dir with the system git config disabled so the data
// home behaves the same on every machine. Pathspecs are literal: a
// hand-edited path with glob characters must match itself, never a
// set of files. The error carries git's output.
func git(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir, "--literal-pathspecs"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
