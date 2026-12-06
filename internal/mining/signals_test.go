// The mistake-signal tests (phase 2, task 5): a reverted commit, a
// superseded decision whose replacement carries a why_changed, and a
// rejected, non-mined review item with a reason each become a lesson
// candidate on the mined path — clean, hash, dedupe, queue cap,
// proposer memorai-mining. The repo reads are incremental (the
// previous branch tips as --not), rewrite-aware (a previous tip no
// longer an ancestor reads everything again) and bounded. Synthetic
// git fixtures in temp dirs only; the git identity comes from the
// environment, never the machine's config.
package mining

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// setTestIdentity pins the git identity and disables commit signing
// for the whole test, all through the environment, so the tests
// never depend on the machine's git config.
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

// testGit runs git in dir and returns its trimmed output, failing the
// test when the command does not exit zero.
func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// newRepo creates a git repo at dir on branch main with one initial
// commit.
func newRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "add", "-A")
	testGit(t, dir, "commit", "-m", "initial")
}

// gitAddCommit writes file with content and commits it, returning
// the commit's sha.
func gitAddCommit(t *testing.T, dir, file, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "add", "-A")
	testGit(t, dir, "commit", "-m", msg)
	return testGit(t, dir, "rev-parse", "HEAD")
}

// gitRevert reverts sha with a reason line: a revert commit whose
// body is git's pointer line plus "the change was wrong" (phase 2,
// fixes D: a plain no-edit revert's body is the pointer line only,
// and a revert without a reason is no lesson — see
// TestRevertWithoutReasonSkipped).
func gitRevert(t *testing.T, dir, sha string) {
	t.Helper()
	testGit(t, dir, "revert", "--no-commit", sha)
	testGit(t, dir, "commit", "-m", "Revert the broken change",
		"-m", "This reverts commit "+sha+".", "-m", "the change was wrong")
}

// gitHead is the repo's HEAD sha.
func gitHead(t *testing.T, dir string) string {
	t.Helper()
	return testGit(t, dir, "rev-parse", "HEAD")
}

// trackRepo stores the fixture repo in the repos table under its
// root-commit identity and returns the id.
func trackRepo(t *testing.T, d *db.DB, dir string) string {
	t.Helper()
	id := testGit(t, dir, "rev-list", "--max-parents=0", "HEAD")
	if err := repos.Save(d, "test", []repos.Repo{{ID: id, Name: "fixture", Path: dir}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	return id
}

// repoTipsSetting reads the stored tips of one repo ("" when absent).
func repoTipsSetting(t *testing.T, d *db.DB, repoID string) string {
	t.Helper()
	var v string
	if err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key=?`, "repo_tips:"+repoID).Scan(&v); err != nil {
		if err.Error() == "sql: no rows in result set" {
			return ""
		}
		t.Fatalf("read the stored tips of %s: %v", repoID, err)
	}
	return v
}

// TestRevertBecomesLesson: a git revert in a tracked repo becomes a
// lesson candidate — tried is the reverted commit's subject, outcome
// reverted, the scope is the repo, and both commits are the
// repo_commit evidence. A re-run over the unchanged repo proposes
// nothing.
func TestRevertBecomesLesson(t *testing.T) {
	setTestIdentity(t)
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	repoDir := t.TempDir()
	newRepo(t, repoDir)
	shaB := gitAddCommit(t, repoDir, "feature.txt", "the feature\n", "add the feature")
	gitRevert(t, repoDir, shaB)
	id := trackRepo(t, d, repoDir)
	now := testNow()

	rep, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed", rep)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	it := items[0]
	if it.Target != "lesson" || it.Proposer != review.MinerProposer {
		t.Fatalf("item = target %s by %s, want a lesson by the miner", it.Target, it.Proposer)
	}
	if it.Record.Text != "add the feature" {
		t.Errorf("tried = %q, want the reverted commit's subject", it.Record.Text)
	}
	if it.Record.Outcome != "reverted" {
		t.Errorf("outcome = %q, want reverted", it.Record.Outcome)
	}
	if it.Record.Reason != "the change was wrong" {
		t.Errorf("reason = %q, want the fixture's reason line (the pointer line is not a reason)", it.Record.Reason)
	}
	if it.Record.Scope != "repo:"+id {
		t.Errorf("scope = %q, want repo:<id>", it.Record.Scope)
	}
	// Both commits as repo_commit evidence: the reverted one, then
	// the revert.
	shaRevert := gitHead(t, repoDir)
	if len(it.Record.Evidence) != 2 {
		t.Fatalf("evidence = %d entries, want 2 (both commits)", len(it.Record.Evidence))
	}
	ev0, ev1 := it.Record.Evidence[0], it.Record.Evidence[1]
	if ev0.Kind != "repo_commit" || ev0.RepoID != id || ev0.Fingerprint != shaB {
		t.Errorf("evidence 1 = %+v, want the reverted commit", ev0)
	}
	if ev1.Kind != "repo_commit" || ev1.RepoID != id || ev1.Fingerprint != shaRevert {
		t.Errorf("evidence 2 = %+v, want the revert commit", ev1)
	}
	// The coverage row: parsed, one unit (the revert), and the tips
	// stored for the incremental read.
	rows := coverageRows(t, d)
	r := rows["repo:"+id]
	if r.State != "parsed" || r.Units != 1 || r.Candidates != 1 {
		t.Errorf("coverage row = %+v, want parsed with 1 unit", r)
	}
	if v := repoTipsSetting(t, d, id); v == "" {
		t.Error("the repo's tips are not stored in settings")
	}

	// A re-run over the unchanged repo proposes nothing.
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Candidates != 0 || rep2.Proposed != 0 || rep2.Parsed != 0 {
		t.Errorf("run 2 report = %+v, want nothing re-read, nothing proposed", rep2)
	}
}

// TestRevertWithoutReasonSkipped (phase 2, fixes D): a plain git
// revert — the no-edit default, whose body is the pointer line only
// — carries no reason and is no lesson: it is skipped and counted
// under revert_no_reason, and the run proposes nothing.
func TestRevertWithoutReasonSkipped(t *testing.T) {
	setTestIdentity(t)
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	repoDir := t.TempDir()
	newRepo(t, repoDir)
	shaB := gitAddCommit(t, repoDir, "feature.txt", "the feature\n", "add the feature")
	testGit(t, repoDir, "revert", "--no-edit", shaB) // body: the pointer line only
	id := trackRepo(t, d, repoDir)
	now := testNow()

	rep, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 0 || rep.Proposed != 0 {
		t.Fatalf("report = %+v, want no candidate, no proposal (the revert has no reason)", rep)
	}
	if n := rep.TurnSkips["revert_no_reason"]; n != 1 {
		t.Errorf("TurnSkips[revert_no_reason] = %d, want 1", n)
	}
	if n := len(openReviewItems(t, d)); n != 0 {
		t.Fatalf("open items = %d, want 0", n)
	}
	// The coverage row is still parsed: the revert was read, and
	// the tips stored, so a re-run reads nothing.
	rows := coverageRows(t, d)
	if r := rows["repo:"+id]; r.State != "parsed" || r.Units != 0 {
		t.Errorf("coverage row = %+v, want parsed with 0 units (the revert was skipped)", r)
	}
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Candidates != 0 || rep2.Proposed != 0 || rep2.Parsed != 0 {
		t.Errorf("run 2 report = %+v, want nothing re-read, nothing proposed", rep2)
	}
}

// TestReappliedRevertSkipped (phase 2, fixes D): a revert that
// another commit in the same walk reverts — the "This reverts commit
// <revert sha>" of a revert-of-a-revert — was undone again: the
// mistake stands corrected, and the first revert is skipped and
// counted under revert_reapplied. The second revert keeps its
// lesson, whose tried is the first revert's subject.
func TestReappliedRevertSkipped(t *testing.T) {
	setTestIdentity(t)
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	repoDir := t.TempDir()
	newRepo(t, repoDir)
	shaB := gitAddCommit(t, repoDir, "feature.txt", "the feature\n", "add the feature")
	gitRevert(t, repoDir, shaB) // R: reverts B, with a reason
	shaR := gitHead(t, repoDir)
	gitRevert(t, repoDir, shaR) // R2: reverts R, with a reason
	id := trackRepo(t, d, repoDir)
	now := testNow()

	rep, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed (only the standing revert)", rep)
	}
	if n := rep.TurnSkips["revert_reapplied"]; n != 1 {
		t.Errorf("TurnSkips[revert_reapplied] = %d, want 1 (the undone revert)", n)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	it := items[0]
	if it.Target != "lesson" || it.Record.Text != "Revert the broken change" {
		t.Errorf("item = target %s tried %q, want the second revert's lesson (tried: the first revert's subject)", it.Target, it.Record.Text)
	}
	// The coverage row counts only the kept revert.
	rows := coverageRows(t, d)
	if r := rows["repo:"+id]; r.State != "parsed" || r.Units != 1 {
		t.Errorf("coverage row = %+v, want parsed with 1 unit (the standing revert)", r)
	}
}

// TestRevertIncrementalAndRewrite: the first run reads all history;
// a later run passes the previous tips as --not and finds only the
// new reverts; a rewrite (a previous tip no longer an ancestor)
// reads everything again, and the dedupe keeps the re-read safe.
func TestRevertIncrementalAndRewrite(t *testing.T) {
	setTestIdentity(t)
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	repoDir := t.TempDir()
	newRepo(t, repoDir) // A
	shaB := gitAddCommit(t, repoDir, "b.txt", "b\n", "add b")
	gitRevert(t, repoDir, shaB) // main: A B R1
	trackRepo(t, d, repoDir)
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Proposed != 1 {
		t.Fatalf("run 1 proposed %d, want 1 (the revert of b)", rep1.Proposed)
	}

	// A new commit and its revert: the incremental read finds the
	// new revert only; the old one is deduped.
	shaC := gitAddCommit(t, repoDir, "c.txt", "c\n", "add c")
	gitRevert(t, repoDir, shaC) // main: A B R1 C R2
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Candidates != 1 || rep2.Proposed != 1 {
		t.Fatalf("run 2 report = %+v, want the new revert only", rep2)
	}
	if n := len(openReviewItems(t, d)); n != 2 {
		t.Fatalf("open items = %d, want 2", n)
	}

	// A rewrite: main is reset back to B and grows another way —
	// the previous tip (R2) is no longer an ancestor of the new tip
	// (R3), so the run reads everything again; the reverts of the
	// new history are proposed, the ones mined in earlier runs are
	// deduped, and the rewritten-away commits are simply gone from
	// the branches (their mined rows stay remembered).
	testGit(t, repoDir, "reset", "--hard", shaB)
	shaD := gitAddCommit(t, repoDir, "d.txt", "d\n", "add d")
	gitRevert(t, repoDir, shaD) // main: A B D R3
	rep3, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep3.Candidates != 1 || rep3.Proposed != 1 {
		t.Fatalf("run 3 report = %+v, want the full re-read (one revert in the new history) with 1 new proposal", rep3)
	}
	if n := len(openReviewItems(t, d)); n != 3 {
		t.Fatalf("open items = %d, want 3 (the rewritten-away reverts are remembered)", n)
	}
}

// TestRewriteDetected (phase 2, task 5): a stored tip that is no
// longer an ancestor of the current tips (a rewrite) is detected as
// one — logArgsFor says errRewrite and the run re-reads everything
// — while a forward move of the same branch keeps the incremental
// --not range.
func TestRewriteDetected(t *testing.T) {
	setTestIdentity(t)
	_, _, _, d := env(t)
	repoDir := t.TempDir()
	newRepo(t, repoDir) // A
	shaB := gitAddCommit(t, repoDir, "b.txt", "b\n", "add b")
	gitRevert(t, repoDir, shaB) // main: A B R1
	r1 := gitHead(t, repoDir)
	id := trackRepo(t, d, repoDir)
	// Store the tips of the current state, as a parsed run would.
	tips, _, err := repoTips(repoDir)
	if err != nil {
		t.Fatalf("repoTips: %v", err)
	}
	b, err := json.Marshal(tips)
	if err != nil {
		t.Fatalf("marshal tips: %v", err)
	}
	if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(
			`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			tipsKey(id), string(b)); err != nil {
			return nil, err
		}
		return []db.Event{{Actor: "test", Op: "test", Table: "settings", RecordID: tipsKey(id), After: string(b)}}, nil
	}); err != nil {
		t.Fatalf("store the tips: %v", err)
	}

	// A forward move of the same branch: the stored tip is still an
	// ancestor — the incremental range is kept.
	gitAddCommit(t, repoDir, "c.txt", "c\n", "add c") // main: A B R1 C
	tips3, _, err := repoTips(repoDir)
	if err != nil {
		t.Fatalf("repoTips (after forward move): %v", err)
	}
	not, err := logArgsFor(d, id, repoDir, tips3)
	if err != nil {
		t.Fatalf("logArgsFor after a forward move = %v, want nil", err)
	}
	if len(not) != 1 || not[0] != r1 {
		t.Fatalf("not = %v, want the stored tip %s only", not, r1)
	}

	// A rewrite: main is reset to the initial commit — the stored
	// tip (R1) is no longer an ancestor of the new tip (A).
	testGit(t, repoDir, "reset", "--hard", testGit(t, repoDir, "rev-list", "--max-parents=0", "HEAD"))
	tips2, _, err := repoTips(repoDir)
	if err != nil {
		t.Fatalf("repoTips (after rewrite): %v", err)
	}
	if _, err := logArgsFor(d, id, repoDir, tips2); !errors.Is(err, errRewrite) {
		t.Fatalf("logArgsFor after a rewrite = %v, want errRewrite", err)
	}
}

// TestRevertOnOtherBranch: git log --branches reads every branch, so
// a revert on a non-default branch is found; a later run whose only
// change is a new commit on another branch proposes nothing.
func TestRevertOnOtherBranch(t *testing.T) {
	setTestIdentity(t)
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	repoDir := t.TempDir()
	newRepo(t, repoDir) // main: A
	testGit(t, repoDir, "checkout", "-b", "fix")
	shaB := gitAddCommit(t, repoDir, "b.txt", "b\n", "add b")
	gitRevert(t, repoDir, shaB) // fix: A B R
	id := trackRepo(t, d, repoDir)
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Candidates != 1 || rep1.Proposed != 1 {
		t.Fatalf("run 1 report = %+v, want the revert on the other branch", rep1)
	}
	// Both branch tips are stored for the incremental read.
	tips := repoTipsSetting(t, d, id)
	if !strings.Contains(tips, "refs/heads/fix") || !strings.Contains(tips, "refs/heads/main") {
		t.Errorf("stored tips = %q, want both branch tips", tips)
	}

	testGit(t, repoDir, "checkout", "main")
	gitAddCommit(t, repoDir, "c.txt", "c\n", "add c") // main: A C
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Candidates != 0 || rep2.Proposed != 0 {
		t.Fatalf("run 2 report = %+v, want nothing (the new commit is not a revert)", rep2)
	}
	if n := len(openReviewItems(t, d)); n != 1 {
		t.Fatalf("open items = %d, want 1", n)
	}
}

// TestGitEnvIgnoresTrace (Codex fix A.4): the mining git runs with a
// controlled environment, never the inherited one — a GIT_TRACE set
// in the parent environment must not make a run write a trace file:
// the inherited environment is not part of a read-only, bounded
// run.
func TestGitEnvIgnoresTrace(t *testing.T) {
	setTestIdentity(t)
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	repoDir := t.TempDir()
	newRepo(t, repoDir)
	shaB := gitAddCommit(t, repoDir, "feature.txt", "the feature\n", "add the feature")
	gitRevert(t, repoDir, shaB)
	trackRepo(t, d, repoDir)

	trace := filepath.Join(t.TempDir(), "trace.log")
	t.Setenv("GIT_TRACE", trace)

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want the revert proposed (the git scan ran)", rep)
	}
	if _, err := os.Stat(trace); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the git run wrote a trace file at %s: the environment is inherited, not controlled", trace)
	}
}

// TestSupersededDecisionBecomesLesson: a decision superseded by a
// replacement that carries a why_changed becomes a lesson — tried is
// the old choice, outcome names the replacement, the reason is the
// why_changed, and the old row's evidence is copied as-is.
func TestSupersededDecisionBecomesLesson(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	now := testNow()
	if _, _, err := records.Add(d, "user", records.Record{
		Kind: "decision", Key: "db.engine", Scope: "global",
		Text: "use Postgres", Question: "which database engine",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the user decided"}},
	}, now); err != nil {
		t.Fatalf("records.Add (first): %v", err)
	}
	if _, _, err := records.Add(d, "user", records.Record{
		Kind: "decision", Key: "db.engine", Scope: "global",
		Text: "use SQLite", Question: "which database engine",
		WhyChanged:  "the load test failed on Postgres",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the user decided again"}},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("records.Add (second): %v", err)
	}

	rep, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed", rep)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	it := items[0]
	if it.Target != "lesson" || it.Proposer != review.MinerProposer {
		t.Fatalf("item = target %s by %s, want a lesson by the miner", it.Target, it.Proposer)
	}
	if it.Record.Text != "use Postgres" {
		t.Errorf("tried = %q, want the old choice", it.Record.Text)
	}
	if it.Record.Outcome != "replaced by: use SQLite" {
		t.Errorf("outcome = %q, want replaced by: use SQLite", it.Record.Outcome)
	}
	if it.Record.Reason != "the load test failed on Postgres" {
		t.Errorf("reason = %q, want the why_changed", it.Record.Reason)
	}
	// The old row's evidence, copied as-is.
	if len(it.Record.Evidence) != 1 || it.Record.Evidence[0].Summary != "the user decided" {
		t.Errorf("evidence = %+v, want the old row's statement", it.Record.Evidence)
	}

	// A re-run proposes nothing (the hash is stored).
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Proposed != 0 {
		t.Errorf("run 2 proposed %d, want 0 (deduped)", rep2.Proposed)
	}
}

// TestStoreLessonsAreCleaned (Codex fix A.1): every store-derived
// lesson text is re-cleaned before it is hashed and proposed — the
// store is hand-editable, and a rejected item's reason is not
// cleaned at its own write — and the drop counts fold into the
// report like every other source.
func TestStoreLessonsAreCleaned(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	now := testNow()
	// The canary is built at runtime (the repo goes public): 32
	// distinct chars mixing upper, lower and digits (H = log2(32) =
	// 5.0, above the 4.3 floor), out of context — the uncertain
	// class the task 1 tests use.
	tok := "ABCDEFGH" + "abcdefghijkl" + "mnop" + "23456789"
	if len(tok) != 32 {
		t.Fatalf("canary is %d chars, want 32", len(tok))
	}
	it, err := review.ProposeRecord(d, store.Config{}, "mcp-client", records.Record{
		Kind: "rule", Key: "style.imports", Scope: "global",
		Text:        "Group imports by vendor",
		SourceClass: "S1",
		Evidence: []facts.Evidence{{
			SourceClass: "S1", Kind: "statement",
			Summary: "the client proposed it", Quote: "Group imports by vendor",
		}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := review.Reject(d, "user", "the checksum was "+tok, it.ID, now.Add(time.Hour)); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	rep, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed", rep)
	}
	if rep.DroppedUncertain != 1 {
		t.Errorf("DroppedUncertain = %d, want 1 (the token in the reject reason)", rep.DroppedUncertain)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	li := items[0]
	if li.Target != "lesson" {
		t.Fatalf("item = target %s, want a lesson", li.Target)
	}
	if strings.Contains(li.Record.Reason, tok) {
		t.Errorf("lesson reason still carries the token: %q", li.Record.Reason)
	}
	if !strings.Contains(li.Record.Reason, "[dropped]") {
		t.Errorf("lesson reason = %q, want the dropped span marked", li.Record.Reason)
	}
}

// TestStoreLessonScanQueueFullIsPending (Codex fix A.2): a store-level
// lesson scan that stops at the queue cap leaves the coverage
// incomplete — the unfinished scans are stored in settings
// (backfill_store_pending), and the verdict names each of them; a
// later run that completes both scans leaves the setting empty and
// the coverage complete.
func TestStoreLessonScanQueueFullIsPending(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	cfg.MiningQueueMax = 1
	now := testNow()
	// Two superseded decisions, each with a why_changed on the
	// replacement: two lesson candidates for one queue slot.
	for i, pair := range []struct{ old, new, why string }{
		{"use Postgres", "use SQLite", "the load test failed on Postgres"},
		{"use Redis", "use SQLite", "the vendor closed"},
	} {
		key := "db.engine"
		if i == 1 {
			key = "app.cache"
		}
		if _, _, err := records.Add(d, "user", records.Record{
			Kind: "decision", Key: key, Scope: "global",
			Text: pair.old, Question: "which engine",
			SourceClass: "S1",
			Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the user decided"}},
		}, now.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatalf("records.Add (old %s): %v", key, err)
		}
		if _, _, err := records.Add(d, "user", records.Record{
			Kind: "decision", Key: key, Scope: "global",
			Text: pair.new, Question: "which engine",
			WhyChanged:  pair.why,
			SourceClass: "S1",
			Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the user decided again"}},
		}, now.Add(time.Duration(i+1)*time.Hour)); err != nil {
			t.Fatalf("records.Add (new %s): %v", key, err)
		}
	}

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now.Add(4*time.Hour))
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Candidates != 2 || rep1.Proposed != 1 {
		t.Fatalf("run 1 report = %+v, want 2 candidates, 1 proposed (the queue cap is 1)", rep1)
	}
	if got := setting(t, d, "backfill_store_pending"); got != "superseded-decisions,rejected-items" {
		t.Errorf("backfill_store_pending = %q, want both scans named (the first stopped at the cap, the second never ran)", got)
	}
	s, err := Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if s.Complete {
		t.Fatal("Complete = true, want false (a store scan stopped at the queue cap)")
	}
	if len(s.Why) != 2 || s.Why[0] != "pending: store scan superseded-decisions (queue full)" ||
		s.Why[1] != "pending: store scan rejected-items (queue full)" {
		t.Errorf("Why = %v, want the two unfinished store scans named", s.Why)
	}

	// Free a slot: the open mined item is decided...
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	if err := review.Reject(d, "codex", "not needed", items[0].ID, now.Add(5*time.Hour)); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	// ...and the second run completes both scans: it proposes the
	// second decision, clears the setting and the coverage is
	// complete.
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(6*time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Proposed != 1 {
		t.Fatalf("run 2 report = %+v, want the second decision proposed", rep2)
	}
	if got := setting(t, d, "backfill_store_pending"); got != "" {
		t.Errorf("backfill_store_pending = %q, want empty (both scans finished)", got)
	}
	s2, err := Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage (run 2): %v", err)
	}
	if !s2.Complete || len(s2.Why) != 0 {
		t.Errorf("coverage after run 2: Complete = %v, Why = %v, want complete", s2.Complete, s2.Why)
	}
}

// TestRejectedItemBecomesLesson: a rejected review item that is not
// a mined one, with a reject reason, becomes a lesson — the proposed
// text was tried, it was rejected, and why. A mined rejection stays
// remembered the same way (its hash is stored, never re-proposed).
func TestRejectedItemBecomesLesson(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	now := testNow()
	it, err := review.ProposeRecord(d, store.Config{}, "mcp-client", records.Record{
		Kind: "rule", Key: "style.imports", Scope: "global",
		Text:        "Group imports by vendor",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the client proposed it"}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := review.Reject(d, "user", "not a rule we need", it.ID, now); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	rep, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed", rep)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	li := items[0]
	if li.Target != "lesson" || li.Proposer != review.MinerProposer {
		t.Fatalf("item = target %s by %s, want a lesson by the miner", li.Target, li.Proposer)
	}
	if li.Record.Text != "Group imports by vendor" {
		t.Errorf("tried = %q, want the proposed text", li.Record.Text)
	}
	if li.Record.Outcome != "rejected" {
		t.Errorf("outcome = %q, want rejected", li.Record.Outcome)
	}
	if li.Record.Reason != "not a rule we need" {
		t.Errorf("reason = %q, want the reject reason", li.Record.Reason)
	}
	if li.Record.Scope != "global" {
		t.Errorf("scope = %q, want the item's scope", li.Record.Scope)
	}
	if len(li.Record.Evidence) != 1 || li.Record.Evidence[0].Summary != "the client proposed it" {
		t.Errorf("evidence = %+v, want the proposal's evidence", li.Record.Evidence)
	}

	// A re-run proposes nothing (the hash is stored).
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Proposed != 0 {
		t.Errorf("run 2 proposed %d, want 0 (deduped)", rep2.Proposed)
	}
}
