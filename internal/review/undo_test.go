// The undo (phase 4, task 4, spec §5): memorai undo <id> --reason
// reverses the approved change of an item, whoever decided it and
// whenever. The compensation, the audit event, the undos row and the
// queued lesson commit in one write, so a refusal commits nothing;
// the bucket the item belongs to goes back to ask with its cooldown;
// a wrong change applied alone by the policy is as reversible as one
// the user approved (phase review focus 1), and an approval older
// than the result columns is undone through the item's own approve
// audit event (phase review focus 5).
package review

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// undoNow is the fixed clock of the undo tests, in UTC.
var undoNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

// undoNowStr is undoNow the way the store keeps times.
const undoNowStr = "2026-11-25T12:00:00Z"

// undoNote is an S3 agent note for the undo tests.
func undoNote(key, text string) records.Record {
	return records.Record{
		Kind: "note", Key: key, Scope: "global", Text: text,
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}
}

// statedNote is a user-stated (S1) note: the base versions the undo
// restores.
func statedNote(key, text string) records.Record {
	return records.Record{
		Kind: "note", Key: key, Scope: "global", Text: text,
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
	}
}

// retractionNote is the S2 retraction proposal the undo's retraction
// cases exercise.
func retractionNote(key string) records.Record {
	return records.Record{
		Kind: "note", Key: key, Scope: "global", Text: "1.22",
		Status: "retracted", WhyChanged: "the source line changed", SourceClass: "S2",
		Evidence: []facts.Evidence{{SourceClass: "S2", Kind: "statement", Summary: "the source line changed"}},
	}
}

// auditCount is the audit table's row count: a refusal commits
// nothing, so it must be unchanged after one.
func auditCount(t *testing.T, d *db.DB) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	return n
}

// refuseUndo runs Undo and checks the refusal: the error carries
// want, and the audit row count is unchanged (nothing committed).
func refuseUndo(t *testing.T, d *db.DB, cfg store.Config, id, reason, want string) {
	t.Helper()
	before := auditCount(t, d)
	_, err := Undo(d, cfg, id, reason, undoNow)
	if err == nil {
		t.Fatalf("Undo (%s) succeeded, want the refusal", id)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("refusal = %q, want it to carry %q", err, want)
	}
	if got := auditCount(t, d); got != before {
		t.Fatalf("the refusal committed changes (audit rows %d -> %d), want nothing", before, got)
	}
}

// assertUndone checks the writes every successful undo commits: the
// undos row (with the undo's time and reason) and the queued lesson —
// kind lesson, proposer memorai-undo, open, key undo.<id> — and the
// returned LessonID.
func assertUndone(t *testing.T, d *db.DB, res UndoResult, id string) {
	t.Helper()
	var at, reason string
	if err := d.SQL().QueryRow(`SELECT at, reason FROM undos WHERE item_id=?`, res.Item.ID).Scan(&at, &reason); err != nil {
		t.Fatalf("no undos row for item %d: %v", res.Item.ID, err)
	}
	if at != undoNowStr {
		t.Fatalf("undos.at = %q, want %q (the injected clock)", at, undoNowStr)
	}
	// The reason is the user's, stored verbatim; the tests pass
	// different ones per case, so only its presence is pinned.
	if reason == "" {
		t.Fatalf("undos.reason is empty, want the user's reason stored")
	}
	var kind, key, proposer string
	err := d.SQL().QueryRow(
		`SELECT kind, fact_key, proposer FROM review_items WHERE fact_key=? AND state='open'`,
		"undo."+id).Scan(&kind, &key, &proposer)
	if err != nil {
		t.Fatalf("no open lesson queued for %s: %v", id, err)
	}
	if kind != "lesson" || proposer != UndoProposer {
		t.Fatalf("queued lesson kind %q proposer %q, want lesson / %s", kind, proposer, UndoProposer)
	}
	if !strings.HasPrefix(res.LessonID, "lesson-") {
		t.Fatalf("LessonID = %q, want lesson-<n>", res.LessonID)
	}
}

// clearResult moves the item's stored result back to the migration-12
// defaults (empty table, row 0) outside the approval path: the shape
// of a row approved before the result columns existed.
func clearResult(t *testing.T, d *db.DB, id int64) {
	t.Helper()
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE review_items SET result_tbl='', result_row=0 WHERE id=?`, id); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "clear-result", Table: "review_items",
			RecordID: strconv.FormatInt(id, 10), After: `{"result_tbl":"","result_row":0}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("clear result: %v", err)
	}
}

// TestUndoRestores (phase 4, task 4): the undo restores the store to
// what it was before the approved change — a new note or fact is
// retracted, a changed note or fact is rolled back to the previous
// version (value and evidence), an edge is retracted, and an approved
// retraction is rolled back to the retracted row — and every case
// commits one undos row and queues the lesson.
func TestUndoRestores(t *testing.T) {
	cfg := store.Config{}
	t0 := undoNow.AddDate(0, 0, -2)

	t.Run("new note", func(t *testing.T) {
		d := newDB(t)
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.new.note", "the new note"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		id := "note-" + strconv.FormatInt(it.ID, 10)
		res, err := Undo(d, cfg, id, "the text was wrong", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if res.Restored != "note undo.new.note retracted" {
			t.Fatalf("Restored = %q, want the retraction line", res.Restored)
		}
		if len(res.Evidence) != 0 {
			t.Fatalf("Evidence = %d rows, want none (the change is taken back)", len(res.Evidence))
		}
		cur, err := records.CurrentRow(d.SQL(), "note", "undo.new.note", "global")
		if err != nil {
			t.Fatalf("records.CurrentRow: %v", err)
		}
		if cur.Key != "" {
			t.Fatalf("current row %q, want none (the new note is retracted)", cur.Text)
		}
		hist, err := records.History(d, "note", "undo.new.note", "global")
		if err != nil {
			t.Fatalf("records.History: %v", err)
		}
		if len(hist) != 1 || hist[0].Status != "retracted" || hist[0].WhyChanged != "the text was wrong" {
			t.Fatalf("History = %+v, want the retracted row with the undo's reason", hist)
		}
		assertUndone(t, d, res, id)
	})

	t.Run("changed note", func(t *testing.T) {
		d := newDB(t)
		if _, _, err := records.Add(d, "user", statedNote("undo.change.note", "version one"), t0); err != nil {
			t.Fatalf("records.Add: %v", err)
		}
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.change.note", "version two"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		id := "note-" + strconv.FormatInt(it.ID, 10)
		res, err := Undo(d, cfg, id, "back to version one", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if res.Restored != "note undo.change.note: version one" {
			t.Fatalf("Restored = %q, want the previous text current", res.Restored)
		}
		if len(res.Evidence) != 1 || res.Evidence[0].Summary != "stated" {
			t.Fatalf("Evidence = %+v, want the restored version's evidence", res.Evidence)
		}
		cur, err := records.CurrentRow(d.SQL(), "note", "undo.change.note", "global")
		if err != nil {
			t.Fatalf("records.CurrentRow: %v", err)
		}
		if cur.Text != "version one" {
			t.Fatalf("current text = %q, want version one", cur.Text)
		}
		assertUndone(t, d, res, id)
	})

	t.Run("new fact", func(t *testing.T) {
		d := newDB(t)
		it := mustPropose(t, d, cfg, "mcp", proposedFact("undo.new.fact", "9090", "guessed in session"), undoNow)
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		id := "fact-" + strconv.FormatInt(it.ID, 10)
		res, err := Undo(d, cfg, id, "the value was wrong", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if res.Restored != "fact undo.new.fact retracted" {
			t.Fatalf("Restored = %q, want the retraction line", res.Restored)
		}
		cur, err := facts.CurrentRow(d.SQL(), "undo.new.fact")
		if err != nil {
			t.Fatalf("facts.CurrentRow: %v", err)
		}
		if cur.Key != "" {
			t.Fatalf("current value %q, want none (the new fact is retracted)", cur.Value)
		}
		hist, err := facts.History(d, "undo.new.fact")
		if err != nil {
			t.Fatalf("facts.History: %v", err)
		}
		if len(hist) != 1 || hist[0].Status != "retracted" {
			t.Fatalf("History = %+v, want the retracted row", hist)
		}
		assertUndone(t, d, res, id)
	})

	t.Run("changed fact", func(t *testing.T) {
		d := newDB(t)
		if _, err := facts.Set(d, "user", statedFact("undo.change.fact", "8080"), t0); err != nil {
			t.Fatalf("facts.Set: %v", err)
		}
		it := mustPropose(t, d, cfg, "mcp", proposedFact("undo.change.fact", "9091", "guessed in session"), undoNow)
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		id := "fact-" + strconv.FormatInt(it.ID, 10)
		res, err := Undo(d, cfg, id, "back to 8080", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if res.Restored != "fact undo.change.fact = 8080" {
			t.Fatalf("Restored = %q, want the previous value current", res.Restored)
		}
		if len(res.Evidence) != 1 || res.Evidence[0].Summary != "stated" {
			t.Fatalf("Evidence = %+v, want the restored version's evidence", res.Evidence)
		}
		cur, err := facts.CurrentRow(d.SQL(), "undo.change.fact")
		if err != nil {
			t.Fatalf("facts.CurrentRow: %v", err)
		}
		if cur.Value != "8080" {
			t.Fatalf("current value = %q, want 8080", cur.Value)
		}
		if len(cur.Evidence) != 1 || cur.Evidence[0].Summary != "stated" {
			t.Fatalf("current evidence = %+v, want the previous version's evidence", cur.Evidence)
		}
		assertUndone(t, d, res, id)
	})

	t.Run("edge", func(t *testing.T) {
		d := newDB(t)
		edgeFixture(t, d)
		rs := loadRS(t, d)
		it := proposeImageEdge(t, d, rs, "mcp", undoNow)
		if err := Approve(d, "user", "checked both files", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		id := "edge-" + strconv.FormatInt(it.ID, 10)
		res, err := Undo(d, cfg, id, "the edge was wrong", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if want := "edge a:Dockerfile:3 -> b:Dockerfile:1 retracted"; res.Restored != want {
			t.Fatalf("Restored = %q, want %q", res.Restored, want)
		}
		es, err := edges.Current(d)
		if err != nil {
			t.Fatalf("edges.Current: %v", err)
		}
		if len(es) != 0 {
			t.Fatalf("edges.Current = %d rows, want none (the edge is retracted)", len(es))
		}
		assertUndone(t, d, res, id)
	})

	t.Run("approved retraction", func(t *testing.T) {
		d := newDB(t)
		if _, _, err := records.Add(d, "user", statedNote("undo.retraction", "1.22"), t0); err != nil {
			t.Fatalf("records.Add: %v", err)
		}
		it, err := ProposeRecord(d, cfg, "mcp", retractionNote("undo.retraction"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		cur, err := records.CurrentRow(d.SQL(), "note", "undo.retraction", "global")
		if err != nil {
			t.Fatalf("records.CurrentRow: %v", err)
		}
		if cur.Key != "" {
			t.Fatalf("the retraction left a current row %q, want none", cur.Text)
		}
		id := "note-" + strconv.FormatInt(it.ID, 10)
		res, err := Undo(d, cfg, id, "the retraction was wrong", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if res.Restored != "note undo.retraction: 1.22" {
			t.Fatalf("Restored = %q, want the retracted row current again", res.Restored)
		}
		cur, err = records.CurrentRow(d.SQL(), "note", "undo.retraction", "global")
		if err != nil {
			t.Fatalf("records.CurrentRow: %v", err)
		}
		if cur.Text != "1.22" {
			t.Fatalf("current text = %q, want the retracted row restored", cur.Text)
		}
		hist, err := records.History(d, "note", "undo.retraction", "global")
		if err != nil {
			t.Fatalf("records.History: %v", err)
		}
		if len(hist) != 2 || hist[0].Status != "stated-unverified" {
			t.Fatalf("History = %+v, want the re-added row first", hist)
		}
		if want := "undo of note-" + strconv.FormatInt(it.ID, 10) + ": "; !strings.HasPrefix(hist[0].WhyChanged, want) {
			t.Fatalf("the re-added row's why_changed = %q, want %q…", hist[0].WhyChanged, want)
		}
		assertUndone(t, d, res, id)
	})
}

// TestUndoRefusals (phase 4, task 4): every refusal commits nothing —
// the audit row count is unchanged after each.
func TestUndoRefusals(t *testing.T) {
	cfg := store.Config{}
	t0 := undoNow.AddDate(0, 0, -2)

	t.Run("open item", func(t *testing.T) {
		d := newDB(t)
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.ref.open", "still waiting"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		refuseUndo(t, d, cfg, "note-"+strconv.FormatInt(it.ID, 10), "why", "is not approved (open)")
	})

	t.Run("rejected item", func(t *testing.T) {
		d := newDB(t)
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.ref.rejected", "no thanks"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Reject(d, "user", "not needed", it.ID, undoNow); err != nil {
			t.Fatalf("Reject: %v", err)
		}
		refuseUndo(t, d, cfg, "note-"+strconv.FormatInt(it.ID, 10), "why", "is not approved (rejected)")
	})

	t.Run("second undo", func(t *testing.T) {
		d := newDB(t)
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.ref.twice", "the note"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		id := "note-" + strconv.FormatInt(it.ID, 10)
		if _, err := Undo(d, cfg, id, "the first undo", undoNow); err != nil {
			t.Fatalf("first Undo: %v", err)
		}
		refuseUndo(t, d, cfg, id, "the second undo", "is already undone")
	})

	t.Run("result row superseded since", func(t *testing.T) {
		d := newDB(t)
		if _, err := facts.Set(d, "user", statedFact("undo.ref.moved", "8080"), t0); err != nil {
			t.Fatalf("facts.Set: %v", err)
		}
		it := mustPropose(t, d, cfg, "mcp", proposedFact("undo.ref.moved", "9091", "guessed in session"), undoNow)
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		// The approved value moves on: the result row is no longer
		// current.
		if _, err := facts.Set(d, "user", statedFact("undo.ref.moved", "9092"), undoNow); err != nil {
			t.Fatalf("facts.Set (again): %v", err)
		}
		refuseUndo(t, d, cfg, "fact-"+strconv.FormatInt(it.ID, 10), "why", "changed since; record the right version")
	})

	t.Run("retraction with a newer retracted row", func(t *testing.T) {
		d := newDB(t)
		if _, _, err := records.Add(d, "user", statedNote("undo.ref.ret", "1.22"), t0); err != nil {
			t.Fatalf("records.Add: %v", err)
		}
		it, err := ProposeRecord(d, cfg, "mcp", retractionNote("undo.ref.ret"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		// The key moved on after the retraction, and that newer row
		// was retracted too: the store is past the retraction either
		// way.
		if _, _, err := records.Add(d, "user", statedNote("undo.ref.ret", "2.0"), undoNow); err != nil {
			t.Fatalf("records.Add (newer row): %v", err)
		}
		if _, err := records.Retract(d, "user", "note", "undo.ref.ret", "global", "the newer row goes too", undoNow); err != nil {
			t.Fatalf("records.Retract: %v", err)
		}
		refuseUndo(t, d, cfg, "note-"+strconv.FormatInt(it.ID, 10), "why", "changed since; record the right version")
	})

	t.Run("empty reason", func(t *testing.T) {
		d := newDB(t)
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.ref.reason", "the note"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		refuseUndo(t, d, cfg, "note-"+strconv.FormatInt(it.ID, 10), "", "undo needs a reason")
	})

	t.Run("secret reason", func(t *testing.T) {
		d := newDB(t)
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.ref.secret", "the note"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		refuseUndo(t, d, cfg, "note-"+strconv.FormatInt(it.ID, 10),
			"AKIA"+strings.Repeat("B", 16), "reason matches a secret pattern")
	})
}

// TestUndoRefusesUserRetracted (phase 4, review round 1, F1): a
// record the user retracted after the approval is not resurrected by
// the undo — the item's own proposal is an add or a change, so the
// result row must still be the current row of (kind, key, scope),
// and the user's retraction moved on: "changed since", nothing
// committed.
func TestUndoRefusesUserRetracted(t *testing.T) {
	d := newDB(t)
	cfg := store.Config{}
	it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.user.retracted", "the note"), undoNow)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	id := "note-" + strconv.FormatInt(it.ID, 10)
	if _, err := records.Retract(d, "user", "note", "undo.user.retracted", "global", "the user retracted it", undoNow); err != nil {
		t.Fatalf("records.Retract: %v", err)
	}
	refuseUndo(t, d, cfg, id, "why", "changed since; record the right version")
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM records WHERE kind='note' AND key=?`, "undo.user.retracted").Scan(&n); err != nil {
		t.Fatalf("count records: %v", err)
	}
	if n != 1 {
		t.Fatalf("records has %d rows, want 1 (the retracted row; the undo added none)", n)
	}
}

// opaqueToken is a 40-char token the known-pattern rules (Find) do
// not flag — no rule shape, not a 40-hex digest, no context word
// within 40 chars of it in the reason — that the entropy-aware
// Clean drops as a high-entropy out-of-context token.
const opaqueToken = "K7mQ2v" + "X9pL4sT8wR3jY6bN1cF5gH0aDzWeUqVr9Z"

// TestUndoRefusesOpaqueSecretReason (phase 4, review round 1, C5):
// an opaque credential in the reason is refused — the reason goes
// through the entropy-aware gate, not only the known-pattern check —
// and the refusal commits nothing and does not echo the token in the
// error.
func TestUndoRefusesOpaqueSecretReason(t *testing.T) {
	reason := "the value was wrong, " + opaqueToken
	if secrets.Contains(reason) {
		t.Fatalf("the synthetic token matches a known pattern; the test needs one that does not")
	}
	if _, dropped := secrets.Clean(reason); dropped.Certain+dropped.Uncertain == 0 {
		t.Fatalf("the synthetic token is not dropped by the entropy-aware gate; the test needs one that is")
	}
	d := newDB(t)
	cfg := store.Config{}
	it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.opaque.reason", "the note"), undoNow)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	id := "note-" + strconv.FormatInt(it.ID, 10)
	before := auditCount(t, d)
	_, err = Undo(d, cfg, id, reason, undoNow)
	if err == nil {
		t.Fatal("Undo succeeded with an opaque credential in the reason")
	}
	if !strings.Contains(err.Error(), "reason matches a secret pattern") {
		t.Fatalf("refusal = %q, want the secret refusal", err)
	}
	if strings.Contains(err.Error(), opaqueToken) {
		t.Fatalf("the error echoes the token: %q", err)
	}
	if got := auditCount(t, d); got != before {
		t.Fatalf("the refusal committed changes (audit rows %d -> %d), want nothing", before, got)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM review_items WHERE fact_key=? AND state='open'`, "undo."+id).Scan(&n); err != nil {
		t.Fatalf("count the queued lesson: %v", err)
	}
	if n != 0 {
		t.Fatal("the refusal queued the lesson, want nothing written")
	}
}

// TestUndoNoop (phase 4, task 4): an approval that changed nothing
// (result_tbl "none") is never undone — the store keeps the current
// row.
func TestUndoNoop(t *testing.T) {
	d := newDB(t)
	cfg := store.Config{}
	t0 := undoNow.AddDate(0, 0, -2)
	if _, err := facts.Set(d, "user", statedFact("undo.noop", "8080"), t0); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	it := mustPropose(t, d, cfg, "mcp", proposedFact("undo.noop", "8080", "guessed the same value"), undoNow)
	if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	var tbl string
	if err := d.SQL().QueryRow(`SELECT result_tbl FROM review_items WHERE id=?`, it.ID).Scan(&tbl); err != nil {
		t.Fatalf("read result_tbl: %v", err)
	}
	if tbl != "none" {
		t.Fatalf("result_tbl = %q, want none (the approval changed nothing)", tbl)
	}
	refuseUndo(t, d, cfg, "fact-"+strconv.FormatInt(it.ID, 10), "why", "changed nothing")
	cur, err := facts.CurrentRow(d.SQL(), "undo.noop")
	if err != nil {
		t.Fatalf("facts.CurrentRow: %v", err)
	}
	if cur.Value != "8080" {
		t.Fatalf("current value = %q, want 8080 (untouched)", cur.Value)
	}
}

// TestUndoLegacyItem (phase 4, task 4, phase review focus 5): an item
// approved before migration 12 carries no result row — the undo finds
// the change through the item's own approve audit event (the target
// table's event at the same timestamp, the supersede excluded) and
// undoes a replacement like any other; an approval the audit cannot
// read is refused with "decided before", and nothing is committed.
func TestUndoLegacyItem(t *testing.T) {
	cfg := store.Config{}
	t0 := undoNow.AddDate(0, 0, -2)

	t.Run("note replacement", func(t *testing.T) {
		d := newDB(t)
		if _, _, err := records.Add(d, "user", statedNote("undo.legacy.note", "version one"), t0); err != nil {
			t.Fatalf("records.Add: %v", err)
		}
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.legacy.note", "version two"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		clearResult(t, d, it.ID)
		res, err := Undo(d, cfg, "note-"+strconv.FormatInt(it.ID, 10), "back to version one", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if res.Restored != "note undo.legacy.note: version one" {
			t.Fatalf("Restored = %q, want the previous text current", res.Restored)
		}
		cur, err := records.CurrentRow(d.SQL(), "note", "undo.legacy.note", "global")
		if err != nil {
			t.Fatalf("records.CurrentRow: %v", err)
		}
		if cur.Text != "version one" {
			t.Fatalf("current text = %q, want version one", cur.Text)
		}
	})

	t.Run("fact replacement", func(t *testing.T) {
		d := newDB(t)
		if _, err := facts.Set(d, "user", statedFact("undo.legacy.fact", "8080"), t0); err != nil {
			t.Fatalf("facts.Set: %v", err)
		}
		it := mustPropose(t, d, cfg, "mcp", proposedFact("undo.legacy.fact", "9091", "guessed in session"), undoNow)
		if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		clearResult(t, d, it.ID)
		res, err := Undo(d, cfg, "fact-"+strconv.FormatInt(it.ID, 10), "back to 8080", undoNow)
		if err != nil {
			t.Fatalf("Undo: %v", err)
		}
		if res.Restored != "fact undo.legacy.fact = 8080" {
			t.Fatalf("Restored = %q, want the previous value current", res.Restored)
		}
	})

	t.Run("no matching audit event", func(t *testing.T) {
		d := newDB(t)
		it, err := ProposeRecord(d, cfg, "mcp", undoNote("undo.legacy.nofound", "the note"), undoNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		// An approval the test writes itself: the item closes with
		// its approve audit event, but no records event at the same
		// timestamp — the store of an approval the undo cannot read.
		err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
			if _, err := tx.Exec(
				`UPDATE review_items SET state='approved', decided_by='user', decided_at=?, checked='checked' WHERE id=?`,
				undoNowStr, it.ID); err != nil {
				return nil, err
			}
			return []db.Event{{
				Actor: "user", Op: "approve", Table: "review_items",
				RecordID: strconv.FormatInt(it.ID, 10),
			}}, nil
		})
		if err != nil {
			t.Fatalf("approve write: %v", err)
		}
		refuseUndo(t, d, cfg, "note-"+strconv.FormatInt(it.ID, 10), "why",
			"was decided before undo could find its change")
	})
}

// TestUndoResetsBucket (phase 4, task 4): the undo is a reset of the
// bucket — it goes back to ask, the undo's time is the last reset,
// and the cooldown runs from the undo for cooldown_days.
func TestUndoResetsBucket(t *testing.T) {
	d := newDB(t)
	cfg := policyCfg()
	cfg.CooldownDays = 7
	moveLedgerSince(t, d)
	root := t.TempDir()
	docsID := roleFixtureRepo(t, d, root, "docs", "docs", "docs", map[string]string{
		"readme.md": "the docs\n",
	})
	scope := "repo:" + docsID

	cleanApprovals(t, d, cfg, "mcp", "ub.clean", scope, 1)
	it, err := ProposeRecord(d, cfg, "mcp", policyNote("ub.now", scope), undoNow)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := Approve(d, "user", "checked", it.ID, undoNow); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if _, err := Undo(d, cfg, "note-"+strconv.FormatInt(it.ID, 10), "undone it", undoNow); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	st, err := BucketState(d.SQL(), cfg, it.Bucket, undoNow)
	if err != nil {
		t.Fatalf("BucketState: %v", err)
	}
	if st.Level != "ask" {
		t.Fatalf("level = %q, want ask (the undo resets the bucket)", st.Level)
	}
	if !st.LastReset.Equal(undoNow) {
		t.Fatalf("LastReset = %v, want the undo's time %v", st.LastReset, undoNow)
	}
	want := undoNow.Add(7 * 24 * time.Hour)
	if !st.CooldownEnd.Equal(want) {
		t.Fatalf("CooldownEnd = %v, want the undo plus cooldown_days %v", st.CooldownEnd, want)
	}
}

// TestUndoEditedLeavesBucketCooldown (v1, task 3b follow-up): an edit
// undo is the user taking back their own words, so it starts no
// cooldown on the agent's bucket and moves no reset — the rejection
// the edit recorded is the bucket's only reset.
func TestUndoEditedLeavesBucketCooldown(t *testing.T) {
	d := newDB(t)
	cfg := policyCfg()
	cfg.CooldownDays = 7
	moveLedgerSince(t, d)
	it, err := ProposeRecord(d, cfg, "mcp", proposedDecision("ub.edited", "which runner", "the race runner"), undoNow)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	editRecord(t, d, it, "the race runner, fixed", undoNow)
	later := undoNow.Add(time.Hour)
	if _, err := Undo(d, cfg, "decision-"+strconv.FormatInt(it.ID, 10), "typo", later); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	st, err := BucketState(d.SQL(), cfg, it.Bucket, later)
	if err != nil {
		t.Fatalf("BucketState: %v", err)
	}
	if !st.CooldownEnd.IsZero() {
		t.Fatalf("CooldownEnd = %v, want none (an edit undo is the user's own words)", st.CooldownEnd)
	}
	if !st.LastReset.Equal(undoNow) {
		t.Fatalf("LastReset = %v, want the edit's rejection %v", st.LastReset, undoNow)
	}
}

// proposedDecision is an S3 agent decision for the undo tests.
func proposedDecision(key, question, text string) records.Record {
	return records.Record{
		Kind: "decision", Key: key, Scope: "global", Text: text, Question: question,
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}
}

// editRecord is EditableJSON of it with the record's text replaced,
// through ApproveEdited: the user's edit stored as their own record.
func editRecord(t *testing.T, d *db.DB, it Item, text string, now time.Time) string {
	t.Helper()
	body, err := EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var rec records.Record
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	rec.Text = text
	edited, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal the edited JSON: %v", err)
	}
	newID, err := ApproveEdited(d, it.ID, edited, now)
	if err != nil {
		t.Fatalf("ApproveEdited: %v", err)
	}
	return newID
}

// TestUndoEditedRecord (v1, task 3b, J): the user's edit is their own
// record, and the undo of it removes it: the proposal is closed as
// replaced by the edit, the undo retracts the user's record (a new
// one), commits the undos row, and queues no lesson — the user undoes
// their own words, not an agent's. A second undo is refused.
func TestUndoEditedRecord(t *testing.T) {
	cfg := store.Config{}
	d := newDB(t)
	it, err := ProposeRecord(d, cfg, "mcp", proposedDecision("undo.edited.decision", "which runner", "the race runner"), undoNow)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	newID := editRecord(t, d, it, "the race runner, fixed", undoNow)
	if !strings.HasPrefix(newID, "decision-") {
		t.Fatalf("new id = %q, want the decision's id", newID)
	}
	id := "decision-" + strconv.FormatInt(it.ID, 10)
	res, err := Undo(d, cfg, id, "typo", undoNow)
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if want := "decision undo.edited.decision retracted"; res.Restored != want {
		t.Fatalf("Restored = %q, want the retraction line", res.Restored)
	}
	cur, err := records.CurrentRow(d.SQL(), "decision", "undo.edited.decision", "global")
	if err != nil {
		t.Fatalf("records.CurrentRow: %v", err)
	}
	if cur.Key != "" {
		t.Fatalf("current row %q, want none (the user's record is undone)", cur.Text)
	}
	var at, reason string
	if err := d.SQL().QueryRow(`SELECT at, reason FROM undos WHERE item_id=?`, it.ID).Scan(&at, &reason); err != nil {
		t.Fatalf("no undos row for item %d: %v", it.ID, err)
	}
	if at != undoNowStr {
		t.Fatalf("undos.at = %q, want %q (the injected clock)", at, undoNowStr)
	}
	if reason != "typo" {
		t.Fatalf("undos.reason = %q, want the user's reason", reason)
	}
	if res.LessonID != "" {
		t.Fatalf("LessonID = %q, want none (the edit is the user's own words)", res.LessonID)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM review_items WHERE fact_key=?`, "undo."+id).Scan(&n); err != nil {
		t.Fatalf("count the lesson items of %s: %v", id, err)
	}
	if n != 0 {
		t.Fatalf("lesson items for %s = %d, want none", id, n)
	}
	_, err = Undo(d, cfg, id, "again", undoNow)
	if err == nil || !strings.Contains(err.Error(), "already undone") {
		t.Fatalf("second Undo = %v, want already undone", err)
	}
}

// TestUndoEditedFactRestoresPrevious (v1, task 3b, J): the edit stores
// the user's value as a change of the fact, and the undo rolls it back
// to the value the user had before the proposal — not the agent's
// proposal — and queues no lesson.
func TestUndoEditedFactRestoresPrevious(t *testing.T) {
	cfg := store.Config{}
	d := newDB(t)
	t0 := undoNow.AddDate(0, 0, -2)
	if _, err := facts.Set(d, "user", statedFact("undo.edited.fact", "8080"), t0); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	it := mustPropose(t, d, cfg, "mcp", proposedFact("undo.edited.fact", "9091", "guessed in session"), undoNow)
	body, err := EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var f facts.Fact
	if err := json.Unmarshal(body, &f); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	f.Value = "9092"
	edited, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal the edited JSON: %v", err)
	}
	if _, err := ApproveEdited(d, it.ID, edited, undoNow); err != nil {
		t.Fatalf("ApproveEdited: %v", err)
	}
	id := "fact-" + strconv.FormatInt(it.ID, 10)
	res, err := Undo(d, cfg, id, "typo", undoNow)
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if want := "fact undo.edited.fact = 8080"; res.Restored != want {
		t.Fatalf("Restored = %q, want the previous value current", res.Restored)
	}
	if res.LessonID != "" {
		t.Fatalf("LessonID = %q, want none (the edit is the user's own words)", res.LessonID)
	}
	cur, err := facts.CurrentRow(d.SQL(), "undo.edited.fact")
	if err != nil {
		t.Fatalf("facts.CurrentRow: %v", err)
	}
	if cur.Value != "8080" {
		t.Fatalf("current value = %q, want 8080 (the user's value before the proposal)", cur.Value)
	}
	if cur.SourceClass != "S1" {
		t.Fatalf("restored source class = %q, want S1 (the user's own row)", cur.SourceClass)
	}
}
