package propagate

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

// setTestIdentity pins the git identity and disables commit signing for
// the whole test, all through the environment, so the tests never
// depend on the machine's git config.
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

// touchAgo sets the mtime of path to now-d, so the quiet window does
// not refuse a write in a test.
func touchAgo(t *testing.T, path string, d time.Duration, now time.Time) {
	t.Helper()
	ts := now.Add(-d)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// newEnv creates a fresh data home and a target repo r containing
// README.md (the registered copy of the fact) and HISTORY.md (a copy
// that is NOT registered), and registers the fact. The test files are
// aged 1 h so the default 10-minute quiet window passes. It returns
// the home, the repo ID and the repo path.
func newEnv(t *testing.T) (home, repoID, repoPath string) {
	t.Helper()
	setTestIdentity(t)
	now := time.Now()

	home = t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	repoPath = filepath.Join(t.TempDir(), "r")
	newRepo(t, repoPath, map[string]string{
		"README.md":  "The app is on `1.0` ok\n",
		"HISTORY.md": "on 2026-10-25 we ran 1.0\n",
	})
	id, err := repos.RootID(repoPath)
	if err != nil {
		t.Fatalf("repos.RootID: %v", err)
	}
	if err := repos.Save(home, []repos.Repo{{ID: id, Path: repoPath, Role: "docs"}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	f := facts.Fact{ID: "app.version", Kind: "version", Value: "1.0", Origin: "file"}
	if _, err := facts.Set(home, f, now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	u := facts.Use{Repo: id, Path: "README.md", Pattern: "The app is on `(?P<v>[0-9.]+)` ok"}
	if err := facts.AddUse(home, "app.version", u); err != nil {
		t.Fatalf("facts.AddUse: %v", err)
	}
	touchAgo(t, filepath.Join(repoPath, "README.md"), time.Hour, now)
	touchAgo(t, filepath.Join(repoPath, "HISTORY.md"), time.Hour, now)
	return home, id, repoPath
}

// setFact bumps the registered fact to value.
func setFact(t *testing.T, home, value string, now time.Time) {
	t.Helper()
	f, err := facts.Get(home, "app.version")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	f.Value = value
	if _, err := facts.Set(home, f, now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
}

// seed adds n approved/human outcomes for the labels of the change
// Plan currently produces. The repo has a single registered copy, so
// there is exactly one change and one label key.
func seed(t *testing.T, home string, n int, now time.Time) {
	t.Helper()
	cs, err := Plan(home, "app.version")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(cs) != 1 {
		t.Fatalf("Plan returned %d changes, want 1", len(cs))
	}
	l := cs[0].Labels
	for i := 0; i < n; i++ {
		if err := ledger.Append(home, ledger.Outcome{
			ChangeID: fmt.Sprintf("seed-%02d", i),
			Labels:   l,
			Decision: "approved",
			By:       "human",
			At:       now.Add(-time.Duration(i+1) * time.Hour),
			Repo:     cs[0].Repo,
			Commit:   fmt.Sprintf("seedcommit%d", i),
		}); err != nil {
			t.Fatalf("ledger.Append: %v", err)
		}
	}
}

// lastCommitMsg returns the full message of the repo's HEAD commit.
func lastCommitMsg(t *testing.T, dir string) string {
	t.Helper()
	return git(t, dir, "log", "-1", "--format=%B")
}

// countPending counts the pending files in the data home.
func countPending(t *testing.T, home string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(home, "pending"))
	if err != nil {
		t.Fatalf("read pending dir: %v", err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			n++
		}
	}
	return n
}

func TestFirstChangeIsQueued(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)

	cs, err := Plan(home, "app.version")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(cs) != 1 {
		t.Fatalf("Plan returned %d changes, want 1 (only the registered copy)", len(cs))
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 {
		t.Errorf("Apply applied %d changes, want 0 before graduation", len(applied))
	}
	if len(queued) != 1 {
		t.Fatalf("Apply queued %d changes, want 1", len(queued))
	}
	if n := countPending(t, home); n != 1 {
		t.Errorf("pending files = %d, want 1", n)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if !strings.Contains(string(data), "`1.0`") {
		t.Errorf("README was written without approval: %q", string(data))
	}
}

func TestApproveCommitsOnlyRegisteredCopy(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if _, _, err := Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := Approve(home, cs[0].ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	readme, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if !strings.Contains(string(readme), "The app is on `1.1`") {
		t.Errorf("README = %q, want it to say 1.1", string(readme))
	}
	history, err := os.ReadFile(filepath.Join(repoPath, "HISTORY.md"))
	if err != nil {
		t.Fatalf("read HISTORY: %v", err)
	}
	if !strings.Contains(string(history), "we ran 1.0") {
		t.Errorf("HISTORY.md = %q, want it unchanged (1.0)", string(history))
	}
	msg := lastCommitMsg(t, repoPath)
	if !strings.Contains(msg, "Memorai-Change: "+cs[0].ID) {
		t.Errorf("last commit message = %q, want the trailer Memorai-Change: %s", msg, cs[0].ID)
	}
	outs, err := ledger.Load(home)
	if err != nil {
		t.Fatalf("ledger.Load: %v", err)
	}
	approved := 0
	for _, o := range outs {
		if o.Decision == "approved" && o.By == "human" {
			approved++
		}
	}
	if approved != 1 {
		t.Errorf("ledger has %d approved outcomes, want 1", approved)
	}
	if n := countPending(t, home); n != 0 {
		t.Errorf("pending files = %d, want 0 after approval", n)
	}
}

func TestAutoAfterGraduation(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)
	seed(t, home, 10, now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 1 || len(queued) != 0 {
		t.Fatalf("Apply applied %d, queued %d; want 1 applied, 0 queued", len(applied), len(queued))
	}
	readme, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if !strings.Contains(string(readme), "The app is on `1.1`") {
		t.Errorf("README = %q, want it updated automatically", string(readme))
	}
	outs, err := ledger.Load(home)
	if err != nil {
		t.Fatalf("ledger.Load: %v", err)
	}
	autos := 0
	for _, o := range outs {
		if o.Decision == "auto" && o.By == "policy" {
			autos++
		}
	}
	if autos != 1 {
		t.Errorf("ledger has %d auto outcomes, want 1", autos)
	}
	if n := countPending(t, home); n != 0 {
		t.Errorf("pending files = %d, want 0", n)
	}
}

func TestRevertDemotes(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)
	seed(t, home, 10, now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 1 || len(queued) != 0 {
		t.Fatalf("Apply applied %d, queued %d; want 1 applied, 0 queued", len(applied), len(queued))
	}
	autoCommit := git(t, repoPath, "rev-parse", "HEAD")
	git(t, repoPath, "revert", "--no-edit", autoCommit)

	n, err := SyncReverts(home)
	if err != nil {
		t.Fatalf("SyncReverts: %v", err)
	}
	if n != 1 {
		t.Fatalf("SyncReverts = %d, want 1", n)
	}
	if n, err := SyncReverts(home); err != nil || n != 0 {
		t.Fatalf("second SyncReverts = %d, err %v; want 0 (idempotent)", n, err)
	}

	// The revert demotes the key: the next change is queued again, and
	// the reason is the lost streak, not the quiet window (the file is
	// aged because the revert just rewrote it).
	setFact(t, home, "1.2", now)
	touchAgo(t, filepath.Join(repoPath, "README.md"), time.Hour, now)
	cs, err = Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	applied, queued, err = Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 || len(queued) != 1 {
		t.Fatalf("Apply after revert applied %d, queued %d; want 0, 1", len(applied), len(queued))
	}
	if !strings.Contains(queued[0].Why, "approvals") {
		t.Errorf("queued Why = %q, want it to name the lost approval streak", queued[0].Why)
	}
}

func TestDirtyTargetQueues(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)
	seed(t, home, 10, now)
	// An uncommitted edit makes the target dirty.
	mustWrite(t, filepath.Join(repoPath, "README.md"), "The app is on `1.0` ok, plus local notes\n")
	// Age the mtime so only the dirty check can fire.
	touchAgo(t, filepath.Join(repoPath, "README.md"), time.Hour, now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 || len(queued) != 1 {
		t.Fatalf("Apply applied %d, queued %d; want 0, 1 (dirty target)", len(applied), len(queued))
	}
	if !strings.Contains(queued[0].Why, "uncommitted changes") {
		t.Errorf("queued Why = %q, want it to mention uncommitted changes", queued[0].Why)
	}
	if n := countPending(t, home); n != 1 {
		t.Errorf("pending files = %d, want 1", n)
	}
}

func TestCredentialTargetQueuesBeforeDecide(t *testing.T) {
	home, id, repoPath := newEnv(t)
	now := time.Now()

	// Two credential targets: one direct (secrets/token.json: a
	// basename check alone misses it, so only the component and
	// resolved-target check can catch it) and one reached through a
	// symlink (config/token.json -> ../secrets/token.json). Commit
	// them so the repo stays clean for the doc change below.
	if err := os.MkdirAll(filepath.Join(repoPath, "secrets"), 0o755); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	mustWrite(t, filepath.Join(repoPath, "secrets", "token.json"), "version 1.0\n")
	if err := os.MkdirAll(filepath.Join(repoPath, "config"), 0o755); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	if err := os.Symlink("../secrets/token.json", filepath.Join(repoPath, "config", "token.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	git(t, repoPath, "add", "-A")
	git(t, repoPath, "commit", "-m", "add credential copies")
	for _, p := range []string{"secrets/token.json", "config/token.json"} {
		if err := facts.AddUse(home, "app.version", facts.Use{Repo: id, Path: p, Pattern: "version (?P<v>[0-9.]+)"}); err != nil {
			t.Fatalf("facts.AddUse %s: %v", p, err)
		}
	}
	touchAgo(t, filepath.Join(repoPath, "secrets", "token.json"), time.Hour, now)

	setFact(t, home, "1.1", now)
	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 3 {
		t.Fatalf("Plan = %d changes, err %v; want 3", len(cs), err)
	}
	// Graduate every key so only the credential floor can stop the
	// credential changes.
	for _, c := range cs {
		for i := 0; i < 10; i++ {
			if err := ledger.Append(home, ledger.Outcome{
				ChangeID: fmt.Sprintf("seed-%s-%02d", c.ID, i),
				Labels:   c.Labels,
				Decision: "approved",
				By:       "human",
				At:       now.Add(-time.Duration(i+1) * time.Hour),
				Repo:     c.Repo,
				Commit:   fmt.Sprintf("seedcommit-%s-%02d", c.ID, i),
			}); err != nil {
				t.Fatalf("ledger.Append: %v", err)
			}
		}
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 1 || len(queued) != 2 {
		t.Fatalf("Apply applied %d, queued %d; want 1 (the doc), 2 (the credential targets)", len(applied), len(queued))
	}
	queuedFiles := map[string]bool{}
	for _, q := range queued {
		queuedFiles[q.File] = true
		if !strings.Contains(q.Why, "hard floor: credential path") {
			t.Errorf("queued %s Why = %q, want hard floor: credential path", q.File, q.Why)
		}
	}
	if !queuedFiles["secrets/token.json"] || !queuedFiles["config/token.json"] {
		t.Errorf("queued files = %v, want both credential targets", queuedFiles)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "secrets", "token.json"))
	if err != nil {
		t.Fatalf("read token.json: %v", err)
	}
	if !strings.Contains(string(data), "version 1.0") {
		t.Errorf("credential file was written without approval: %q", string(data))
	}
}

func TestNeverPushes(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	bare := filepath.Join(t.TempDir(), "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatalf("mkdir bare: %v", err)
	}
	git(t, bare, "init", "--bare", "-b", "main")
	git(t, repoPath, "remote", "add", "origin", bare)
	git(t, repoPath, "push", "origin", "main")
	before := git(t, bare, "rev-parse", "refs/heads/main")

	// Approval path: with no approvals the change is queued, a human
	// approves it, and the commit must stay local.
	setFact(t, home, "1.1", now)
	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 || len(queued) != 1 {
		t.Fatalf("Apply applied %d, queued %d; want 0, 1", len(applied), len(queued))
	}
	if err := Approve(home, cs[0].ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	// Auto path: the key now graduates, so the next change applies by
	// itself. The approve rewrote the file, so age it again.
	setFact(t, home, "1.2", now)
	seed(t, home, 10, now)
	touchAgo(t, filepath.Join(repoPath, "README.md"), time.Hour, now)
	cs, err = Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	applied, queued, err = Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 1 || len(queued) != 0 {
		t.Fatalf("Apply applied %d, queued %d; want 1, 0 (auto)", len(applied), len(queued))
	}

	after := git(t, bare, "rev-parse", "refs/heads/main")
	if after != before {
		t.Errorf("bare main moved from %s to %s; memorAI must never push", before, after)
	}
}

func TestCommitFailureRestoresOriginal(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if _, _, err := Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// A pre-commit hook that always fails makes the commit fail after
	// the file has been rewritten and staged.
	hook := filepath.Join(repoPath, ".git", "hooks", "pre-commit")
	mustWrite(t, hook, "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatalf("chmod hook: %v", err)
	}
	original, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read original: %v", err)
	}

	if err := Approve(home, cs[0].ID, now); err == nil {
		t.Fatal("Approve succeeded with a failing pre-commit hook; want an error")
	}
	got, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README after failed approve: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("README after failed commit = %q, want the original bytes %q", got, original)
	}
	if staged, _ := gitOutput(repoPath, "diff", "--cached", "--name-only", "--", "README.md"); staged != "" {
		t.Errorf("staged changes for README.md = %q, want none (the failed commit's staging must be undone)", staged)
	}
	if status, _ := gitOutput(repoPath, "status", "--porcelain", "--", "README.md"); strings.TrimSpace(status) != "" {
		t.Errorf("git status for README.md = %q, want empty (restored and unstaged)", status)
	}
}

func TestRewriteFileRefusesHeadMismatch(t *testing.T) {
	home, _, repoPath := newEnv(t)
	setFact(t, home, "1.1", time.Now())
	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	// A concurrent edit that lands after CanWrite: the working tree no
	// longer matches HEAD, so rewriteFile must refuse instead of
	// committing the foreign edit.
	mustWrite(t, filepath.Join(repoPath, "README.md"), "The app is on `1.0` ok, edited concurrently\n")
	_, _, reason := rewriteFile(cs[0])
	if reason != "file changed" {
		t.Fatalf("rewriteFile reason = %q, want \"file changed\"", reason)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if !strings.Contains(string(data), "edited concurrently") {
		t.Errorf("README = %q, want the concurrent edit left intact", data)
	}
}

// TestWriteRuleFileRefusesSecret: the rule write path refuses new
// content that matches a secret pattern: the target is left byte-
// identical and no backup is created.
func TestWriteRuleFileRefusesSecret(t *testing.T) {
	secret := "token = abcdef" + "123456"
	dir := t.TempDir()
	p := filepath.Join(dir, "CLAUDE.md")
	if err := os.WriteFile(p, []byte("current content\n"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	c := Change{
		ID:    "rule",
		File:  p,
		Edits: []Edit{{Old: "current content\n", New: "current content\n" + secret + "\n"}},
	}
	if _, reason := writeRuleFile(c); reason == "" {
		t.Fatal("writeRuleFile accepted new content that matches a secret pattern")
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "current content\n" {
		t.Errorf("target file was modified: %q", got)
	}
	if _, err := os.Stat(p + ".memorai-bak"); !os.IsNotExist(err) {
		t.Errorf("a refused write created a backup: %v", err)
	}
}

// TestCommitMessageRedactsSecretOld: the target repo's commit message
// is pushed history — a secret in the edit's old text (e.g. a value
// that was itself a credential, replaced by the change) must reach
// the log as [hidden], never as raw text.
func TestCommitMessageRedactsSecretOld(t *testing.T) {
	secret := "sk-" + strings.Repeat("a", 24)
	c := Change{
		ID:     "abcdef123456",
		FactID: "app.port",
		Edits:  []Edit{{Line: 1, Old: secret, New: "8080"}},
	}
	msg := commitMessage(c)
	if strings.Contains(msg, secret) {
		t.Errorf("commit message carries the secret old text: %q", msg)
	}
	if !strings.Contains(msg, "[hidden]") {
		t.Errorf("commit message = %q, want the secret old redacted to [hidden]", msg)
	}
}

func TestApproveRefusesHandEditedPending(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	// Repoint the second tracked file so that the pending change's
	// edit span (line 1, [15:18)) holds "1.0" there too: without a
	// fresh-plan check, approval would rewrite and commit it.
	mustWrite(t, filepath.Join(repoPath, "HISTORY.md"), "the app is now 1.0 x\n")
	git(t, repoPath, "add", "HISTORY.md")
	git(t, repoPath, "commit", "-m", "reword history")
	touchAgo(t, filepath.Join(repoPath, "HISTORY.md"), time.Hour, now)

	setFact(t, home, "1.1", now)
	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if _, _, err := Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	id := cs[0].ID

	// Hand-edit the pending JSON: point it at the other clean tracked
	// file.
	p := filepath.Join(home, "pending", id+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read pending: %v", err)
	}
	if !strings.Contains(string(data), `"file": "README.md"`) {
		t.Fatalf("pending JSON = %s, want it to name README.md", data)
	}
	mustWrite(t, p, strings.Replace(string(data), `"file": "README.md"`, `"file": "HISTORY.md"`, 1))

	before, err := os.ReadFile(filepath.Join(repoPath, "HISTORY.md"))
	if err != nil {
		t.Fatalf("read HISTORY: %v", err)
	}
	if err := Approve(home, id, now); err == nil {
		t.Fatal("Approve succeeded on a hand-edited pending file; want an error")
	}
	after, err := os.ReadFile(filepath.Join(repoPath, "HISTORY.md"))
	if err != nil {
		t.Fatalf("read HISTORY after approve: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("HISTORY.md was rewritten by approval of a hand-edited pending file")
	}
	if _, err := os.ReadFile(p); err != nil {
		t.Errorf("pending file %s was removed; a refused approval must keep it", p)
	}
}

func TestApproveRefusesStaleValue(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if _, _, err := Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	id := cs[0].ID
	original, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}

	// The fact moves on while the 1.1 change sits in the queue.
	setFact(t, home, "1.2", now)

	if err := Approve(home, id, now); err == nil {
		t.Fatal("Approve succeeded for a change whose value is no longer current; want an error")
	}
	got, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README after approve: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("README = %q, want it untouched (the 1.1 change is stale)", got)
	}
	if _, err := os.ReadFile(filepath.Join(home, "pending", id+".json")); err != nil {
		t.Error("the pending file was removed; a refused approval must keep it")
	}
}

func TestApplyQueuesStalePlan(t *testing.T) {
	home, _, repoPath := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)
	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	// The fact moves on before Apply runs, so the planned 1.1 change
	// is obsolete even though the key has graduated.
	setFact(t, home, "1.2", now)
	seed(t, home, 10, now)
	original, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}

	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 || len(queued) != 1 {
		t.Fatalf("Apply applied %d, queued %d; want 0, 1 (stale)", len(applied), len(queued))
	}
	if !strings.Contains(queued[0].Why, "stale: plan changed") {
		t.Errorf("queued Why = %q, want stale: plan changed", queued[0].Why)
	}
	got, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("README = %q, want it untouched (the 1.1 plan is stale)", got)
	}
}

func TestPlanDedupesDuplicateSpans(t *testing.T) {
	home, id, repoPath := newEnv(t)
	now := time.Now()
	// A second registration that matches the exact same span as the
	// first one (the literal "1.0" is the same 1.0).
	if err := facts.AddUse(home, "app.version", facts.Use{Repo: id, Path: "README.md", Pattern: `(?P<v>1\.0)`}); err != nil {
		t.Fatalf("facts.AddUse: %v", err)
	}
	setFact(t, home, "1.10", now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if len(cs[0].Edits) != 1 {
		t.Fatalf("change has %d edits, want 1 (the duplicate span deduped)", len(cs[0].Edits))
	}
	seed(t, home, 10, now)
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 1 || len(queued) != 0 {
		t.Fatalf("Apply applied %d, queued %d; want 1, 0", len(applied), len(queued))
	}
	readme, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if n := strings.Count(string(readme), "1.10"); n != 1 {
		t.Errorf("README has %d occurrences of 1.10, want exactly 1: %q", n, readme)
	}
	if strings.Contains(string(readme), "1.100") {
		t.Errorf("README = %q, want no corruption from a double-applied edit", readme)
	}
	if !strings.Contains(string(readme), "The app is on `1.10` ok") {
		t.Errorf("README = %q, want the single 1.10 registration", readme)
	}
}

func TestPlanOverlapQueues(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	repoPath := filepath.Join(t.TempDir(), "r")
	newRepo(t, repoPath, map[string]string{"README.md": "value 1.00 here\n"})
	id, err := repos.RootID(repoPath)
	if err != nil {
		t.Fatalf("repos.RootID: %v", err)
	}
	if err := repos.Save(home, []repos.Repo{{ID: id, Path: repoPath, Role: "docs"}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	// The fact is 9.9, so both copies drift: "1.0" [6:9) and "1.00"
	// [6:10) on line 1. The spans overlap, so no edit order can apply
	// both and the file must be queued.
	if _, err := facts.Set(home, facts.Fact{ID: "app.version", Kind: "version", Value: "9.9", Origin: "file"}, now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	if err := facts.AddUse(home, "app.version", facts.Use{Repo: id, Path: "README.md", Pattern: `value (?P<v>1\.0)`}); err != nil {
		t.Fatalf("facts.AddUse: %v", err)
	}
	if err := facts.AddUse(home, "app.version", facts.Use{Repo: id, Path: "README.md", Pattern: `(?P<v>1\.00)`}); err != nil {
		t.Fatalf("facts.AddUse: %v", err)
	}
	touchAgo(t, filepath.Join(repoPath, "README.md"), time.Hour, now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if len(cs[0].Edits) != 0 {
		t.Fatalf("change has %d edits, want none (overlapping registrations)", len(cs[0].Edits))
	}
	if cs[0].Why != "overlapping registrations" {
		t.Fatalf("Why = %q, want overlapping registrations", cs[0].Why)
	}

	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 || len(queued) != 1 {
		t.Fatalf("Apply applied %d, queued %d; want 0, 1", len(applied), len(queued))
	}
	if !strings.Contains(queued[0].Why, "overlapping registrations") {
		t.Errorf("queued Why = %q, want overlapping registrations", queued[0].Why)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if string(data) != "value 1.00 here\n" {
		t.Errorf("README = %q, want it untouched", data)
	}
}

func TestQueueHeldKeepsEditedPending(t *testing.T) {
	home, _, _ := newEnv(t)
	now := time.Now()
	setFact(t, home, "1.1", now)

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if _, _, err := Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	id := cs[0].ID
	p := filepath.Join(home, "pending", id+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read pending: %v", err)
	}
	// A human annotates the pending file while it waits.
	annotated := strings.Replace(string(data), `"why":`, `"human-note": "checked the diff", "why":`, 1)
	if annotated == string(data) {
		t.Fatalf("pending JSON has no \"why\" field to annotate: %s", data)
	}
	mustWrite(t, p, annotated)

	// Re-running the plan and apply must not clobber the annotation.
	cs, err = Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	if _, _, err := Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read pending: %v", err)
	}
	if !strings.Contains(string(after), `"human-note": "checked the diff"`) {
		t.Errorf("pending file lost the human annotation: %s", after)
	}
}

func TestApplyRefusesSwappedRepo(t *testing.T) {
	home, id, repoPath := newEnv(t)
	now := time.Now()
	// Swap the registered repo directory for a different repo that
	// happens to hold the same text at the same path: the recorded
	// path string is unchanged, only the root commit differs.
	other := filepath.Join(t.TempDir(), "o")
	newRepo(t, other, map[string]string{
		"README.md":  "The app is on `1.0` ok\n",
		"HISTORY.md": "swapped in\n",
	})
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove repo: %v", err)
	}
	if err := os.Rename(other, repoPath); err != nil {
		t.Fatalf("swap repo: %v", err)
	}
	touchAgo(t, filepath.Join(repoPath, "README.md"), time.Hour, now)

	setFact(t, home, "1.1", now)
	seed(t, home, 10, now)
	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 1 {
		t.Fatalf("Plan = %d changes, err %v; want 1", len(cs), err)
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 || len(queued) != 1 {
		t.Fatalf("Apply applied %d, queued %d; want 0, 1 (swapped repo)", len(applied), len(queued))
	}
	if !strings.Contains(queued[0].Why, "is not "+id) {
		t.Errorf("queued Why = %q, want it to name the identity mismatch (repo at %s is not %s)", queued[0].Why, repoPath, id)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if !strings.Contains(string(data), "`1.0`") {
		t.Errorf("the swapped repo was written: %q", data)
	}
}

func TestSyncRevertsSurfacesErrors(t *testing.T) {
	home, id, repoPath := newEnv(t)
	now := time.Now()
	// A second repo with a second registered copy, so the scan has two
	// outcomes to check: one whose repo breaks (error) and one that
	// really is reverted (must still be recorded).
	otherPath := filepath.Join(t.TempDir(), "o")
	newRepo(t, otherPath, map[string]string{"README.md": "The app is on `1.0` ok\n"})
	oid, err := repos.RootID(otherPath)
	if err != nil {
		t.Fatalf("repos.RootID: %v", err)
	}
	if err := repos.Save(home, []repos.Repo{
		{ID: id, Path: repoPath, Role: "docs"},
		{ID: oid, Path: otherPath, Role: "docs"},
	}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	touchAgo(t, filepath.Join(otherPath, "README.md"), time.Hour, now)
	if err := facts.AddUse(home, "app.version", facts.Use{Repo: oid, Path: "README.md", Pattern: "The app is on `(?P<v>[0-9.]+)` ok"}); err != nil {
		t.Fatalf("facts.AddUse: %v", err)
	}
	setFact(t, home, "1.1", now)
	// Both changes share one label key, so ten approvals graduate
	// both at once. (seed() expects a single change; seed by hand.)
	cs2, err := Plan(home, "app.version")
	if err != nil || len(cs2) != 2 {
		t.Fatalf("Plan = %d changes, err %v; want 2", len(cs2), err)
	}
	for i := 0; i < 10; i++ {
		if err := ledger.Append(home, ledger.Outcome{
			ChangeID: fmt.Sprintf("seed-%02d", i),
			Labels:   cs2[0].Labels,
			Decision: "approved",
			By:       "human",
			At:       now.Add(-time.Duration(i+1) * time.Hour),
			Repo:     cs2[0].Repo,
			Commit:   fmt.Sprintf("seedcommit%d", i),
		}); err != nil {
			t.Fatalf("ledger.Append: %v", err)
		}
	}

	cs, err := Plan(home, "app.version")
	if err != nil || len(cs) != 2 {
		t.Fatalf("Plan = %d changes, err %v; want 2", len(cs), err)
	}
	applied, queued, err := Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 2 || len(queued) != 0 {
		t.Fatalf("Apply applied %d, queued %d; want 2, 0", len(applied), len(queued))
	}
	outs, err := ledger.Load(home)
	if err != nil {
		t.Fatalf("ledger.Load: %v", err)
	}
	autoCommit := map[string]string{}
	for _, o := range outs {
		if o.Decision == "auto" {
			autoCommit[o.Repo] = o.Commit
		}
	}
	if len(autoCommit) != 2 {
		t.Fatalf("ledger has %d auto outcomes, want 2", len(autoCommit))
	}

	// Break the first repo for the scan: git can no longer read it.
	if err := os.RemoveAll(filepath.Join(repoPath, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}
	// The second repo really is reverted.
	git(t, otherPath, "revert", "--no-edit", autoCommit[oid])

	n, err := SyncReverts(home)
	if err == nil {
		t.Fatal("SyncReverts returned no error; want the RevertedBy failure of the broken repo")
	}
	if n != 1 {
		t.Errorf("SyncReverts = %d, want 1 (the real revert is still recorded)", n)
	}
	outs, err = ledger.Load(home)
	if err != nil {
		t.Fatalf("ledger.Load: %v", err)
	}
	reverted := 0
	for _, o := range outs {
		if o.Decision == "reverted" && o.Repo == oid {
			reverted++
		}
	}
	if reverted != 1 {
		t.Errorf("ledger has %d reverted outcomes for the second repo, want 1", reverted)
	}
}
