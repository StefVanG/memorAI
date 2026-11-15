// Package review tests: review items in the database replace the
// pending-facts files (phase 0, task 4). An agent's proposal is a row
// a human decides through the CLI; approving sets the fact and closes
// the item in one write (design §3), the proposer can never approve
// its own change, and decided items are kept forever (design §4).
package review

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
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
func mustPropose(t *testing.T, d *db.DB, proposer string, f facts.Fact, now time.Time) Item {
	t.Helper()
	it, err := Propose(d, proposer, f, now)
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
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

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
	first := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "first guess"), now)

	_, err := Propose(d, "mcp", proposedFact("app.port", "7070", "second guess"), now)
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
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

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
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)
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
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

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
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)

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
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)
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

	other := mustPropose(t, d, "mcp", proposedFact("other.key", "1", "guessed"), now)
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
		if _, err := Propose(d, "mcp", f, now); err == nil {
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
			_, errs[i] = Propose(d, "mcp", proposedFact("app.port", "9090", "guess"), now)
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
