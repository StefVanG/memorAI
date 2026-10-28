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

	t.Run("mid-cherry-pick", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{
			"conflict.txt": "base\n",
			"clean.txt":    "stable\n",
		})
		// feature has a change to conflict.txt; main changes the same
		// line; cherry-picking feature onto main must conflict.
		// clean.txt is untouched by the cherry-pick.
		git(t, repo, "branch", "feature")
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "main\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "main change")
		git(t, repo, "checkout", "-q", "feature")
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "feature\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "feature change")
		git(t, repo, "checkout", "-q", "main")
		if err := gitFail(t, repo, "cherry-pick", "feature"); err == nil {
			t.Fatal("cherry-pick did not conflict; the test setup is wrong")
		}
		touchAgo(t, filepath.Join(repo, "clean.txt"), time.Hour, now)
		ok, reason := CanWrite(repo, "clean.txt", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal mid-cherry-pick", ok, reason)
		}
	})

	t.Run("mid-revert", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{
			"conflict.txt": "base\n",
			"clean.txt":    "stable\n",
		})
		// Reverting the second change conflicts with the third: the
		// inverted patch expects "second" but the file says "third".
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "second\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "second change")
		second := git(t, repo, "rev-parse", "HEAD")
		mustWrite(t, filepath.Join(repo, "conflict.txt"), "third\n")
		git(t, repo, "add", "conflict.txt")
		git(t, repo, "commit", "-m", "third change")
		if err := gitFail(t, repo, "revert", second); err == nil {
			t.Fatal("revert did not conflict; the test setup is wrong")
		}
		touchAgo(t, filepath.Join(repo, "clean.txt"), time.Hour, now)
		ok, reason := CanWrite(repo, "clean.txt", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal mid-revert", ok, reason)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		setTestIdentity(t)
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "app")
		outside := filepath.Join(tmp, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatalf("mkdir outside: %v", err)
		}
		mustWrite(t, filepath.Join(outside, "target.md"), "outside\n")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		// notes.md is a tracked symlink to a file outside the repo.
		if err := os.Symlink(filepath.Join(outside, "target.md"), filepath.Join(repo, "notes.md")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		git(t, repo, "add", "notes.md")
		git(t, repo, "commit", "-m", "add link")
		touchAgo(t, filepath.Join(repo, "notes.md"), time.Hour, now)
		ok, reason := CanWrite(repo, "notes.md", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal for a symlinked target", ok, reason)
		}
	})

	t.Run("symlinked parent dir", func(t *testing.T) {
		setTestIdentity(t)
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "app")
		outside := filepath.Join(tmp, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatalf("mkdir outside: %v", err)
		}
		mustWrite(t, filepath.Join(outside, "target.md"), "outside\n")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		// dir/ is a tracked symlink to a directory outside the repo.
		if err := os.Symlink(outside, filepath.Join(repo, "dir")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		git(t, repo, "add", "dir")
		git(t, repo, "commit", "-m", "add dir link")
		touchAgo(t, filepath.Join(repo, "dir", "target.md"), time.Hour, now)
		ok, reason := CanWrite(repo, "dir/target.md", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal for a path through a symlinked parent dir", ok, reason)
		}
	})

	t.Run("assume-unchanged", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		// The edit is real, but the flag hides it from git status.
		mustWrite(t, filepath.Join(repo, "README.md"), "changed\n")
		git(t, repo, "update-index", "--assume-unchanged", "README.md")
		touchAgo(t, filepath.Join(repo, "README.md"), time.Hour, now)
		ok, reason := CanWrite(repo, "README.md", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal for an assume-unchanged file with hidden edits", ok, reason)
		}
	})

	t.Run("skip-worktree", func(t *testing.T) {
		setTestIdentity(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"README.md": "hello\n"})
		mustWrite(t, filepath.Join(repo, "README.md"), "changed\n")
		git(t, repo, "update-index", "--skip-worktree", "README.md")
		touchAgo(t, filepath.Join(repo, "README.md"), time.Hour, now)
		ok, reason := CanWrite(repo, "README.md", quiet, now)
		if ok || reason == "" {
			t.Fatalf("CanWrite = %v, %q; want a refusal for a skip-worktree file with hidden edits", ok, reason)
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

func TestCommitFileLeavesOtherStagedFiles(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"A.txt": "a\n", "B.txt": "b\n"})
	mustWrite(t, filepath.Join(repo, "A.txt"), "a2\n")
	mustWrite(t, filepath.Join(repo, "B.txt"), "b2\n")
	// B.txt is staged before CommitFile runs.
	git(t, repo, "add", "B.txt")

	sha, err := CommitFile(repo, "A.txt", "update A")
	if err != nil {
		t.Fatalf("CommitFile: %v", err)
	}
	if head := git(t, repo, "rev-parse", "HEAD"); sha != head {
		t.Errorf("CommitFile sha = %s, want HEAD %s", sha, head)
	}
	// B.txt must still be staged...
	if status := git(t, repo, "status", "--porcelain", "--", "B.txt"); !strings.HasPrefix(status, "M ") {
		t.Errorf("B.txt status = %q, want it still staged (M  )", status)
	}
	// ...and not in the new commit.
	if files := git(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); files != "A.txt" {
		t.Errorf("HEAD commit touches %q, want exactly A.txt", files)
	}
}

func TestCommitFileLiteralPathspec(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"README.md": "hello\n", "other.md": "other\n"})
	// A dirty tracked file that a glob pathspec would sweep in.
	mustWrite(t, filepath.Join(repo, "other.md"), "other2\n")

	// ":(top)*" is pathspec magic. With literal pathspecs it is a file
	// name; no file of that name exists, so the call must fail, and
	// other.md must not be committed.
	_, err := CommitFile(repo, ":(top)*", "commit everything?")
	if err == nil {
		t.Fatal("CommitFile succeeded on the literal name \":(top)*\"; want an error")
	}
	if status := git(t, repo, "status", "--porcelain", "--", "other.md"); strings.TrimSpace(status) == "" {
		t.Error("other.md was committed by a literal pathspec that should have failed")
	}
	if cnt := git(t, repo, "rev-list", "--count", "HEAD"); cnt != "1" {
		t.Errorf("commit count = %s, want 1 (no new commit)", cnt)
	}
}

func TestUnstage(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"A.txt": "a\n"})
	mustWrite(t, filepath.Join(repo, "A.txt"), "a2\n")
	git(t, repo, "add", "A.txt")

	if err := Unstage(repo, "A.txt"); err != nil {
		t.Fatalf("Unstage: %v", err)
	}
	// The index matches HEAD again (nothing staged)...
	if staged, _ := gitOutput(repo, "diff", "--cached", "--name-only", "--", "A.txt"); staged != "" {
		t.Errorf("staged changes after Unstage = %q, want none", staged)
	}
	// ...and the worktree still carries the edit.
	if diff, _ := gitOutput(repo, "diff", "--name-only", "--", "A.txt"); diff != "A.txt" {
		t.Errorf("worktree diff after Unstage = %q, want A.txt still modified", diff)
	}
	// The worktree must be untouched: Unstage only resets the index.
	data, err := os.ReadFile(filepath.Join(repo, "A.txt"))
	if err != nil {
		t.Fatalf("read A.txt: %v", err)
	}
	if string(data) != "a2\n" {
		t.Errorf("A.txt = %q, want the worktree edit left in place", data)
	}
	// A path git does not know about is an error, not a silent no-op.
	if err := Unstage(repo, "nope.txt"); err == nil {
		t.Error("Unstage of an unknown path succeeded; want an error")
	}
}

func TestHeadContent(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"A.txt": "  padded  \n"})

	got, err := HeadContent(repo, "A.txt")
	if err != nil {
		t.Fatalf("HeadContent: %v", err)
	}
	if string(got) != "  padded  \n" {
		t.Errorf("HeadContent = %q, want the exact committed bytes (no trimming)", got)
	}
	// A file that is not in HEAD cannot be read back: the caller must
	// refuse, not guess.
	if _, err := HeadContent(repo, "missing.txt"); err == nil {
		t.Error("HeadContent of a file absent from HEAD succeeded; want an error")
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

func TestRevertedByOlderRevert(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"README.md": "v1\n"})
	mustWrite(t, filepath.Join(repo, "README.md"), "v2\n")
	git(t, repo, "add", "README.md")
	git(t, repo, "commit", "-m", "bump to v2")
	x := git(t, repo, "rev-parse", "HEAD")
	git(t, repo, "revert", "--no-edit", x)
	// Two more commits after the revert, so the revert is no longer HEAD.
	mustWrite(t, filepath.Join(repo, "README.md"), "v3\n")
	git(t, repo, "add", "README.md")
	git(t, repo, "commit", "-m", "bump to v3")
	mustWrite(t, filepath.Join(repo, "README.md"), "v4\n")
	git(t, repo, "add", "README.md")
	git(t, repo, "commit", "-m", "bump to v4")

	revertSHA, found, err := RevertedBy(repo, x)
	if err != nil {
		t.Fatalf("RevertedBy: %v", err)
	}
	if !found {
		t.Fatal("RevertedBy did not find a revert that is two commits behind HEAD")
	}
	want := git(t, repo, "rev-parse", "HEAD~2")
	if revertSHA != want {
		t.Errorf("RevertedBy = %s, want the revert commit %s", revertSHA, want)
	}
}

func TestRevertedByIgnoresQuotedMarker(t *testing.T) {
	setTestIdentity(t)
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"README.md": "v1\n"})
	mustWrite(t, filepath.Join(repo, "README.md"), "v2\n")
	git(t, repo, "add", "README.md")
	git(t, repo, "commit", "-m", "bump to v2")
	x := git(t, repo, "rev-parse", "HEAD")
	// A later commit merely quotes the revert marker; it is not a revert.
	mustWrite(t, filepath.Join(repo, "README.md"), "v3\n")
	git(t, repo, "add", "README.md")
	git(t, repo, "commit", "-m", "see: This reverts commit "+x+" was discussed")

	revertSHA, found, err := RevertedBy(repo, x)
	if err != nil {
		t.Fatalf("RevertedBy: %v", err)
	}
	if found {
		t.Errorf("RevertedBy = %s for a quoted marker; want not found", revertSHA)
	}
}
