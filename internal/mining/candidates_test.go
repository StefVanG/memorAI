// Package mining's candidate tests (phase 2, task 3): a candidate
// becomes a mined review proposal — secrets dropped and counted
// first, scope from the session's directory, a stable mined.<slug>-
// <hash6> key, deduplicated against the mined table (a hash already
// present is never proposed again, whatever its state) and against
// the current records of the scope (a duplicate is stored, not
// proposed) — and the backfill stays idempotent, bounded by the
// mined queue cap and resumable.
package mining

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
)

// extractOpts is the run option the candidate tests use: extraction
// on, no source cap.
var extractOpts = Options{Extract: true}

// writeSession writes a session file at root/name carrying one user
// turn per line, under session id sid.
func writeSession(t *testing.T, root, name, sid string, lines []string) {
	t.Helper()
	var b strings.Builder
	for i, l := range lines {
		uuid := fmt.Sprintf("11111111-0000-4000-8000-%012d", i+1)
		ts := fmt.Sprintf("2026-01-02T09:00:%02d.000Z", i)
		b.WriteString(userLine(sid, uuid, ts, l))
		b.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(root, name), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// appendSessionLine appends one user turn to a session file.
func appendSessionLine(t *testing.T, root, name, sid, uuid, ts, text string) {
	t.Helper()
	p := filepath.Join(root, name)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(data, []byte(userLine(sid, uuid, ts, text)+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// openReviewItems lists the open review items, oldest first.
func openReviewItems(t *testing.T, d *db.DB) []review.Item {
	t.Helper()
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	return items
}

// minedStateOf returns the mined row's state for the review item.
func minedStateOf(t *testing.T, d *db.DB, itemID int64) string {
	t.Helper()
	var state string
	if err := d.SQL().QueryRow(`SELECT state FROM mined WHERE item_id=?`, itemID).Scan(&state); err != nil {
		t.Fatalf("mined row for item %d: %v", itemID, err)
	}
	return state
}

// minedCount counts the mined rows in state.
func minedCount(t *testing.T, d *db.DB, state string) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM mined WHERE state=?`, state).Scan(&n); err != nil {
		t.Fatalf("count mined: %v", err)
	}
	return n
}

// TestCandidateSecretDropped (design test 4, review focus 2): a
// canary secret in a user sentence never reaches the review item,
// the FTS index or the audit: the span is dropped and counted, and
// the candidate is stored with the span gone.
func TestCandidateSecretDropped(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	// The canary is built at runtime (the repo goes public): an
	// OpenAI-style key the certain patterns catch.
	const scheme = "sk-"
	tok := scheme + strings.Repeat("aB3x", 7)
	if !secrets.Contains(tok) {
		t.Fatalf("test canary %q is not caught by the secret patterns", tok)
	}
	sid := "bbbbbbbb-0000-4000-8000-000000000001"
	writeSession(t, root, "a.jsonl", sid, []string{
		"Remember: the rotation token is " + tok + " now.",
	})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 || rep.DroppedCertain != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed, 1 certain span dropped", rep)
	}

	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	it := items[0]
	if it.Proposer != review.MinerProposer {
		t.Errorf("proposer = %q, want %q", it.Proposer, review.MinerProposer)
	}
	if it.Record.Text != "Remember: the rotation token is [dropped] now." {
		t.Errorf("record text = %q, want the sentence with the span dropped", it.Record.Text)
	}
	if len(it.Record.Evidence) != 1 || strings.Contains(it.Record.Evidence[0].Quote, tok) {
		t.Errorf("evidence quote carries the canary: %+v", it.Record.Evidence)
	}
	// The stored proposal (the review_items column the decider is
	// shown) must not carry it either.
	var proposal string
	if err := d.SQL().QueryRow(`SELECT proposal FROM review_items WHERE id=?`, it.ID).Scan(&proposal); err != nil {
		t.Fatalf("read proposal: %v", err)
	}
	if strings.Contains(proposal, tok) {
		t.Error("the stored proposal carries the canary")
	}
	// The FTS index: the canary matches nothing.
	var fts int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM records_fts WHERE records_fts MATCH ?`, `"`+tok+`"`).Scan(&fts); err != nil {
		t.Fatalf("FTS search: %v", err)
	}
	if fts != 0 {
		t.Errorf("FTS matches the canary in %d row(s)", fts)
	}
	// The audit: no before or after field carries it.
	evs, err := d.Audit(context.Background(), 1000)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	for _, ev := range evs {
		if strings.Contains(ev.Before, tok) || strings.Contains(ev.After, tok) {
			t.Errorf("audit event %+v carries the canary", ev)
		}
	}
	// The coverage row counts the span.
	rows := coverageRows(t, d)
	for _, r := range rows {
		if r.DroppedCertain != 1 {
			t.Errorf("coverage row %s dropped_certain = %d, want 1", r.Source, r.DroppedCertain)
		}
	}
}

// TestMinedKeyWithSecretLikeSlug: the mined key is built from the
// user's own words, and a slug can form a secret pattern of its own
// (the word "sk" followed by dash-joined words looks like an
// openai-style key): the key must not match one, or the proposal is
// refused and the whole run aborts. Such a candidate falls back to
// the pattern-free key mined-<hash6> and is proposed as usual.
func TestMinedKeyWithSecretLikeSlug(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	sid := "cccccccc-0000-4000-8000-000000000003"
	const line = "Sk deploy rollback procedure always runs before release."
	writeSession(t, root, "c.jsonl", sid, []string{line})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill (the key would have matched a secret pattern): %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed", rep)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	if items[0].Record.Text != line {
		t.Errorf("record text = %q, want the sentence", items[0].Record.Text)
	}
	// The key carries no secret pattern and no slug: the fallback.
	if secrets.Contains(items[0].FactKey) {
		t.Errorf("key %q matches a secret pattern", items[0].FactKey)
	}
	if !strings.HasPrefix(items[0].FactKey, "mined-") {
		t.Errorf("key = %q, want the pattern-free mined- fallback", items[0].FactKey)
	}
}

// TestMinedHashCollisionStillProposed (Codex fix A.7): the mined
// identity is the full digest — the key only shows its first six hex
// chars — so two different statements that collide on the short hash
// are two different candidates: both are proposed, each under its
// own key (the first keeps the short-hash key, the second moves to
// the full-digest key), and re-runs stay no-ops.
func TestMinedHashCollisionStillProposed(t *testing.T) {
	// Force every mined hash to share its first six hex chars; the
	// full digest stays distinct per statement.
	old := minedHashFn
	minedHashFn = func(s string) string {
		sum := sha256.Sum256([]byte(s))
		full := hex.EncodeToString(sum[:])
		return "ab12cd" + full[6:]
	}
	t.Cleanup(func() { minedHashFn = old })

	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	const sid = "c8f1a2b4-3d5e-4f6a-8b7c-9d0e1f2a3b4c"
	const t1 = "Always run the tests before pushing code."
	const t2 = "Always run the tests before pushing binaries."
	writeSession(t, root, "s1.jsonl", sid, []string{t1, t2})

	now := testNow()
	rep, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 2 || rep.Proposed != 2 {
		t.Fatalf("report = %+v, want both colliding statements proposed", rep)
	}
	items := openReviewItems(t, d)
	if len(items) != 2 {
		t.Fatalf("open items = %d, want 2", len(items))
	}
	prefix := "mined.always-run-the-tests-before-ab12cd"
	var short, full string
	for _, it := range items {
		if !strings.HasPrefix(it.FactKey, prefix) {
			t.Fatalf("key %q does not start with %q", it.FactKey, prefix)
		}
		if len(it.FactKey) == len(prefix) {
			short = it.FactKey
		} else if len(it.FactKey) == len(prefix)+58 {
			full = it.FactKey
		} else {
			t.Fatalf("key %q has neither the short nor the full hash", it.FactKey)
		}
	}
	if short == "" || full == "" {
		t.Fatalf("keys = %q and %q, want one short-hash key and one full-digest key", short, full)
	}
	if n := minedCount(t, d, "open"); n != 2 {
		t.Errorf("open mined rows = %d, want 2 (distinct full digests)", n)
	}

	// A re-run proposes nothing: both digests are stored.
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Proposed != 0 {
		t.Errorf("run 2 proposed %d, want 0 (both digests are remembered)", rep2.Proposed)
	}
}

// TestMinedKeyOccupiedByCurrentRecord (Codex fix A.8): a mined
// proposal never targets a key memory already holds: when the
// current record of the same kind and scope sits on the candidate's
// key (its text necessarily differs — the same text is the step-2
// duplicate case), the candidate moves to the key carrying the full
// 64-hex digest; a proposal on the occupied key would overwrite the
// record's identity.
func TestMinedKeyOccupiedByCurrentRecord(t *testing.T) {
	old := minedHashFn
	minedHashFn = func(s string) string {
		sum := sha256.Sum256([]byte(s))
		full := hex.EncodeToString(sum[:])
		return "ab12cd" + full[6:]
	}
	t.Cleanup(func() { minedHashFn = old })

	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	now := testNow()
	const t1 = "Always run the tests before pushing code."
	const t2 = "Always run the tests before pushing binaries."
	// The current record holds the candidate's short-hash key,
	// under different text.
	h2 := minedHash("rule", "global", t2)
	key := minedKey(minedSlug(t2, "rule"), h2)
	if _, _, err := records.Add(d, "user", records.Record{
		Kind: "rule", Key: key, Scope: "global", Text: t1,
		SourceClass: "S1",
		Evidence: []facts.Evidence{{
			SourceClass: "S1", Kind: "statement", Summary: "the user decided",
		}},
	}, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}

	const sid = "c8f1a2b4-3d5e-4f6a-8b7c-9d0e1f2a3b4c"
	writeSession(t, root, "s1.jsonl", sid, []string{t2})

	rep, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want the candidate proposed under its own key", rep)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	if items[0].FactKey == key {
		t.Errorf("the proposal targets the key the current record holds: %q", items[0].FactKey)
	}
	if want := minedKeyFull(key, h2); items[0].FactKey != want {
		t.Errorf("FactKey = %q, want the full-digest key %q", items[0].FactKey, want)
	}
}

// TestBackfillIdempotentAndRejectedRemembered (review focus 3): a
// second run over unchanged history proposes nothing; a rejected
// candidate is remembered and never proposed again; a session that
// grew is re-read without duplicating what was already proposed.
func TestBackfillIdempotentAndRejectedRemembered(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	sidA := "aaaaaaaa-0000-4000-8000-000000000001"
	sidB := "bbbbbbbb-0000-4000-8000-000000000002"
	writeSession(t, root, "a.jsonl", sidA, []string{
		"Always run the tests in CI.",
		"Never hardcode credentials.",
	})
	writeSession(t, root, "b.jsonl", sidB, []string{
		"Remember the deploy order.",
		"We decided to use Postgres.",
	})
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Candidates != 4 || rep1.Proposed != 4 {
		t.Fatalf("run 1 report = %+v, want 4 candidates, 4 proposed", rep1)
	}
	items := openReviewItems(t, d)
	if len(items) != 4 {
		t.Fatalf("open items = %d, want 4", len(items))
	}

	// Reject one: the item closes, the mined row remembers it.
	if err := review.Reject(d, "user", "not a rule", items[0].ID, now); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if got := minedStateOf(t, d, items[0].ID); got != "rejected" {
		t.Fatalf("mined state after reject = %q, want rejected", got)
	}

	// Run 2: nothing changed: nothing is re-read, nothing proposed.
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Candidates != 0 || rep2.Proposed != 0 || rep2.Parsed != 0 {
		t.Fatalf("run 2 report = %+v, want nothing re-read, nothing proposed", rep2)
	}
	if items := openReviewItems(t, d); len(items) != 3 {
		t.Fatalf("open items after run 2 = %d, want 3 (the rejected one stays closed)", len(items))
	}

	// Grow a.jsonl with a new marked line: only it is proposed; the
	// two old candidates are known (one rejected) and are not
	// re-proposed.
	appendSessionLine(t, root, "a.jsonl", sidA,
		"11111111-0000-4000-8000-0000000000ff", "2026-01-02T09:05:00.000Z",
		"From now on, use tabs for config files.")
	rep3, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep3.Proposed != 1 || rep3.Candidates != 3 {
		t.Fatalf("run 3 report = %+v, want 3 candidates re-read, 1 proposed (the new one)", rep3)
	}
	if items := openReviewItems(t, d); len(items) != 4 {
		t.Fatalf("open items after run 3 = %d, want 4", len(items))
	}
	if n := minedCount(t, d, "rejected"); n != 1 {
		t.Errorf("rejected mined rows = %d, want 1 (the rejection is remembered)", n)
	}
}

// TestDuplicateOfExistingRecordNotProposed (review focus 3): a
// candidate whose normalized text equals a current record's
// normalized text in the same scope is stored as a mined duplicate
// and not proposed: mining never re-asks what memory already holds.
func TestDuplicateOfExistingRecordNotProposed(t *testing.T) {
	userHome, root, cfg, d := env(t)
	clearRoot(t, root)
	// A current rule with the same words as the session's sentence.
	if _, _, err := records.Add(d, "user", records.Record{
		Kind: "rule", Key: "style.tests", Scope: "global",
		Text: "Always run the tests", SourceClass: "S1",
		Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
	}, testNow()); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	sid := "cccccccc-0000-4000-8000-000000000001"
	writeSession(t, root, "a.jsonl", sid, []string{"Always run the tests."})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 0 {
		t.Fatalf("report = %+v, want 1 candidate, 0 proposed", rep)
	}
	if n := minedCount(t, d, "duplicate"); n != 1 {
		t.Errorf("mined duplicates = %d, want 1", n)
	}
	if items := openReviewItems(t, d); len(items) != 0 {
		t.Errorf("open items = %d, want 0", len(items))
	}
	// The source is covered: every candidate was handled (a
	// duplicate counts as handled).
	rows := coverageRows(t, d)
	for src, r := range rows {
		if r.State != "parsed" {
			t.Errorf("coverage row %s = %q, want parsed", src, r.State)
		}
	}
}

// TestQueueCapLeavesPending (review focus 4): with the mined queue
// full, the backfill stops proposing and leaves the remaining
// sources pending with reason queue full; a decision that frees a
// slot lets the next run resume, and the mined rows leave the open
// queue when their items are decided.
func TestQueueCapLeavesPending(t *testing.T) {
	userHome, root, cfg, d := env(t)
	cfg.MiningQueueMax = 2
	clearRoot(t, root)
	writeSession(t, root, "a.jsonl", "aaaaaaaa-0000-4000-8000-000000000001", []string{"Always run the tests in CI."})
	writeSession(t, root, "b.jsonl", "bbbbbbbb-0000-4000-8000-000000000002", []string{"Never hardcode credentials."})
	writeSession(t, root, "c.jsonl", "cccccccc-0000-4000-8000-000000000003", []string{"Remember the deploy order."})
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Proposed != 2 || rep1.Pending != 1 || rep1.Candidates != 3 {
		t.Fatalf("run 1 report = %+v, want 2 proposed, 1 pending, 3 candidates", rep1)
	}
	rows := coverageRows(t, d)
	var pendingN int
	for src, r := range rows {
		if r.State == "pending" {
			pendingN++
			if r.Reason != "queue full" {
				t.Errorf("pending row %s reason = %q, want queue full", src, r.Reason)
			}
		}
	}
	if pendingN != 1 {
		t.Fatalf("pending rows = %d, want 1", pendingN)
	}
	if n := minedCount(t, d, "open"); n != 2 {
		t.Fatalf("open mined = %d, want 2 (the cap)", n)
	}

	// The reviewer agent decides one mined item at once (machine
	// proposer: no waiting, even with the age fallback off).
	cfg.ReviewerAgent = "codex"
	cfg.ReviewFallbackMinutes = 0
	items := openReviewItems(t, d)
	if err := review.MayDecide(d, cfg, items[0], "codex", now); err != nil {
		t.Fatalf("MayDecide refused a fresh mined item: %v (machine proposers decide at once)", err)
	}
	if err := review.Approve(d, "codex", "checked the quote", items[0].ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if got := minedStateOf(t, d, items[0].ID); got != "approved" {
		t.Errorf("mined state after approve = %q, want approved", got)
	}

	// Run 2: one slot is free: the pending source is re-read and its
	// candidate proposed; the end state is complete.
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Proposed != 1 || rep2.Pending != 0 {
		t.Fatalf("run 2 report = %+v, want 1 proposed, nothing pending", rep2)
	}
	if n := minedCount(t, d, "open"); n != 2 {
		t.Errorf("open mined after run 2 = %d, want 2 (back at the cap)", n)
	}
	s, err := Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if !s.Complete {
		t.Errorf("coverage Complete = false, want true: %v", s.Why)
	}
}
