// The undo (phase 4, task 4, spec §5): the reversal of an approved
// review item, run from the CLI only (there is no MCP tool — the
// user reverses). Undo compensates the change the approval wrote: a
// new fact or record is retracted, a changed one is stored again at
// its previous row (value and evidence), an approved retraction is
// stored back to the retracted row, and an edge is retracted with
// the edge it superseded stored again. The compensation, the audit
// event on the item, the undos row and the queued lesson commit in
// one db.Write — a refusal commits nothing — and the undos row is
// what resets the item's bucket and starts its cooldown (the ledger
// level reads it).
//
// The row the approval wrote is read from the item's result columns
// (migration 12). For an approval older than the columns, ResultRow
// finds the change through the item's own approve audit event: the
// target-table event at the same timestamp, the supersede excluded —
// and an approval the audit cannot read is refused, never guessed.
package review

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// UndoResult is what an undo restored to current: the item that was
// undone, the one-line summary of what is now current, the evidence
// of the restored version (empty when the change was taken back
// instead of rolled back to a previous one) and the id of the queued
// lesson.
type UndoResult struct {
	Item     Item
	Restored string
	Evidence []facts.Evidence
	LessonID string
}

// editedUndo reports whether the item closes an approve --edit
// (v1, task 3b, J): rejected, with the replaced-by-your-edit note
// and a stored result row naming the user's own record. Undo accepts
// it — the spec's "Undo removes the user's record" — and the
// "already undone" and "no longer current" refusals hold for it as
// for an approval. It queues no lesson: the user undoes their own
// words, not an agent's.
func editedUndo(it Item) bool {
	return it.State == "rejected" &&
		strings.HasPrefix(it.Checked, "replaced by your edit: ") &&
		it.ResultTbl != "" && it.ResultTbl != "none"
}

// Undo reverses the approved change of the item addressed by id
// ("<target>-<n>", the id pending and show name), with the reason
// the user gives: the reason is stored in the undos row, in the
// compensation's why_changed and in the queued lesson, so "why was
// this undone" is answered from the store everywhere. An item that
// an approve --edit closed as replaced (editedUndo) is undone the
// same way, minus the lesson (v1, task 3b, J). The order of the
// refusals — each commits nothing — is: an empty reason or a reason
// the entropy-aware secret gate drops (a known pattern, a PEM block
// or a high-entropy token), an item that is neither approved nor an
// edit, an item that is already undone, an approval that changed
// nothing (result "none"), an approval whose change cannot be found
// (a pre-migration row the audit does not read), and a change that
// is no longer current (the store moved on since the approval; the
// right version is recorded again with memorai record or memorai
// fact). On success the compensation, the audit event on the item,
// the undos row and, for an approval, the lesson proposal commit in
// one db.Write.
func Undo(d *db.DB, cfg store.Config, id, reason string, now time.Time) (UndoResult, error) {
	if reason == "" {
		return UndoResult{}, errors.New("memorai: undo needs a reason")
	}
	// The reason is stored in the undos row, in the compensation's
	// why_changed and in the queued lesson — every copy passes the
	// entropy-aware gate before the write: a credential a known
	// pattern does not flag is still dropped (and refused) when
	// Clean would drop it, and a refusal commits nothing.
	if _, dropped := secrets.Clean(reason); dropped.Certain+dropped.Uncertain > 0 {
		return UndoResult{}, errors.New("memorai: the reason matches a secret pattern; not stored")
	}
	nowStr := now.UTC().Format(time.RFC3339)
	var res UndoResult
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		it, err := itemByIDTx(tx, id)
		if err != nil {
			return nil, err
		}
		if it.State != "approved" && !editedUndo(it) {
			return nil, fmt.Errorf("memorai: %s is not approved (%s)", id, it.State)
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM undos WHERE item_id=?`, it.ID).Scan(&n); err != nil {
			return nil, fmt.Errorf("memorai: read the undos of item %d: %w", it.ID, err)
		}
		if n > 0 {
			return nil, fmt.Errorf("memorai: %s is already undone", id)
		}
		tbl, row, err := ResultRow(tx, it)
		if err != nil {
			return nil, err
		}
		if tbl == "none" {
			return nil, fmt.Errorf("memorai: %s changed nothing", id)
		}
		// An edit stored a normal add/change row (records.AddTx
		// never retracts), so its undo takes the add/change branch
		// even when the proposal it replaced was a retraction.
		comp := it
		if editedUndo(it) {
			comp.Record.Status = ""
		}
		var events []db.Event
		switch comp.Target {
		case "fact":
			events, err = undoFact(tx, comp, id, row, reason, now, &res)
		case "edge":
			events, err = undoEdge(tx, comp, id, row, reason, now, &res)
		default:
			events, err = undoRecord(tx, comp, id, row, reason, now, &res)
		}
		if err != nil {
			return nil, err
		}
		// The undo is stored: the undos row — what the bucket's
		// reset and cooldown read — and the audit event on the
		// item. The item row itself does not change (the undos
		// table says the approval was undone), so the event
		// carries the same snapshot in before and after.
		snapshot := jsonOf(it)
		if _, err := tx.Exec(`INSERT INTO undos(item_id, at, reason) VALUES (?, ?, ?)`,
			it.ID, nowStr, reason); err != nil {
			return nil, fmt.Errorf("memorai: store the undo of item %d: %w", it.ID, err)
		}
		events = append(events, db.Event{
			Actor: "user", Op: "undo", Table: "review_items",
			RecordID: strconv.FormatInt(it.ID, 10), Before: snapshot, After: snapshot,
		})
		// The lesson: the undo is evidence the stored version was
		// wrong, and the candidate goes to the reviewer agent like
		// every machine proposal. Its bucket is floored (the
		// proposer class "undo"), so it never applies alone. An
		// edit queues none: the user undoes their own words, not
		// an agent's (v1, task 3b, J).
		if !editedUndo(it) {
			rs, err := reposTx(tx)
			if err != nil {
				return nil, err
			}
			lessonIt, lessonEvents, err := ProposeRecordTx(tx, cfg, UndoProposer, records.Record{
				Kind:        "lesson",
				Key:         "undo." + id,
				Scope:       it.Scope,
				Text:        "Undone: " + Line(it, rs),
				Reason:      reason,
				Outcome:     "undone by the user",
				SourceClass: "S1",
				Evidence: []facts.Evidence{{
					SourceClass: "S1", Kind: "statement", Summary: "memorai undo " + id,
				}},
			}, now)
			if err != nil {
				return nil, err
			}
			events = append(events, lessonEvents...)
			res.LessonID = fmt.Sprintf("lesson-%d", lessonIt.ID)
		}
		res.Item = it
		return events, nil
	})
	if err != nil {
		return UndoResult{}, err
	}
	return res, nil
}

// itemByIDTx reads the item addressed by id through the undo's write
// transaction: the same addressing rules as GetByID (the id's target
// prefix must be the item's target), the read inside the transaction,
// so the whole undo sees the item as it stands for the write.
func itemByIDTx(tx *sql.Tx, id string) (Item, error) {
	target, n, err := ParseID(id)
	if err != nil {
		return Item{}, err
	}
	it, err := scanItem(tx.QueryRow(`SELECT `+itemColumns+` FROM review_items WHERE id=?`, n))
	if err == sql.ErrNoRows {
		return Item{}, fmt.Errorf("memorai: no review item %d", n)
	}
	if err != nil {
		return Item{}, fmt.Errorf("memorai: read review item %d: %w", n, err)
	}
	if it.Target != target {
		return Item{}, fmt.Errorf("memorai: %s is a %s item", id, it.Target)
	}
	return it, nil
}

// ResultRow returns the table and row the approval of it wrote
// ("none" with 0 when the approval changed nothing): the stored
// result columns when they hold (migration 12); for an approval
// older than the columns, the item's own approve audit event — the
// write that decided it — and the change it applied in that same
// write: the target-table event at the same timestamp whose op is
// not supersede (the supersede closes the old row, it is not the row
// the change wrote), with the after-image's key checked against the
// item (the fact's key; the record's kind, key and scope; the edge's
// seven-part key). Exactly one matching after-image names the row;
// anything else is a store the undo cannot read, refused, never
// guessed.
func ResultRow(q facts.Querier, it Item) (string, int64, error) {
	if it.ResultTbl != "" {
		return it.ResultTbl, it.ResultRow, nil
	}
	noResult := func() error {
		return fmt.Errorf("memorai: %s-%d was decided before undo could find its change; record the right version with memorai record or memorai fact",
			it.Target, it.ID)
	}
	var at string
	err := q.QueryRow(
		`SELECT at FROM audit WHERE tbl='review_items' AND op='approve' AND record_id=?`,
		strconv.FormatInt(it.ID, 10)).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, noResult()
	}
	if err != nil {
		return "", 0, fmt.Errorf("memorai: read the approve event of item %d: %w", it.ID, err)
	}
	targetTbl := "facts"
	switch it.Target {
	case "edge":
		targetTbl = "edges"
	default:
		if it.Target != "fact" {
			targetTbl = "records"
		}
	}
	rows, err := q.Query(
		`SELECT after FROM audit WHERE at=? AND tbl=? AND op != 'supersede' AND after IS NOT NULL AND after != ''`,
		at, targetTbl)
	if err != nil {
		return "", 0, fmt.Errorf("memorai: read the change events of item %d: %w", it.ID, err)
	}
	defer rows.Close()
	var row int64
	matches := 0
	for rows.Next() {
		var after string
		if err := rows.Scan(&after); err != nil {
			return "", 0, fmt.Errorf("memorai: scan the change events of item %d: %w", it.ID, err)
		}
		r, ok := resultRowMatches(it, targetTbl, after)
		if !ok {
			continue
		}
		matches++
		row = r
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if matches != 1 {
		return "", 0, noResult()
	}
	return targetTbl, row, nil
}

// resultRowMatches reports whether the after-image of one change
// event on table names a row of it: the fact's key; the record's
// kind, key and scope; the edge's seven-part key. The row comes from
// the image itself.
func resultRowMatches(it Item, table, after string) (int64, bool) {
	switch table {
	case "facts":
		var r struct {
			Row int64  `json:"row"`
			Key string `json:"key"`
		}
		if json.Unmarshal([]byte(after), &r) != nil || r.Key != it.FactKey {
			return 0, false
		}
		return r.Row, true
	case "records":
		var r struct {
			Row   int64  `json:"row"`
			Kind  string `json:"kind"`
			Key   string `json:"key"`
			Scope string `json:"scope"`
		}
		if json.Unmarshal([]byte(after), &r) != nil ||
			r.Kind != it.Kind || r.Key != it.FactKey || r.Scope != it.Scope {
			return 0, false
		}
		return r.Row, true
	case "edges":
		var r struct {
			Row         int64  `json:"row"`
			UpRepo      string `json:"up_repo"`
			UpPath      string `json:"up_path"`
			UpSetting   string `json:"up_setting"`
			DownRepo    string `json:"down_repo"`
			DownPath    string `json:"down_path"`
			DownSetting string `json:"down_setting"`
			Relation    string `json:"relation"`
		}
		if json.Unmarshal([]byte(after), &r) != nil {
			return 0, false
		}
		key := strings.Join([]string{r.UpRepo, r.UpPath, r.UpSetting,
			r.DownRepo, r.DownPath, r.DownSetting, r.Relation}, "|")
		if key != it.FactKey {
			return 0, false
		}
		return r.Row, true
	}
	return 0, false
}

// changedSinceErr is the refusal for a change that is no longer
// current: the store moved on since the approval, and the right
// version is recorded again, not the old one resurrected.
func changedSinceErr(id string) error {
	return fmt.Errorf("memorai: %s changed since; record the right version with memorai record or memorai fact", id)
}

// undoFact compensates the approved fact change: the row the
// approval wrote must still be the fact's current row (the store
// moving on since the approval is "changed since", not an undo); the
// previous row — the result row's supersedes — is set again with its
// value, kind, scope and evidence, and a new fact (no previous row)
// is retracted instead.
func undoFact(tx *sql.Tx, it Item, id string, row int64, reason string, now time.Time, res *UndoResult) ([]db.Event, error) {
	cur, err := facts.CurrentRow(tx, it.FactKey)
	if err != nil {
		return nil, err
	}
	if cur.Row != row {
		return nil, changedSinceErr(id)
	}
	f, err := factRowFull(tx, row)
	if err != nil {
		return nil, err
	}
	if f.Supersedes == 0 {
		_, evs, err := facts.RetractTx(tx, "user", it.FactKey, reason, now)
		if err != nil {
			return nil, err
		}
		res.Restored = "fact " + it.FactKey + " retracted"
		return evs, nil
	}
	prev, err := factRowFull(tx, f.Supersedes)
	if err != nil {
		return nil, err
	}
	// The restored row is stored again now: its validity starts at
	// the undo, not at the first storage (the original row keeps
	// its own valid_from in the store).
	prev.ValidFrom = ""
	_, evs, err := facts.SetTx(tx, "user", prev, now)
	if err != nil {
		return nil, err
	}
	res.Restored = "fact " + it.FactKey + " = " + prev.Value
	res.Evidence = prev.Evidence
	return evs, nil
}

// undoRecord compensates the approved record change: the row the
// approval wrote is read with its status and supersedes link. Which
// branch runs is the item's own proposal, not the row's status: an
// approved retraction is undone by storing the retracted row again —
// "no longer current" is any row of the same kind, key and scope
// written after it; an add or a change is undone by storing the
// previous row (the link's target) again — "no longer current" is
// the result row no longer the current row of (kind, key, scope) —
// or, for a new record (no previous row), by retracting it. A row
// the user retracted after the approval is a move on, not the
// proposal's retraction: the branch is chosen from the proposal, and
// the result row must still be current (the status is the user's
// doing, and undoing would resurrect the row). A restored row
// carries the undo as its why_changed, so History answers why the
// row is back.
func undoRecord(tx *sql.Tx, it Item, id string, row int64, reason string, now time.Time, res *UndoResult) ([]db.Event, error) {
	r, err := recordRowFull(tx, row)
	if err != nil {
		return nil, err
	}
	why := "undo of " + id + ": " + reason
	if it.Record.Status == "retracted" {
		var newer int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM records WHERE kind=? AND key=? AND scope=? AND row > ?`,
			it.Kind, it.FactKey, it.Scope, row).Scan(&newer); err != nil {
			return nil, fmt.Errorf("memorai: read the rows of %s %s: %w", it.Kind, it.FactKey, err)
		}
		if newer > 0 {
			return nil, changedSinceErr(id)
		}
		restored := r
		restored.Status = ""
		restored.ValidFrom = ""
		restored.WhyChanged = why
		_, evs, err := records.AddTx(tx, "user", restored, now)
		if err != nil {
			return nil, err
		}
		res.Restored = fmt.Sprintf("%s %s: %s", it.Kind, it.FactKey, restored.Text)
		res.Evidence = restored.Evidence
		return evs, nil
	}
	cur, err := records.CurrentRow(tx, it.Kind, it.FactKey, it.Scope)
	if err != nil {
		return nil, err
	}
	if cur.Row != row {
		return nil, changedSinceErr(id)
	}
	if r.Supersedes == 0 {
		_, evs, err := records.RetractTx(tx, "user", it.Kind, it.FactKey, it.Scope, reason, now)
		if err != nil {
			return nil, err
		}
		res.Restored = fmt.Sprintf("%s %s retracted", it.Kind, it.FactKey)
		return evs, nil
	}
	prev, err := recordRowFull(tx, r.Supersedes)
	if err != nil {
		return nil, err
	}
	prev.ValidFrom = ""
	prev.WhyChanged = why
	_, evs, err := records.AddTx(tx, "user", prev, now)
	if err != nil {
		return nil, err
	}
	res.Restored = fmt.Sprintf("%s %s: %s", it.Kind, it.FactKey, prev.Text)
	res.Evidence = prev.Evidence
	return evs, nil
}

// undoEdge compensates the approved edge change: the edge the
// approval wrote must still be the key's verified row (the store
// moving on since the approval is "changed since", not an undo); it
// is retracted with the undo as its reason, and the edge it
// superseded, when there is one, is stored again verified (its two
// evidence rows re-linked to the new row).
func undoEdge(tx *sql.Tx, it Item, id string, row int64, reason string, now time.Time, res *UndoResult) ([]db.Event, error) {
	e, supersedes, err := edgeRowFull(tx, row)
	if err != nil {
		return nil, err
	}
	if e.Status != "verified" {
		return nil, changedSinceErr(id)
	}
	evs, err := edges.RetractTx(tx, "user", row, reason, now)
	if err != nil {
		return nil, err
	}
	rs, err := reposTx(tx)
	if err != nil {
		return nil, err
	}
	res.Restored = "edge " + e.Up.String(rs) + " -> " + e.Down.String(rs) + " retracted"
	if supersedes == 0 {
		return evs, nil
	}
	old, _, err := edgeRowFull(tx, supersedes)
	if err != nil {
		return nil, err
	}
	old.Evidence, err = facts.LoadEvidence(tx, "edges", supersedes)
	if err != nil {
		return nil, err
	}
	added, err := edges.AddTx(tx, "user", old, now)
	if err != nil {
		return nil, err
	}
	return append(evs, added...), nil
}

// factRowFull reads one facts row by its row id, any status, with
// its evidence: the undo reads the row the approval wrote and the
// row it superseded straight from the store.
func factRowFull(q facts.Querier, row int64) (facts.Fact, error) {
	var f facts.Fact
	err := q.QueryRow(
		`SELECT row, key, value, kind, scope, source_class, status, valid_from, `+
			`COALESCE(valid_to, ''), COALESCE(last_checked, ''), COALESCE(supersedes, 0) `+
			`FROM facts WHERE row=?`, row).
		Scan(&f.Row, &f.Key, &f.Value, &f.Kind, &f.Scope, &f.SourceClass,
			&f.Status, &f.ValidFrom, &f.ValidTo, &f.LastChecked, &f.Supersedes)
	if err != nil {
		return facts.Fact{}, fmt.Errorf("memorai: no fact row %d", row)
	}
	f.Evidence, err = facts.LoadEvidence(q, "facts", row)
	return f, err
}

// recordRowFull reads one records row by its row id, any status,
// with its evidence.
func recordRowFull(q facts.Querier, row int64) (records.Record, error) {
	var r records.Record
	var subjects string
	err := q.QueryRow(
		`SELECT row, kind, key, scope, text, question, reason, outcome, conditions, `+
			`why_changed, source_class, status, decided_by, valid_from, `+
			`COALESCE(valid_to, ''), COALESCE(supersedes, 0), subjects FROM records WHERE row=?`, row).
		Scan(&r.Row, &r.Kind, &r.Key, &r.Scope, &r.Text, &r.Question, &r.Reason,
			&r.Outcome, &r.Conditions, &r.WhyChanged, &r.SourceClass, &r.Status,
			&r.DecidedBy, &r.ValidFrom, &r.ValidTo, &r.Supersedes, &subjects)
	if err != nil {
		return records.Record{}, fmt.Errorf("memorai: no record row %d", row)
	}
	if err := json.Unmarshal([]byte(subjects), &r.Subjects); err != nil {
		return records.Record{}, fmt.Errorf("memorai: read the subjects of record row %d: %w", row, err)
	}
	r.Evidence, err = facts.LoadEvidence(q, "records", row)
	return r, err
}

// edgeRowFull reads one edges row by its row id, any status, with
// its supersedes link.
func edgeRowFull(q facts.Querier, row int64) (edges.Edge, int64, error) {
	var e edges.Edge
	var supersedes int64
	err := q.QueryRow(
		`SELECT row, up_repo, up_path, up_setting, up_line, COALESCE(up_via, ''), down_repo, down_path, `+
			`down_setting, down_line, relation, note, status, source_class, valid_from, COALESCE(supersedes, 0) `+
			`FROM edges WHERE row=?`, row).
		Scan(&e.Row, &e.Up.Repo, &e.Up.Path, &e.Up.Setting, &e.Up.Line, &e.UpVia,
			&e.Down.Repo, &e.Down.Path, &e.Down.Setting, &e.Down.Line,
			&e.Relation, &e.Note, &e.Status, &e.SourceClass, &e.ValidFrom, &supersedes)
	if err != nil {
		return edges.Edge{}, 0, fmt.Errorf("memorai: no edge row %d", row)
	}
	return e, supersedes, nil
}
