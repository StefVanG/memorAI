package gitx

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setTestIdentity pins the git identity and disables commit signing for
// the whole test, all through the environment, so the tests never
// depend on the machine's git config. The production code must not set
// or pass any identity of its own.
func setTestIdentity(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
}

// gitOutput runs a git command in dir and returns its trimmed output.
// The identity comes from the environment (setTestIdentity).
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// git runs a git command in dir and returns its trimmed output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitOutput(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

// gitFail runs a git command and reports its failure, for commands
// that are expected to fail (conflicting merges and rebases).
func gitFail(t *testing.T, dir string, args ...string) error {
	t.Helper()
	_, err := gitOutput(dir, args...)
	return err
}

// newRepo creates a git repo at dir with the initial branch "main",
// containing the given files and a single initial commit.
func newRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	git(t, dir, "init", "-b", "main")
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-m", "initial")
}

// mustWrite writes content to path or fails the test.
func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// touchAgo sets the mtime of path to now-d.
func touchAgo(t *testing.T, path string, d time.Duration, now time.Time) {
	t.Helper()
	ts := now.Add(-d)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

func TestCanWriteCleanOldFile(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"README.md": "hello\n"})
	now := time.Now()
	touchAgo(t, filepath.Join(repo, "README.md"), time.Hour, now)

	ok, reason := CanWrite(repo, "README.md", 10*time.Minute, now)
	if !ok {
		t.Fatalf("CanWrite = false, %q; want ok for a clean file untouched for an hour", reason)
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty when ok", reason)
	}
}

func TestCanWriteRefusals(t *testing.T) {
	now := time.Now()
	quiet := 10 * time.Minute

	t.Run("dirty file", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		mustWrite(t, filepath.Join(repo, "README.md"), "changed\n")
		// Age the mtime so only the dirty check can fire.
		touchAgo(t, filepath.Join(repo, "README.md"), time.Hour, now)
		ok, reason := CanWrite(repo, "README.md", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal for a dirty file", ok, reason)
		}
	})

	t.Run("recently touched", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		touchAgo(t, filepath.Join(repo, "README.md"), time.Minute, now)
		ok, reason := CanWrite(repo, "README.md", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal for a file touched 1m ago with a 10m quiet window", ok, reason)
		}
	})

	t.Run("detached HEAD", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		git(t, repo, "checkout", "--detach")
		touchAgo(t, filepath.Join(repo, "README.md"), time.Hour, now)
		ok, reason := CanWrite(repo, "README.md", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal on a detached HEAD", ok, reason)
		}
	})

	t.Run("mid-merge", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{
			"conflict.txt": "base\n",
			"clean.txt":    "stable\n",
		})
		// Both branches change the same line of conflict.txt; the
		// merge must conflict. clean.txt is untouched by the merge.
		git(t, repo, "checkout", "-qb", "feature")
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "feature\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "feature change")
		git(t, repo, "checkout", "-q", "main")
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "main\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "main change")
		if err := gitFail(t, repo, "merge", "feature"); err == nil {
			t.Fatal("merge did not conflict; the test setup is wrong")
		}
		touchAgo(t, filepath.Join(repo, "clean.txt"), time.Hour, now)
		ok, reason := CanWrite(repo, "clean.txt", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal mid-merge", ok, reason)
		}
	})

	t.Run("mid-rebase", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{
			"conflict.txt": "base\n",
			"clean.txt":    "stable\n",
		})
		// feature branches from the initial commit; main moves on.
		// Rebasing feature onto main must conflict. clean.txt is
		// untouched by the rebase.
		git(t, repo, "branch", "feature")
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "main\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "main change")
		git(t, repo, "checkout", "-q", "feature")
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "feature\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "feature change")
		if err := gitFail(t, repo, "rebase", "main"); err == nil {
			t.Fatal("rebase did not conflict; the test setup is wrong")
		}
		touchAgo(t, filepath.Join(repo, "clean.txt"), time.Hour, now)
		ok, reason := CanWrite(repo, "clean.txt", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal mid-rebase", ok, reason)
		}
	})

	t.Run("path outside repo", func(t *testing.T) {
		// No repo state is involved: the path check fires before any
		// git command.
		dir := t.TempDir()
		if ok, reason := CanWrite(dir, "../outside.md", quiet, now); ok || reason == "" {
			t.Errorf("CanWrite = %v, %q; want a refusal for a path escaping the repo", ok, reason)
		}
		if ok, reason := CanWrite(dir, "/etc/hosts", quiet, now); ok || reason == "" {
			t.Errorf("CanWrite = %v, %q; want a refusal for an absolute path", ok, reason)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		ok, reason := CanWrite(repo, "nope.txt", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal for a missing file", ok, reason)
		}
	})
}

func TestCommitFileOnlyThatPath(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"A.txt": "a\n", "B.txt": "b\n"})
	mustWrite(t, filepath.Join(repo, "A.txt"), "a2\n")
	mustWrite(t, filepath.Join(repo, "B.txt"), "b2\n")

	sha, err := CommitFile(repo, "A.txt", "update A")
	if err != nil {
		t.Fatalf("CommitFile: %v", err)
	}
	if head := git(t, repo, "rev-parse", "HEAD"); sha != head {
		t.Errorf("CommitFile sha = %s, want HEAD %s", sha, head)
	}
	if status := git(t, repo, "status", "--porcelain", "--", "B.txt"); strings.TrimSpace(status) == "" {
		t.Error("B.txt is clean after CommitFile, want it still dirty")
	}
	if status := git(t, repo, "status", "--porcelain", "--", "A.txt"); strings.TrimSpace(status) != "" {
		t.Errorf("A.txt is dirty after CommitFile: %q", status)
	}
	if files := git(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); files != "A.txt" {
		t.Errorf("HEAD commit touches %q, want exactly A.txt", files)
	}
}

func TestRevertedBy(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"README.md": "v1\n"})
	mustWrite(t, filepath.Join(repo, "README.md"), "v2\n")
	git(t, repo, "add", "README.md")
	git(t, repo, "commit", "-m", "bump to v2")
	x := git(t, repo, "rev-parse", "HEAD")
	git(t, repo, "revert", "--no-edit", x)

	revertSHA, found, err := RevertedBy(repo, x)
	if err != nil {
		t.Fatalf("RevertedBy: %v", err)
	}
	if !found {
		t.Fatal("RevertedBy did not find the revert commit")
	}
	if head := git(t, repo, "rev-parse", "HEAD"); revertSHA != head {
		t.Errorf("RevertedBy = %s, want the revert commit (HEAD) %s", revertSHA, head)
	}
	first := git(t, repo, "rev-list", "--max-parents=0", "HEAD")
	if _, found, err := RevertedBy(repo, first); err != nil || found {
		t.Errorf("RevertedBy(first commit) = found=%v, err=%v; want not found, no error", found, err)
	}
}
