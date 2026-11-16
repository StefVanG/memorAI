// Read-only guarantees (phase 0, task 2). These tests pin the core
// promise of docs/design.md §2: after the rework, no memorai command
// writes, commits or even refreshes the index of a target repo — a
// repo with uncommitted work or an in-progress rebase must survive
// every command byte-identical.
package cli_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/store"
)

// gitRO runs a git command in dir with GIT_OPTIONAL_LOCKS=0 and
// returns its trimmed output. A plain `git status` may rewrite
// .git/index itself (the stat-cache refresh), which would break the
// mtime comparison in TestNothingWritesInRepos; with the variable set
// even status leaves the index untouched. A non-zero exit fails the
// test.
func gitRO(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// mustRebaseConflict starts a rebase in dir onto branch onto and fails
// the test when it does not stop on a conflict.
func mustRebaseConflict(t *testing.T, dir, onto string) {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "rebase", onto)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("git rebase %s did not stop on the conflict: %s", onto, strings.TrimSpace(string(out)))
	}
}

// TestNothingWritesInRepos (Review Focus 1): a repo with a dirty
// worktree and an in-progress rebase is the worst case for a read.
// Every command that touches a repo — fact set, check, find, pending,
// session-start, repos scan — must leave the index mtime, the file
// bytes, HEAD and the porcelain status all unchanged.
func TestNothingWritesInRepos(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	repoPath := filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{
		"notes.txt":  "port is 8080\n",
		"second.txt": "line one\n",
		"third.txt":  "third\n",
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}
	// The fact exists with the current value before the copy is
	// registered, so use add has a fact to attach to (no copies yet,
	// so nothing is planned and the repo is untouched).
	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "notes.txt"},
		&out, &errOut, now); rc != 0 {
		t.Fatalf("fact set (initial) exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>[0-9]+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}

	// A rebase that stops on a conflict: two branches edit the same
	// line of second.txt. git refuses to start a rebase on a dirty
	// tree, hence the uncommitted edit to third.txt comes after.
	runGit(t, repoPath, "checkout", "-b", "feature")
	mustWrite(t, filepath.Join(repoPath, "second.txt"), "line one (feature)\n")
	runGit(t, repoPath, "commit", "-am", "feature edit")
	runGit(t, repoPath, "checkout", "main")
	mustWrite(t, filepath.Join(repoPath, "second.txt"), "line one (main)\n")
	runGit(t, repoPath, "commit", "-am", "main edit")
	mustRebaseConflict(t, repoPath, "feature")
	mustWrite(t, filepath.Join(repoPath, "third.txt"), "third (dirty)\n")

	// Record the four values that must not move: the index mtime
	// FIRST (even the test's own git status could rewrite the index),
	// then the notes.txt bytes, HEAD and the porcelain status.
	indexBefore, err := os.Stat(filepath.Join(repoPath, ".git", "index"))
	if err != nil {
		t.Fatalf("stat .git/index: %v", err)
	}
	notesBefore, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	headBefore := gitRO(t, repoPath, "rev-parse", "HEAD")
	statusBefore := gitRO(t, repoPath, "status", "--porcelain")

	// Every command that touches a repo must leave it untouched.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"fact", "set", "app.port", "9090",
		"--kind", "service", "--origin", "stated", "--evidence", "test"},
		&out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	factSet := out.String()
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"check"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("check exited %d, want 1 (drift): %s%s", rc, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"find", "8080"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("find exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"pending"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("pending exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d: %s", rc, out.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}

	indexAfter, err := os.Stat(filepath.Join(repoPath, ".git", "index"))
	if err != nil {
		t.Fatalf("stat .git/index after: %v", err)
	}
	if !indexBefore.ModTime().Equal(indexAfter.ModTime()) {
		t.Fatalf(".git/index mtime moved: %s -> %s (a command refreshed the index)",
			indexBefore.ModTime(), indexAfter.ModTime())
	}
	notesAfter, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt after: %v", err)
	}
	if !bytes.Equal(notesBefore, notesAfter) {
		t.Fatalf("notes.txt changed: %q -> %q", notesBefore, notesAfter)
	}
	if got := gitRO(t, repoPath, "rev-parse", "HEAD"); got != headBefore {
		t.Fatalf("HEAD moved: %s -> %s", headBefore, got)
	}
	if got := gitRO(t, repoPath, "status", "--porcelain"); got != statusBefore {
		t.Fatalf("git status changed:\nbefore:\n%s\nafter:\n%s", statusBefore, got)
	}
	// The new value is stated-unverified (phase 0 cannot verify), so
	// the drifted copy is a possible conflict with both sources, not
	// a stale fix (design §5).
	if !strings.Contains(factSet, "conflict: ") {
		t.Fatalf("fact set printed no conflict report: %q", factSet)
	}
	if !strings.Contains(factSet, "the file has 8080, memorAI has 9090") {
		t.Fatalf("fact set conflict report lacks both sources and values: %q", factSet)
	}
}

// TestRemovedCommandsExplain: the removed commands fail with a
// one-line explanation instead of silently disappearing or behaving
// like a usage error. (approve is not here: phase 1 brought it back
// as the review decision command, memorai approve <id>. summary is
// not here either: task 3 brought it back as the memory change
// report, memorai summary.)
func TestRemovedCommandsExplain(t *testing.T) {
	now := time.Now()
	t.Setenv("MEMORAI_HOME", t.TempDir())
	for _, args := range [][]string{
		{"edited", "x"},
		{"rules", "render"},
		{"sync"},
	} {
		var out, errOut bytes.Buffer
		rc := cli.Run(args, &out, &errOut, now)
		if rc == 0 {
			t.Errorf("Run(%q) exited 0, want non-zero", args)
		}
		if !strings.Contains(errOut.String(), "was removed: memorAI no longer writes in repos") {
			t.Errorf("Run(%q) stderr %q does not explain the removal", args, errOut.String())
		}
	}
}
