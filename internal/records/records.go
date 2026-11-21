// Package records stores the four kinds of memory a session can hold
// and an agent can recall: notes, decisions, lessons and rules
// (design §4).
//
// Records supersede, never delete (design §4): a changed record is a
// new row; the old row becomes superseded with valid_to set, so "what
// was it before, and when did it change" stays answerable. A decision
// or lesson that replaces another must say why it changed (Review
// Focus 1); a record without a reason is stored as-is and shown as
// "reason not recorded" later, never invented. Evidence is
// self-contained (design §2): a record answers from the store alone.
// Every write goes through db.Write, so a change and its audit events
// commit in one transaction (design §3).
//
// The FTS5 index (migration 2) is kept in sync by triggers, so
// Search finds a record by a word in any indexed column; it filters
// to current rows and their scopes in SQL before ranking and
// limiting (Review Focus 3).
package records

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
)

// kinds is the set of record kinds the schema accepts.
var kinds = map[string]bool{
	"note": true, "decision": true, "lesson": true, "rule": true,
}

// idRe is the key syntax, shared with the facts key syntax.
var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// repoScopeRe is a repo scope: "repo:" plus the 40 lowercase hex of
// the repo's root commit, optionally plus the configured repo_names
// name (<root>-<name>), so two projects that share a root commit keep
// separate scopes. Records refer to repos by identity, never by path.
var repoScopeRe = regexp.MustCompile(`^repo:[0-9a-f]{40}(-` + repos.NameFragment + `)?$`)

// Record is one versioned piece of memory. Text is the note text, the
// decision choice, what the lesson tried, or the rule text; Question
// is the decision's; Outcome and Conditions the lesson's; Reason is
// the decision reason or why the lesson's attempt failed or worked.
// Subjects are the files and settings the record is about, one string
// each in the canonical <full-repo-id>:<path>[#SETTING] form (a
// whole-repo subject is <full-repo-id>:): the repo by its full
// identity, the line the end was named with dropped. They are part of
// the record's content (phase 5, task 5): persisted, in the audit
// snapshots and in AddTx's no-op comparison.
type Record struct {
	Row         int64
	Kind        string
	Key         string
	Scope       string
	Text        string
	Question    string
	Reason      string
	Outcome     string
	Conditions  string
	WhyChanged  string
	Subjects    []string
	SourceClass string
	Status      string
	DecidedBy   string
	ValidFrom   string
	ValidTo     string
	Supersedes  int64
	Evidence    []facts.Evidence
}

// recordColumns is the column list every records-row scan shares; the
// nullable columns are COALESCEd so the row scans into plain fields.
// subjects is NOT NULL (the migration's default '[]' fills the
// existing rows), so it scans as-is.
const recordColumns = `row, kind, key, scope, text, question, reason, outcome, conditions, ` +
	`why_changed, source_class, status, decided_by, valid_from, ` +
	`COALESCE(valid_to, ''), COALESCE(supersedes, 0), subjects`

// searchColumns is recordColumns with every column qualified for the
// Search query, which joins the FTS table (whose columns share the
// names key, text, question, reason, outcome and conditions).
const searchColumns = `records.row, records.kind, records.key, records.scope, records.text, ` +
	`records.question, records.reason, records.outcome, records.conditions, ` +
	`records.why_changed, records.source_class, records.status, records.decided_by, ` +
	`records.valid_from, COALESCE(records.valid_to, ''), COALESCE(records.supersedes, 0), records.subjects`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRecord(s rowScanner) (Record, error) {
	var r Record
	var subjects string
	err := s.Scan(&r.Row, &r.Kind, &r.Key, &r.Scope, &r.Text, &r.Question, &r.Reason,
		&r.Outcome, &r.Conditions, &r.WhyChanged, &r.SourceClass, &r.Status,
		&r.DecidedBy, &r.ValidFrom, &r.ValidTo, &r.Supersedes, &subjects)
	if err != nil {
		return r, err
	}
	// The column is NOT NULL with the '[]' default, so a corrupted
	// store is the only other shape: name the record, fail loudly.
	if err := json.Unmarshal([]byte(subjects), &r.Subjects); err != nil {
		return r, fmt.Errorf("memorai: read the subjects of %s %s: %w", r.Kind, r.Key, err)
	}
	return r, nil
}

// Validate checks r the way Add checks it before the write: the kind,
// the key syntax, the scope (global, or the repo's root commit), the
// non-empty text, the decision's question, the lesson's outcome, the
// source class, secrets in every string field (the error names the
// field only, never the value) and the evidence, shared with facts
// (design §2). An empty scope is legal and becomes global on write,
// as in facts. Exported so review can run the same checks on a
// proposed record before it becomes a review item.
func Validate(r Record) error {
	if !kinds[r.Kind] {
		// The value failed the syntax check, so it may carry a
		// secret pattern: the error names the field, never the
		// value.
		return fmt.Errorf("memorai: invalid record kind %q", secrets.Redact(r.Kind))
	}
	if !idRe.MatchString(r.Key) {
		return fmt.Errorf("memorai: invalid record key %q", secrets.Redact(r.Key))
	}
	if r.Scope != "" && r.Scope != "global" && !repoScopeRe.MatchString(r.Scope) {
		return fmt.Errorf("memorai: invalid scope %q for record %s", secrets.Redact(r.Scope), secrets.Redact(r.Key))
	}
	if r.Text == "" {
		return fmt.Errorf("memorai: %s %s needs text", r.Kind, r.Key)
	}
	if r.Kind == "decision" && r.Question == "" {
		return fmt.Errorf("memorai: decision %s needs a question", r.Key)
	}
	if r.Kind == "lesson" && r.Outcome == "" {
		return fmt.Errorf("memorai: lesson %s needs an outcome", r.Key)
	}
	if r.SourceClass != "S1" && r.SourceClass != "S2" && r.SourceClass != "S3" {
		return fmt.Errorf("memorai: invalid source class %q for record %s", secrets.Redact(r.SourceClass), secrets.Redact(r.Key))
	}
	// Every string field that will be stored is checked, in a fixed
	// order, so the reported field is deterministic: the subjects
	// join the list as "subject", one entry each, in the order
	// given.
	fields := []struct{ name, value string }{
		{"kind", r.Kind}, {"key", r.Key}, {"scope", r.Scope}, {"text", r.Text},
		{"question", r.Question}, {"reason", r.Reason}, {"outcome", r.Outcome},
		{"conditions", r.Conditions}, {"why_changed", r.WhyChanged},
		{"source_class", r.SourceClass}, {"decided_by", r.DecidedBy},
	}
	for _, s := range r.Subjects {
		fields = append(fields, struct{ name, value string }{"subject", s})
	}
	for _, f := range fields {
		if secrets.Contains(f.value) {
			return fmt.Errorf("memorai: %s matches a secret pattern; not stored", f.name)
		}
	}
	for _, s := range r.Subjects {
		if err := validateSubject(s); err != nil {
			return err
		}
	}
	// The summary check runs before facts.ValidateEvidence with the
	// record's kind in the message: the fact's text naming a fact is
	// kept for facts.
	if !facts.EvidenceSummarised(r.Evidence) {
		return fmt.Errorf("memorai: a %s needs evidence with a summary", r.Kind)
	}
	return facts.ValidateEvidence(r.Evidence)
}

// subjectRepoRe is a stored subject's repo part: the full identity —
// the 40 lowercase hex of the root commit, optionally plus the
// configured repo_names name — never a logical name: a subject must
// point at the repo whatever the registry later says.
var subjectRepoRe = regexp.MustCompile(`^[0-9a-f]{40}(-` + repos.NameFragment + `)?$`)

// validateSubject checks s is a stored subject: <full-repo-id> plus
// an optional :<path>[#SETTING] — the ParseEnd form with the line
// dropped, the way edges.CanonicalSubject stores it. The path rules
// are the end parser's: repo-relative, not absolute, no escape out
// of the repo, a whole-repo subject named alone, and a # needs a
// setting after it. The caller's input may carry a secret pattern,
// so the error redacts the value.
func validateSubject(s string) error {
	repoPart, rest, ok := strings.Cut(s, ":")
	if !ok {
		return fmt.Errorf("memorai: bad subject %q (want <repo>:<path>[#SETTING] or <repo>:)", secrets.Redact(s))
	}
	if !subjectRepoRe.MatchString(repoPart) {
		return fmt.Errorf("memorai: bad subject %q: a subject names the repo by its full identity", secrets.Redact(s))
	}
	if rest == "" {
		return nil // a whole-repo subject
	}
	pathPart, setting, hasSetting := strings.Cut(rest, "#")
	if pathPart == "" {
		return fmt.Errorf("memorai: bad subject %q: a whole-repo subject is named alone (<repo>:)", secrets.Redact(s))
	}
	if filepath.IsAbs(pathPart) {
		return fmt.Errorf("memorai: subject path %q is absolute; subject paths are repo-relative", secrets.Redact(pathPart))
	}
	cleaned := filepath.Clean(pathPart)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return fmt.Errorf("memorai: subject path %q escapes the repo", secrets.Redact(pathPart))
	}
	if hasSetting && setting == "" {
		return fmt.Errorf("memorai: bad subject %q: a # needs a setting after it", secrets.Redact(s))
	}
	return nil
}

// CurrentRow returns the current row of (kind, key, scope) with its
// evidence, or a zero Record when there is none. The read goes through
// q (the database handle or a write transaction), so a caller that
// changes the same record inside its own transaction reads the row as
// it stands in that transaction (design §3).
func CurrentRow(q facts.Querier, kind, key, scope string) (Record, error) {
	r, err := scanRecord(q.QueryRow(
		`SELECT `+recordColumns+` FROM records WHERE kind=? AND key=? AND scope=? `+
			`AND status NOT IN ('superseded','retracted')`,
		kind, key, scope))
	if err == sql.ErrNoRows {
		return Record{}, nil
	}
	if err != nil {
		return Record{}, fmt.Errorf("memorai: read %s %s: %w", kind, key, err)
	}
	r.Evidence, err = facts.LoadEvidence(q, "records", r.Row)
	return r, err
}

// validateCoords checks the kind, key and scope a Get, History or
// Search coordinate must satisfy.
func validateCoords(kind, key, scope string) error {
	if !kinds[kind] {
		return fmt.Errorf("memorai: invalid record kind %q", secrets.Redact(kind))
	}
	if !idRe.MatchString(key) {
		return fmt.Errorf("memorai: invalid record key %q", secrets.Redact(key))
	}
	if scope != "" && scope != "global" && !repoScopeRe.MatchString(scope) {
		return fmt.Errorf("memorai: invalid scope %q for record %s", secrets.Redact(scope), secrets.Redact(key))
	}
	return nil
}

// Get returns the current row of (kind, key, scope) with its
// evidence. A record with no current row is an error naming it.
func Get(d *db.DB, kind, key, scope string) (Record, error) {
	if err := validateCoords(kind, key, scope); err != nil {
		return Record{}, err
	}
	r, err := CurrentRow(d.SQL(), kind, key, scope)
	if err != nil {
		return Record{}, err
	}
	if r.Key == "" {
		return Record{}, fmt.Errorf("memorai: no %s %s in %s", kind, key, scope)
	}
	return r, nil
}

// History returns every row of (kind, key, scope), newest first: the
// current row plus the superseded and retracted rows it replaced
// (supersede, never delete, design §4). A record that was never
// stored is an error naming it.
func History(d *db.DB, kind, key, scope string) ([]Record, error) {
	if err := validateCoords(kind, key, scope); err != nil {
		return nil, err
	}
	rows, err := d.SQL().Query(
		`SELECT `+recordColumns+` FROM records WHERE kind=? AND key=? AND scope=? ORDER BY row DESC`,
		kind, key, scope)
	if err != nil {
		return nil, fmt.Errorf("memorai: read %s %s: %w", kind, key, err)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("memorai: no %s %s in %s", kind, key, scope)
	}
	for i := range out {
		out[i].Evidence, err = facts.LoadEvidence(d.SQL(), "records", out[i].Row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// recordRow is the JSON shape of a records row in audit Before/After
// fields.
type recordRow struct {
	Row         int64    `json:"row"`
	Kind        string   `json:"kind"`
	Key         string   `json:"key"`
	Scope       string   `json:"scope"`
	Text        string   `json:"text"`
	Question    string   `json:"question"`
	Reason      string   `json:"reason"`
	Outcome     string   `json:"outcome"`
	Conditions  string   `json:"conditions"`
	WhyChanged  string   `json:"why_changed"`
	Subjects    []string `json:"subjects,omitempty"`
	SourceClass string   `json:"source_class"`
	Status      string   `json:"status"`
	DecidedBy   string   `json:"decided_by"`
	ValidFrom   string   `json:"valid_from"`
	ValidTo     string   `json:"valid_to,omitempty"`
	Supersedes  int64    `json:"supersedes,omitempty"`
}

func rowJSON(r Record) string {
	b, _ := json.Marshal(recordRow{
		Row: r.Row, Kind: r.Kind, Key: r.Key, Scope: r.Scope, Text: r.Text,
		Question: r.Question, Reason: r.Reason, Outcome: r.Outcome,
		Conditions: r.Conditions, WhyChanged: r.WhyChanged, Subjects: r.Subjects,
		SourceClass: r.SourceClass, Status: r.Status, DecidedBy: r.DecidedBy,
		ValidFrom: r.ValidFrom, ValidTo: r.ValidTo, Supersedes: r.Supersedes,
	})
	return string(b)
}

// AddTx stores r as the current row of (kind, key, scope), inside the
// already open write transaction tx, and returns the change's audit
// events: it reads the current row through tx, marks it superseded
// with valid_to = now when the content changed (design §4), and
// inserts the new row with its supersedes link and every evidence
// row. A changed decision or lesson that replaces a current row must
// say why it changed (Review Focus 1); notes and rules do not. The
// stored status is always stated-unverified. An Add with the same
// content as the current row is a no-op: zero changes, zero events.
// The caller validates r with Validate and commits the transaction;
// the events it returns commit the change and its audit rows together
// (design §3). Exported so review can add the record inside its own
// decision write, record set and item close in one transaction.
func AddTx(tx *sql.Tx, actor string, r Record, now time.Time) (old Record, events []db.Event, err error) {
	nowStr := now.UTC().Format(time.RFC3339)
	validFrom := r.ValidFrom
	if validFrom == "" {
		validFrom = nowStr
	}
	scope := r.Scope
	if scope == "" {
		scope = "global"
	}
	const status = "stated-unverified"

	// The current row is read inside the write transaction, not
	// before it: Write begins IMMEDIATE, so concurrent Adds of the
	// same record serialize on the write lock and each one sees the
	// row the previous one committed. A read before the write let
	// two concurrent Adds see the same "current"; the second then
	// inserted a second current row and hit the records_current
	// unique index (constraint failed).
	cur, err := CurrentRow(tx, r.Kind, r.Key, scope)
	if err != nil {
		return old, nil, err
	}
	if cur.Key != "" && cur.Text == r.Text && cur.Question == r.Question &&
		cur.Reason == r.Reason && cur.Outcome == r.Outcome && cur.Conditions == r.Conditions &&
		sameSubjects(cur.Subjects, r.Subjects) {
		// Same content as current: a no-op — zero changes, zero
		// events. Subjects compare as a set: the order a user names
		// them in is not content.
		return cur, nil, nil
	}
	if cur.Key != "" && (r.Kind == "decision" || r.Kind == "lesson") && r.WhyChanged == "" {
		return old, nil, fmt.Errorf("memorai: %s %s replaces an earlier one; say why it changed", r.Kind, r.Key)
	}
	supersedes := int64(0)
	var superseded any // NULL for a first row: the FK only holds for existing rows
	if cur.Key != "" {
		superseded = cur.Row
		supersedes = cur.Row
		before := rowJSON(cur)
		if _, err := tx.Exec(`UPDATE records SET status='superseded', valid_to=? WHERE row=?`,
			nowStr, cur.Row); err != nil {
			return old, nil, err
		}
		after := cur
		after.Status = "superseded"
		after.ValidTo = nowStr
		events = append(events, db.Event{
			Actor: actor, Op: "supersede", Table: "records",
			RecordID: strconv.FormatInt(cur.Row, 10),
			Before:   before, After: rowJSON(after),
		})
	}
	res, err := tx.Exec(
		`INSERT INTO records(kind, key, scope, text, question, reason, outcome, conditions, `+
			`why_changed, subjects, source_class, status, decided_by, valid_from, supersedes) `+
			`VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Kind, r.Key, scope, r.Text, r.Question, r.Reason, r.Outcome, r.Conditions,
		r.WhyChanged, subjectsJSON(r.Subjects), r.SourceClass, status, r.DecidedBy, validFrom, superseded)
	if err != nil {
		return old, nil, err
	}
	newRow, err := res.LastInsertId()
	if err != nil {
		return old, nil, err
	}
	newRecord := Record{
		Kind: r.Kind, Key: r.Key, Scope: scope, Text: r.Text, Question: r.Question,
		Reason: r.Reason, Outcome: r.Outcome, Conditions: r.Conditions,
		WhyChanged: r.WhyChanged, Subjects: r.Subjects, SourceClass: r.SourceClass,
		Status: status, DecidedBy: r.DecidedBy, ValidFrom: validFrom, Row: newRow,
		Supersedes: supersedes,
	}
	events = append(events, db.Event{
		Actor: actor, Op: "set", Table: "records",
		RecordID: strconv.FormatInt(newRow, 10), After: rowJSON(newRecord),
	})
	evEvents, err := facts.InsertEvidence(tx, actor, "records", newRow, r.SourceClass, r.Evidence, now)
	if err != nil {
		return old, nil, err
	}
	events = append(events, evEvents...)
	return cur, events, nil
}

// Add stores r as the current row of (kind, key, scope). It validates
// r with Validate, then in one Write runs AddTx: the current row
// becomes superseded with valid_to = now (design §4), the new row and
// its evidence are inserted, and the change and its audit events
// commit together (design §3). A changed decision or lesson without
// a WhyChanged is refused (Review Focus 1). An Add with the same
// content as the current row is a no-op: it changes nothing, so it
// commits zero changes, adds no audit event, and returns changed
// false with the current record as old. changed is true when a row
// was stored (first row or supersede); old is the current record as
// it stood before the store (zero for a first row).
func Add(d *db.DB, actor string, r Record, now time.Time) (old Record, changed bool, err error) {
	if err := Validate(r); err != nil {
		return old, false, err
	}
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var ev []db.Event
		var werr error
		old, ev, werr = AddTx(tx, actor, r, now)
		changed = werr == nil && len(ev) > 0
		return ev, werr
	})
	return old, changed, err
}

// RetractTx marks the current row of (kind, key, scope) retracted —
// supersede-style, with valid_to — inside the already open write
// transaction tx, and returns the change's audit event. A retracted
// record leaves the current view, not the store (design §4): it is
// kept, shown as retracted, recallable through History. It is the
// write behind the review approval of a retraction proposal (phase 2,
// task 4): a record whose every evidence is a home_file of a changed
// or removed file goes back to review, and an approved retraction
// takes it out of the current view. The reason is stored in the
// row's why_changed in the same UPDATE, so the retraction answers
// "why was it taken back" in History without inventing it (phase 2,
// fixes D). The caller commits the transaction; the events it returns
// commit the change and its audit row together (design §3).
func RetractTx(tx *sql.Tx, actor, kind, key, scope, reason string, now time.Time) (old Record, events []db.Event, err error) {
	nowStr := now.UTC().Format(time.RFC3339)
	if scope == "" {
		scope = "global"
	}
	cur, err := CurrentRow(tx, kind, key, scope)
	if err != nil {
		return old, nil, err
	}
	if cur.Key == "" {
		return old, nil, fmt.Errorf("memorai: no current %s %s in %s", kind, key, scope)
	}
	before := rowJSON(cur)
	if _, err := tx.Exec(`UPDATE records SET status='retracted', valid_to=?, why_changed=? WHERE row=?`,
		nowStr, reason, cur.Row); err != nil {
		return old, nil, err
	}
	after := cur
	after.Status = "retracted"
	after.ValidTo = nowStr
	after.WhyChanged = reason
	events = append(events, db.Event{
		Actor: actor, Op: "retract", Table: "records",
		RecordID: strconv.FormatInt(cur.Row, 10),
		Before:   before, After: rowJSON(after),
	})
	return cur, events, nil
}

// Retract marks the current row of (kind, key, scope) retracted with
// reason in one Write: the row and its audit event commit together
// (design §3), and the reason lands in the row's why_changed so the
// retraction is answerable in History (phase 2, fixes D). There is no
// current row when the coordinates name no record — the same error
// Get reports.
func Retract(d *db.DB, actor, kind, key, scope, reason string, now time.Time) (old Record, err error) {
	if err := validateCoords(kind, key, scope); err != nil {
		return old, err
	}
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var ev []db.Event
		var werr error
		old, ev, werr = RetractTx(tx, actor, kind, key, scope, reason, now)
		return ev, werr
	})
	return old, err
}

// Current returns the current records of kind (all kinds when kind is
// empty) whose scope is in scopes, sorted by kind, key, each with its
// evidence.
func Current(d *db.DB, kind string, scopes []string) ([]Record, error) {
	if kind != "" && !kinds[kind] {
		return nil, fmt.Errorf("memorai: invalid record kind %q", secrets.Redact(kind))
	}
	if len(scopes) == 0 {
		return nil, nil
	}
	query := `SELECT ` + recordColumns + ` FROM records WHERE status NOT IN ('superseded','retracted') ` +
		`AND scope IN (` + placeholders(len(scopes)) + `) `
	args := make([]any, 0, len(scopes)+1)
	for _, s := range scopes {
		args = append(args, s)
	}
	if kind != "" {
		query += `AND kind=? `
		args = append(args, kind)
	}
	query += `ORDER BY kind, key, scope`
	rows, err := d.SQL().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("memorai: list records: %w", err)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Evidence, err = facts.LoadEvidence(d.SQL(), "records", out[i].Row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// matchExpr builds the FTS5 match expression for text: the
// whitespace-separated terms, each a double-quoted string literal
// (every embedded " doubled, the FTS5 string escape), joined by spaces
// (implicit AND). Empty text matches nothing.
func matchExpr(text string) string {
	var terms []string
	for _, term := range strings.Fields(text) {
		terms = append(terms, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
	}
	return strings.Join(terms, " ")
}

// Search finds the current records whose scope is in scopes and whose
// indexed columns match every term of text, ranked by bm25 (best
// first) and limited to limit rows. The scope and current-row filters
// run in SQL before the ranking and the LIMIT, so rows out of scope
// can never displace in-scope matches. Empty text or no scopes return
// no results, no error.
func Search(d *db.DB, text string, scopes []string, limit int) ([]Record, error) {
	expr := matchExpr(text)
	if expr == "" || len(scopes) == 0 {
		return nil, nil
	}
	query := `SELECT ` + searchColumns + ` FROM records ` +
		`JOIN records_fts ON records_fts.rowid = records.row ` +
		`WHERE records_fts MATCH ? AND records.status NOT IN ('superseded','retracted') ` +
		`AND records.scope IN (` + placeholders(len(scopes)) + `) ` +
		`ORDER BY bm25(records_fts) LIMIT ?`
	args := make([]any, 0, len(scopes)+2)
	args = append(args, expr)
	for _, s := range scopes {
		args = append(args, s)
	}
	args = append(args, limit)
	rows, err := d.SQL().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("memorai: search records: %w", err)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Evidence, err = facts.LoadEvidence(d.SQL(), "records", out[i].Row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// placeholders renders n "?"s joined by commas.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// sameSubjects compares two subject lists as sets: equal length, and
// the same elements in any order (AddTx's no-op comparison; the order
// a user names subjects is not content).
func sameSubjects(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

// subjectsJSON renders the subjects column: the empty list as '[]'
// (the migration default, so a record that names no file reads back
// exactly what was written), otherwise the JSON array of the stored
// strings.
func subjectsJSON(subjects []string) string {
	if len(subjects) == 0 {
		return "[]"
	}
	b, err := json.Marshal(subjects)
	if err != nil {
		// Marshal of a []string cannot fail.
		panic(err)
	}
	return string(b)
}
