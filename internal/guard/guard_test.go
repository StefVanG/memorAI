// Package guard_test drives the publishing guard against a real git
// repository in a temp dir: tracked files only, synthetic content
// built at runtime so no source line here matches a secret rule.
package guard_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/guard"
)

// setTestIdentity pins the git identity and disables commit signing
// through the environment, so the tests never depend on the machine's
// git config.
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

// runGit runs git in dir with the system config disabled.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
}

// pemLine is a private-key header built at runtime so this source
// line itself matches no rule.
func pemLine() string {
	return "-----BEGIN " + "RSA PRIVATE KEY-----"
}

// findDiff reports the first mismatch between got and want.
func findDiff(t *testing.T, got, want []guard.Finding) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("Check returned %d findings, want %d:\ngot  %v\nwant %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("finding %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestGuardFindsTermAndSecret: a tracked file carrying a private term
// and a fake PEM header yields exactly two findings — one per kind —
// sorted deterministically, and a term under 4 chars is ignored.
func TestGuardFindsTermAndSecret(t *testing.T) {
	setTestIdentity(t)
	repo := t.TempDir()
	content := "the BlueOrchid plan ships next quarter\n" + pemLine() + "\n"
	if err := os.WriteFile(filepath.Join(repo, "notes.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")

	got, err := guard.Check(repo, []string{"BlueOrchid", "a"})
	if err != nil {
		t.Fatalf("guard.Check: %v", err)
	}
	want := []guard.Finding{
		{File: "notes.md", Line: 1, Kind: "term", Text: "BlueOrchid"},
		{File: "notes.md", Line: 2, Kind: "secret", Text: "pem_private_key"},
	}
	findDiff(t, got, want)
}

// TestGuardIgnoresUntracked: only the tracked content is scanned —
// the index is the boundary, so a dirty worktree with untracked
// material is clean.
func TestGuardIgnoresUntracked(t *testing.T) {
	setTestIdentity(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("clean tracked content\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")
	// Written after the commit: untracked, never scanned.
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"),
		[]byte("the BlueOrchid plan\n"+pemLine()+"\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := guard.Check(repo, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.Check: %v", err)
	}
	findDiff(t, got, nil)
}

// TestGuardSkipsBinaryFiles: a NUL byte in the first 8 KiB marks a
// file binary and skips it, even when it contains a term and a
// secret; a NUL beyond the probe window does not.
func TestGuardSkipsBinaryFiles(t *testing.T) {
	setTestIdentity(t)
	repo := t.TempDir()
	// binary.bin: NUL first, then term and secret.
	bin := append([]byte{0x00}, []byte("the BlueOrchid plan "+pemLine()+"\n")...)
	if err := os.WriteFile(filepath.Join(repo, "binary.bin"), bin, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// texty.bin: 8 KiB of text (the whole probe window), then a NUL
	// line with the term — past the window, so still scanned.
	texty := strings.Repeat("x ", 4096) + "\n\x00BlueOrchid\n"
	if err := os.WriteFile(filepath.Join(repo, "texty.bin"), []byte(texty), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")

	got, err := guard.Check(repo, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.Check: %v", err)
	}
	want := []guard.Finding{
		{File: "texty.bin", Line: 2, Kind: "term", Text: "BlueOrchid"},
	}
	findDiff(t, got, want)
}

// shortSHA is the spelling CheckRange uses in finding files: the first
// 7 chars of the full hash (git's minimum abbreviation length).
func shortSHA(sha string) string { return sha[:7] }

// mustGit runs git in dir and returns the combined output, failing the
// test on a non-zero exit.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return string(out)
}

// TestCheckRangeFindsWorktreeRemovedSecret: a secret that is committed
// and then removed only in the worktree is still in the pushed head —
// CheckRange over the head (the range a push would add) must find it,
// while the worktree-based Check sees clean tracked content.
func TestCheckRangeFindsWorktreeRemovedSecret(t *testing.T) {
	setTestIdentity(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"),
		[]byte("the BlueOrchid plan\n"+pemLine()+"\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")
	// Remove the secret in the worktree only: HEAD still carries it.
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"),
		[]byte("clean notes\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, err := guard.Check(repo, []string{"BlueOrchid"}); err != nil || len(got) != 0 {
		t.Fatalf("worktree Check = %d findings, err %v; want 0 (the worktree is clean)", len(got), err)
	}
	sha := strings.Fields(mustGit(t, repo, "rev-parse", "HEAD"))[0]
	got, err := guard.CheckRange(repo, []string{sha, "--not", "--remotes"}, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.CheckRange: %v", err)
	}
	want := []guard.Finding{
		{File: shortSHA(sha) + ":notes.txt", Line: 1, Kind: "term", Text: "BlueOrchid"},
		{File: shortSHA(sha) + ":notes.txt", Line: 2, Kind: "secret", Text: "pem_private_key"},
	}
	findDiff(t, got, want)
}

// TestCheckRangeFindsCommitMessageSecret checks material in a commit
// message: the message is pushed with the commit, so the range scan
// covers it, with File "<short-sha>:message".
func TestCheckRangeFindsCommitMessageSecret(t *testing.T) {
	setTestIdentity(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "initial")
	// A clean file, a message carrying the secret.
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("cleaner\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "commit", "-am", "the BlueOrchid plan "+pemLine())
	sha := strings.Fields(mustGit(t, repo, "rev-parse", "HEAD"))[0]
	got, err := guard.CheckRange(repo, []string{sha, "--not", "--remotes"}, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.CheckRange: %v", err)
	}
	want := []guard.Finding{
		{File: shortSHA(sha) + ":message", Line: 1, Kind: "secret", Text: "pem_private_key"},
		{File: shortSHA(sha) + ":message", Line: 1, Kind: "term", Text: "BlueOrchid"},
	}
	findDiff(t, got, want)
}

// TestPushMergeResolution: a line the merge's conflict resolution
// introduces (in neither parent's tree) is part of what a push would
// transfer — the range scan must report it, with the merge's sha as
// the file label.
func TestPushMergeResolution(t *testing.T) {
	setTestIdentity(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	writeFile := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte(content), 0o644); err != nil {
			t.Fatalf("write f.txt: %v", err)
		}
	}
	writeFile("base\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "base")
	base := strings.Fields(mustGit(t, repo, "rev-parse", "HEAD"))[0]

	runGit(t, repo, "checkout", "-b", "a")
	writeFile("base\nalpha\n")
	runGit(t, repo, "commit", "-am", "a1")
	runGit(t, repo, "checkout", "-b", "b", base)
	writeFile("base\nbeta\n")
	runGit(t, repo, "commit", "-am", "b1")
	runGit(t, repo, "checkout", "a")
	// The merge conflicts; the resolution keeps both lines and adds
	// a secret line that is in neither parent.
	cmd := exec.Command("git", append([]string{"-C", repo}, "merge", "--no-edit", "b")...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("merge of b into a did not conflict: %s", out)
	}
	writeFile("base\nalpha\nbeta\n" + pemLine() + "\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "merge b into a")
	merge := strings.Fields(mustGit(t, repo, "rev-parse", "HEAD"))[0]

	got, err := guard.CheckRange(repo, []string{merge}, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.CheckRange: %v", err)
	}
	want := []guard.Finding{
		{File: shortSHA(merge) + ":f.txt", Line: 4, Kind: "secret", Text: "pem_private_key"},
	}
	findDiff(t, got, want)
}

// TestShortTermWarning: the stderr line for a term the scan skips as
// too short. A term that itself matches a secret pattern is not
// echoed: the warning must not print the thing it warns about.
func TestShortTermWarning(t *testing.T) {
	if got := guard.ShortTermWarning("abc"); !strings.Contains(got, `"abc"`) || !strings.Contains(got, "ignored") {
		t.Fatalf("ShortTermWarning(abc) = %q, want the term and 'ignored'", got)
	}
	w := guard.ShortTermWarning(pemLine())
	if strings.Contains(w, "PRIVATE KEY") || strings.Contains(w, "-----BEGIN") {
		t.Fatalf("ShortTermWarning echoed a secret-pattern term: %q", w)
	}
	if !strings.Contains(w, "ignored") {
		t.Fatalf("ShortTermWarning(secret term) = %q, want 'ignored'", w)
	}
}

// TestPushSubmoduleGitlink: a commit that moves a submodule pointer
// (mode 160000) records another repository's commit sha, not a blob
// of this repository — the range scan must not try to read it as a
// blob and must not fail the push.
func TestPushSubmoduleGitlink(t *testing.T) {
	setTestIdentity(t)
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatalf("mkdir parent: %v", err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	// The submodule's own history. Its objects live in its own
	// repository; the parent only records the pointer.
	runGit(t, sub, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(sub, "inner.txt"), []byte("inner one\n"), 0o644); err != nil {
		t.Fatalf("write inner: %v", err)
	}
	runGit(t, sub, "add", "-A")
	runGit(t, sub, "commit", "-m", "sub one")
	sub1 := strings.Fields(mustGit(t, sub, "rev-parse", "HEAD"))[0]
	// The parent: a clean first commit, then the gitlink.
	runGit(t, parent, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(parent, "notes.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatalf("write notes: %v", err)
	}
	runGit(t, parent, "add", "-A")
	runGit(t, parent, "commit", "-m", "parent one")
	setGitlink := func(sha, msg string) {
		t.Helper()
		runGit(t, parent, "update-index", "--add", "--cacheinfo", "160000,"+sha+",sub")
		runGit(t, parent, "commit", "-m", msg)
	}
	setGitlink(sub1, "add submodule")
	// A new submodule commit, and the pointer moved to it.
	if err := os.WriteFile(filepath.Join(sub, "inner.txt"), []byte("inner two\n"), 0o644); err != nil {
		t.Fatalf("write inner: %v", err)
	}
	runGit(t, sub, "commit", "-am", "sub two")
	sub2 := strings.Fields(mustGit(t, sub, "rev-parse", "HEAD"))[0]
	setGitlink(sub2, "update submodule")
	p3 := strings.Fields(mustGit(t, parent, "rev-parse", "HEAD"))[0]

	got, err := guard.CheckRange(parent, []string{p3}, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("CheckRange over the gitlink commit: %v", err)
	}
	findDiff(t, got, nil)
}

// TestCheckRangeExcludesAncestorCommits: a commit already on a remote
// is not in the pushed range — with the ancestor excluded, a clean
// range yields no findings, while the full range would carry the term.
func TestCheckRangeExcludesAncestorCommits(t *testing.T) {
	setTestIdentity(t)
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"),
		[]byte("the BlueOrchid plan\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "first")
	first := strings.Fields(mustGit(t, repo, "rev-parse", "HEAD"))[0]
	// A second, clean commit on top.
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"),
		[]byte("cleaner notes\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	runGit(t, repo, "commit", "-am", "second")
	sha := strings.Fields(mustGit(t, repo, "rev-parse", "HEAD"))[0]
	// The full range carries the term...
	full, err := guard.CheckRange(repo, []string{sha}, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.CheckRange (full): %v", err)
	}
	if len(full) != 1 || full[0].File != shortSHA(first)+":notes.txt" {
		t.Fatalf("full range = %+v, want the term in the first commit's file", full)
	}
	// ...and the range beyond the already-pushed first commit does not.
	got, err := guard.CheckRange(repo, []string{sha, "--not", first}, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.CheckRange: %v", err)
	}
	findDiff(t, got, nil)
}

// TestGuardWorktreeNonRegularEntries: the worktree scan handles what a
// tracked path can be besides a file. A submodule checkout (a
// directory) is not read; a symlink is scanned as its target text,
// never followed (here to a directory, and to a file outside the repo
// that carries the term); a tracked file deleted in the worktree is
// skipped. None of these is an error.
func TestGuardWorktreeNonRegularEntries(t *testing.T) {
	setTestIdentity(t)
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	outside := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outside, []byte("the BlueOrchid plan\n"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	runGit(t, sub, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(sub, "inner.txt"), []byte("inner\n"), 0o644); err != nil {
		t.Fatalf("write inner: %v", err)
	}
	runGit(t, sub, "add", "-A")
	runGit(t, sub, "commit", "-m", "sub")
	subSHA := strings.Fields(mustGit(t, sub, "rev-parse", "HEAD"))[0]
	runGit(t, repo, "init", "-b", "main")
	for name, content := range map[string]string{"notes.txt": "clean\n", "gone.txt": "clean too\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(repo, "link-file")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Symlink(sub, filepath.Join(repo, "link-dir")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	runGit(t, repo, "add", "notes.txt", "gone.txt", "link-file", "link-dir")
	runGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",sub")
	runGit(t, repo, "commit", "-m", "initial")
	if err := os.Remove(filepath.Join(repo, "gone.txt")); err != nil {
		t.Fatalf("remove: %v", err)
	}

	got, err := guard.Check(repo, []string{"BlueOrchid"})
	if err != nil {
		t.Fatalf("guard.Check: %v", err)
	}
	findDiff(t, got, nil)
}

// TestRemoteShasErrorOmitsURL: a failed destination lookup must not
// echo the URL, which may embed a credential.
func TestRemoteShasErrorOmitsURL(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	marker := "credpart" + "9f3k"
	_, err := guard.RemoteShas(repo, filepath.Join(t.TempDir(), marker, "missing.git"))
	if err == nil {
		t.Fatal("RemoteShas on a missing destination: want an error")
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("the error echoes the destination URL: %v", err)
	}
}

// TestObjectPresentNoLazyFetch: the guard's local reads never fetch.
// In a partial clone a filtered blob is reported absent and stays
// absent: the presence check did not pull it from the remote.
func TestObjectPresentNoLazyFetch(t *testing.T) {
	setTestIdentity(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "big.txt"), []byte("a blob the clone leaves out\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, origin, "add", "-A")
	runGit(t, origin, "commit", "-q", "-m", "initial")
	runGit(t, origin, "config", "uploadpack.allowFilter", "true")
	blob := strings.TrimSpace(mustGit(t, origin, "rev-parse", "HEAD:big.txt"))
	clone := filepath.Join(root, "clone")
	runGit(t, root, "clone", "-q", "--no-checkout", "--filter=blob:none", "file://"+origin, clone)

	if guard.ObjectPresent(clone, blob) {
		t.Fatalf("ObjectPresent found the filtered blob: it was fetched")
	}
	check := exec.Command("git", "-C", clone, "cat-file", "-e", blob)
	check.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1")
	if err := check.Run(); err == nil {
		t.Fatalf("the filtered blob is in the clone after the check: it was fetched")
	}
}
