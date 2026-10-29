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
)

// Config holds the user-tunable settings stored in config.json.
type Config struct {
	Roots               []string `json:"roots"`
	LiveConfigDirs      []string `json:"live_config_dirs"`
	QuietMinutes        int      `json:"quiet_minutes"`
	GraduationThreshold int      `json:"graduation_threshold"`
	GlobalRuleFiles     []string `json:"global_rule_files"`
	RepoRuleFiles       []string `json:"repo_rule_files"`
	PrivateTerms        []string `json:"private_terms"`
}

func defaultConfig() Config {
	return Config{
		QuietMinutes:        10,
		GraduationThreshold: 10,
		RepoRuleFiles: []string{
			"CLAUDE.md",
			".claude/CLAUDE.md",
			"AGENTS.md",
			"QWEN.md",
			".qwen/QWEN.md",
		},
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

// Commit stages the given paths (relative to home; all changes when none
// are given) and commits them in the home repo. When there is nothing to
// commit the call is a no-op, not an error.
func Commit(home, msg string, paths ...string) error {
	if len(paths) == 0 {
		if err := git(home, "add", "-A"); err != nil {
			return fmt.Errorf("memorai: %w", err)
		}
	} else {
		if err := git(home, append([]string{"add", "--"}, paths...)...); err != nil {
			return fmt.Errorf("memorai: %w", err)
		}
	}
	err := git(home,
		"-c", "user.name=memorAI",
		"-c", "user.email=memorai@local",
		"commit", "-m", msg,
	)
	if err != nil {
		if strings.Contains(err.Error(), "nothing to commit") {
			return nil
		}
		return fmt.Errorf("memorai: %w", err)
	}
	return nil
}

// git runs git in dir with the system git config disabled so the data
// home behaves the same on every machine. The error carries git's output.
func git(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
