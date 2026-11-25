// Package facts stores versioned values (facts) in the data home's
// database, tracks where each value is written (registered copies),
// and finds copies that drifted from the current value.
//
// Facts supersede, never delete (design §4): a changed value is a new
// row; the old row becomes superseded with valid_to set, so "what was
// it before, and when did it change" stays answerable. Evidence is
// self-contained (design §2): a record answers from the store alone,
// its source gone or not. Every write goes through db.Write, so a
// change and its audit event commit in one transaction (design §3).
package facts

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
)

// Use says where a fact's value is written: file Path inside tracked
// repo Repo (its root-commit ID), matched by Pattern. Pattern is a Go
// regexp with exactly one named group, "v"; the value at a match is
// that group.
type Use struct {
	Repo    string `json:"repo"`
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
}

// Evidence is one self-contained account of where a fact came from
// (design §2): a summary and a short quote the store alone can answer
// with, plus the locator (repo identity, path, session fingerprint)
// used to re-check it later. Summary and Quote are refused at write
// when they match a secret pattern.
type Evidence struct {
	SourceClass   string `json:"source_class"`
	Kind          string `json:"kind"`
	RepoID        string `json:"repo_id,omitempty"`
	RelPath       string `json:"rel_path,omitempty"`
	Adapter       string `json:"adapter,omitempty"`
	SessionFP     string `json:"session_fp,omitempty"`
	Fingerprint   string `json:"fingerprint,omitempty"`
	ObservedAt    string `json:"observed_at"`
	Summary       string `json:"summary"`
	Quote         string `json:"quote,omitempty"`
	LineStart     int    `json:"line_start,omitempty"`
	LineEnd       int    `json:"line_end,omitempty"`
	AgentsAccount bool   `json:"agents_account,omitempty"`
}

// evidenceKinds are the evidence kinds the schema accepts.
var evidenceKinds = map[string]bool{
	"statement":   true,
	"repo_file":   true,
	"home_file":   true,
	"session":     true,
	"repo_commit": true,
}

// Fact is one versioned value. SourceClass records how memorAI
// learned it (design §4): S1 stated by the user, S2 observed in a
// file, S3 mined by a model. Status is how much the value has been
// checked; phase 0 only ever stores stated-unverified (only a check
// verifies, phase 2).
type Fact struct {
	Key         string     `json:"key"`
	Value       string     `json:"value"`
	Kind        string     `json:"kind"`
	Scope       string     `json:"scope"`
	SourceClass string     `json:"source_class"`
	Status      string     `json:"status"`
	ValidFrom   string     `json:"valid_from"`
	ValidTo     string     `json:"valid_to,omitempty"`
	LastChecked string     `json:"last_checked,omitempty"`
	Row         int64      `json:"row"`
	Supersedes  int64      `json:"supersedes,omitempty"`
	Evidence    []Evidence `json:"evidence"`
}

// Copy is one place where a fact's value is written, as found on disk.
// Start and End are the byte offsets of the value (group v) within the
// line's text; Line is 1-based.
type Copy struct {
	Use   Use    `json:"use"`
	File  string `json:"file"`
	Line  int    `json:"line"`
	Value string `json:"value"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// sourceClasses maps the origin vocabulary used by the CLI and the MCP
// server to the design's source classes (design §4).
var sourceClasses = map[string]string{
	"stated":   "S1",
	"file":     "S2",
	"inferred": "S3",
}

// SourceClassFor maps an origin (stated, file, inferred) to its source
// class (S1, S2, S3).
func SourceClassFor(origin string) (string, bool) {
	sc, ok := sourceClasses[origin]
	return sc, ok
}

func validateID(id string) error {
	if !idRe.MatchString(id) {
		// A malformed id is caller input: redact it in the error.
		return fmt.Errorf("memorai: invalid fact id %q", secrets.Redact(id))
	}
	return nil
}

// factColumns is the column list every facts-row scan shares; the
// nullable columns are COALESCEd so the row scans into plain fields.
const factColumns = `row, key, value, kind, scope, source_class, status, valid_from, ` +
	`COALESCE(valid_to, ''), COALESCE(last_checked, ''), COALESCE(supersedes, 0)`

type rowScanner interface {
	Scan(dest ...any) error
}

// Querier is the read surface CurrentRow and loadEvidence need from a
// handle. Both *sql.DB and *sql.Tx satisfy it: Set reads the current
// row inside its own write transaction, through the tx; review reads
// it through the tx of its own decision write.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func scanFact(rows rowScanner) (Fact, error) {
	var f Fact
	err := rows.Scan(&f.Row, &f.Key, &f.Value, &f.Kind, &f.Scope, &f.SourceClass,
		&f.Status, &f.ValidFrom, &f.ValidTo, &f.LastChecked, &f.Supersedes)
	return f, err
}

// LoadEvidence returns every evidence row recorded for the row at
// table/row ('facts' or 'records'), in storage order. Exported so
// records load their evidence from the same table.
func LoadEvidence(q Querier, table string, row int64) ([]Evidence, error) {
	rows, err := q.Query(`SELECT source_class, kind, COALESCE(repo_id, ''), COALESCE(rel_path, ''), `+
		`COALESCE(adapter, ''), COALESCE(session_fp, ''), COALESCE(fingerprint, ''), observed_at, `+
		`summary, COALESCE(quote, ''), COALESCE(line_start, 0), COALESCE(line_end, 0), agents_account `+
		`FROM evidence WHERE record_tbl=? AND record_row=? ORDER BY id`, table, row)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Evidence
	for rows.Next() {
		var e Evidence
		var agents int
		if err := rows.Scan(&e.SourceClass, &e.Kind, &e.RepoID, &e.RelPath, &e.Adapter,
			&e.SessionFP, &e.Fingerprint, &e.ObservedAt, &e.Summary, &e.Quote,
			&e.LineStart, &e.LineEnd, &agents); err != nil {
			return nil, err
		}
		e.AgentsAccount = agents != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// CurrentRow returns the current row of key with its evidence, or a
// zero Fact when the key has none. The read goes through q (the
// database handle or a write transaction), so a caller that changes
// the same key inside its own transaction reads the row as it stands
// in that transaction (design §3).
func CurrentRow(q Querier, key string) (Fact, error) {
	f, err := scanFact(q.QueryRow(
		`SELECT `+factColumns+` FROM facts WHERE key=? AND status NOT IN ('superseded','retracted')`, key))
	if err == sql.ErrNoRows {
		return Fact{}, nil
	}
	if err != nil {
		return Fact{}, fmt.Errorf("memorai: read fact %s: %w", key, err)
	}
	f.Evidence, err = LoadEvidence(q, "facts", f.Row)
	return f, err
}

// Get returns the current row of the fact with the given key and its
// evidence. A key with no current row is an error naming the key.
func Get(d *db.DB, key string) (Fact, error) {
	if err := validateID(key); err != nil {
		return Fact{}, err
	}
	f, err := CurrentRow(d.SQL(), key)
	if err != nil {
		return Fact{}, err
	}
	if f.Key == "" {
		return Fact{}, fmt.Errorf("memorai: no fact %s", key)
	}
	return f, nil
}

// IsNoFact reports whether err is the error Get, History and AddUse
// return for a key that was never stored (or has no current row).
func IsNoFact(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "memorai: no fact ")
}

// List returns every current fact, sorted by key, each with its
// evidence.
func List(d *db.DB) ([]Fact, error) {
	rows, err := d.SQL().Query(
		`SELECT ` + factColumns + ` FROM facts WHERE status NOT IN ('superseded','retracted') ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("memorai: list facts: %w", err)
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Evidence, err = LoadEvidence(d.SQL(), "facts", out[i].Row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// History returns every row of the fact with the given key, newest
// first: the current row plus the superseded and retracted rows it
// replaced (supersede, never delete, design §4). A key that was never
// stored is an error naming it.
func History(d *db.DB, key string) ([]Fact, error) {
	if err := validateID(key); err != nil {
		return nil, err
	}
	rows, err := d.SQL().Query(`SELECT `+factColumns+` FROM facts WHERE key=? ORDER BY row DESC`, key)
	if err != nil {
		return nil, fmt.Errorf("memorai: read fact %s: %w", key, err)
	}
	defer rows.Close()
	var out []Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("memorai: no fact %s", key)
	}
	for i := range out {
		out[i].Evidence, err = LoadEvidence(d.SQL(), "facts", out[i].Row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// factRow is the JSON shape of a facts row in audit Before/After
// fields. Reason is set only in a retraction's after-image: the
// table has no why_changed column, so the reason lives in the audit
// row (and, for the undo, in the undos row and the queued lesson).
type factRow struct {
	Row         int64  `json:"row"`
	Key         string `json:"key"`
	Value       string `json:"value"`
	Kind        string `json:"kind"`
	Scope       string `json:"scope"`
	SourceClass string `json:"source_class"`
	Status      string `json:"status"`
	ValidFrom   string `json:"valid_from"`
	ValidTo     string `json:"valid_to,omitempty"`
	LastChecked string `json:"last_checked,omitempty"`
	Supersedes  int64  `json:"supersedes,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func rowJSON(f Fact) string {
	return rowJSONReason(f, "")
}

// rowJSONReason is rowJSON with the retraction's reason in the
// after-image (facts.RetractTx).
func rowJSONReason(f Fact, reason string) string {
	b, _ := json.Marshal(factRow{
		Row: f.Row, Key: f.Key, Value: f.Value, Kind: f.Kind, Scope: f.Scope,
		SourceClass: f.SourceClass, Status: f.Status, ValidFrom: f.ValidFrom,
		ValidTo: f.ValidTo, LastChecked: f.LastChecked, Supersedes: f.Supersedes,
		Reason: reason,
	})
	return string(b)
}

// EvidenceSummarised reports whether ev has at least one evidence
// with a non-empty summary: the record must answer from the store
// alone (design §2). Exported so records can refuse an unsummarised
// record with its own message (the fact's text naming a fact is kept
// for facts).
func EvidenceSummarised(ev []Evidence) bool {
	for i := range ev {
		if strings.TrimSpace(ev[i].Summary) != "" {
			return true
		}
	}
	return false
}

// ValidateEvidence checks ev the way Validate checks a fact's
// evidence: the kinds, secrets in every evidence string field (the
// error names the field only, never the value), and at least one
// evidence with a non-empty summary: the record must answer from the
// store alone (design §2). Shared by facts and records.
func ValidateEvidence(ev []Evidence) error {
	for i := range ev {
		if !evidenceKinds[ev[i].Kind] {
			return fmt.Errorf("memorai: invalid evidence kind %q", secrets.Redact(ev[i].Kind))
		}
		// The evidence locator is stored too: a secret in any of
		// these fields would reach the audit and agent-facing
		// output, so each one is gated like the value.
		if secrets.Contains(ev[i].RepoID) {
			return fmt.Errorf("memorai: evidence repo_id matches a secret pattern; not stored")
		}
		if secrets.Contains(ev[i].RelPath) {
			return fmt.Errorf("memorai: evidence rel_path matches a secret pattern; not stored")
		}
		if secrets.Contains(ev[i].Adapter) {
			return fmt.Errorf("memorai: evidence adapter matches a secret pattern; not stored")
		}
		if secrets.Contains(ev[i].SessionFP) {
			return fmt.Errorf("memorai: evidence session_fp matches a secret pattern; not stored")
		}
		if secrets.Contains(ev[i].Fingerprint) {
			return fmt.Errorf("memorai: evidence fingerprint matches a secret pattern; not stored")
		}
		if secrets.Contains(ev[i].Summary) {
			return fmt.Errorf("memorai: summary matches a secret pattern; not stored")
		}
		if secrets.Contains(ev[i].Quote) {
			return fmt.Errorf("memorai: quote matches a secret pattern; not stored")
		}
	}
	if !EvidenceSummarised(ev) {
		return fmt.Errorf("memorai: a fact needs evidence with a summary")
	}
	return nil
}

// Validate checks f the way Set checks it before the write: the key
// shape, the source class, secrets in every persisted string — the
// value, the kind, the scope and each evidence summary, quote and
// locator (the error names the field only, never the value), the
// evidence kinds, and at least one evidence with a non-empty summary:
// the record must answer from the store alone (design §2). The secret
// gate covers every persisted string: a fact row is agent-facing
// storage, and a hand-crafted field could carry a credential past the
// Set boundary into the audit and the agent-facing output (design §8).
// Exported so review can run the same checks on a proposed fact
// before it becomes a review item.
func Validate(f Fact) error {
	if err := validateID(f.Key); err != nil {
		return err
	}
	if f.SourceClass != "S1" && f.SourceClass != "S2" && f.SourceClass != "S3" {
		return fmt.Errorf("memorai: invalid source class %q for fact %s", secrets.Redact(f.SourceClass), secrets.Redact(f.Key))
	}
	// Every string field that will be stored is checked, not only
	// the value. The checks run in a fixed order so the reported
	// field is deterministic.
	if secrets.Contains(f.Value) {
		return fmt.Errorf("memorai: value matches a secret pattern; not stored")
	}
	if secrets.Contains(f.Kind) {
		return fmt.Errorf("memorai: kind matches a secret pattern; not stored")
	}
	if secrets.Contains(f.Scope) {
		return fmt.Errorf("memorai: scope matches a secret pattern; not stored")
	}
	return ValidateEvidence(f.Evidence)
}

// SetTx stores f as the current row of its key, inside the already
// open write transaction tx, and returns the change's audit events:
// it reads the current row through tx, marks it superseded with
// valid_to = now when the value changed (design §4), and inserts the
// new row with its supersedes link and every evidence row. The stored
// status is always stated-unverified: only a check verifies (design
// §4) — SetVerifiedTx is the one exception. A Set with the same
// value as the current row is a no-op: zero changes, zero events.
// The caller validates f with Validate and commits the transaction;
// the events it returns commit the change and its audit rows
// together (design §3). Exported so review can set the fact inside
// its own decision write, item close and fact set in one transaction.
func SetTx(tx *sql.Tx, actor string, f Fact, now time.Time) (old Fact, events []db.Event, err error) {
	return setTx(tx, actor, f, "stated-unverified", nil, now)
}

// SetVerifiedTx is SetTx with the stored row verified: the approval
// of a probe proposal is the one path that verifies a fact (phase 2,
// task 6, design §4) — the row is stored with status verified and
// last_checked the probe's time, taken from the proposal's
// LastChecked when it carries one (the verify that proposed it),
// else the decision time.
func SetVerifiedTx(tx *sql.Tx, actor string, f Fact, now time.Time) (old Fact, events []db.Event, err error) {
	checkedAt := now
	if f.LastChecked != "" {
		if t, perr := time.Parse(time.RFC3339, f.LastChecked); perr == nil {
			checkedAt = t
		}
	}
	return setTx(tx, actor, f, "verified", &checkedAt, now)
}

// setTx is SetTx with the stored row's status and, when checkedAt is
// set, its last_checked: the status the row is stored with is the
// caller's (stated-unverified for a plain set, verified for the
// probe's approval), everything else — the supersede, the no-op on
// an unchanged value, the evidence rows, the audit events — is the
// same.
func setTx(tx *sql.Tx, actor string, f Fact, status string, checkedAt *time.Time, now time.Time) (old Fact, events []db.Event, err error) {
	nowStr := now.UTC().Format(time.RFC3339)
	var lastChecked *string
	if checkedAt != nil {
		s := checkedAt.UTC().Format(time.RFC3339)
		lastChecked = &s
	}
	validFrom := f.ValidFrom
	if validFrom == "" {
		validFrom = nowStr
	}
	scope := f.Scope
	if scope == "" {
		scope = "global"
	}

	// The current row is read inside the write transaction, not
	// before it: Write begins IMMEDIATE, so concurrent Sets of the
	// same key serialize on the write lock and each one sees the row
	// the previous one committed. A read before the write let two
	// concurrent Sets see the same "current"; the second then
	// inserted a second current row and hit the facts_current unique
	// index (constraint failed).
	cur, err := CurrentRow(tx, f.Key)
	if err != nil {
		return old, nil, err
	}
	if cur.Key != "" && cur.Value == f.Value {
		// Same value as current: a no-op — zero changes, zero
		// events.
		return cur, nil, nil
	}
	supersedes := int64(0)
	var superseded any // NULL for a first row: the FK only holds for existing rows
	if cur.Key != "" {
		supersedes = cur.Row
		superseded = cur.Row
		before := rowJSON(cur)
		if _, err := tx.Exec(`UPDATE facts SET status='superseded', valid_to=? WHERE row=?`,
			nowStr, cur.Row); err != nil {
			return old, nil, err
		}
		after := cur
		after.Status = "superseded"
		after.ValidTo = nowStr
		events = append(events, db.Event{
			Actor: actor, Op: "supersede", Table: "facts",
			RecordID: strconv.FormatInt(cur.Row, 10),
			Before:   before, After: rowJSON(after),
		})
	}
	res, err := tx.Exec(
		`INSERT INTO facts(key, value, kind, scope, source_class, status, valid_from, last_checked, supersedes) `+
			`VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.Key, f.Value, f.Kind, scope, f.SourceClass, status, validFrom, lastChecked, superseded)
	if err != nil {
		return old, nil, err
	}
	newRow, err := res.LastInsertId()
	if err != nil {
		return old, nil, err
	}
	newFact := Fact{
		Key: f.Key, Value: f.Value, Kind: f.Kind, Scope: scope,
		SourceClass: f.SourceClass, Status: status, ValidFrom: validFrom,
		Row: newRow, Supersedes: supersedes,
	}
	if lastChecked != nil {
		newFact.LastChecked = *lastChecked
	}
	events = append(events, db.Event{
		Actor: actor, Op: "set", Table: "facts",
		RecordID: strconv.FormatInt(newRow, 10), After: rowJSON(newFact),
	})
	evEvents, err := InsertEvidence(tx, actor, "facts", newRow, f.SourceClass, f.Evidence, now)
	if err != nil {
		return old, nil, err
	}
	events = append(events, evEvents...)
	return cur, events, nil
}

// InsertEvidence stores ev for the row at table/row ('facts' or
// 'records') inside the already open write transaction tx and returns
// the change's audit events: one "evidence" event per row (design §3).
// An empty SourceClass falls back to sourceClass, an empty ObservedAt
// to now. Exported so records store their evidence in the same table
// with the same accounting.
func InsertEvidence(tx *sql.Tx, actor, table string, row int64, sourceClass string, ev []Evidence, now time.Time) ([]db.Event, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	var events []db.Event
	for i := range ev {
		e := ev[i]
		if e.SourceClass == "" {
			e.SourceClass = sourceClass
		}
		if e.ObservedAt == "" {
			e.ObservedAt = nowStr
		}
		res, err := tx.Exec(
			`INSERT INTO evidence(record_tbl, record_row, source_class, kind, repo_id, rel_path, `+
				`adapter, session_fp, line_start, line_end, fingerprint, observed_at, summary, quote, agents_account) `+
				`VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			table, row, e.SourceClass, e.Kind, e.RepoID, e.RelPath, e.Adapter,
			e.SessionFP, e.LineStart, e.LineEnd, e.Fingerprint, e.ObservedAt,
			e.Summary, e.Quote, agentsAccount(e.AgentsAccount))
		if err != nil {
			return nil, err
		}
		evID, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(e)
		events = append(events, db.Event{
			Actor: actor, Op: "evidence", Table: "evidence",
			RecordID: strconv.FormatInt(evID, 10), After: string(b),
		})
	}
	return events, nil
}

// Set stores f as the current row of its key. It validates f with
// Validate, then in one Write runs SetTx: the current row becomes
// superseded with valid_to = now (design §4), the new row and its
// evidence are inserted, and the change and its audit events commit
// together (design §3). A Set with the same value as the current row
// is a no-op returning the current fact: it changes nothing, so it
// commits zero changes and adds no audit event.
func Set(d *db.DB, actor string, f Fact, now time.Time) (old Fact, err error) {
	if err := Validate(f); err != nil {
		return old, err
	}
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var ev []db.Event
		var werr error
		old, ev, werr = SetTx(tx, actor, f, now)
		return ev, werr
	})
	return old, err
}

// RetractTx marks the current row of key retracted — with valid_to —
// inside the already open write transaction tx, and returns the
// change's audit event. A retracted fact leaves the current view,
// not the store (design §4): it is kept, shown as retracted,
// recallable through History. The reason is not a facts column (the
// table has no why_changed): it is carried in the audit after-image,
// and, for the undo that calls this, in the undos row and the queued
// lesson. A key with no current row is an error naming it. The
// caller commits the transaction; the event it returns commits the
// change and its audit row together (design §3). Exported so the
// undo can retract a fact inside its own decision write.
func RetractTx(tx *sql.Tx, actor, key, reason string, now time.Time) (old Fact, events []db.Event, err error) {
	nowStr := now.UTC().Format(time.RFC3339)
	cur, err := CurrentRow(tx, key)
	if err != nil {
		return old, nil, err
	}
	if cur.Key == "" {
		return old, nil, fmt.Errorf("memorai: no current fact %s", key)
	}
	if _, err := tx.Exec(`UPDATE facts SET status='retracted', valid_to=? WHERE row=?`, nowStr, cur.Row); err != nil {
		return old, nil, err
	}
	after := cur
	after.Status = "retracted"
	after.ValidTo = nowStr
	events = append(events, db.Event{
		Actor: actor, Op: "retract", Table: "facts",
		RecordID: strconv.FormatInt(cur.Row, 10),
		Before:   rowJSON(cur), After: rowJSONReason(after, reason),
	})
	return cur, events, nil
}

// MarkStatus changes the current row of key's status — and, when
// checkedAt is non-zero, its last_checked — with no new row: the
// verify's metadata change (phase 2, task 6, design §4: only a check
// verifies, and a check updates the row in place, never supersede).
// One write, one audit event (op verify or dispute). A key with no
// current row is an error naming it; a call that would change
// nothing writes nothing.
func MarkStatus(d *db.DB, actor, key, status string, checkedAt time.Time) (Fact, error) {
	if err := validateID(key); err != nil {
		return Fact{}, err
	}
	if status != "verified" && status != "disputed" {
		return Fact{}, fmt.Errorf("memorai: invalid status %q (want verified or disputed)", status)
	}
	var old Fact
	nowStr := ""
	if !checkedAt.IsZero() {
		nowStr = checkedAt.UTC().Format(time.RFC3339)
	}
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		cur, err := CurrentRow(tx, key)
		if err != nil {
			return nil, err
		}
		if cur.Key == "" {
			return nil, fmt.Errorf("memorai: no fact %s", key)
		}
		if cur.Status == status && (nowStr == "" || cur.LastChecked == nowStr) {
			old = cur
			return nil, nil // nothing changes: no write, no event
		}
		query := `UPDATE facts SET status=? WHERE row=?`
		args := []any{status, cur.Row}
		if nowStr != "" {
			query = `UPDATE facts SET status=?, last_checked=? WHERE row=?`
			args = []any{status, nowStr, cur.Row}
		}
		if _, err := tx.Exec(query, args...); err != nil {
			return nil, err
		}
		after := cur
		after.Status = status
		if nowStr != "" {
			after.LastChecked = nowStr
		}
		op := "dispute"
		if status == "verified" {
			op = "verify"
		}
		old = cur
		return []db.Event{{
			Actor: actor, Op: op, Table: "facts",
			RecordID: strconv.FormatInt(cur.Row, 10),
			Before:   rowJSON(cur), After: rowJSON(after),
		}}, nil
	})
	return old, err
}

// DemoteMachineFacts demotes every current fact whose kind is in
// kinds from verified to stated-unverified, keeping last_checked
// (phase 2, task 6, design §8: the restore lands on a new machine,
// so a machine fact verified on the previous one is stated-unverified
// until a probe confirms it there — an old-machine value must never
// mark a copy stale). The demotion of every fact and its audit
// events commit in one write, and the demoted facts are returned for
// the report. An empty kinds list changes nothing.
func DemoteMachineFacts(d *db.DB, actor string, kinds []string) ([]Fact, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	inKinds := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		inKinds[k] = true
	}
	rows, err := d.SQL().Query(`SELECT ` + factColumns + ` FROM facts WHERE status='verified' ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("memorai: list verified facts: %w", err)
	}
	var demoted []Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if inKinds[f.Kind] {
			demoted = append(demoted, f)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(demoted) == 0 {
		return nil, nil
	}
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var events []db.Event
		for _, f := range demoted {
			res, err := tx.Exec(
				`UPDATE facts SET status='stated-unverified' WHERE row=? AND status='verified'`, f.Row)
			if err != nil {
				return nil, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n == 0 {
				continue // a concurrent decision moved the row: nothing changed
			}
			after := f
			after.Status = "stated-unverified"
			events = append(events, db.Event{
				Actor: actor, Op: "demote", Table: "facts",
				RecordID: strconv.FormatInt(f.Row, 10),
				Before:   rowJSON(f), After: rowJSON(after),
			})
		}
		return events, nil
	})
	if err != nil {
		return nil, err
	}
	return demoted, nil
}

// agentsAccount renders a bool for the evidence.agents_account column.
func agentsAccount(b bool) int {
	if b {
		return 1
	}
	return 0
}

// AddUse registers u as a place where the fact key's value is
// written. The path must be a relative path inside the repo and the
// pattern must compile with exactly one named group, "v". A use whose
// repo, path or pattern matches a secret pattern is refused: those
// strings are persisted (design §8). Adding a use that is already
// present is a no-op.
func AddUse(d *db.DB, actor, key string, u Use) error {
	if err := validateID(key); err != nil {
		return err
	}
	// The secret gate runs before the write, on every persisted
	// field of the use.
	if secrets.Contains(u.Repo) {
		return fmt.Errorf("memorai: where-used repo matches a secret pattern; not stored")
	}
	if secrets.Contains(u.Path) {
		return fmt.Errorf("memorai: where-used path matches a secret pattern; not stored")
	}
	if secrets.Contains(u.Pattern) {
		return fmt.Errorf("memorai: where-used pattern matches a secret pattern; not stored")
	}
	if err := validateUsePath(u.Path); err != nil {
		return err
	}
	if _, err := validatePattern(u.Pattern); err != nil {
		return err
	}
	if _, err := Get(d, key); err != nil {
		return err
	}
	var n int
	if err := d.SQL().QueryRow(
		`SELECT COUNT(*) FROM copies WHERE fact_key=? AND repo_id=? AND rel_path=? AND pattern=?`,
		key, u.Repo, u.Path, u.Pattern).Scan(&n); err != nil {
		return fmt.Errorf("memorai: read copies of %s: %w", key, err)
	}
	if n > 0 {
		return nil
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		res, err := tx.Exec(
			`INSERT INTO copies(fact_key, repo_id, rel_path, pattern) VALUES (?, ?, ?, ?)`,
			key, u.Repo, u.Path, u.Pattern)
		if err != nil {
			return nil, err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(u)
		return []db.Event{{
			Actor: actor, Op: "add-use", Table: "copies",
			RecordID: strconv.FormatInt(id, 10), After: string(b),
		}}, nil
	})
}

// validateUsePath reports an error when p is not a relative path that
// stays inside its repo: it is empty, absolute, or escapes the root
// via "..". The paths are read on later scans, so an escaping path
// would read outside the repo.
func validateUsePath(p string) error {
	if !filepath.IsLocal(p) {
		return fmt.Errorf("memorai: where-used path %q must be a relative path inside its repo", p)
	}
	return nil
}

// validatePattern compiles p and requires exactly one named group, "v".
func validatePattern(p string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(p)
	if err != nil {
		return nil, fmt.Errorf("memorai: pattern: %w", err)
	}
	// SubexpNames is indexed by capture group; entry 0 is the whole
	// match and is always "".
	named := 0
	for _, name := range re.SubexpNames()[1:] {
		if name != "" {
			named++
			if name != "v" {
				return nil, fmt.Errorf("memorai: pattern must name its value group \"v\", got %q", name)
			}
		}
	}
	if named != 1 {
		return nil, fmt.Errorf("memorai: pattern must have exactly one named group \"v\"")
	}
	return re, nil
}

// loadUses returns the copies registered for key, in storage order.
func loadUses(sqlDB *sql.DB, key string) ([]Use, error) {
	rows, err := sqlDB.Query(`SELECT repo_id, rel_path, pattern FROM copies WHERE fact_key=? ORDER BY id`, key)
	if err != nil {
		return nil, fmt.Errorf("memorai: read copies of %s: %w", key, err)
	}
	defer rows.Close()
	var out []Use
	for rows.Next() {
		var u Use
		if err := rows.Scan(&u.Repo, &u.Path, &u.Pattern); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// Copies finds every match of every registered copy of f on disk.
// Uses and repo paths come from the database. A use whose pattern
// matches nothing is reported as a "pattern lost" error (the
// surrounding text changed); an untracked repo, an unreadable file
// and a use whose path is not a relative path inside its repo are
// reported too (a row can be edited outside the write path).
func Copies(d *db.DB, f Fact) ([]Copy, []error) {
	rs, err := repos.Load(d)
	if err != nil {
		return nil, []error{err}
	}
	uses, err := loadUses(d.SQL(), f.Key)
	if err != nil {
		return nil, []error{err}
	}
	var out []Copy
	var errs []error
	for _, u := range uses {
		if err := validateUsePath(u.Path); err != nil {
			errs = append(errs, err)
			continue
		}
		re, ok := rs[u.Repo]
		if !ok {
			errs = append(errs, fmt.Errorf("memorai: pattern lost: repo %s is not tracked", u.Repo))
			continue
		}
		pat, err := validatePattern(u.Pattern)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		file := filepath.Join(re.Path, u.Path)
		data, err := os.ReadFile(file)
		if err != nil {
			errs = append(errs, fmt.Errorf("memorai: read %s: %w", u.Path, err))
			continue
		}
		v := pat.SubexpIndex("v")
		matches := 0
		for i, line := range strings.Split(string(data), "\n") {
			for _, idx := range pat.FindAllStringSubmatchIndex(line, -1) {
				if idx[2*v] < 0 {
					continue // group did not participate in this match
				}
				out = append(out, Copy{
					Use:   u,
					File:  file,
					Line:  i + 1,
					Value: line[idx[2*v]:idx[2*v+1]],
					Start: idx[2*v],
					End:   idx[2*v+1],
				})
				matches++
			}
		}
		if matches == 0 {
			errs = append(errs, fmt.Errorf("memorai: pattern lost: %s:%s: %q", u.Repo, u.Path, u.Pattern))
		}
	}
	return out, errs
}

// Drift returns every copy whose value differs from its fact's
// current value, across all current facts.
func Drift(d *db.DB) ([]Copy, []error) {
	all, err := List(d)
	if err != nil {
		return nil, []error{err}
	}
	var out []Copy
	var errs []error
	for _, f := range all {
		copies, uerrs := Copies(d, f)
		errs = append(errs, uerrs...)
		for _, c := range copies {
			if c.Value != f.Value {
				out = append(out, c)
			}
		}
	}
	return out, errs
}

// StaleCopies reports every copy of f whose value on disk differs from
// f.Value, one line per copy. Which line depends on the fact's status
// (design §5: only a verified value can mark another copy stale):
// a verified f gets the exact-fix line
// "stale: <repo-name>:<rel-path>:<line>: <old> -> <new>"; an
// unverified f reports a possible conflict with both sources instead,
// "conflict: <repo-name>:<rel-path>:<line>: the file has <old>,
// memorAI has <new> (unverified; evidence: <first evidence summary>)".
// The repo name is the tracked repo's logical name (the repo ID when
// the name is unknown), the path the repo-relative file, and every
// value and the summary go through secrets.Redact: the report is
// agent-facing.
// Errors (lost patterns, untracked repos) are returned alongside the
// lines, never hidden.
func StaleCopies(d *db.DB, f Fact) ([]string, []error) {
	rs, err := repos.Load(d)
	if err != nil {
		return nil, []error{err}
	}
	copies, errs := Copies(d, f)
	var lines []string
	for _, c := range copies {
		if c.Value == f.Value {
			continue // in sync; nothing to report
		}
		name := c.Use.Repo
		if re, ok := rs[c.Use.Repo]; ok && re.Name != "" {
			name = re.Name
		}
		if f.Status != "verified" {
			// An unverified value must not mark the copy stale:
			// it is a possible conflict with the file, and the
			// evidence summary is the source the claim came from.
			summary := ""
			if len(f.Evidence) > 0 {
				summary = f.Evidence[0].Summary
			}
			lines = append(lines, fmt.Sprintf(
				"conflict: %s:%s:%d: the file has %s, memorAI has %s (unverified; evidence: %s)",
				name, c.Use.Path, c.Line,
				secrets.Redact(c.Value), secrets.Redact(f.Value), secrets.Redact(summary)))
			continue
		}
		lines = append(lines, fmt.Sprintf("stale: %s:%s:%d: %s -> %s",
			name, c.Use.Path, c.Line, secrets.Redact(c.Value), secrets.Redact(f.Value)))
	}
	return lines, errs
}
