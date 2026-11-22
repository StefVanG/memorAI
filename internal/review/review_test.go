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
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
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
	fresh := mustPropose(t, d, "mcp", proposedFact("other.port", "1", "guessed"), now)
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
	it, err := ProposeRecord(d, "mcp", r, now)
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
	it2, err := ProposeRecord(d, "mcp", records.Record{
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
	it, err := ProposeRecord(d, "mcp", r, now)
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
	it, err := ProposeEdge(d, rs, proposer, edges.Edge{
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
	_, err = ProposeEdge(d, rs, "mcp", edges.Edge{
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
	it2, err := ProposeEdge(d, rs, "mcp", edges.Edge{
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
	_, err = ProposeEdge(d, rs, "mcp", edges.Edge{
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

	rep, err := ProposeEdges(d, rs, ParserProposer, cands, now)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if rep != (SuggestReport{Proposed: 2}) {
		t.Fatalf("first run = %+v, want Proposed 2", rep)
	}

	rep, err = ProposeEdges(d, rs, ParserProposer, cands, now)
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
	rep, err = ProposeEdges(d, rs, ParserProposer, cands, now)
	if err != nil {
		t.Fatalf("third run: %v", err)
	}
	if rep != (SuggestReport{AlreadyOpen: 1, PreviouslyRejected: 1}) {
		t.Fatalf("third run = %+v, want AlreadyOpen 1, PreviouslyRejected 1", rep)
	}

	if err := Approve(d, "user", "checked both ends", open[1].ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	rep, err = ProposeEdges(d, rs, ParserProposer, cands, now)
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
