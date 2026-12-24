// Package review tests: review items in the database replace the
// pending-facts files (phase 0, task 4). An agent's proposal is a row
// a human decides through the CLI; approving sets the fact and closes
// the item in one write (design §3), the proposer can never approve
// its own change, and decided items are kept forever (design §4).
package review

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

// newDB opens a fresh database for the test and closes it on cleanup.
func newDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(t.TempDir() + "/memorai.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// proposedFact builds the fact the MCP server proposes for key: source
// class S3 (mined, a candidate only) with one statement evidence.
func proposedFact(key, value, summary string) facts.Fact {
	return facts.Fact{
		Key:         key,
		Kind:        "service",
		Value:       value,
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: summary}},
	}
}

// mustPropose stores the proposal and fails the test on error.
func mustPropose(t *testing.T, d *db.DB, cfg store.Config, proposer string, f facts.Fact, now time.Time) Item {
	t.Helper()
	it, err := Propose(d, cfg, proposer, f, now)
	if err != nil {
		t.Fatalf("Propose %s: %v", f.Key, err)
	}
	return it
}

// statedFact is a stored fact: source class S1 with one statement
// evidence.
func statedFact(key, value string) facts.Fact {
	return facts.Fact{
		Key:         key,
		Kind:        "service",
		Value:       value,
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
	}
}

// TestProposeThenApproveSetsFactAndClosesItem: the happy path. A
// proposal by mcp, a decision by the user: the fact is set with the
// S3 source class kept, the item closes, and the fact insert and the
// item update commit in one write — their audit rows carry the same
// timestamp (design §3).
func TestProposeThenApproveSetsFactAndClosesItem(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

	if err := Approve(d, "user", "checked notes.txt", it.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "9090" {
		t.Fatalf("fact value = %q, want 9090", f.Value)
	}
	if f.SourceClass != "S3" {
		t.Fatalf("fact source class = %q, want S3", f.SourceClass)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "approved" {
		t.Fatalf("item state = %q, want approved", got.State)
	}
	if got.DecidedBy != "user" || got.Checked != "checked notes.txt" {
		t.Fatalf("item decided_by %q checked %q, want user / checked notes.txt", got.DecidedBy, got.Checked)
	}
	// The fact insert and the item update are audit rows of the same
	// write, so they carry the same at.
	rows, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	var factAt, itemAt string
	for _, r := range rows {
		switch {
		case r.Table == "facts" && r.Op == "set":
			factAt = r.At
		case r.Table == "review_items" && r.Op == "approve":
			itemAt = r.At
		}
	}
	if factAt == "" || itemAt == "" {
		t.Fatalf("audit has fact insert at %q and item update at %q; want both present", factAt, itemAt)
	}
	if factAt != itemAt {
		t.Fatalf("fact insert at %s and item update at %s, want one write (same at)", factAt, itemAt)
	}
}

// TestSecondOpenProposalRefused: an open item for the same key refuses
// a second proposal with the exact error text the CLI and the MCP
// server show, and the first proposal stays unchanged.
func TestSecondOpenProposalRefused(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	first := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "first guess"), now)

	_, err := Propose(d, store.Config{}, "mcp", proposedFact("app.port", "7070", "second guess"), now)
	if err == nil {
		t.Fatal("second Propose succeeded, want a refusal")
	}
	want := "memorai: a proposal for app.port is already pending; ask the user to approve or reject it first"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	got, gerr := Get(d, first.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.Proposal.Value != "9090" || got.Proposal.Evidence[0].Summary != "first guess" {
		t.Fatalf("first proposal changed: value %q summary %q, want 9090 / first guess",
			got.Proposal.Value, got.Proposal.Evidence[0].Summary)
	}
}

// TestProposerCannotApprove: the proposer of a change cannot approve
// it — an agent can never approve its own proposal. The item stays
// open and the fact is never set.
func TestProposerCannotApprove(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

	err := Approve(d, "mcp", "checked notes.txt", it.ID, now)
	if err == nil {
		t.Fatal("Approve by the proposer succeeded, want a refusal")
	}
	want := "memorai: the proposer of a change cannot approve it"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	got, gerr := Get(d, it.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open (the refusal changes nothing)", got.State)
	}
	if _, gerr := facts.Get(d, "app.port"); !facts.IsNoFact(gerr) {
		t.Fatalf("the fact was set by a refused approval (err %v)", gerr)
	}
}

// TestApproveRefusesWhenFactMoved: the proposal freezes the fact's
// value at proposal time (base value). When the fact has moved on
// since, the approval is refused — the human must approve the value
// they were shown, not a stale base.
func TestApproveRefusesWhenFactMoved(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	if _, err := facts.Set(d, "cli", statedFact("app.port", "8080"), now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)
	if it.BaseValue != "8080" {
		t.Fatalf("base value = %q, want 8080 (the value at proposal time)", it.BaseValue)
	}
	// The fact moves on after the proposal.
	if _, err := facts.Set(d, "cli", statedFact("app.port", "8081"), now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}

	err := Approve(d, "user", "checked notes.txt", it.ID, now)
	if err == nil {
		t.Fatal("Approve accepted a proposal whose base value is stale, want a refusal")
	}
	want := "memorai: the fact changed since this proposal; reject it and propose again"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	f, gerr := facts.Get(d, "app.port")
	if gerr != nil {
		t.Fatalf("facts.Get: %v", gerr)
	}
	if f.Value != "8081" {
		t.Fatalf("fact value = %q, want the unchanged 8081", f.Value)
	}
}

// TestApproveRevalidatesStoredProposal: the proposal column is
// editable by hand outside Propose's checks (the store is a file on
// disk), so Approve must re-run facts.Validate on the stored proposal
// before setting the fact: a secret planted in it must not become a
// stored fact (design §8). The refusal changes nothing — no fact,
// item still open.
func TestApproveRevalidatesStoredProposal(t *testing.T) {
	path := t.TempDir() + "/memorai.db"
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	now := time.Now()
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

	// A hand edit puts a secret value into the stored proposal: a
	// plain database/sql connection to the file, simulating an edit
	// made outside review.Propose's secret checks.
	secret := "sk-" + strings.Repeat("a", 24)
	proposal, err := json.Marshal(proposedFact("app.port", secret, "guessed in session"))
	if err != nil {
		t.Fatalf("marshal proposal: %v", err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.Exec(`UPDATE review_items SET proposal=? WHERE id=?`, string(proposal), it.ID); err != nil {
		t.Fatalf("hand-edit proposal: %v", err)
	}

	err = Approve(d, "user", "checked notes.txt", it.ID, now)
	if err == nil {
		t.Fatal("Approve accepted a stored proposal carrying a secret, want the secret refusal")
	}
	if !strings.Contains(err.Error(), "value matches a secret pattern") {
		t.Fatalf("error %q does not name the field", err)
	}
	// The fact is unchanged...
	if _, gerr := facts.Get(d, "app.port"); !facts.IsNoFact(gerr) {
		t.Fatalf("the fact was set by a refused approval (err %v)", gerr)
	}
	// ...and the item is still open for the human's decision.
	got, gerr := Get(d, it.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open (a refused approval changes nothing)", got.State)
	}
}

// TestRejectedItemsAreKept: a rejection closes the queue for the key
// but the item is kept forever with the reason (design §4: decide,
// never delete) — Open is empty, Get still returns it.
func TestRejectedItemsAreKept(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

	if err := Reject(d, "user", "not now", it.ID, now); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	open, err := Open(d)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(open) != 0 {
		t.Fatalf("Open = %d items, want none", len(open))
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "rejected" {
		t.Fatalf("item state = %q, want rejected", got.State)
	}
	if got.Checked != "not now" {
		t.Fatalf("item checked = %q, want the rejection reason", got.Checked)
	}
}

// TestDecideRefusesNonOpenItem: deciding an item that is not open is
// refused and names its state, in both directions — approving a
// rejected item and rejecting an approved one.
func TestDecideRefusesNonOpenItem(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)
	if err := Reject(d, "user", "no", it.ID, now); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	err := Approve(d, "user", "checked notes.txt", it.ID, now)
	if err == nil {
		t.Fatal("Approve of a rejected item succeeded, want a refusal")
	}
	want := "memorai: fact-" + strconv.FormatInt(it.ID, 10) + " is not open (rejected)"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}

	other := mustPropose(t, d, store.Config{}, "mcp", proposedFact("other.key", "1", "guessed"), now)
	if err := Approve(d, "user", "checked notes.txt", other.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	err = Reject(d, "user", "no", other.ID, now)
	if err == nil {
		t.Fatal("Reject of an approved item succeeded, want a refusal")
	}
	want = "memorai: fact-" + strconv.FormatInt(other.ID, 10) + " is not open (approved)"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

// TestProposeRefusesSecrets: the same secret and evidence checks as
// facts.Set refuse a proposal whose value, kind or evidence carries a
// secret; nothing is stored, and the error names the field only.
func TestProposeRefusesSecrets(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	secret := "token: " + "abcdef" + "123456"
	cases := []facts.Fact{
		proposedFact("app.port", secret, "clean"),
		proposedFact("app.port", "9090", secret),
	}
	cases[1].Kind = secret
	for _, f := range cases {
		if _, err := Propose(d, store.Config{}, "mcp", f, now); err == nil {
			t.Fatalf("Propose accepted a fact with a secret field")
		} else if !isSecretRefusal(err) {
			t.Fatalf("Propose error %q does not refuse a secret", err)
		}
	}
	open, err := Open(d)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(open) != 0 {
		t.Fatalf("Open = %d items, want none after refusals", len(open))
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM review_items`).Scan(&n); err != nil {
		t.Fatalf("count review_items: %v", err)
	}
	if n != 0 {
		t.Fatalf("review_items has %d rows, want none", n)
	}
	var m int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM facts`).Scan(&m); err != nil {
		t.Fatalf("count facts: %v", err)
	}
	if m != 0 {
		t.Fatalf("facts has %d rows, want none", m)
	}
}

// isSecretRefusal reports whether err is one of the secret-pattern
// refusals, without naming the secret itself.
func isSecretRefusal(err error) bool {
	for _, field := range []string{"value", "kind", "summary", "quote"} {
		if e := "memorai: " + field + " matches a secret pattern; not stored"; err.Error() == e {
			return true
		}
	}
	return false
}

// TestConcurrentProposeSameKeySerializes: two processes proposing the
// same key at once — one wins, the other gets the pending refusal, no
// error, and the winner's proposal is the one stored. Propose checks
// the open item inside its write transaction, so the check and the
// insert cannot race.
func TestConcurrentProposeSameKeySerializes(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = Propose(d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guess"), now)
		}(i)
	}
	wg.Wait()
	if errs[0] == nil && errs[1] == nil {
		t.Fatal("both concurrent Propose calls succeeded, want one pending refusal")
	}
	if errs[0] != nil && errs[1] != nil {
		t.Fatalf("both Propose calls failed: %v / %v", errs[0], errs[1])
	}
	open, err := Open(d)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("Open = %d items, want exactly one", len(open))
	}
}

// proposedRecord builds the decision a record proposal carries:
// source class S3 (mined, a candidate only) with one statement
// evidence.
func proposedRecord(key, choice, reason, whyChanged string) records.Record {
	return records.Record{
		Kind: "decision", Key: key, Scope: "global",
		Text: choice, Question: "which sqlite driver?", Reason: reason,
		WhyChanged: whyChanged, SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}
}

// TestProposeRecordThenApprove: the record happy path. A proposal by
// mcp, a decision by the user: the record is stored with the S3
// source class kept, the item closes, and the record insert and the
// item update commit in one write — their audit rows carry the same
// timestamp (design §3).
func TestProposeRecordThenApprove(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it, err := ProposeRecord(d, store.Config{}, "mcp", proposedRecord("db.driver", "modernc", "pure Go", ""), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if it.Target != "decision" || it.Scope != "global" {
		t.Fatalf("item target %q scope %q, want decision global", it.Target, it.Scope)
	}
	if it.BaseRow != 0 {
		t.Fatalf("base row = %d, want 0 (no current record at proposal time)", it.BaseRow)
	}

	if err := Approve(d, "user", "checked the build", it.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	r, err := records.Get(d, "decision", "db.driver", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if r.Text != "modernc" {
		t.Fatalf("record choice = %q, want modernc", r.Text)
	}
	if r.SourceClass != "S3" {
		t.Fatalf("record source class = %q, want S3", r.SourceClass)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "approved" {
		t.Fatalf("item state = %q, want approved", got.State)
	}
	if got.DecidedBy != "user" || got.Checked != "checked the build" {
		t.Fatalf("item decided_by %q checked %q, want user / checked the build", got.DecidedBy, got.Checked)
	}
	// The record insert and the item update are audit rows of the
	// same write, so they carry the same at.
	rows, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	var recordAt, itemAt string
	for _, row := range rows {
		switch {
		case row.Table == "records" && row.Op == "set":
			recordAt = row.At
		case row.Table == "review_items" && row.Op == "approve":
			itemAt = row.At
		}
	}
	if recordAt == "" || itemAt == "" {
		t.Fatalf("audit has record insert at %q and item update at %q; want both present", recordAt, itemAt)
	}
	if recordAt != itemAt {
		t.Fatalf("record insert at %s and item update at %s, want one write (same at)", recordAt, itemAt)
	}
}

// userRule is the rule the user stated through an agent (phase rf,
// task 1): source class S1 — the user's own words — with the
// statement evidence flagged as the agent's account: the user spoke,
// the agent wrote it down.
func userRule(key string) records.Record {
	return records.Record{
		Kind: "rule", Key: key, Scope: "global", Text: "keep the replies short",
		SourceClass: "S1",
		Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "statement",
			Summary: "the user stated it in the session", AgentsAccount: true}},
	}
}

// TestUserOnlyRuleReviewerRefused (phase rf, task 1, review focus 1):
// a rule stated by the user waits for the user's own confirmation on
// every permission path — unattended mode on, the age fallback past,
// the bucket at trial, and the machine-proposer route — the reviewer
// agent never decides it, the refusal says so without naming the
// reviewer agent, and the item stays open.
func TestUserOnlyRuleReviewerRefused(t *testing.T) {
	assertRefused := func(t *testing.T, d *db.DB, cfg store.Config, it Item, reviewer string, at time.Time, why string) {
		t.Helper()
		// The configured reviewer agent first — it is the one the
		// permission paths would let decide — then another client.
		for _, decider := range []string{reviewer, "other"} {
			err := MayDecide(d, cfg, it, decider, at)
			if err == nil {
				t.Fatalf("MayDecide let %q decide the user's own rule (%s)", decider, why)
			}
			if !strings.Contains(err.Error(), "waits for the user's own confirmation") {
				t.Fatalf("MayDecide error %q does not say the rule waits for the user's own confirmation (%s)", err, why)
			}
			if strings.Contains(err.Error(), "reviewer") {
				t.Fatalf("MayDecide error %q mentions the reviewer agent (%s)", err, why)
			}
		}
		got, err := Get(d, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open (the refusal changes nothing)", got.State)
		}
	}

	t.Run("unattended on", func(t *testing.T) {
		d := newDB(t)
		cfg := reviewerConfig(15)
		it, err := ProposeRecord(d, cfg, "mcp", userRule("uonly.unattended"), mayDecideNow.Add(-time.Minute))
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := SetUnattended(d, mayDecideNow.Add(time.Hour), mayDecideNow); err != nil {
			t.Fatalf("SetUnattended: %v", err)
		}
		assertRefused(t, d, cfg, it, "reviewer", mayDecideNow, "unattended is on")
	})

	t.Run("age fallback past", func(t *testing.T) {
		d := newDB(t)
		cfg := reviewerConfig(15)
		it, err := ProposeRecord(d, cfg, "mcp", userRule("uonly.age"), mayDecideNow.Add(-time.Hour))
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		assertRefused(t, d, cfg, it, "reviewer", mayDecideNow, "the item is past the age fallback")
	})

	t.Run("bucket at trial", func(t *testing.T) {
		d := newDB(t)
		cfg := policyCfg() // the configured reviewer agent is codex
		moveLedgerSince(t, d)
		// Two clean user approvals take the user-rule bucket to
		// trial: the trial shortcut is the one that would let the
		// reviewer decide at once.
		t0 := policyNow.AddDate(0, 0, -2)
		for _, key := range []string{"uonly.trial1", "uonly.trial2"} {
			it, err := ProposeRecord(d, cfg, "mcp", userRule(key), t0)
			if err != nil {
				t.Fatalf("ProposeRecord (%s): %v", key, err)
			}
			if err := Approve(d, "user", "checked", it.ID, t0); err != nil {
				t.Fatalf("Approve (%s): %v", key, err)
			}
		}
		it, err := ProposeRecord(d, cfg, "mcp", userRule("uonly.trial3"), policyNow)
		if err != nil {
			t.Fatalf("ProposeRecord (third): %v", err)
		}
		st, err := BucketState(d.SQL(), cfg, it.Bucket, policyNow)
		if err != nil {
			t.Fatalf("BucketState: %v", err)
		}
		if st.Level != "trial" {
			t.Fatalf("bucket level = %q, want trial (the setup would not exercise the shortcut)", st.Level)
		}
		assertRefused(t, d, cfg, it, "codex", policyNow, "the bucket is at trial")
	})

	t.Run("machine proposer", func(t *testing.T) {
		d := newDB(t)
		cfg := store.Config{ReviewerAgent: "codex", ReviewFallbackMinutes: 0}
		it, err := ProposeRecord(d, cfg, MinerProposer, userRule("uonly.mined"), mayDecideNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		assertRefused(t, d, cfg, it, "codex", mayDecideNow, "the machine-proposer route")
	})
}

// TestUserOnlyRuleNotAppliedAlone (phase rf, task 1, review focus 2):
// a bucket at auto applies its new proposals alone with the decider
// policy — except a rule stated by the user (source class S1): the
// ledger never applies it, the item stays open for the user's own
// confirmation. The config carries no autonomy floors, so kind=rule
// is not floored: only the user-only hold keeps the item open.
func TestUserOnlyRuleNotAppliedAlone(t *testing.T) {
	d := newDB(t)
	cfg := policyCfg()
	moveLedgerSince(t, d)
	t0 := policyNow.AddDate(0, 0, -2)
	// Four clean user approvals take the user-rule bucket to auto.
	var bucket string
	for i := 1; i <= 4; i++ {
		key := "uonly.auto" + strconv.Itoa(i)
		it, err := ProposeRecord(d, cfg, "mcp", userRule(key), t0)
		if err != nil {
			t.Fatalf("ProposeRecord (%s): %v", key, err)
		}
		bucket = it.Bucket
		if err := Approve(d, "user", "checked", it.ID, t0); err != nil {
			t.Fatalf("Approve (%s): %v", key, err)
		}
	}
	st, err := BucketState(d.SQL(), cfg, bucket, policyNow)
	if err != nil {
		t.Fatalf("BucketState: %v", err)
	}
	if st.Level != "auto" {
		t.Fatalf("bucket level = %q, want auto (the setup would not exercise applyAlone)", st.Level)
	}
	it, err := ProposeRecord(d, cfg, "mcp", userRule("uonly.auto5"), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord (fifth): %v", err)
	}
	if it.State != "open" {
		t.Fatalf("item %d state %q, want open (the ledger never applies a rule the user stated)", it.ID, it.State)
	}
}

// TestUserOnlyRuleApprovedByUser (phase rf, task 1): the user decides
// the queued rule at the CLI: it is stored with the S1 source class
// the user's statement earns, decided by user, and the evidence keeps
// the flag that the agent wrote it down.
func TestUserOnlyRuleApprovedByUser(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it, err := ProposeRecord(d, store.Config{}, "mcp", userRule("uonly.approved"), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := Approve(d, "user", "read the rule in the session", it.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	r, err := records.Get(d, "rule", "uonly.approved", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if r.SourceClass != "S1" {
		t.Fatalf("stored source class = %q, want S1 (the user's statement)", r.SourceClass)
	}
	if r.DecidedBy != "user" {
		t.Fatalf("stored decided_by = %q, want user", r.DecidedBy)
	}
	if len(r.Evidence) != 1 || !r.Evidence[0].AgentsAccount {
		t.Fatalf("evidence = %+v, want the statement flagged as the agent's account", r.Evidence)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "approved" || got.DecidedBy != "user" {
		t.Fatalf("item state %q decided_by %q, want approved / user", got.State, got.DecidedBy)
	}
}

// TestMinedRuleStillReviewerDecidable (phase rf, task 1 correction):
// a mined rule is not user-only — its S1 evidence carries the quote
// memorAI took from the user's own history, no agent's-account flag
// — so the machine-proposer route still lets the reviewer agent
// decide it at once: fresh, fallback off, unattended off.
func TestMinedRuleStillReviewerDecidable(t *testing.T) {
	d := newDB(t)
	cfg := store.Config{ReviewerAgent: "codex", ReviewFallbackMinutes: 0}
	mined := records.Record{
		Kind: "rule", Key: "uonly.minedquote", Scope: "global",
		Text: "always run the tests", SourceClass: "S1",
		Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "session",
			Summary: "the user said", Quote: "always run the tests"}},
	}
	it, err := ProposeRecord(d, cfg, MinerProposer, mined, mayDecideNow)
	if err != nil {
		t.Fatalf("ProposeRecord (mined): %v", err)
	}
	if UserOnly(it) {
		t.Fatalf("UserOnly = true for a mined rule (its quote is the user's own history, not the agent's account)")
	}
	if err := MayDecide(d, cfg, it, "codex", mayDecideNow); err != nil {
		t.Fatalf("MayDecide refused a fresh mined rule: %v (machine proposers decide at once)", err)
	}
}

// TestProposeRecordSecondOpenRefused: an open record proposal for the
// same (target, key, scope) refuses a second proposal with the exact
// error text, and the first proposal stays unchanged.
func TestProposeRecordSecondOpenRefused(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	first, err := ProposeRecord(d, store.Config{}, "mcp", proposedRecord("db.driver", "modernc", "pure Go", ""), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}

	_, err = ProposeRecord(d, store.Config{}, "mcp", proposedRecord("db.driver", "mattn", "faster", ""), now)
	if err == nil {
		t.Fatal("second ProposeRecord succeeded, want a refusal")
	}
	want := "memorai: a proposal for decision db.driver is already pending; ask the user to approve or reject it first"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	got, gerr := Get(d, first.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.Record.Text != "modernc" || got.Record.Evidence[0].Summary != "guessed in session" {
		t.Fatalf("first proposal changed: %+v", got.Record)
	}
	open, oerr := Open(d)
	if oerr != nil {
		t.Fatalf("Open: %v", oerr)
	}
	if len(open) != 1 {
		t.Fatalf("Open = %d items, want exactly one", len(open))
	}
}

// TestFactAndRecordSameKeyCanBothBeOpen: the open-item uniqueness is
// per (target, key, scope), not per key alone: a fact proposal and a
// record proposal for the same key are two different decisions.
func TestFactAndRecordSameKeyCanBothBeOpen(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	if _, err := Propose(d, store.Config{}, "mcp", proposedFact("db.driver", "8080", "guessed"), now); err != nil {
		t.Fatalf("Propose fact: %v", err)
	}
	if _, err := ProposeRecord(d, store.Config{}, "mcp", proposedRecord("db.driver", "modernc", "pure Go", ""), now); err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	open, err := Open(d)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(open) != 2 {
		t.Fatalf("Open = %d items, want the fact and the record both open", len(open))
	}
}

// TestApproveRecordRefusedAfterSameTextChange: the proposal freezes
// the row of the current record of (kind, key, scope) at proposal
// time (base row). When the record has moved on since — here only its
// reason, so a new row — the approval is refused with the same error
// text as for facts; the proposal does not land.
func TestApproveRecordRefusedAfterSameTextChange(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	base := proposedRecord("db.driver", "modernc", "the pure Go driver", "")
	base.SourceClass = "S1"
	base.Evidence = []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}}
	if _, _, err := records.Add(d, "cli", base, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	it, err := ProposeRecord(d, store.Config{}, "mcp", proposedRecord("db.driver", "mattn", "the cgo driver", "revisited"), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if it.BaseRow == 0 {
		t.Fatal("base row = 0, want the row of the current decision")
	}
	// The current record changes after the proposal: the same choice,
	// a new reason — a new row via the normal write path.
	changed := base
	changed.Reason = "the team standard changed"
	changed.WhyChanged = "revised"
	if _, _, err := records.Add(d, "cli", changed, now.Add(time.Hour)); err != nil {
		t.Fatalf("records.Add changed: %v", err)
	}

	err = Approve(d, "user", "checked the build", it.ID, now)
	if err == nil {
		t.Fatal("Approve accepted a proposal whose base row is stale, want a refusal")
	}
	want := "memorai: the fact changed since this proposal; reject it and propose again"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	got, gerr := Get(d, it.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open (a refused approval changes nothing)", got.State)
	}
	cur, cerr := records.Get(d, "decision", "db.driver", "global")
	if cerr != nil {
		t.Fatalf("records.Get: %v", cerr)
	}
	if cur.Text != "modernc" || cur.Reason != "the team standard changed" {
		t.Fatalf("record = %q %q, want the unchanged modernc / the team standard changed", cur.Text, cur.Reason)
	}
}

// TestDetailShowsTheWholeProposal: the reviewer must see everything
// they approve (design §6). The one-line form reduces the proposal to
// its key and text; Detail carries every field of the proposed
// record, its evidence, and the current version the approval would
// replace — so a proposal that changes the question or the reason
// shows those changes, not only the choice.
func TestDetailShowsTheWholeProposal(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	base := proposedRecord("db.driver", "modernc", "the pure Go driver", "")
	base.SourceClass = "S1"
	base.Evidence = []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}}
	if _, _, err := records.Add(d, "cli", base, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	prop := proposedRecord("db.driver", "libsql", "the vendor maintains it", "revisit the driver")
	prop.Question = "which sqlite driver, round two?"
	it, err := ProposeRecord(d, store.Config{}, "mcp", prop, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	text, err := Detail(d, it, nil)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	for _, want := range []string{
		"decision-" + strconv.FormatInt(it.ID, 10), // the Line header
		"which sqlite driver, round two?",          // the proposed question
		"libsql",                                   // the proposed choice
		"the vendor maintains it",                  // the proposed reason
		"revisit the driver",                       // the proposed why_changed
		"modernc",                                  // the current version's choice
		"guessed in session",                       // the proposal's evidence
		"stated",                                   // the current version's evidence
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Detail does not contain %q:\n%s", want, text)
		}
	}
}

// TestDecideGatesMetadataSecrets: the metadata a decision stores —
// the proposer at propose time, the decider and the checked note at
// approve time, the decider and the reason at reject time — goes
// through the secret gate like every stored string: refused before
// the write, the error names the field, never the value, and the
// item stays open.
func TestDecideGatesMetadataSecrets(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	secret := "token: " + strings.Repeat("a", 12)

	// A secret proposer is refused at propose time, for facts and
	// records alike; nothing is stored.
	if _, err := Propose(d, store.Config{}, secret, proposedFact("app.port", "9090", "guess"), now); err == nil {
		t.Fatal("Propose with a secret proposer succeeded, want a refusal")
	} else if !strings.Contains(err.Error(), "proposer") || !strings.Contains(err.Error(), "secret pattern") || strings.Contains(err.Error(), secret) {
		t.Fatalf("proposer refusal = %q, want the field named without the value", err)
	}
	if _, err := ProposeRecord(d, store.Config{}, secret, proposedRecord("db.driver", "modernc", "pure Go", ""), now); err == nil {
		t.Fatal("ProposeRecord with a secret proposer succeeded, want a refusal")
	} else if !strings.Contains(err.Error(), "proposer") || strings.Contains(err.Error(), secret) {
		t.Fatalf("proposer refusal = %q, want the field named without the value", err)
	}

	// A secret checked note is refused at approve time.
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guess"), now)
	err := Approve(d, "user", secret, it.ID, now)
	if err == nil {
		t.Fatal("Approve with a secret checked note succeeded, want a refusal")
	} else if !strings.Contains(err.Error(), "checked") || !strings.Contains(err.Error(), "secret pattern") || strings.Contains(err.Error(), secret) {
		t.Fatalf("checked refusal = %q, want the field named without the value", err)
	}

	// A secret decider is refused too.
	err = Approve(d, secret, "checked the notes", it.ID, now)
	if err == nil {
		t.Fatal("Approve with a secret decider succeeded, want a refusal")
	} else if !strings.Contains(err.Error(), "decided_by") || strings.Contains(err.Error(), secret) {
		t.Fatalf("decided_by refusal = %q, want the field named without the value", err)
	}

	// A secret rejection reason is refused at reject time.
	err = Reject(d, "user", secret, it.ID, now)
	if err == nil {
		t.Fatal("Reject with a secret reason succeeded, want a refusal")
	} else if !strings.Contains(err.Error(), "reason") || !strings.Contains(err.Error(), "secret pattern") || strings.Contains(err.Error(), secret) {
		t.Fatalf("reason refusal = %q, want the field named without the value", err)
	}

	// Every refusal changes nothing: the item is still open and the
	// fact was never set.
	got, gerr := Get(d, it.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open (a refused decision changes nothing)", got.State)
	}
	if _, gerr := facts.Get(d, "app.port"); !facts.IsNoFact(gerr) {
		t.Fatalf("the fact was set by a refused approval (err %v)", gerr)
	}
	if open, oerr := Open(d); oerr != nil || len(open) != 1 {
		t.Fatalf("Open = %d items (%v), want the one still open", len(open), oerr)
	}
}

// TestDetailFactItem: a fact proposal's Detail carries the proposed
// value, kind and evidence, plus the current value it would replace —
// or "replaces: nothing (new)" when there is none.
func TestDetailFactItem(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	if _, err := facts.Set(d, "cli", statedFact("app.port", "8080"), now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)
	text, err := Detail(d, it, nil)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	for _, want := range []string{
		"fact-" + strconv.FormatInt(it.ID, 10), // the Line header
		"service",                              // the proposed kind
		"9090",                                 // the proposed value
		"8080",                                 // the current value
		"guessed in session",                   // the proposed evidence
	} {
		if !strings.Contains(text, want) {
			t.Errorf("Detail does not contain %q:\n%s", want, text)
		}
	}
	// A new fact has nothing to replace.
	fresh := mustPropose(t, d, store.Config{}, "mcp", proposedFact("other.port", "1", "guessed"), now)
	text2, err := Detail(d, fresh, nil)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if !strings.Contains(text2, "replaces: nothing (new)") {
		t.Errorf("Detail for a new fact lacks the replaces: nothing (new) line:\n%s", text2)
	}
}

// TestDetailShowsLessonSubjects (phase 5, fix L): a lesson's detail
// lists its subjects — where the lesson applies — by the repos'
// logical names, never the 40-hex identity: a subject the reviewer
// cannot map to a repo is a subject they cannot weigh. A record
// without subjects (and every non-lesson record) shows (none).
func TestDetailShowsLessonSubjects(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	id := fixtureRepo(t, d, root, "ls-a", "ls-a", map[string]string{
		"Dockerfile": "ARG V=1\nFROM reg.example/base\n",
	})
	now := time.Now()
	r := records.Record{
		Kind: "lesson", Key: "base-bump", Scope: "global",
		Text: "bumped the base tag", Outcome: "the build broke",
		Subjects:    []string{id + ":Dockerfile#V", id + ":"},
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user at the CLI"}},
	}
	it, err := ProposeRecord(d, store.Config{}, "mcp", r, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	rs := loadRS(t, d)
	text, err := Detail(d, it, rs)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if !strings.Contains(text, "subjects: ls-a:Dockerfile#V, ls-a:") {
		t.Errorf("Detail lacks the subjects line with the logical repo names:\n%s", text)
	}
	if strings.Contains(text, id) {
		t.Errorf("Detail carries the repo identity %s:\n%s", id, text)
	}
	// The same detail, with no repo registry: the subjects stay
	// verbatim (the names are unknown, not invented), the line is
	// still there.
	text2, err := Detail(d, it, nil)
	if err != nil {
		t.Fatalf("Detail(nil): %v", err)
	}
	if !strings.Contains(text2, "subjects: "+id+":Dockerfile#V, "+id+":") {
		t.Errorf("Detail without repos lacks the verbatim subjects line:\n%s", text2)
	}
	// A lesson without subjects shows (none).
	it2, err := ProposeRecord(d, store.Config{}, "mcp", records.Record{
		Kind: "lesson", Key: "base-bump2", Scope: "global",
		Text: "bumped the tag again", Outcome: "fine this time",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user at the CLI"}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord (no subjects): %v", err)
	}
	text3, err := Detail(d, it2, rs)
	if err != nil {
		t.Fatalf("Detail (no subjects): %v", err)
	}
	if !strings.Contains(text3, "subjects: (none)") {
		t.Errorf("Detail of a subjectless lesson lacks subjects: (none):\n%s", text3)
	}
}

// TestDetailLessonSubjectsExactIDs (Codex re-review): a subject's
// repo part is replaced only when it equals a tracked ID exactly.
// Two IDs that overlap as prefixes — a template repo's plain root
// commit H and the same root's named checkout H-mirror (a real
// shape: the identity is the root commit plus -name) — must not
// mangle each other's subjects: a prefix replacement would render
// H-mirror:Dockerfile as base-mirror:Dockerfile when H is named
// base.
func TestDetailLessonSubjectsExactIDs(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// H: the template repo at its plain root commit, named base.
	dirH := filepath.Join(root, "base")
	if err := os.MkdirAll(dirH, 0o755); err != nil {
		t.Fatalf("mkdir base: %v", err)
	}
	git(t, dirH, "init")
	if err := os.WriteFile(filepath.Join(dirH, "Dockerfile"), []byte("ARG V=1\nFROM reg.example/base\n"), 0o644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
	git(t, dirH, "add", "-A")
	git(t, dirH, "commit", "-m", "initial")
	idH := git(t, dirH, "rev-list", "--max-parents=0", "HEAD")
	if err := repos.Save(d, "test", []repos.Repo{{ID: idH, Name: "base", Path: dirH, Role: "unknown"}}); err != nil {
		t.Fatalf("repos.Save base: %v", err)
	}
	// H-mirror: a second checkout of the same root, named in the
	// scan, so its identity is the root commit plus -mirror.
	dirM := filepath.Join(root, "mirror")
	cmd := exec.Command("cp", "-R", dirH, dirM)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cp: %v: %s", err, out)
	}
	idM, err := repos.Identity(dirM, map[string]string{dirM: "mirror"})
	if err != nil {
		t.Fatalf("repos.Identity(mirror): %v", err)
	}
	if !strings.HasPrefix(idM, idH+"-") {
		t.Fatalf("mirror id %q, want the root commit %q plus a -name suffix", idM, idH)
	}
	if err := repos.Save(d, "test", []repos.Repo{{ID: idM, Name: "mirror", Path: dirM, Role: "unknown"}}); err != nil {
		t.Fatalf("repos.Save mirror: %v", err)
	}

	now := time.Now()
	r := records.Record{
		Kind: "lesson", Key: "mirror-bump", Scope: "global",
		Text: "bumped the mirror", Outcome: "the build broke",
		Subjects:    []string{idM + ":Dockerfile", idH + ":Dockerfile#V"},
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user at the CLI"}},
	}
	it, err := ProposeRecord(d, store.Config{}, "mcp", r, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	rs := loadRS(t, d)
	text, err := Detail(d, it, rs)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if !strings.Contains(text, "subjects: mirror:Dockerfile, base:Dockerfile#V") {
		t.Errorf("Detail lacks the exact-id subjects line:\n%s", text)
	}
	if strings.Contains(text, "base-mirror") {
		t.Errorf("Detail mangled the mirror id by prefix replacement:\n%s", text)
	}
}

// --- edge items (phase 5, task 2) ---

// git runs a git command in dir with a fixed test author and signing
// disabled, so the edge tests never depend on the machine's global
// git config (the same helper edges_test.go uses).
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir,
		"-c", "user.name=test",
		"-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// fixtureRepo creates a git repo at root/dirName holding files with a
// single initial commit and tracks it in d under the logical name
// name, returning the repo's full identity.
func fixtureRepo(t *testing.T, d *db.DB, root, dirName, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	git(t, dir, "init")
	for n, content := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", n, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-m", "initial")
	id, err := repos.Identity(dir, nil)
	if err != nil {
		t.Fatalf("repos.Identity(%s): %v", dirName, err)
	}
	if err := repos.Save(d, "test", []repos.Repo{{ID: id, Name: name, Path: dir, Role: "unknown"}}); err != nil {
		t.Fatalf("repos.Save(%s): %v", name, err)
	}
	return id
}

// edgeFixture is the shared edge fixture: repo a produces a base
// image (Dockerfile, ARG BASE=1.2 on line 3) and repo b consumes it
// (Dockerfile, FROM on line 1) — the same shape the edges tests use.
// It returns both checkouts; the line-change test rewrites b's.
func edgeFixture(t *testing.T, d *db.DB) (dirA, dirB string) {
	t.Helper()
	root := t.TempDir()
	fixtureRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile": "# base\n# of the image\nARG BASE=1.2\nFROM $BASE\nRUN echo done\n",
	})
	fixtureRepo(t, d, root, "b", "b", map[string]string{
		"Dockerfile": "FROM reg.example/base:1.2\nRUN echo hi\n",
	})
	return filepath.Join(root, "a"), filepath.Join(root, "b")
}

func loadRS(t *testing.T, d *db.DB) map[string]repos.Repo {
	t.Helper()
	rs, err := repos.Load(d)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	return rs
}

// proposeImageEdge queues the agent proposal the edge tests exercise:
// an image edge from a's ARG BASE line to b's FROM line, the way the
// MCP tool does for said_by agent.
func proposeImageEdge(t *testing.T, d *db.DB, rs map[string]repos.Repo, proposer string, now time.Time) Item {
	t.Helper()
	up, err := edges.ParseEnd("a:Dockerfile:3", rs)
	if err != nil {
		t.Fatalf("ParseEnd up: %v", err)
	}
	down, err := edges.ParseEnd("b:Dockerfile:1", rs)
	if err != nil {
		t.Fatalf("ParseEnd down: %v", err)
	}
	it, err := ProposeEdge(d, rs, store.Config{}, proposer, edges.Edge{
		Up: up, Down: down, Relation: "image", Note: "b runs a's base image",
	}, now)
	if err != nil {
		t.Fatalf("ProposeEdge: %v", err)
	}
	return it
}

// TestProposeEdgeQueued: an agent's edge proposal is an open review
// item with target edge — the proposal-time evidence (memorAI's own
// quotes, one per end) is stored with the item, nothing lands in the
// edges table, Line shows the change in one line, and a second
// proposal for the same key is refused while the first is open: a
// human's pending decision is not swapped under them.
func TestProposeEdgeQueued(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	edgeFixture(t, d)
	rs := loadRS(t, d)
	it := proposeImageEdge(t, d, rs, "mcp", now)

	if it.Target != "edge" || it.Scope != "global" || it.State != "open" {
		t.Fatalf("item target %q scope %q state %q, want edge global open", it.Target, it.Scope, it.State)
	}
	if it.BaseRow != 0 {
		t.Fatalf("base row = %d, want 0 (no verified edge of the key at proposal time)", it.BaseRow)
	}
	if it.Edge == nil {
		t.Fatal("item carries no edge proposal")
	}
	if len(it.Edge.Evidence) != 2 {
		t.Fatalf("evidence = %d rows, want 2 (up end first, then down end)", len(it.Edge.Evidence))
	}
	if it.Edge.Evidence[0].Quote != "ARG BASE=1.2" || it.Edge.Evidence[1].Quote != "FROM reg.example/base:1.2" {
		t.Fatalf("evidence quotes = %q / %q, want the lines memorAI read at proposal time",
			it.Edge.Evidence[0].Quote, it.Edge.Evidence[1].Quote)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&n); err != nil {
		t.Fatalf("count edges: %v", err)
	}
	if n != 0 {
		t.Fatalf("edges has %d rows, want none (a proposal is not a verified edge)", n)
	}
	// Line shows the change in one line: up -> down (relation), the
	// ends by the repos' logical names (the fixture's "a" and "b"),
	// not the 40-hex identity.
	line := Line(it, rs)
	want := it.Edge.Up.String(rs) + " -> " + it.Edge.Down.String(rs) + " (image)"
	if want != "a:Dockerfile:3 -> b:Dockerfile:1 (image)" {
		t.Fatalf("the fixture's ends resolve to %q, want the named a/b ends", want)
	}
	if !strings.Contains(line, want) {
		t.Fatalf("Line %q does not show %q", line, want)
	}
	// The stored proposal round-trips through scanItem.
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Edge == nil || got.Edge.Evidence[1].Quote != "FROM reg.example/base:1.2" {
		t.Fatalf("stored proposal lost its evidence: %+v", got.Edge)
	}
	// A second proposal for the same key is refused while the first
	// is open.
	_, err = ProposeEdge(d, rs, store.Config{}, "mcp", edges.Edge{
		Up: it.Edge.Up, Down: it.Edge.Down, Relation: "image", Note: "again",
	}, now)
	if err == nil {
		t.Fatal("second ProposeEdge for the same key succeeded, want the pending refusal")
	}
	if !strings.Contains(err.Error(), "already pending") {
		t.Fatalf("second proposal error %q does not name the pending proposal", err)
	}
}

// TestApproveEdgeStoresVerified: the approval of an agent's edge
// proposal stores the edge verified with the S3 source class and
// fresh evidence — the edge write and the item close commit in one
// transaction — and the proposer can never approve its own proposal.
func TestApproveEdgeStoresVerified(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	edgeFixture(t, d)
	rs := loadRS(t, d)
	it := proposeImageEdge(t, d, rs, "mcp", now)

	if err := Approve(d, "user", "checked both files", it.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	es, err := edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 1 {
		t.Fatalf("edges.Current = %d edges, want 1", len(es))
	}
	e := es[0]
	if e.Status != "verified" || e.SourceClass != "S3" {
		t.Fatalf("stored edge status %q class %q, want verified S3", e.Status, e.SourceClass)
	}
	if e.Relation != "image" || e.Note != "b runs a's base image" {
		t.Fatalf("stored edge = %+v, want the proposed image edge with its note", e)
	}
	if e.Up.Line != 3 || e.Down.Line != 1 {
		t.Fatalf("stored lines %d/%d, want 3/1", e.Up.Line, e.Down.Line)
	}
	if len(e.Evidence) != 2 {
		t.Fatalf("stored evidence = %d rows, want 2 (up first, then down)", len(e.Evidence))
	}
	if e.Evidence[0].Quote != "ARG BASE=1.2" || e.Evidence[1].Quote != "FROM reg.example/base:1.2" {
		t.Fatalf("stored quotes = %q / %q, want the lines as they stand at approval",
			e.Evidence[0].Quote, e.Evidence[1].Quote)
	}
	// The evidence is fresh, taken at approval: the whole-file
	// sha256 of b's Dockerfile as it stands now.
	fpB := sha256.Sum256([]byte("FROM reg.example/base:1.2\nRUN echo hi\n"))
	if e.Evidence[1].Fingerprint != hex.EncodeToString(fpB[:]) {
		t.Fatal("stored down fingerprint is not the fresh whole-file sha256")
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "approved" || got.DecidedBy != "user" {
		t.Fatalf("item state %q decider %q, want approved by user", got.State, got.DecidedBy)
	}
	// The edge write and the item close are one transaction: their
	// audit rows carry the same timestamp.
	rows, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	var edgeAt, itemAt string
	for _, r := range rows {
		switch {
		case r.Table == "edges" && r.Op == "add":
			edgeAt = r.At
		case r.Table == "review_items" && r.Op == "approve":
			itemAt = r.At
		}
	}
	if edgeAt == "" || itemAt == "" || edgeAt != itemAt {
		t.Fatalf("edge add at %q and item approve at %q, want one write (same at)", edgeAt, itemAt)
	}

	// The proposer can never approve its own proposal: refused, the
	// item stays open, nothing more is stored.
	up2, err := edges.ParseEnd("a:Dockerfile:4", rs)
	if err != nil {
		t.Fatalf("ParseEnd up2: %v", err)
	}
	down2, err := edges.ParseEnd("b:Dockerfile:2", rs)
	if err != nil {
		t.Fatalf("ParseEnd down2: %v", err)
	}
	it2, err := ProposeEdge(d, rs, store.Config{}, "mcp", edges.Edge{
		Up: up2, Down: down2, Relation: "image", Note: "second lines",
	}, now)
	if err != nil {
		t.Fatalf("ProposeEdge: %v", err)
	}
	err = Approve(d, "mcp", "checked", it2.ID, now)
	if err == nil {
		t.Fatal("the proposer approved its own edge proposal, want a refusal")
	}
	if !strings.Contains(err.Error(), "proposer") {
		t.Fatalf("error %q does not name the proposer rule", err)
	}
	got2, gerr := Get(d, it2.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got2.State != "open" {
		t.Fatalf("item state %q, want open (the refusal changes nothing)", got2.State)
	}
	es, err = edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 1 {
		t.Fatalf("edges.Current = %d edges, want still 1", len(es))
	}
}

// TestApproveEdgeRefusedWhenLineChanged: the approval re-reads both
// ends and trusts the proposal's quotes only while the files still
// say what memorAI quoted at proposal time — the down FROM line
// changed to another image on the same line number, so the approval
// is refused naming the end; the item stays open and nothing is
// stored.
func TestApproveEdgeRefusedWhenLineChanged(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	_, dirB := edgeFixture(t, d)
	rs := loadRS(t, d)
	it := proposeImageEdge(t, d, rs, "mcp", now)

	// The down end's line 1 changes to another image: same line
	// number, different quote.
	if err := os.WriteFile(filepath.Join(dirB, "Dockerfile"),
		[]byte("FROM reg.example/other:2.0\nRUN echo hi\n"), 0o644); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
	git(t, dirB, "add", "-A")
	git(t, dirB, "commit", "-m", "base image changed")

	err := Approve(d, "user", "checked both files", it.ID, now)
	if err == nil {
		t.Fatal("Approve accepted a proposal whose down end no longer holds, want a refusal")
	}
	if !strings.Contains(err.Error(), "down end") {
		t.Fatalf("error %q does not name the down end", err)
	}
	got, gerr := Get(d, it.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.State != "open" {
		t.Fatalf("item state %q, want open (a refused approval changes nothing)", got.State)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&n); err != nil {
		t.Fatalf("count edges: %v", err)
	}
	if n != 0 {
		t.Fatalf("edges has %d rows, want none (the refused approval stored nothing)", n)
	}
}

// TestApproveEdgeRefusedWhenBaseMoved: the proposal froze the row of
// the current verified edge of its key (0 for none). A user edge of
// the same key stored after the proposal moves the base, so the
// approval is refused — the human approves the base they were shown,
// and the stored edge stays the user's.
func TestApproveEdgeRefusedWhenBaseMoved(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	edgeFixture(t, d)
	rs := loadRS(t, d)
	it := proposeImageEdge(t, d, rs, "mcp", now)
	if it.BaseRow != 0 {
		t.Fatalf("base row = %d, want 0 (no verified edge at proposal time)", it.BaseRow)
	}

	// A user-stated edge of the same key lands after the proposal.
	up, err := edges.ParseEnd("a:Dockerfile:3", rs)
	if err != nil {
		t.Fatalf("ParseEnd up: %v", err)
	}
	down, err := edges.ParseEnd("b:Dockerfile:1", rs)
	if err != nil {
		t.Fatalf("ParseEnd down: %v", err)
	}
	if _, err := edges.Add(d, rs, "user", edges.Edge{
		Up: up, Down: down, Relation: "image", Note: "user stated it", SourceClass: "S1",
	}, now); err != nil {
		t.Fatalf("edges.Add: %v", err)
	}

	err = Approve(d, "user", "checked both files", it.ID, now)
	if err == nil {
		t.Fatal("Approve accepted a proposal whose base moved, want a refusal")
	}
	if !strings.Contains(err.Error(), "since this proposal") {
		t.Fatalf("error %q does not name the moved base", err)
	}
	got, gerr := Get(d, it.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.State != "open" {
		t.Fatalf("item state %q, want open (a refused approval changes nothing)", got.State)
	}
	es, err := edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 1 || es[0].SourceClass != "S1" || es[0].Note != "user stated it" {
		t.Fatalf("edges.Current = %+v, want only the user-stated edge", es)
	}
}

// TestRejectEdge: a rejected edge proposal stores nothing — the item
// is kept forever with the reason (design §4), the queue is empty,
// and the edges table stays untouched.
func TestRejectEdge(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	edgeFixture(t, d)
	rs := loadRS(t, d)
	it := proposeImageEdge(t, d, rs, "mcp", now)

	if err := Reject(d, "user", "not now", it.ID, now); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	open, err := Open(d)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(open) != 0 {
		t.Fatalf("Open = %d items, want none", len(open))
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "rejected" || got.Checked != "not now" {
		t.Fatalf("item state %q checked %q, want rejected / not now", got.State, got.Checked)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&n); err != nil {
		t.Fatalf("count edges: %v", err)
	}
	if n != 0 {
		t.Fatalf("edges has %d rows, want none", n)
	}
}

// TestProposeEdgeRefusesWholeRepoEnd: a proposed edge needs a file
// end at both ends — a whole-repo end takes the user's statement as
// its evidence (template edges only, stated by the user only), and a
// proposal has no statement to freeze. The refusal names the end;
// nothing is queued.
func TestProposeEdgeRefusesWholeRepoEnd(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	root := t.TempDir()
	idA := fixtureRepo(t, d, root, "a", "a", map[string]string{"Dockerfile": "FROM base\n"})
	fixtureRepo(t, d, root, "b", "b", map[string]string{"Dockerfile": "FROM reg.example/base\n"})
	rs := loadRS(t, d)
	down, err := edges.ParseEnd("b:Dockerfile:1", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	_, err = ProposeEdge(d, rs, store.Config{}, "mcp", edges.Edge{
		Up: edges.End{Repo: idA}, Down: down, Relation: "template", Note: "b copies a",
	}, now)
	if err == nil {
		t.Fatal("ProposeEdge accepted a whole-repo end, want a refusal")
	}
	if !strings.Contains(err.Error(), "whole-repo end") {
		t.Fatalf("error %q does not name the whole-repo end", err)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM review_items`).Scan(&n); err != nil {
		t.Fatalf("count review_items: %v", err)
	}
	if n != 0 {
		t.Fatalf("review_items has %d rows, want none", n)
	}
}

// TestSuggestIdempotent: re-running the image parser proposes nothing
// it already queued (a pending decision is not swapped under the
// user), a rejected proposal is not proposed again, and an approved
// one is not either — its key already holds a verified edge. The
// approved parser proposal lands S2 (observed in a file).
func TestSuggestIdempotent(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	root := t.TempDir()
	fixtureRepo(t, d, root, "base", "base", map[string]string{
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
		"Dockerfile":   "FROM scratch\n",
	})
	fixtureRepo(t, d, root, "svc", "svc", map[string]string{
		"Dockerfile":   "ARG REG=reg.example\nFROM ${REG}/base:1.2\n",
		"compose.yaml": "services:\n  svc:\n    build: .\n    image: reg.example/svc\n",
	})
	fixtureRepo(t, d, root, "site", "site", map[string]string{
		"compose.yaml": "services:\n  site:\n    image: reg.example/svc:latest\n",
	})
	rs := loadRS(t, d)
	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates = %d (%+v), want 2", len(cands), cands)
	}

	rep, err := ProposeEdges(d, rs, store.Config{}, ParserProposer, cands, now)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if rep != (SuggestReport{Proposed: 2}) {
		t.Fatalf("first run = %+v, want Proposed 2", rep)
	}

	rep, err = ProposeEdges(d, rs, store.Config{}, ParserProposer, cands, now)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if rep != (SuggestReport{AlreadyOpen: 2}) {
		t.Fatalf("second run = %+v, want Proposed 0, AlreadyOpen 2", rep)
	}

	open, err := Open(d)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(open) != 2 {
		t.Fatalf("open items = %d, want 2", len(open))
	}
	if err := Reject(d, "user", "not an edge", open[0].ID, now); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	rep, err = ProposeEdges(d, rs, store.Config{}, ParserProposer, cands, now)
	if err != nil {
		t.Fatalf("third run: %v", err)
	}
	if rep != (SuggestReport{AlreadyOpen: 1, PreviouslyRejected: 1}) {
		t.Fatalf("third run = %+v, want AlreadyOpen 1, PreviouslyRejected 1", rep)
	}

	if err := Approve(d, "user", "checked both ends", open[1].ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	rep, err = ProposeEdges(d, rs, store.Config{}, ParserProposer, cands, now)
	if err != nil {
		t.Fatalf("fourth run: %v", err)
	}
	if rep != (SuggestReport{PreviouslyRejected: 1, AlreadyVerified: 1}) {
		t.Fatalf("fourth run = %+v, want PreviouslyRejected 1, AlreadyVerified 1", rep)
	}

	es, err := edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 1 || es[0].SourceClass != "S2" || es[0].Relation != "image" {
		t.Fatalf("edges.Current = %+v, want one verified S2 image edge", es)
	}
}

// fixtureSymlinkRepo is fixtureRepo with one extra file that is a
// symlink: linkName is the repo-relative link, target the relative
// link target. Git stores the symlink as a symlink, so the resolved
// target of the link is what a file check reads.
func fixtureSymlinkRepo(t *testing.T, d *db.DB, root, dirName, name string, files map[string]string, linkName, target string) string {
	t.Helper()
	dir := filepath.Join(root, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dirName, err)
	}
	git(t, dir, "init")
	for n, content := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", n, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	linkPath := filepath.Join(dir, linkName)
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", linkName, err)
	}
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("symlink %s: %v", linkName, err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-m", "initial")
	id, err := repos.Identity(dir, nil)
	if err != nil {
		t.Fatalf("repos.Identity(%s): %v", dirName, err)
	}
	if err := repos.Save(d, "test", []repos.Repo{{ID: id, Name: name, Path: dir, Role: "unknown"}}); err != nil {
		t.Fatalf("repos.Save(%s): %v", name, err)
	}
	return id
}

// roleFixtureRepo is fixtureRepo with the repo's role assigned
// (SetRole, by its recorded path): the roles the bucket's repo_class
// reads from the repos table.
func roleFixtureRepo(t *testing.T, d *db.DB, root, dirName, name, role string, files map[string]string) string {
	t.Helper()
	id := fixtureRepo(t, d, root, dirName, name, files)
	if err := repos.SetRole(d, "test", filepath.Join(root, dirName), role); err != nil {
		t.Fatalf("repos.SetRole(%s): %v", name, err)
	}
	return id
}

// sensitivityField is the sensitivity field of a bucket key.
func sensitivityField(t *testing.T, key string) string {
	t.Helper()
	parts := strings.Split(key, "|")
	if len(parts) != 7 {
		t.Fatalf("bucket key %q has %d fields, want 7", key, len(parts))
	}
	return parts[5]
}

// TestProposeStoresBucket (phase 4, task 1): every proposal stores
// its bucket key on the item — the seven fields the ledger counts
// per class of change, computed once at proposal time. The tests
// cover the op (add, change, retract), the scope's repo role, an
// edge's up>down class, the machine sensitivity, the protected
// sensitivity (a .env, a symlink into a secrets folder, a home file
// under a live-config folder) and a scope repo the registry does not
// know (unknown).
func TestProposeStoresBucket(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	root := t.TempDir()

	docsID := roleFixtureRepo(t, d, root, "docs", "docs", "docs", map[string]string{
		"readme.md": "the docs\n",
	})
	serviceID := roleFixtureRepo(t, d, root, "svc", "service", "service", map[string]string{
		"svc.txt": "port 8080\n",
	})
	siteID := roleFixtureRepo(t, d, root, "site", "site", "site", map[string]string{
		"site.txt": "hello\n",
	})
	cfg := store.Config{}
	_ = serviceID
	_ = siteID

	// 1. An agent note scoped to the docs repo: a new note, S3,
	// normal (statement evidence), proposed by an agent.
	r1 := records.Record{
		Kind: "note", Key: "docs.style", Scope: "repo:" + docsID,
		Text: "keep the docs short", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}
	it1, err := ProposeRecord(d, cfg, "mcp", r1, now)
	if err != nil {
		t.Fatalf("ProposeRecord (docs note): %v", err)
	}
	if it1.Bucket != "add|note|S3|repo|docs|normal|agent" {
		t.Fatalf("bucket = %q, want add|note|S3|repo|docs|normal|agent", it1.Bucket)
	}
	// Stored on the row, not only on the returned item.
	var stored string
	if err := d.SQL().QueryRow(`SELECT bucket FROM review_items WHERE id=?`, it1.ID).Scan(&stored); err != nil {
		t.Fatalf("read the stored bucket: %v", err)
	}
	if stored != it1.Bucket {
		t.Fatalf("stored bucket = %q, want %q", stored, it1.Bucket)
	}

	// 2. After the approval, a second proposal for the key is a
	// change: a current version exists.
	if err := Approve(d, "user", "checked the docs", it1.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	r2 := r1
	r2.Text = "keep the docs shorter"
	it2, err := ProposeRecord(d, cfg, "mcp", r2, now)
	if err != nil {
		t.Fatalf("ProposeRecord (second docs note): %v", err)
	}
	if it2.Bucket != "change|note|S3|repo|docs|normal|agent" {
		t.Fatalf("bucket = %q, want change|note|S3|repo|docs|normal|agent", it2.Bucket)
	}

	// 3. A fact of a machine kind is machine, not normal.
	mcfg := store.Config{MachineKinds: []string{"version"}}
	f := facts.Fact{
		Key: "app.version", Kind: "version", Value: "1.2.3", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "from a session"}},
	}
	it3, err := Propose(d, mcfg, "mcp", f, now)
	if err != nil {
		t.Fatalf("Propose (version fact): %v", err)
	}
	if it3.Bucket != "add|fact:version|S3|global|-|machine|agent" {
		t.Fatalf("bucket = %q, want add|fact:version|S3|global|-|machine|agent", it3.Bucket)
	}

	// 4. An edge's repo class is the ends' roles, up>down.
	rs := loadRS(t, d)
	up, err := edges.ParseEnd("service:svc.txt:1", rs)
	if err != nil {
		t.Fatalf("ParseEnd up: %v", err)
	}
	down, err := edges.ParseEnd("site:site.txt:1", rs)
	if err != nil {
		t.Fatalf("ParseEnd down: %v", err)
	}
	it4, err := ProposeEdge(d, rs, cfg, "mcp", edges.Edge{
		Up: up, Down: down, Relation: "image", Note: "b runs a's image",
	}, now)
	if err != nil {
		t.Fatalf("ProposeEdge: %v", err)
	}
	if it4.Bucket != "add|edge:image|S3|global|service>site|normal|agent" {
		t.Fatalf("bucket = %q, want add|edge:image|S3|global|service>site|normal|agent", it4.Bucket)
	}

	// 5. A retraction proposal is op retract.
	base := records.Record{
		Kind: "note", Key: "golang.version", Scope: "global", Text: "1.22", SourceClass: "S1",
		Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
	}
	if _, _, err := records.Add(d, "cli", base, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	ret := records.Record{
		Kind: "note", Key: "golang.version", Scope: "global", Text: "1.22",
		Status: "retracted", WhyChanged: "the file changed", SourceClass: "S2",
		Evidence: []facts.Evidence{{SourceClass: "S2", Kind: "statement", Summary: "the file changed"}},
	}
	it5, err := ProposeRecord(d, cfg, "mcp", ret, now)
	if err != nil {
		t.Fatalf("ProposeRecord (retraction): %v", err)
	}
	if it5.Bucket != "retract|note|S2|global|-|normal|agent" {
		t.Fatalf("bucket = %q, want retract|note|S2|global|-|normal|agent", it5.Bucket)
	}

	// 6. repo_file evidence on a .env is protected.
	appID := roleFixtureRepo(t, d, root, "app", "app", "service", map[string]string{
		".env": "FOO=bar\n",
	})
	r6 := records.Record{
		Kind: "note", Key: "app.env.note", Scope: "repo:" + appID,
		Text: "the env file", SourceClass: "S2",
		Evidence: []facts.Evidence{{
			SourceClass: "S2", Kind: "repo_file", RepoID: appID, RelPath: ".env",
			LineStart: 1, ObservedAt: now.UTC().Format(time.RFC3339),
			Summary: "the .env file", Quote: "FOO=bar",
		}},
	}
	it6, err := ProposeRecord(d, cfg, "mcp", r6, now)
	if err != nil {
		t.Fatalf("ProposeRecord (.env note): %v", err)
	}
	if it6.Bucket != "add|note|S2|repo|service|protected|agent" {
		t.Fatalf("bucket = %q, want add|note|S2|repo|service|protected|agent", it6.Bucket)
	}

	// 7. A repo file that symlinks into a secrets folder is
	// protected: the name says config, the resolved target does not.
	linkID := fixtureSymlinkRepo(t, d, root, "link", "link",
		map[string]string{"secrets/key.json": "{}\n"},
		"config/app.json", "../secrets/key.json")
	if err := repos.SetRole(d, "test", filepath.Join(root, "link"), "service"); err != nil {
		t.Fatalf("repos.SetRole(link): %v", err)
	}
	r7 := records.Record{
		Kind: "note", Key: "link.app.note", Scope: "repo:" + linkID,
		Text: "the app config", SourceClass: "S2",
		Evidence: []facts.Evidence{{
			SourceClass: "S2", Kind: "repo_file", RepoID: linkID, RelPath: "config/app.json",
			LineStart: 1, ObservedAt: now.UTC().Format(time.RFC3339),
			Summary: "config/app.json", Quote: "{}",
		}},
	}
	it7, err := ProposeRecord(d, cfg, "mcp", r7, now)
	if err != nil {
		t.Fatalf("ProposeRecord (symlink note): %v", err)
	}
	if it7.Bucket != "add|note|S2|repo|service|protected|agent" {
		t.Fatalf("bucket = %q, want add|note|S2|repo|service|protected|agent", it7.Bucket)
	}

	// 8. home_file evidence under a live_config_dirs folder is
	// protected: the live config is not a place for agent changes.
	live := filepath.Join(userHome, "liveconf")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatalf("mkdir liveconf: %v", err)
	}
	if err := os.WriteFile(filepath.Join(live, "app.toml"), []byte("a = 1\n"), 0o644); err != nil {
		t.Fatalf("write app.toml: %v", err)
	}
	lcfg := store.Config{LiveConfigDirs: []string{live}}
	r8 := records.Record{
		Kind: "note", Key: "live.note", Scope: "global",
		Text: "the live config", SourceClass: "S2",
		Evidence: []facts.Evidence{{
			SourceClass: "S2", Kind: "home_file", RelPath: "liveconf/app.toml",
			ObservedAt: now.UTC().Format(time.RFC3339),
			Summary:    "the live config file", Quote: "a = 1",
		}},
	}
	it8, err := ProposeRecord(d, lcfg, "mcp", r8, now)
	if err != nil {
		t.Fatalf("ProposeRecord (live config note): %v", err)
	}
	if got := sensitivityField(t, it8.Bucket); got != "protected" {
		t.Fatalf("bucket = %q, want sensitivity protected", it8.Bucket)
	}

	// 9. A scope repo the registry does not know is unknown: the
	// class cannot be read, so the decision stays with a human later.
	unknownID := strings.Repeat("a", 40)
	r9 := records.Record{
		Kind: "note", Key: "unknown.note", Scope: "repo:" + unknownID,
		Text: "a note for an untracked repo", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}
	it9, err := ProposeRecord(d, cfg, "mcp", r9, now)
	if err != nil {
		t.Fatalf("ProposeRecord (unknown repo note): %v", err)
	}
	if it9.Bucket != "add|note|S3|repo|unknown|normal|agent" {
		t.Fatalf("bucket = %q, want add|note|S3|repo|unknown|normal|agent", it9.Bucket)
	}
}

// TestApproveStoresResultRow (phase 4, task 1): the approval stores
// the row the change wrote on the item — the new facts row, the new
// (or, for a retraction, the retracted) records row, the new edges
// row — taken from the change's own audit event, so a supersede never
// passes for the new row. An approval that changed nothing (a fact
// set to its current value) stores result_tbl "none": there is no
// row to undo.
func TestApproveStoresResultRow(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	cfg := store.Config{}

	// A note: the result is the new records row, current for the key.
	it, err := ProposeRecord(d, cfg, "mcp", records.Record{
		Kind: "note", Key: "a.note", Scope: "global", Text: "a note", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined"}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := Approve(d, "user", "checked", it.ID, now); err != nil {
		t.Fatalf("Approve (note): %v", err)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	cur, err := records.CurrentRow(d.SQL(), "note", "a.note", "global")
	if err != nil {
		t.Fatalf("records.CurrentRow: %v", err)
	}
	if got.ResultTbl != "records" || got.ResultRow != cur.Row {
		t.Fatalf("result = %s/%d, want records/%d (the current row)", got.ResultTbl, got.ResultRow, cur.Row)
	}

	// A fact: the result is the new facts row.
	it2, err := Propose(d, cfg, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if err := Approve(d, "user", "checked", it2.ID, now); err != nil {
		t.Fatalf("Approve (fact): %v", err)
	}
	got2, err := Get(d, it2.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if got2.ResultTbl != "facts" || got2.ResultRow != f.Row {
		t.Fatalf("result = %s/%d, want facts/%d (the current row)", got2.ResultTbl, got2.ResultRow, f.Row)
	}

	// An edge: the result is the new edges row.
	edgeFixture(t, d)
	rs := loadRS(t, d)
	ite := proposeImageEdge(t, d, rs, "mcp", now)
	if err := Approve(d, "user", "checked both ends", ite.ID, now); err != nil {
		t.Fatalf("Approve (edge): %v", err)
	}
	got3, err := Get(d, ite.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	es, err := edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 1 {
		t.Fatalf("edges.Current = %d rows, want 1", len(es))
	}
	if got3.ResultTbl != "edges" || got3.ResultRow != es[0].Row {
		t.Fatalf("result = %s/%d, want edges/%d (the verified row)", got3.ResultTbl, got3.ResultRow, es[0].Row)
	}

	// A fact proposal equal to the current value changes nothing:
	// the approval is a no-op and stores "none", with no row.
	if _, err := facts.Set(d, "cli", statedFact("app.timeout", "30s"), now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	it4, err := Propose(d, cfg, "mcp", facts.Fact{
		Key: "app.timeout", Kind: "service", Value: "30s", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("Propose (no-op fact): %v", err)
	}
	if err := Approve(d, "user", "checked", it4.ID, now); err != nil {
		t.Fatalf("Approve (no-op fact): %v", err)
	}
	got4, err := Get(d, it4.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got4.ResultTbl != "none" || got4.ResultRow != 0 {
		t.Fatalf("result = %s/%d, want none/0 (the approval changed nothing)", got4.ResultTbl, got4.ResultRow)
	}
}

// TestLevelBucketsIsolated (phase 4, task 2, the phase's review
// focus): trust must not leak between buckets — four clean user
// approvals of agent notes in a docs repo take the docs note bucket
// to auto, while the same note class in a site repo, a host-config
// repo and global stays ask 0/2: the docs bucket's history is not
// the site's, the host's or the global one's, and those proposals
// wait as today.
func TestLevelBucketsIsolated(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	docsID := roleFixtureRepo(t, d, root, "docs", "docs", "docs", map[string]string{
		"readme.md": "the docs\n",
	})
	siteID := roleFixtureRepo(t, d, root, "site", "site", "site", map[string]string{
		"site.txt": "hello\n",
	})
	hostID := roleFixtureRepo(t, d, root, "host", "host", "host-config", map[string]string{
		"host.toml": "a = 1\n",
	})
	// The ledger counts from ledger_since (the spec's Q2): a fresh
	// database stamps the setting with the migration time, not the
	// test's clock, so the test moves it before its own weeks-old
	// approvals. SQL() is the query-only handle; the write goes
	// through d.Write like every other.
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE settings SET value='2026-01-01T00:00:00Z' WHERE key='ledger_since'`); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "set", Table: "settings", RecordID: "ledger_since",
			After: `{"value":"2026-01-01T00:00:00Z"}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("move ledger_since: %v", err)
	}
	cfg := store.Config{GraduationThreshold: 2}
	proposal := func(key, scope string) records.Record {
		return records.Record{
			Kind: "note", Key: key, Scope: scope, Text: "a note for the bucket test",
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}
	}
	// Four clean user approvals in the docs bucket, weeks old (the
	// clean window is 7 days).
	for i := 1; i <= 4; i++ {
		at := now.AddDate(0, 0, -8-i)
		it, err := ProposeRecord(d, cfg, "mcp", proposal("docs.note."+strconv.Itoa(i), "repo:"+docsID), at)
		if err != nil {
			t.Fatalf("ProposeRecord (docs note %d): %v", i, err)
		}
		if it.Bucket != "add|note|S3|repo|docs|normal|agent" {
			t.Fatalf("docs note %d bucket = %q, want the docs note bucket", i, it.Bucket)
		}
		if err := Approve(d, "user", "checked the docs", it.ID, at); err != nil {
			t.Fatalf("Approve (docs note %d): %v", i, err)
		}
	}
	// The same note class elsewhere: proposed and still open —
	// waiting as today, whatever docs has earned.
	for key, scope := range map[string]string{
		"site.note":   "repo:" + siteID,
		"host.note":   "repo:" + hostID,
		"global.note": "global",
	} {
		if _, err := ProposeRecord(d, cfg, "mcp", proposal(key, scope), now); err != nil {
			t.Fatalf("ProposeRecord (%s): %v", key, err)
		}
	}
	check := func(bucket, wantLevel string, wantClean, wantNeed int) {
		t.Helper()
		var st ledger.State
		var err error
		if st, err = BucketState(d.SQL(), cfg, bucket, now); err != nil {
			t.Fatalf("BucketState (%s): %v", bucket, err)
		}
		if st.Level != wantLevel || st.Clean != wantClean || st.Need != wantNeed {
			t.Errorf("%s = %s %d/%d, want %s %d/%d", bucket, st.Level, st.Clean, st.Need, wantLevel, wantClean, wantNeed)
		}
	}
	check("add|note|S3|repo|docs|normal|agent", "auto", 4, 4)
	check("add|note|S3|repo|site|normal|agent", "ask", 0, 2)
	check("add|note|S3|repo|host-config|normal|agent", "ask", 0, 2)
	check("add|note|S3|global|-|normal|agent", "ask", 0, 2)
}

// TestProposeStoresBucketNamedRepo (phase 4, review round 1, C1): a
// named checkout is its own repo in the registry — the full identity
// <root>-<name> as repos.Identity stores it — and a note in it
// carries its own role's bucket, not the plain checkout of the same
// root commit's.
func TestProposeStoresBucketNamedRepo(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	root := t.TempDir()
	plainID := roleFixtureRepo(t, d, root, "plain", "plain", "docs", map[string]string{
		"readme.md": "the docs\n",
	})
	// The second checkout: a clone of the same root commit, whose
	// top folder is named in repo_names, so its identity carries the
	// -named suffix and the registry knows it under that identity.
	namedDir := filepath.Join(root, "named")
	git(t, root, "clone", filepath.Join(root, "plain"), namedDir)
	namedID, err := repos.Identity(namedDir, map[string]string{namedDir: "named"})
	if err != nil {
		t.Fatalf("repos.Identity(named): %v", err)
	}
	if !strings.HasSuffix(namedID, "-named") {
		t.Fatalf("the named identity %q does not carry the -named suffix", namedID)
	}
	if err := repos.Save(d, "test", []repos.Repo{{ID: namedID, Name: "named", Path: namedDir, Role: "unknown"}}); err != nil {
		t.Fatalf("repos.Save(named): %v", err)
	}
	if err := repos.SetRole(d, "test", namedDir, "site"); err != nil {
		t.Fatalf("repos.SetRole(named): %v", err)
	}
	note := func(key, scope string) records.Record {
		return records.Record{
			Kind: "note", Key: key, Scope: scope, Text: "a note for the named-repo test",
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}
	}
	it, err := ProposeRecord(d, store.Config{}, "mcp", note("named.note", "repo:"+namedID), now)
	if err != nil {
		t.Fatalf("ProposeRecord (named): %v", err)
	}
	if it.Bucket != "add|note|S3|repo|site|normal|agent" {
		t.Fatalf("named bucket = %q, want the site bucket", it.Bucket)
	}
	it2, err := ProposeRecord(d, store.Config{}, "mcp", note("plain.note", "repo:"+plainID), now)
	if err != nil {
		t.Fatalf("ProposeRecord (plain): %v", err)
	}
	if it2.Bucket != "add|note|S3|repo|docs|normal|agent" {
		t.Fatalf("plain bucket = %q, want the docs bucket", it2.Bucket)
	}
}

// proposedNote builds the note a record proposal carries: source
// class S3 (mined, a candidate only) with one statement evidence.
func proposedNote(key, text string) records.Record {
	return records.Record{
		Kind: "note", Key: key, Scope: "global", Text: text,
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}
}

// statedDecision is a user-stated (S1) decision: the base version an
// edit's stale check and current-value check run against.
func statedDecision(key, question, text string) records.Record {
	return records.Record{
		Kind: "decision", Key: key, Scope: "global", Text: text, Question: question,
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
	}
}

// TestApproveEditedRecord (v1, task 3): the user's edit is stored as
// the user's own record — S1, decided by the user — with its evidence
// linking back to the proposal, and the proposal closes as rejected,
// replaced by the edit: not a clean approval of the agent's change.
func TestApproveEditedRecord(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it, err := ProposeRecord(d, store.Config{}, "mcp", proposedNote("test.run", "Run tests"), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	body, err := EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var rec records.Record
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	rec.Text = "Run the race tests"
	edited, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal the edited JSON: %v", err)
	}

	newID, err := ApproveEdited(d, it.ID, edited, now)
	if err != nil {
		t.Fatalf("ApproveEdited: %v", err)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "rejected" {
		t.Fatalf("item state = %q, want rejected (the edit replaces the proposal)", got.State)
	}
	if got.DecidedBy != "user" {
		t.Fatalf("item decided_by = %q, want user", got.DecidedBy)
	}
	if want := "replaced by your edit: " + newID; got.Checked != want {
		t.Fatalf("item checked = %q, want %q", got.Checked, want)
	}
	if !strings.HasPrefix(got.Checked, "replaced by your edit: note-") {
		t.Fatalf("item checked = %q, want the replaced-by-your-edit line naming the note", got.Checked)
	}
	r, err := records.Get(d, "note", "test.run", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if r.Text != "Run the race tests" {
		t.Fatalf("stored note text = %q, want the edited text", r.Text)
	}
	if r.DecidedBy != "user" || r.SourceClass != "S1" {
		t.Fatalf("stored note decided_by %q class %q, want user S1 (the user's own record)", r.DecidedBy, r.SourceClass)
	}
	if want := fmt.Sprintf("note-%d", r.Row); newID != want {
		t.Fatalf("new id = %q, want the stored note's id %q", newID, want)
	}
	if len(r.Evidence) != 1 {
		t.Fatalf("evidence = %d rows, want 1 (the link to the proposal)", len(r.Evidence))
	}
	if !strings.HasPrefix(r.Evidence[0].Summary, "edited from proposal note-") {
		t.Fatalf("evidence summary = %q, want the edited-from-proposal link", r.Evidence[0].Summary)
	}
}

// TestApproveEditedFact (v1, task 3): the edited fact value is stored
// as stated by the user, and the proposal closes as replaced by the
// edit, the checked line naming the fact's key.
func TestApproveEditedFact(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("api.port", "8081", "guessed in session"), now)
	body, err := EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var f facts.Fact
	if err := json.Unmarshal(body, &f); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	f.Value = "8082"
	edited, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal the edited JSON: %v", err)
	}

	newID, err := ApproveEdited(d, it.ID, edited, now)
	if err != nil {
		t.Fatalf("ApproveEdited: %v", err)
	}
	if newID != "api.port" {
		t.Fatalf("new id = %q, want the fact's key", newID)
	}
	cur, err := facts.Get(d, "api.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if cur.Value != "8082" {
		t.Fatalf("current fact value = %q, want the edited 8082", cur.Value)
	}
	if cur.SourceClass != "S1" {
		t.Fatalf("stored fact source class = %q, want S1 (stated by the user)", cur.SourceClass)
	}
	if len(cur.Evidence) != 1 || !strings.HasPrefix(cur.Evidence[0].Summary, "edited from proposal fact-") {
		t.Fatalf("evidence = %+v, want one row linking to the proposal", cur.Evidence)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "rejected" {
		t.Fatalf("item state = %q, want rejected (the edit replaces the proposal)", got.State)
	}
	if want := "replaced by your edit: api.port"; got.Checked != want {
		t.Fatalf("item checked = %q, want %q", got.Checked, want)
	}
}

// TestApproveEditedRefusals (v1, task 3, review focus 6): an edit that
// changes nothing, changes the proposal's identity (kind, key), or is
// not JSON at all is refused, and an edge item is not editable — every
// refusal leaves the item open and the audit untouched.
func TestApproveEditedRefusals(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	it, err := ProposeRecord(d, store.Config{}, "mcp", proposedNote("test.run", "Run tests"), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	body, err := EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var rec records.Record
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	same, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	kindChanged := rec
	kindChanged.Kind = "rule"
	bKind, err := json.Marshal(kindChanged)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	keyChanged := rec
	keyChanged.Key = "test.other"
	bKey, err := json.Marshal(keyChanged)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	scopeChanged := rec
	scopeChanged.Scope = "repo:" + strings.Repeat("a", 40)
	bScope, err := json.Marshal(scopeChanged)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	auditCount := func() int {
		var n int
		if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&n); err != nil {
			t.Fatalf("count audit: %v", err)
		}
		return n
	}
	before := auditCount()
	refuse := func(name string, item int64, edited []byte) {
		t.Run(name, func(t *testing.T) {
			_, err := ApproveEdited(d, item, edited, now)
			if err == nil {
				t.Fatal("ApproveEdited succeeded, want a refusal")
			}
			got, gerr := Get(d, item)
			if gerr != nil {
				t.Fatalf("Get: %v", gerr)
			}
			if got.State != "open" {
				t.Fatalf("item state = %q, want open (the refusal commits nothing)", got.State)
			}
			if after := auditCount(); after != before {
				t.Fatalf("audit rows %d -> %d, want unchanged", before, after)
			}
		})
	}
	refuse("record-unchanged", it.ID, same)
	refuse("record-kind", it.ID, bKind)
	refuse("record-key", it.ID, bKey)
	refuse("record-scope", it.ID, bScope)
	refuse("record-invalid", it.ID, []byte("{not json"))

	fit := mustPropose(t, d, store.Config{}, "mcp", proposedFact("api.port", "8081", "guessed in session"), now)
	fbody, err := EditableJSON(fit)
	if err != nil {
		t.Fatalf("EditableJSON (fact): %v", err)
	}
	var ff facts.Fact
	if err := json.Unmarshal(fbody, &ff); err != nil {
		t.Fatalf("unmarshal the editable JSON (fact): %v", err)
	}
	fsame, err := json.Marshal(ff)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	fkey := ff
	fkey.Key = "api.ports"
	bFKey, err := json.Marshal(fkey)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	before = auditCount()
	refuse("fact-unchanged", fit.ID, fsame)
	refuse("fact-key", fit.ID, bFKey)
	refuse("fact-invalid", fit.ID, []byte("[1,"))

	edgeFixture(t, d)
	rs := loadRS(t, d)
	eit := proposeImageEdge(t, d, rs, "mcp", now)
	before = auditCount()
	refuse("edge", eit.ID, []byte(`{"note":"not an edge edit"}`))
}

// TestApproveEditedRefusesStaleFact (v1, task 3b, K): an edit, like an
// approval, refuses to overwrite a fact that moved on after the
// proposal: the base check runs inside the edit's transaction, with
// the approval's refusal, and a refusal commits nothing.
func TestApproveEditedRefusesStaleFact(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	if _, err := facts.Set(d, "user", statedFact("stale.edited.fact", "v1"), now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("stale.edited.fact", "v2", "guessed in session"), now)
	// The user moved the fact on after the proposal.
	if _, err := facts.Set(d, "user", statedFact("stale.edited.fact", "v9"), now.Add(time.Minute)); err != nil {
		t.Fatalf("facts.Set (move on): %v", err)
	}
	body, err := EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var f facts.Fact
	if err := json.Unmarshal(body, &f); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	f.Value = "v3"
	edited, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal the edited JSON: %v", err)
	}
	before := auditCount(t, d)
	_, err = ApproveEdited(d, it.ID, edited, now)
	if err == nil {
		t.Fatal("ApproveEdited succeeded, want the stale refusal")
	}
	if want := "the fact changed since this proposal; reject it and propose again"; !strings.Contains(err.Error(), want) {
		t.Fatalf("refusal = %q, want it to carry %q", err, want)
	}
	if after := auditCount(t, d); after != before {
		t.Fatalf("audit rows %d -> %d, want unchanged (the refusal commits nothing)", before, after)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open", got.State)
	}
	cur, err := facts.Get(d, "stale.edited.fact")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if cur.Value != "v9" {
		t.Fatalf("current value = %q, want v9 (the edit commits nothing)", cur.Value)
	}
}

// TestApproveEditedRefusesStaleRecord (v1, task 3b, K): the same for a
// record: a current row that moved on after the proposal is a
// different record from the one the user was shown.
func TestApproveEditedRefusesStaleRecord(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	if _, _, err := records.Add(d, "user", statedDecision("stale.edited.decision", "which runner", "the fast runner"), now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	it, err := ProposeRecord(d, store.Config{}, "mcp", proposedDecision("stale.edited.decision", "which runner", "the stable runner"), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	// The user moved the decision on after the proposal.
	mover := statedDecision("stale.edited.decision", "which runner", "the measured runner")
	mover.WhyChanged = "measured it"
	if _, _, err := records.Add(d, "user", mover, now.Add(time.Minute)); err != nil {
		t.Fatalf("records.Add (move on): %v", err)
	}
	body, err := EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var rec records.Record
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	rec.Text = "the new runner"
	edited, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal the edited JSON: %v", err)
	}
	before := auditCount(t, d)
	_, err = ApproveEdited(d, it.ID, edited, now)
	if err == nil {
		t.Fatal("ApproveEdited succeeded, want the stale refusal")
	}
	if want := "the fact changed since this proposal; reject it and propose again"; !strings.Contains(err.Error(), want) {
		t.Fatalf("refusal = %q, want it to carry %q", err, want)
	}
	if after := auditCount(t, d); after != before {
		t.Fatalf("audit rows %d -> %d, want unchanged (the refusal commits nothing)", before, after)
	}
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open", got.State)
	}
	cur, err := records.Get(d, "decision", "stale.edited.decision", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if cur.Text != "the measured runner" {
		t.Fatalf("current text = %q, want the user's move on (the edit commits nothing)", cur.Text)
	}
}

// TestApproveEditedRefusesMetadataOnlyEdit (v1, task 3b, L): an edit
// that changes only the fields the edit itself overwrites (source
// class and evidence here) changes nothing that is stored: the
// comparison runs after normalizing those fields to the values the
// edit stores, so the agent's text cannot be stored as the user's.
func TestApproveEditedRefusesMetadataOnlyEdit(t *testing.T) {
	d := newDB(t)
	now := time.Now()

	t.Run("record", func(t *testing.T) {
		it, err := ProposeRecord(d, store.Config{}, "mcp", proposedNote("meta.edited.note", "Run tests"), now)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		body, err := EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var rec records.Record
		if err := json.Unmarshal(body, &rec); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		rec.SourceClass = "S1"
		rec.Evidence = []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the user's own summary"}}
		edited, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		before := auditCount(t, d)
		_, err = ApproveEdited(d, it.ID, edited, now)
		if err == nil {
			t.Fatal("ApproveEdited succeeded, want the changes-nothing refusal")
		}
		if want := "the edit changes nothing; approve or reject the proposal as proposed"; !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal = %q, want it to carry %q", err, want)
		}
		if after := auditCount(t, d); after != before {
			t.Fatalf("audit rows %d -> %d, want unchanged", before, after)
		}
		got, err := Get(d, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open", got.State)
		}
	})

	t.Run("fact", func(t *testing.T) {
		it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("meta.edited.port", "8081", "guessed in session"), now)
		body, err := EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var f facts.Fact
		if err := json.Unmarshal(body, &f); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		f.SourceClass = "S1"
		f.Evidence = []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the user's own summary"}}
		edited, err := json.Marshal(f)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		before := auditCount(t, d)
		_, err = ApproveEdited(d, it.ID, edited, now)
		if err == nil {
			t.Fatal("ApproveEdited succeeded, want the changes-nothing refusal")
		}
		if want := "the edit changes nothing; approve or reject the proposal as proposed"; !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal = %q, want it to carry %q", err, want)
		}
		if after := auditCount(t, d); after != before {
			t.Fatalf("audit rows %d -> %d, want unchanged", before, after)
		}
		got, err := Get(d, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open", got.State)
		}
	})
}

// TestApproveEditedRefusesStoreManagedOnlyEdit (v1, re-review): the
// fields the store assigns itself (row, status, valid_to, supersedes,
// and a fact's last_checked) are not the user's words, so an edit of
// only those changes nothing: refused, item open, no audit row.
func TestApproveEditedRefusesStoreManagedOnlyEdit(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	refused := func(t *testing.T, id int64, edited []byte) {
		t.Helper()
		before := auditCount(t, d)
		_, err := ApproveEdited(d, id, edited, now)
		if err == nil || !strings.Contains(err.Error(), "the edit changes nothing") {
			t.Fatalf("ApproveEdited = %v, want the changes-nothing refusal", err)
		}
		if after := auditCount(t, d); after != before {
			t.Fatalf("audit rows %d -> %d, want unchanged", before, after)
		}
		got, err := Get(d, id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open", got.State)
		}
	}

	t.Run("record", func(t *testing.T) {
		it, err := ProposeRecord(d, store.Config{}, "mcp", proposedNote("managed.edited.note", "Run tests"), now)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		body, err := EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var rec records.Record
		if err := json.Unmarshal(body, &rec); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		rec.Row, rec.Status, rec.ValidTo, rec.Supersedes = 99, "retracted", "2030-01-01T00:00:00Z", 7
		edited, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		refused(t, it.ID, edited)
	})

	t.Run("fact", func(t *testing.T) {
		it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("managed.edited.port", "8081", "guessed in session"), now)
		body, err := EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var f facts.Fact
		if err := json.Unmarshal(body, &f); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		f.Row, f.Status, f.ValidTo, f.Supersedes = 99, "verified", "2030-01-01T00:00:00Z", 7
		f.LastChecked = now.UTC().Format(time.RFC3339)
		edited, err := json.Marshal(f)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		refused(t, it.ID, edited)
	})
}

// TestApproveEditedRefusesCurrentValue (v1, task 3b, L): an edit equal
// to what is already stored would be a no-op store, yet the item would
// close as replaced and point at the old row: it is refused, nothing
// is written, and the item stays open.
func TestApproveEditedRefusesCurrentValue(t *testing.T) {
	d := newDB(t)
	now := time.Now()

	t.Run("fact", func(t *testing.T) {
		if _, err := facts.Set(d, "user", statedFact("current.edited.fact", "8080"), now); err != nil {
			t.Fatalf("facts.Set: %v", err)
		}
		it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("current.edited.fact", "8081", "guessed in session"), now)
		body, err := EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var f facts.Fact
		if err := json.Unmarshal(body, &f); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		f.Value = "8080"
		edited, err := json.Marshal(f)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		before := auditCount(t, d)
		_, err = ApproveEdited(d, it.ID, edited, now)
		if err == nil {
			t.Fatal("ApproveEdited succeeded, want the matches-stored-value refusal")
		}
		if want := "your edit matches what is already stored; reject the proposal instead"; !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal = %q, want it to carry %q", err, want)
		}
		if after := auditCount(t, d); after != before {
			t.Fatalf("audit rows %d -> %d, want unchanged", before, after)
		}
		got, err := Get(d, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open", got.State)
		}
		hist, err := facts.History(d, "current.edited.fact")
		if err != nil {
			t.Fatalf("facts.History: %v", err)
		}
		if len(hist) != 1 {
			t.Fatalf("fact rows = %d, want 1 (nothing stored)", len(hist))
		}
	})

	t.Run("record", func(t *testing.T) {
		if _, _, err := records.Add(d, "user", statedNote("current.edited.note", "version one"), now); err != nil {
			t.Fatalf("records.Add: %v", err)
		}
		it, err := ProposeRecord(d, store.Config{}, "mcp", proposedNote("current.edited.note", "version two"), now)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		body, err := EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var rec records.Record
		if err := json.Unmarshal(body, &rec); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		rec.Text = "version one"
		edited, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		before := auditCount(t, d)
		_, err = ApproveEdited(d, it.ID, edited, now)
		if err == nil {
			t.Fatal("ApproveEdited succeeded, want the matches-stored-value refusal")
		}
		if want := "your edit matches what is already stored; reject the proposal instead"; !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal = %q, want it to carry %q", err, want)
		}
		if after := auditCount(t, d); after != before {
			t.Fatalf("audit rows %d -> %d, want unchanged", before, after)
		}
		got, err := Get(d, it.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open", got.State)
		}
		hist, err := records.History(d, "note", "current.edited.note", "global")
		if err != nil {
			t.Fatalf("records.History: %v", err)
		}
		if len(hist) != 1 {
			t.Fatalf("record rows = %d, want 1 (nothing stored)", len(hist))
		}
	})
}

// TestApproveFactChangeRefusedAfterUndo (phase 4, review round 1,
// C2): a fact change proposed while the fact exists is refused when
// the fact is gone by the time it is approved — the base froze a
// value, and a key with no current row is a move on (the undo of the
// add retracted it), not a new add: approving would store the change
// under the change bucket's authority.
func TestApproveFactChangeRefusedAfterUndo(t *testing.T) {
	d := newDB(t)
	cfg := store.Config{}
	t0 := time.Now()
	add := mustPropose(t, d, cfg, "mcp", proposedFact("c2.app.port", "8080", "guessed in session"), t0)
	if err := Approve(d, "user", "checked", add.ID, t0); err != nil {
		t.Fatalf("Approve (add): %v", err)
	}
	change := mustPropose(t, d, cfg, "mcp", proposedFact("c2.app.port", "9091", "guessed later"), t0.Add(time.Minute))
	if change.BaseValue != "8080" {
		t.Fatalf("BaseValue = %q, want the frozen current value", change.BaseValue)
	}
	// The undo of the add retracts the fact through
	// facts.RetractTx: the key has no current row any more.
	if _, err := Undo(d, cfg, "fact-"+strconv.FormatInt(add.ID, 10), "the add was wrong", t0.Add(2*time.Minute)); err != nil {
		t.Fatalf("Undo (the add): %v", err)
	}
	cur, err := facts.CurrentRow(d.SQL(), "c2.app.port")
	if err != nil {
		t.Fatalf("facts.CurrentRow: %v", err)
	}
	if cur.Key != "" {
		t.Fatalf("current row %q, want none (the undo retracted the add)", cur.Value)
	}
	err = Approve(d, "user", "checked", change.ID, t0.Add(3*time.Minute))
	if err == nil {
		t.Fatal("Approve accepted a fact change whose base is gone")
	}
	if want := "memorai: the fact changed since this proposal; reject it and propose again"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	got, gerr := Get(d, change.ID)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open (the refusal commits nothing)", got.State)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM facts WHERE key=?`, "c2.app.port").Scan(&n); err != nil {
		t.Fatalf("count facts: %v", err)
	}
	if n != 1 {
		t.Fatalf("facts has %d rows, want 1 (the retracted add; the change added none)", n)
	}
}

// TestDecidedByUser (v1 plan C, task 1): the items the user decided
// themselves in the window — approved and rejected alike — newest
// first; the reviewer agent's decisions and the user's decisions
// older than the window stay out, the undos-table EXISTS sets the
// derived Undone field.
func TestDecidedByUser(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	// 1: approved by the user, inside the window.
	it1 := mustPropose(t, d, store.Config{}, "mcp", proposedFact("dbyu.approved", "8080", "the port"), now)
	if err := Approve(d, "user", "read it", it1.ID, now); err != nil {
		t.Fatalf("Approve (user): %v", err)
	}
	// 2: rejected by the user, inside the window; the newest item.
	it2 := mustPropose(t, d, store.Config{}, "mcp", proposedFact("dbyu.rejected", "9090", "the port"), now)
	if err := Reject(d, "user", "not it", it2.ID, now); err != nil {
		t.Fatalf("Reject (user): %v", err)
	}
	// 3: approved by the reviewer agent: not the user's decision.
	it3 := mustPropose(t, d, store.Config{}, "mcp", proposedFact("dbyu.other", "7070", "the port"), now)
	if err := Approve(d, "codex", "checked it", it3.ID, now); err != nil {
		t.Fatalf("Approve (codex): %v", err)
	}
	// 4: the user's decision 8 days before now: outside the window.
	older := now.AddDate(0, 0, -8)
	it4 := mustPropose(t, d, store.Config{}, "mcp", proposedFact("dbyu.older", "6060", "the port"), older)
	if err := Approve(d, "user", "read it", it4.ID, older); err != nil {
		t.Fatalf("Approve (user, older): %v", err)
	}
	got, err := DecidedByUser(d, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("DecidedByUser: %v", err)
	}
	if len(got) != 2 {
		ids := make([]int64, len(got))
		for i := range got {
			ids[i] = got[i].ID
		}
		t.Fatalf("DecidedByUser = %d items %v, want the two user decisions in the window", len(got), ids)
	}
	if got[0].ID != it2.ID || got[1].ID != it1.ID {
		t.Fatalf("DecidedByUser order = (%d, %d), want (%d, %d) newest first", got[0].ID, got[1].ID, it2.ID, it1.ID)
	}
	if got[0].State != "rejected" || got[1].State != "approved" {
		t.Fatalf("states = (%q, %q), want (rejected, approved)", got[0].State, got[1].State)
	}
	if got[0].Undone || got[1].Undone {
		t.Fatalf("Undone = (%v, %v), want (false, false): no undos", got[0].Undone, got[1].Undone)
	}
}

// TestDecidedByUserByDecisionTime: Recent lists what the user decided
// last first — by the decision's time, not by when the item was
// proposed: an older proposal decided later comes first.
func TestDecidedByUserByDecisionTime(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	older := mustPropose(t, d, store.Config{}, "mcp", proposedFact("dbyu.first", "1", "the port"), now.Add(-3*time.Hour))
	newer := mustPropose(t, d, store.Config{}, "mcp", proposedFact("dbyu.second", "2", "the port"), now.Add(-3*time.Hour))
	if err := Approve(d, "user", "read it", newer.ID, now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("Approve (newer, first): %v", err)
	}
	if err := Approve(d, "user", "read it", older.ID, now.Add(-1*time.Hour)); err != nil {
		t.Fatalf("Approve (older, last): %v", err)
	}
	got, err := DecidedByUser(d, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("DecidedByUser: %v", err)
	}
	if len(got) != 2 || got[0].ID != older.ID || got[1].ID != newer.ID {
		ids := make([]int64, len(got))
		for i := range got {
			ids[i] = got[i].ID
		}
		t.Fatalf("DecidedByUser = %v, want [%d %d]: the last decision first", ids, older.ID, newer.ID)
	}
}
