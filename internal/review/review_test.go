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
	"github.com/StefVanG/memorai/internal/records"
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
	it, err := ProposeRecord(d, "mcp", proposedRecord("db.driver", "modernc", "pure Go", ""), now)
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

// TestProposeRecordSecondOpenRefused: an open record proposal for the
// same (target, key, scope) refuses a second proposal with the exact
// error text, and the first proposal stays unchanged.
func TestProposeRecordSecondOpenRefused(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	first, err := ProposeRecord(d, "mcp", proposedRecord("db.driver", "modernc", "pure Go", ""), now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}

	_, err = ProposeRecord(d, "mcp", proposedRecord("db.driver", "mattn", "faster", ""), now)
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
	if _, err := Propose(d, "mcp", proposedFact("db.driver", "8080", "guessed"), now); err != nil {
		t.Fatalf("Propose fact: %v", err)
	}
	if _, err := ProposeRecord(d, "mcp", proposedRecord("db.driver", "modernc", "pure Go", ""), now); err != nil {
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
	it, err := ProposeRecord(d, "mcp", proposedRecord("db.driver", "mattn", "the cgo driver", "revisited"), now)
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
	it, err := ProposeRecord(d, "mcp", prop, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	text, err := Detail(d, it)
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
	if _, err := Propose(d, secret, proposedFact("app.port", "9090", "guess"), now); err == nil {
		t.Fatal("Propose with a secret proposer succeeded, want a refusal")
	} else if !strings.Contains(err.Error(), "proposer") || !strings.Contains(err.Error(), "secret pattern") || strings.Contains(err.Error(), secret) {
		t.Fatalf("proposer refusal = %q, want the field named without the value", err)
	}
	if _, err := ProposeRecord(d, secret, proposedRecord("db.driver", "modernc", "pure Go", ""), now); err == nil {
		t.Fatal("ProposeRecord with a secret proposer succeeded, want a refusal")
	} else if !strings.Contains(err.Error(), "proposer") || strings.Contains(err.Error(), secret) {
		t.Fatalf("proposer refusal = %q, want the field named without the value", err)
	}

	// A secret checked note is refused at approve time.
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guess"), now)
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
	it := mustPropose(t, d, "mcp", proposedFact("app.port", "9090", "guessed in session"), now)
	text, err := Detail(d, it)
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
	fresh := mustPropose(t, d, "mcp", proposedFact("other.port", "1", "guessed"), now)
	text2, err := Detail(d, fresh)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if !strings.Contains(text2, "replaces: nothing (new)") {
		t.Errorf("Detail for a new fact lacks the replaces: nothing (new) line:\n%s", text2)
	}
}
