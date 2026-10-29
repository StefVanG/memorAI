package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gitRevParse runs git in dir with the system config disabled, mirroring
// how the store itself invokes git.
func gitRevParse(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
}

func TestInitCreatesLayoutAndGitRepo(t *testing.T) {
	tmp := t.TempDir()
	if err := Init(tmp); err != nil {
		t.Fatalf("Init: %v", err)
	}
	for _, d := range []string{
		"facts",
		"entities/repos",
		"rules",
		"rules/roles",
		"pending",
		"ledger",
	} {
		fi, err := os.Stat(filepath.Join(tmp, d))
		if err != nil {
			t.Errorf("missing directory %q: %v", d, err)
			continue
		}
		if !fi.IsDir() {
			t.Errorf("%q exists but is not a directory", d)
		}
	}
	cfg, err := LoadConfig(tmp)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.GraduationThreshold != 10 {
		t.Errorf("GraduationThreshold = %d, want 10", cfg.GraduationThreshold)
	}
	if cfg.QuietMinutes != 10 {
		t.Errorf("QuietMinutes = %d, want 10", cfg.QuietMinutes)
	}
	gitRevParse(t, tmp)
}

func TestInitIsIdempotent(t *testing.T) {
	tmp := t.TempDir()
	if err := Init(tmp); err != nil {
		t.Fatalf("first Init: %v", err)
	}
	cfg, err := LoadConfig(tmp)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.QuietMinutes = 42
	if err := WriteJSON(filepath.Join(tmp, "config.json"), cfg); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if err := Init(tmp); err != nil {
		t.Fatalf("second Init: %v", err)
	}
	cfg2, err := LoadConfig(tmp)
	if err != nil {
		t.Fatalf("LoadConfig after second Init: %v", err)
	}
	if cfg2.QuietMinutes != 42 {
		t.Errorf("QuietMinutes = %d after second Init, want 42 (edited config must be preserved)", cfg2.QuietMinutes)
	}
	if len(cfg2.RepoRuleFiles) != 5 {
		t.Errorf("RepoRuleFiles = %v after second Init, want the 5 defaults", cfg2.RepoRuleFiles)
	}
}

// TestCommitOnlyTouchesGivenPaths: a Commit given paths stages and
// commits ONLY those paths. An unrelated file that is already in the
// index (a concurrent operation's work) must not be swept into the
// commit, and it must remain staged for its owner.
func TestCommitOnlyTouchesGivenPaths(t *testing.T) {
	tmp := t.TempDir()
	if err := Init(tmp); err != nil {
		t.Fatalf("Init: %v", err)
	}
	// Unrelated, already staged by something else.
	if err := os.WriteFile(filepath.Join(tmp, "unrelated.txt"), []byte("someone else's staged work\n"), 0o644); err != nil {
		t.Fatalf("write unrelated: %v", err)
	}
	if err := git(tmp, "add", "unrelated.txt"); err != nil {
		t.Fatalf("git add unrelated: %v", err)
	}
	// This operation's own file.
	if err := os.WriteFile(filepath.Join(tmp, "facts", "x.json"), []byte(`{"n":1}`+"\n"), 0o644); err != nil {
		t.Fatalf("write facts/x.json: %v", err)
	}
	if err := Commit(tmp, "scoped commit", "facts/x.json"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	out, err := exec.Command("git", "-C", tmp, "show", "--name-only", "--format=", "HEAD").Output()
	if err != nil {
		t.Fatalf("git show: %v: %s", err, strings.TrimSpace(string(out)))
	}
	files := strings.Fields(string(out))
	if len(files) != 1 || files[0] != "facts/x.json" {
		t.Errorf("commit contains %v, want exactly [facts/x.json]", files)
	}
	// The unrelated file is still staged, not committed.
	staged, err := exec.Command("git", "-C", tmp, "diff", "--cached", "--name-only", "--", "unrelated.txt").Output()
	if err != nil {
		t.Fatalf("git diff --cached: %v", err)
	}
	if strings.TrimSpace(string(staged)) != "unrelated.txt" {
		t.Errorf("unrelated.txt is no longer staged after the scoped commit (staged=%q)", staged)
	}
}

// TestCommitRemovesDeletedPaths: a Commit given a path of a tracked
// file that was deleted in the worktree commits the deletion — the
// pending-removal callers rely on it.
func TestCommitRemovesDeletedPaths(t *testing.T) {
	tmp := t.TempDir()
	if err := Init(tmp); err != nil {
		t.Fatalf("Init: %v", err)
	}
	p := filepath.Join(tmp, "pending", "abcdef123456.json")
	if err := os.WriteFile(p, []byte("queued change\n"), 0o644); err != nil {
		t.Fatalf("write pending: %v", err)
	}
	if err := Commit(tmp, "add pending", "pending/abcdef123456.json"); err != nil {
		t.Fatalf("first Commit: %v", err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatalf("remove pending: %v", err)
	}
	if err := Commit(tmp, "remove pending", "pending/abcdef123456.json"); err != nil {
		t.Fatalf("deletion Commit: %v", err)
	}
	out, err := exec.Command("git", "-C", tmp, "ls-tree", "--name-only", "HEAD", "--", "pending/abcdef123456.json").Output()
	if err != nil {
		t.Fatalf("git ls-tree: %v", err)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("HEAD still contains the deleted pending file:\n%s", out)
	}
}

func TestLockSerializes(t *testing.T) {
	tmp := t.TempDir()
	if err := Init(tmp); err != nil {
		t.Fatalf("Init: %v", err)
	}
	unlock, err := Lock(tmp)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}

	acquired := make(chan struct{})
	go func() {
		unlock2, err := Lock(tmp)
		if err != nil {
			t.Errorf("second Lock: %v", err)
			return
		}
		close(acquired)
		unlock2()
	}()

	select {
	case <-acquired:
		t.Fatal("second Lock returned while the first lock was still held")
	case <-time.After(200 * time.Millisecond):
		// expected: the second Lock is still blocked
	}

	unlock()

	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("second Lock did not return after unlock")
	}
}

func TestLockFileNeverCommitted(t *testing.T) {
	tmp := t.TempDir()
	if err := Init(tmp); err != nil {
		t.Fatalf("Init: %v", err)
	}
	unlock, err := Lock(tmp)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	unlock()
	if err := WriteJSON(filepath.Join(tmp, "facts", "x.json"), map[string]int{"n": 1}); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if err := Commit(tmp, "test"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	out, err := exec.Command("git", "-C", tmp, "ls-files").CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-files: %v: %s", err, strings.TrimSpace(string(out)))
	}
	listed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			listed[line] = true
		}
	}
	if !listed["facts/x.json"] {
		t.Errorf("facts/x.json not tracked; ls-files = %q", string(out))
	}
	if !listed[".gitignore"] {
		t.Errorf(".gitignore not tracked; ls-files = %q", string(out))
	}
	if listed[".lock"] {
		t.Errorf(".lock is tracked; ls-files = %q", string(out))
	}
}

func TestInitCompletesRepoWithoutCommits(t *testing.T) {
	tmp := t.TempDir()
	cmd := exec.Command("git", "-C", tmp, "init")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if err := Init(tmp); err != nil {
		t.Fatalf("Init: %v", err)
	}
	gitRevParse(t, tmp)
}

func TestWriteJSONAtomic(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "data.json")
	in := map[string]int{"a": 1, "b": 2}
	if err := WriteJSON(path, in); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var out map[string]int
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if out["a"] != 1 || out["b"] != 2 {
		t.Errorf("decoded %v, want map[a:1 b:2]", out)
	}
}
