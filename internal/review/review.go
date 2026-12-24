// Package review stores the items a human must decide: fact and
// record proposals made by agents. The proposals live in the database,
// not in files: every change and its audit event commit in one
// transaction (design §3), and decided items are kept forever —
// supersede, never delete (design §4). The user decides every item at
// any time through the CLI (memorai approve|reject); an MCP client
// may decide only when it is the configured reviewer agent and the
// user is away — unattended mode on, or the item open at least
// review_fallback_minutes (MayDecide) — and the proposer of a change
// can never approve it (Approve).
package review

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// Item is one decision that awaits or has received a human answer:
// the proposed change, the base of that change at proposal time, and
// the decision itself. Target is "fact" for a fact item, "edge" for
// an edge item, or the record's kind (note, decision, lesson, rule)
// for a record item — the prefix of the item's id. For a fact item
// Proposal holds the proposed facts.Fact, secret-checked by
// facts.Validate at propose time, and BaseValue the fact's value
// (empty for a new fact); for a record item Record holds the proposed
// records.Record, secret-checked by records.Validate, and BaseRow the
// row of the current record of (kind, key, scope) (0 for a new
// record); for an edge item Edge holds the proposed edges.Edge with
// its proposal-time evidence (memorAI's own quotes, one per end — the
// approval re-checks them against the files), and BaseRow the row of
// the current verified edge of the edge's seven-part key (0 for none).
// Approving is refused when the base has moved on since, so the human
// approves the change they were shown.
type Item struct {
	ID        int64
	Kind      string
	FactKey   string
	Proposer  string
	CreatedAt string
	State     string
	DecidedBy string
	DecidedAt string
	Checked   string
	BaseValue string
	Target    string
	Scope     string
	BaseRow   int64
	// Batch is the mine batch the run that proposed the item sent
	// its requests in (migration 8, phase 3, task 4): set only for
	// the memorai-model items, 0 for everything else — and 0 is not
	// a batch: the batch quality (task 5) measures batches > 0.
	Batch int
	// Bucket is the key of the bucket the ledger counts the item
	// under (migration 12, phase 4, task 1): the seven-field key
	// (op|kind|source|scope|repo_class|sensitivity|proposer)
	// computed once at proposal time. "" on items proposed before
	// the migration: they carry no bucket.
	Bucket string
	// ResultTbl and ResultRow name the row the approval wrote
	// (migration 12, phase 4, task 1): "facts"/"records"/"edges"
	// with the new row, "none" with 0 when the approval changed
	// nothing (a no-op approval) — the undo looks the row up by
	// this, not by the item.
	ResultTbl string
	ResultRow int64
	Proposal  facts.Fact
	Record    records.Record
	// Edge is the proposed edge with its proposal-time evidence
	// (target "edge" items only; nil for every other target and for
	// a hand-corrupted proposal).
	Edge *edges.Edge
	// Undone is true when the item's approval was undone (the
	// undos table holds its id, phase 4, task 4). It is derived,
	// never stored on the item row: the queries that list decided
	// items (DecidedByOthers, DoneAlone) join the undos table and
	// set it, so their lines can carry the (undone) mark.
	Undone bool
}

// itemColumns is the column list every review_items scan shares; the
// nullable columns are COALESCEd so the row scans into plain fields.
const itemColumns = `id, kind, fact_key, proposal, base_value, proposer, created_at, state, ` +
	`COALESCE(decided_by, ''), COALESCE(decided_at, ''), COALESCE(checked, ''), ` +
	`target, scope, base_row, batch, bucket, result_tbl, result_row`

type rowScanner interface {
	Scan(dest ...any) error
}

// decodeProposal decodes the proposal column of it back into a
// facts.Fact (fact items), an edges.Edge (edge items) or a
// records.Record (record items).
func decodeProposal(it Item, proposal string) (Item, error) {
	switch it.Target {
	case "fact":
		if err := json.Unmarshal([]byte(proposal), &it.Proposal); err != nil {
			return Item{}, fmt.Errorf("memorai: parse review item %d proposal: %w", it.ID, err)
		}
	case "edge":
		var e edges.Edge
		if err := json.Unmarshal([]byte(proposal), &e); err != nil {
			return Item{}, fmt.Errorf("memorai: parse review item %d proposal: %w", it.ID, err)
		}
		it.Edge = &e
	default:
		if err := json.Unmarshal([]byte(proposal), &it.Record); err != nil {
			return Item{}, fmt.Errorf("memorai: parse review item %d proposal: %w", it.ID, err)
		}
	}
	return it, nil
}

// scanItem scans one review_items row into an Item, decoding the
// proposal column back into a facts.Fact (fact items), an
// edges.Edge (edge items) or a records.Record (record items).
func scanItem(s rowScanner) (Item, error) {
	var it Item
	var proposal string
	if err := s.Scan(&it.ID, &it.Kind, &it.FactKey, &proposal, &it.BaseValue, &it.Proposer,
		&it.CreatedAt, &it.State, &it.DecidedBy, &it.DecidedAt, &it.Checked,
		&it.Target, &it.Scope, &it.BaseRow, &it.Batch,
		&it.Bucket, &it.ResultTbl, &it.ResultRow); err != nil {
		return Item{}, err
	}
	return decodeProposal(it, proposal)
}

// scanItemUndone scans the decided-item variant: itemColumns plus
// the undos-table EXISTS as a 19th column, which sets the derived
// Undone field the lines render as the (undone) mark.
func scanItemUndone(s rowScanner) (Item, error) {
	var it Item
	var proposal string
	var undone bool
	if err := s.Scan(&it.ID, &it.Kind, &it.FactKey, &proposal, &it.BaseValue, &it.Proposer,
		&it.CreatedAt, &it.State, &it.DecidedBy, &it.DecidedAt, &it.Checked,
		&it.Target, &it.Scope, &it.BaseRow, &it.Batch,
		&it.Bucket, &it.ResultTbl, &it.ResultRow, &undone); err != nil {
		return Item{}, err
	}
	it.Undone = undone
	return decodeProposal(it, proposal)
}

// itemJSON is the JSON shape of a review_items row in audit
// Before/After fields.
type itemJSON struct {
	ID        int64          `json:"id"`
	Kind      string         `json:"kind"`
	FactKey   string         `json:"fact_key"`
	Proposal  facts.Fact     `json:"proposal"`
	Record    records.Record `json:"record"`
	Edge      *edges.Edge    `json:"edge,omitempty"`
	BaseValue string         `json:"base_value"`
	Target    string         `json:"target"`
	Scope     string         `json:"scope"`
	BaseRow   int64          `json:"base_row"`
	Batch     int            `json:"batch"`
	Bucket    string         `json:"bucket"`
	ResultTbl string         `json:"result_tbl"`
	ResultRow int64          `json:"result_row"`
	Proposer  string         `json:"proposer"`
	CreatedAt string         `json:"created_at"`
	State     string         `json:"state"`
	DecidedBy string         `json:"decided_by,omitempty"`
	DecidedAt string         `json:"decided_at,omitempty"`
	Checked   string         `json:"checked,omitempty"`
}

// jsonOf renders it as the JSON kept in audit Before/After fields.
func jsonOf(it Item) string {
	b, _ := json.Marshal(itemJSON{
		ID: it.ID, Kind: it.Kind, FactKey: it.FactKey, Proposal: it.Proposal,
		Record: it.Record, Edge: it.Edge, BaseValue: it.BaseValue,
		Target: it.Target, Scope: it.Scope, BaseRow: it.BaseRow, Batch: it.Batch,
		Bucket: it.Bucket, ResultTbl: it.ResultTbl, ResultRow: it.ResultRow,
		Proposer: it.Proposer, CreatedAt: it.CreatedAt, State: it.State,
		DecidedBy: it.DecidedBy, DecidedAt: it.DecidedAt, Checked: it.Checked,
	})
	return string(b)
}

// batchHold reports whether batch is flagged — at least
// pass2_min_decided items decided and the reject rate above
// pass2_max_reject_rate — and not cleared by memorai mine clear
// (phase 3, task 5, design §7), and returns the reject rate in whole
// percents for the refusal message. The per-item mirror of
// mining.BatchQuality's flag, which owns the batch-wide view: the
// formula must agree with it. Batch 0 is not a batch and never
// holds.
func batchHold(d *db.DB, cfg store.Config, batch int) (hold bool, rejectPct int, err error) {
	minDecided, maxReject := cfg.Pass2Quality()
	var approved, rejected int
	if err := d.SQL().QueryRow(
		`SELECT COALESCE(SUM(CASE WHEN state='approved' THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN state='rejected' THEN 1 ELSE 0 END), 0)
		 FROM review_items WHERE batch=?`, batch).Scan(&approved, &rejected); err != nil {
		return false, 0, fmt.Errorf("memorai: read batch %d decisions: %w", batch, err)
	}
	decided := approved + rejected
	if decided < minDecided || float64(rejected)/float64(decided) <= maxReject {
		return false, 0, nil
	}
	v, err := readingSetting(d, "pass2_cleared_"+strconv.Itoa(batch))
	if err != nil {
		return false, 0, err
	}
	return v == "", (rejected*100 + decided/2) / decided, nil
}

// Propose queues f for a human decision as an open review item of
// kind "fact". It runs the same secret and evidence checks as
// facts.Set (facts.Validate), freezes the fact's current value as
// the item's base value (empty for a new fact) — approving is
// refused when the fact has moved on since, so the human approves
// the value they were shown — and refuses when an open item already
// exists for the key: a human's pending decision must not be swapped
// under them. The open-item check and the insert run inside one
// write transaction, so two concurrent proposals serialize on the
// write lock.
func Propose(d *db.DB, cfg store.Config, proposer string, f facts.Fact, now time.Time) (Item, error) {
	if err := facts.Validate(f); err != nil {
		return Item{}, err
	}
	// The proposer is stored on the item (and in the audit): it goes
	// through the same secret gate as every stored string, before the
	// transaction writes.
	if secrets.Contains(proposer) {
		return Item{}, errors.New("memorai: proposer matches a secret pattern; not stored")
	}
	nowStr := now.UTC().Format(time.RFC3339)
	proposal, err := json.Marshal(f)
	if err != nil {
		return Item{}, fmt.Errorf("memorai: encode proposal for %s: %w", f.Key, err)
	}
	var it Item
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		cur, err := facts.CurrentRow(tx, f.Key)
		if err != nil {
			return nil, err
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM review_items WHERE target='fact' AND fact_key=? AND scope='global' AND state='open'`,
			f.Key).Scan(&n); err != nil {
			return nil, fmt.Errorf("memorai: read open proposals for %s: %w", f.Key, err)
		}
		if n > 0 {
			return nil, fmt.Errorf("memorai: a proposal for %s is already pending; ask the user to approve or reject it first", f.Key)
		}
		// The bucket, classified once at proposal time from the item
		// as proposed (phase 4, task 1): a classification that cannot
		// be read fails the proposal, it does not store a guess.
		b, err := BucketOf(tx, cfg, Item{
			Kind: "fact", FactKey: f.Key, Proposal: f,
			BaseValue: cur.Value, Proposer: proposer, CreatedAt: nowStr, State: "open",
			Target: "fact", Scope: "global",
		})
		if err != nil {
			return nil, err
		}
		res, err := tx.Exec(
			`INSERT INTO review_items(kind, fact_key, proposal, base_value, proposer, created_at, state, target, scope, base_row, bucket) `+
				`VALUES ('fact', ?, ?, ?, ?, ?, 'open', 'fact', 'global', 0, ?)`,
			f.Key, string(proposal), cur.Value, proposer, nowStr, b.Key())
		if err != nil {
			return nil, err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		it = Item{
			ID: id, Kind: "fact", FactKey: f.Key, Proposal: f,
			BaseValue: cur.Value, Proposer: proposer, CreatedAt: nowStr, State: "open",
			Target: "fact", Scope: "global", Bucket: b.Key(),
		}
		events := []db.Event{{
			Actor: proposer, Op: "propose", Table: "review_items",
			RecordID: strconv.FormatInt(id, 10), After: jsonOf(it),
		}}
		if aev, err := applyAlone(tx, cfg, &it, now); err != nil {
			return nil, err
		} else if len(aev) > 0 {
			events = append(events, aev...)
		}
		return events, nil
	})
	if err != nil {
		return Item{}, err
	}
	return it, nil
}

// ProposeRecordTx queues r for a decision as an open review item of
// the record's kind on the given write transaction (phase 2, task
// 3): the mining backfill calls it so the review item, its audit
// events and its mined row commit in one transaction. The checks are
// ProposeRecord's — the record is validated, the proposer
// secret-gated, the current record's row frozen as the base, and an
// open item for the same (kind, key, scope) is refused — and it
// returns the item with the events the caller writes with it; it
// commits nothing on its own.
func ProposeRecordTx(tx *sql.Tx, cfg store.Config, proposer string, r records.Record, now time.Time) (Item, []db.Event, error) {
	if err := records.Validate(r); err != nil {
		return Item{}, nil, err
	}
	// The proposer is stored on the item (and in the audit): it goes
	// through the same secret gate as every stored string, before the
	// transaction writes.
	if secrets.Contains(proposer) {
		return Item{}, nil, errors.New("memorai: proposer matches a secret pattern; not stored")
	}
	scope := r.Scope
	if scope == "" {
		scope = "global"
	}
	r.Scope = scope
	nowStr := now.UTC().Format(time.RFC3339)
	proposal, err := json.Marshal(r)
	if err != nil {
		return Item{}, nil, fmt.Errorf("memorai: encode proposal for %s %s: %w", r.Kind, r.Key, err)
	}
	cur, err := records.CurrentRow(tx, r.Kind, r.Key, scope)
	if err != nil {
		return Item{}, nil, err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM review_items WHERE target=? AND fact_key=? AND scope=? AND state='open'`,
		r.Kind, r.Key, scope).Scan(&n); err != nil {
		return Item{}, nil, fmt.Errorf("memorai: read open proposals for %s %s: %w", r.Kind, r.Key, err)
	}
	if n > 0 {
		return Item{}, nil, fmt.Errorf("memorai: a proposal for %s %s is already pending; ask the user to approve or reject it first", r.Kind, r.Key)
	}
	// The bucket, classified once at proposal time from the item as
	// proposed (phase 4, task 1): a classification that cannot be
	// read fails the proposal, it does not store a guess.
	b, err := BucketOf(tx, cfg, Item{
		Kind: r.Kind, FactKey: r.Key, Record: r,
		Proposer: proposer, CreatedAt: nowStr, State: "open",
		Target: r.Kind, Scope: scope, BaseRow: cur.Row,
	})
	if err != nil {
		return Item{}, nil, err
	}
	res, err := tx.Exec(
		`INSERT INTO review_items(kind, fact_key, proposal, proposer, created_at, state, target, scope, base_row, bucket) `+
			`VALUES (?, ?, ?, ?, ?, 'open', ?, ?, ?, ?)`,
		r.Kind, r.Key, string(proposal), proposer, nowStr, r.Kind, scope, cur.Row, b.Key())
	if err != nil {
		return Item{}, nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Item{}, nil, err
	}
	it := Item{
		ID: id, Kind: r.Kind, FactKey: r.Key, Record: r,
		Proposer: proposer, CreatedAt: nowStr, State: "open",
		Target: r.Kind, Scope: scope, BaseRow: cur.Row, Bucket: b.Key(),
	}
	events := []db.Event{{
		Actor: proposer, Op: "propose", Table: "review_items",
		RecordID: strconv.FormatInt(id, 10), After: jsonOf(it),
	}}
	if aev, err := applyAlone(tx, cfg, &it, now); err != nil {
		return Item{}, nil, err
	} else if len(aev) > 0 {
		events = append(events, aev...)
	}
	return it, events, nil
}

// ProposeRecord queues r for a human decision as an open review item
// of the record's kind (its target). It runs the same secret and
// evidence checks as records.Add (records.Validate), freezes the row
// of the current record of (kind, key, scope) as the item's base row
// (0 for a new record) — approving is refused when the record has
// moved on since, so the human approves the record they were shown —
// and refuses when an open item already exists for the same target
// and key: a human's pending decision must not be swapped under them.
// The open-item check and the insert run inside one write
// transaction, so two concurrent proposals serialize on the write
// lock.
func ProposeRecord(d *db.DB, cfg store.Config, proposer string, r records.Record, now time.Time) (Item, error) {
	var it Item
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var ev []db.Event
		var err error
		it, ev, err = ProposeRecordTx(tx, cfg, proposer, r, now)
		return ev, err
	})
	if err != nil {
		return Item{}, err
	}
	return it, nil
}

// ProposeEdgeTx queues e for a decision as an open review item with
// target "edge" on the given write transaction: e.Evidence is
// already built at proposal time (the up end's row first, then the
// down end's row — memorAI's own quotes the approval re-checks
// against the files when it decides), the item's fact key is the
// edge's seven-part key, its scope is global, and its base row is
// the row of the current verified edge of that key (0 for none) —
// the approval is refused when the base has moved on since, so the
// human approves the base they were shown. The checks are the
// edge's: one of the fixed relations, a source class the design
// knows, and a file end at both ends — a whole-repo end takes the
// user's statement as its evidence (template edges only, stated by
// the user only), and a proposal has no statement to freeze. An open
// item for the same key is refused: a human's pending decision must
// not be swapped under them. It returns the item with the events the
// caller writes with it; it commits nothing on its own.
func ProposeEdgeTx(tx *sql.Tx, cfg store.Config, proposer string, e edges.Edge, now time.Time) (Item, []db.Event, error) {
	// The source class is what the proposer's kind earns on approval
	// (Approve derives the same one), not a caller's input: the
	// deterministic parser's edges are observed in a file (S2),
	// every other proposer's are S3.
	e.SourceClass = "S3"
	if proposer == ParserProposer {
		e.SourceClass = "S2"
	}
	if err := edges.Validate(e); err != nil {
		return Item{}, nil, err
	}
	if e.Up.Path == "" || e.Down.Path == "" {
		whole := e.Up
		if whole.Path != "" {
			whole = e.Down
		}
		return Item{}, nil, fmt.Errorf("memorai: %s is a whole-repo end: a proposed edge needs a file end (a whole-repo end takes the user's statement as evidence)", whole.Repo)
	}
	// The proposer is stored on the item (and in the audit): it goes
	// through the same secret gate as every stored string, before the
	// transaction writes.
	if secrets.Contains(proposer) {
		return Item{}, nil, errors.New("memorai: proposer matches a secret pattern; not stored")
	}
	key := e.Key()
	nowStr := now.UTC().Format(time.RFC3339)
	proposal, err := json.Marshal(e)
	if err != nil {
		return Item{}, nil, fmt.Errorf("memorai: encode edge proposal: %w", err)
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM review_items WHERE target='edge' AND fact_key=? AND scope='global' AND state='open'`,
		key).Scan(&n); err != nil {
		return Item{}, nil, fmt.Errorf("memorai: read open proposals for edge %s: %w", key, err)
	}
	if n > 0 {
		return Item{}, nil, fmt.Errorf("memorai: a proposal for edge %s is already pending; ask the user to approve or reject it first", key)
	}
	// The base row is read inside the transaction, so same-key
	// writes serialize on the write lock the way the fact and record
	// bases do.
	var baseRow int64
	err = tx.QueryRow(`SELECT row FROM edges WHERE status='verified' AND `+edgeKeyWhere,
		e.Up.Repo, e.Up.Path, e.Up.Setting, e.Down.Repo, e.Down.Path, e.Down.Setting, e.Relation).Scan(&baseRow)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Item{}, nil, err
	}
	stored := e
	// The bucket, classified once at proposal time from the item as
	// proposed (phase 4, task 1): a classification that cannot be
	// read fails the proposal, it does not store a guess.
	b, err := BucketOf(tx, cfg, Item{
		Kind: "edge", FactKey: key,
		Proposer: proposer, CreatedAt: nowStr, State: "open",
		Target: "edge", Scope: "global", BaseRow: baseRow, Edge: &stored,
	})
	if err != nil {
		return Item{}, nil, err
	}
	res, err := tx.Exec(
		`INSERT INTO review_items(kind, fact_key, proposal, proposer, created_at, state, target, scope, base_row, bucket) `+
			`VALUES ('edge', ?, ?, ?, ?, 'open', 'edge', 'global', ?, ?)`,
		key, string(proposal), proposer, nowStr, baseRow, b.Key())
	if err != nil {
		return Item{}, nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Item{}, nil, err
	}
	it := Item{
		ID: id, Kind: "edge", FactKey: key,
		Proposer: proposer, CreatedAt: nowStr, State: "open",
		Target: "edge", Scope: "global", BaseRow: baseRow, Edge: &stored, Bucket: b.Key(),
	}
	events := []db.Event{{
		Actor: proposer, Op: "propose", Table: "review_items",
		RecordID: strconv.FormatInt(id, 10), After: jsonOf(it),
	}}
	if aev, err := applyAlone(tx, cfg, &it, now); err != nil {
		return Item{}, nil, err
	} else if len(aev) > 0 {
		events = append(events, aev...)
	}
	return it, events, nil
}

// ProposeEdge queues an agent-proposed edge e (the agent path: the
// stored proposal is source class S3; the parser proposes its
// candidates through ProposeEdgeTx as S2). It runs the same checks
// as edges.Add before the write — the fixed relations, the source
// class, a file end at both ends — cleans the note (memorAI quotes,
// agents don't: an agent's note is cleaned before it is stored), and
// builds the proposal-time evidence for both ends — EndEvidence for
// the file ends, which fills a Line from a Setting that occurs on
// exactly one line — then runs ProposeEdgeTx in one Write. A refusal
// commits nothing. The returned item carries the filled ends and its
// evidence.
func ProposeEdge(d *db.DB, rs map[string]repos.Repo, cfg store.Config, proposer string, e edges.Edge, now time.Time) (Item, error) {
	e.SourceClass = "S3"
	if proposer == ParserProposer {
		e.SourceClass = "S2"
	}
	if err := edges.Validate(e); err != nil {
		return Item{}, err
	}
	if e.Up.Path == "" || e.Down.Path == "" {
		whole := e.Up
		if whole.Path != "" {
			whole = e.Down
		}
		return Item{}, fmt.Errorf("memorai: %s is a whole-repo end: a proposed edge needs a file end (a whole-repo end takes the user's statement as evidence)", whole.Repo)
	}
	e.Note, _ = secrets.Clean(e.Note)
	up, down := e.Up, e.Down
	var evidence []facts.Evidence
	ev, filled, err := edges.EndEvidence(rs, up, now)
	if err != nil {
		return Item{}, err
	}
	up = filled
	evidence = append(evidence, ev)
	ev, filled, err = edges.EndEvidence(rs, down, now)
	if err != nil {
		return Item{}, err
	}
	down = filled
	evidence = append(evidence, ev)
	e.Up, e.Down, e.Evidence = up, down, evidence

	var it Item
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var evts []db.Event
		var werr error
		it, evts, werr = ProposeEdgeTx(tx, cfg, proposer, e, now)
		return evts, werr
	})
	if err != nil {
		return Item{}, err
	}
	return it, nil
}

// SuggestReport counts what one parser run did with its candidates:
// Proposed the items queued now, AlreadyOpen the keys with an item
// already waiting (a pending decision is not swapped under the user),
// PreviouslyRejected the keys the user already refused (a rejected
// proposal is not proposed again — design §4), AlreadyVerified the
// keys that already hold a verified edge.
type SuggestReport struct {
	Proposed, AlreadyOpen, PreviouslyRejected, AlreadyVerified int
}

// ProposeEdges is the parser's write side (phase 5, task 3): every
// candidate that is not open, rejected or verified is queued as an
// edge item — its evidence built now, from both ends, the way
// ProposeEdge builds it — and the run's items with their audit
// events commit in one db.Write: all-or-nothing, so a run that fails
// midway proposes nothing. A key that is already decided stays
// decided: the same run never proposes a key it proposed a moment
// ago, and the proposer's own items are the ones it cannot approve
// (the proposer rule in Approve).
func ProposeEdges(d *db.DB, rs map[string]repos.Repo, cfg store.Config, proposer string, cands []edges.Edge, now time.Time) (SuggestReport, error) {
	if secrets.Contains(proposer) {
		return SuggestReport{}, errors.New("memorai: proposer matches a secret pattern; not stored")
	}
	var rep SuggestReport
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var events []db.Event
		for _, c := range cands {
			key := c.Key()
			var n int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM review_items WHERE target='edge' AND fact_key=? AND scope='global' AND state='open'`,
				key).Scan(&n); err != nil {
				return nil, fmt.Errorf("memorai: read open proposals for edge %s: %w", key, err)
			}
			if n > 0 {
				rep.AlreadyOpen++
				continue
			}
			var baseRow int64
			err := tx.QueryRow(`SELECT row FROM edges WHERE status='verified' AND `+edgeKeyWhere,
				c.Up.Repo, c.Up.Path, c.Up.Setting, c.Down.Repo, c.Down.Path, c.Down.Setting, c.Relation).
				Scan(&baseRow)
			if err == nil {
				rep.AlreadyVerified++
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if err := tx.QueryRow(`SELECT COUNT(*) FROM review_items WHERE target='edge' AND fact_key=? AND scope='global' AND state='rejected'`,
				key).Scan(&n); err != nil {
				return nil, fmt.Errorf("memorai: read rejected proposals for edge %s: %w", key, err)
			}
			if n > 0 {
				rep.PreviouslyRejected++
				continue
			}
			// The candidate's evidence, built now: memorAI's own
			// quotes of both ends, up first — the approval
			// re-checks them against the files when it decides.
			c.Note, _ = secrets.Clean(c.Note)
			ev, filled, err := edges.EndEvidence(rs, c.Up, now)
			if err != nil {
				return nil, err
			}
			c.Up = filled
			ev2, filled, err := edges.EndEvidence(rs, c.Down, now)
			if err != nil {
				return nil, err
			}
			c.Down = filled
			c.Evidence = []facts.Evidence{ev, ev2}
			if _, evs, err := ProposeEdgeTx(tx, cfg, proposer, c, now); err != nil {
				return nil, err
			} else {
				rep.Proposed++
				events = append(events, evs...)
			}
		}
		return events, nil
	})
	if err != nil {
		return SuggestReport{}, err
	}
	return rep, nil
}

// edgeKeyWhere is the seven-part key as a WHERE clause: the current
// verified edge of the key is what an edge proposal freezes as its
// base and the approval looks for when it re-checks it.
const edgeKeyWhere = `up_repo=? AND up_path=? AND up_setting=? AND down_repo=? AND down_path=? AND down_setting=? AND relation=?`

// BucketOf classifies it into the bucket the ledger counts it under
// (migration 12, phase 4, task 1, spec §3): the seven fields,
// computed once at proposal time, from the item as proposed. Every
// Propose* calls it inside its write transaction, before the insert:
// a classification that cannot be read (a repos table the query
// fails on) fails the proposal, it never stores a guess.
//
//	op:          retract for a retracted record proposal, change
//	             when a base exists (a current fact value, a
//	             current record or edge row), add otherwise;
//	kind:        fact:<kind>, the record's kind, edge:<relation>;
//	source:      the proposal's source class;
//	scope:       global or repo;
//	repo_class:  the scope repo's role (an edge: the ends' roles,
//	             up>down), "-" for global, unknown when the
//	             registry has no role for a repo;
//	sensitivity: protected (an evidence target that is credential
//	             material, live config or ci, or that cannot be
//	             resolved — fail closed), machine (a fact of a
//	             machine kind), else normal;
//	proposer:    the proposer's class, never its name.
func BucketOf(tx *sql.Tx, cfg store.Config, it Item) (ledger.Bucket, error) {
	b := ledger.Bucket{
		Op:       bucketOp(it),
		Kind:     bucketKind(it),
		Source:   bucketSource(it),
		Scope:    bucketScope(it),
		Proposer: ledger.ProposerClass(it.Proposer),
	}
	rc, err := bucketRepoClass(tx, it)
	if err != nil {
		return ledger.Bucket{}, err
	}
	b.RepoClass = rc
	b.Sensitivity = bucketSensitivity(tx, cfg, it)
	return b, nil
}

// bucketOp is the op field: what the proposal does to the base.
func bucketOp(it Item) string {
	switch it.Target {
	case "fact":
		// The base is the fact's current value, frozen as
		// BaseValue at proposal time ("" when there is none).
		if it.BaseValue != "" {
			return "change"
		}
		return "add"
	case "edge":
		if it.BaseRow != 0 {
			return "change"
		}
		return "add"
	default: // a record kind: note, decision, lesson, rule
		if it.Record.Status == "retracted" {
			return "retract"
		}
		if it.BaseRow != 0 {
			return "change"
		}
		return "add"
	}
}

// bucketKind is the kind field (spec §3): fact:<kind>, the record's
// kind, or edge:<relation>.
func bucketKind(it Item) string {
	switch it.Target {
	case "fact":
		return "fact:" + it.Proposal.Kind
	case "edge":
		rel := "unknown"
		if it.Edge != nil {
			rel = it.Edge.Relation
		}
		return "edge:" + rel
	default:
		return it.Target
	}
}

// bucketSource is the source field: the proposal's source class.
func bucketSource(it Item) string {
	switch it.Target {
	case "fact":
		return it.Proposal.SourceClass
	case "edge":
		if it.Edge != nil {
			return it.Edge.SourceClass
		}
		return ""
	default:
		return it.Record.SourceClass
	}
}

// bucketScope is the scope field: global or repo.
func bucketScope(it Item) string {
	if it.Scope == "" || it.Scope == "global" {
		return "global"
	}
	return "repo"
}

// repoRole is the role of repoID from the repos table (through tx,
// so a repo saved earlier in the same transaction is visible), or
// "unknown" when the registry has no repo under that id.
func repoRole(tx *sql.Tx, repoID string) (string, error) {
	var role string
	err := tx.QueryRow(`SELECT role FROM repos WHERE id=?`, repoID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "unknown", nil
	}
	if err != nil {
		return "", err
	}
	return role, nil
}

// bucketRepoClass is the repo_class field: the scope repo's role,
// the ends' roles up>down for an edge, "-" for global, unknown when
// the registry has no repo under the identity (a scope repo the
// registry does not know cannot be classed, so the decision stays
// with a human later). The lookup is by the full stored identity —
// the 40-hex root commit, with the -<name> suffix for a named
// checkout (repos.Identity): a named checkout is its own repo with
// its own role, and stripping the suffix would let it share the
// plain checkout's bucket (phase 4, review round 1, C1).
func bucketRepoClass(tx *sql.Tx, it Item) (string, error) {
	if it.Target == "edge" {
		if it.Edge == nil {
			return "unknown", nil
		}
		up, err := repoRole(tx, it.Edge.Up.Repo)
		if err != nil {
			return "", err
		}
		down, err := repoRole(tx, it.Edge.Down.Repo)
		if err != nil {
			return "", err
		}
		return up + ">" + down, nil
	}
	if it.Scope == "" || it.Scope == "global" {
		return "-", nil
	}
	return repoRole(tx, it.Scope[len("repo:"):])
}

// bucketSensitivity is the sensitivity field: protected, machine or
// normal, in that order of precedence.
func bucketSensitivity(tx *sql.Tx, cfg store.Config, it Item) string {
	var evidence []facts.Evidence
	switch it.Target {
	case "fact":
		evidence = it.Proposal.Evidence
	case "edge":
		if it.Edge != nil {
			evidence = it.Edge.Evidence
		}
	default:
		evidence = it.Record.Evidence
	}
	home, homeErr := os.UserHomeDir()
	for _, ev := range evidence {
		switch ev.Kind {
		case "repo_file", "repo_commit":
			// A repo-located target: credential material, live
			// config or ci is protected — and so is a target in a
			// repo the registry has no path for: what cannot be
			// verified is protected (fail closed).
			var path string
			if err := tx.QueryRow(`SELECT path FROM repos WHERE id=?`, ev.RepoID).Scan(&path); err != nil || path == "" {
				return "protected"
			}
			if ledger.IsCredentialTarget(path, ev.RelPath) {
				return "protected"
			}
			if c := ledger.ClassifyTarget(path, ev.RelPath, cfg.LiveConfigDirs); c == "live_config" || c == "ci" {
				return "protected"
			}
		case "home_file":
			// A home target, resolved against the user's home
			// through symlinks: the given path or the resolved one
			// (relative to the resolved home) naming credential
			// material, or the resolved path lying in a live-config
			// folder, is protected; anything that cannot be
			// resolved is too (fail closed).
			if homeErr != nil || home == "" {
				return "protected"
			}
			abs := ev.RelPath
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(home, abs)
			}
			resolved, err := filepath.EvalSymlinks(abs)
			if err != nil {
				return "protected"
			}
			homeResolved, err := filepath.EvalSymlinks(home)
			if err != nil {
				return "protected"
			}
			rel, err := filepath.Rel(homeResolved, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
				return "protected"
			}
			if ledger.IsCredentialPath(filepath.ToSlash(ev.RelPath)) || ledger.IsCredentialPath(rel) {
				return "protected"
			}
			for _, dir := range cfg.LiveConfigDirs {
				live := dir
				if !filepath.IsAbs(live) {
					live = filepath.Join(home, live)
				}
				liveResolved, err := filepath.EvalSymlinks(live)
				if err != nil {
					return "protected"
				}
				if resolved == liveResolved || strings.HasPrefix(resolved, liveResolved+string(filepath.Separator)) {
					return "protected"
				}
			}
		}
	}
	if it.Target == "fact" {
		for _, k := range cfg.MachineKinds {
			if k == it.Proposal.Kind {
				return "machine"
			}
		}
	}
	return "normal"
}

// unattendedKey is the settings key holding the unattended mode's
// end time (migration 3).
const unattendedKey = "unattended_until"

// The machine proposers: the items they propose are candidates the
// configured reviewer agent decides immediately (MayDecide), without
// the age fallback or unattended mode. memorai-mining mines marked
// user sentences (phase 2, task 3); memorai-model proposes the
// session summaries and items the local model mined, with the
// quotes memorAI took from the cited session lines — the reviewer
// checks them (phase 3, task 4); memorai-probe surfaces verified
// findings (phase 2, task 6); memorai-parser proposes the image
// edges it reads from Dockerfiles and compose files (phase 5,
// tasks 2–3), with the quotes memorAI took from both ends;
// memorai-undo queues the lesson an undone approval leaves (phase 4,
// task 4) — the undo is the user's act, its lesson is the machine's.
const (
	MinerProposer  = "memorai-mining"
	ModelProposer  = "memorai-model"
	ProbeProposer  = "memorai-probe"
	ParserProposer = "memorai-parser"
	UndoProposer   = "memorai-undo"
)

// IsMachineProposer reports whether p is a machine proposer: the
// mining backfill, the model mining, the probe, the image parser or
// the undo.
func IsMachineProposer(p string) bool {
	return p == MinerProposer || p == ModelProposer || p == ProbeProposer || p == ParserProposer || p == UndoProposer
}

// readingSetting returns the settings table's value for key, or ""
// when the key is absent (the read handle: settings are written only
// through SetUnattended and ClearUnattended, both audited).
func readingSetting(d *db.DB, key string) (string, error) {
	var value string
	err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("memorai: read setting %s: %w", key, err)
	}
	return value, nil
}

// SetUnattended switches unattended mode on until (design §6): from
// now until that time, the configured reviewer agent may decide
// review items while the user is away. It stores until as UTC RFC3339
// under the settings key unattended_until through one db.Write, with
// an audit event — actor user, op unattended, the old value in
// before and the new one in after. until must be after now. Setting
// the value the key already holds is a no-op (no write, no event).
func SetUnattended(d *db.DB, until, now time.Time) error {
	if !until.After(now) {
		return errors.New("memorai: unattended needs a time in the future")
	}
	value := until.UTC().Format(time.RFC3339)
	old, err := readingSetting(d, unattendedKey)
	if err != nil {
		return err
	}
	if old == value {
		return nil
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(
			`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			unattendedKey, value); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "user", Op: "unattended", Table: "settings",
			RecordID: unattendedKey, Before: old, After: value,
		}}, nil
	})
}

// ClearUnattended switches unattended mode off (design §6): it
// deletes the settings key through one db.Write, with an audit event
// — actor user, op unattended_clear, the old value in before — and is
// a no-op, no write and no event, when the key is absent.
func ClearUnattended(d *db.DB, now time.Time) error {
	old, err := readingSetting(d, unattendedKey)
	if err != nil {
		return err
	}
	if old == "" {
		return nil
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		res, err := tx.Exec(`DELETE FROM settings WHERE key=?`, unattendedKey)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			// Cleared concurrently: no change, no event.
			return nil, nil
		}
		return []db.Event{{
			Actor: "user", Op: "unattended_clear", Table: "settings",
			RecordID: unattendedKey, Before: old,
		}}, nil
	})
}

// Unattended reports unattended mode at now: the stored end time and
// whether the mode is on — now before the end time. Absent, off.
func Unattended(d *db.DB, now time.Time) (until time.Time, on bool, err error) {
	value, err := readingSetting(d, unattendedKey)
	if err != nil {
		return time.Time{}, false, err
	}
	if value == "" {
		return time.Time{}, false, nil
	}
	until, err = time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("memorai: parse the unattended end time: %w", err)
	}
	return until, now.Before(until), nil
}

// UserOnly reports whether only the user may decide it (phase rf,
// task 1, finding 1): a rule stated by the user over MCP — a record
// proposal of kind rule whose proposed record carries the S1 source
// class of the user's statement and at least one evidence entry
// flagged as the agent's account: the MCP write path marks it, the
// agent wrote down the user's words. A mined rule is not user-only:
// its S1 evidence is the quote memorAI took from the user's own
// history (no agent's-account flag), and the machine-proposer route
// decides it at once, as before. A rule is a standing instruction to
// every later session, and its attribution is the user's, so a
// stated one waits for the user's own confirmation at the CLI: the
// reviewer agent, the trial and auto routes, the unattended mode and
// the age fallback never decide it.
func UserOnly(it Item) bool {
	if it.Kind != "rule" || it.Record.SourceClass != "S1" {
		return false
	}
	for _, ev := range it.Record.Evidence {
		if ev.AgentsAccount {
			return true
		}
	}
	return false
}

// userOnlyRefusal is the refusal for a UserOnly item: it says the
// rule waits for the user's own confirmation and names the CLI route
// — without mentioning the reviewer agent, which has no route here.
func userOnlyRefusal(id int64) error {
	return fmt.Errorf("memorai: this rule waits for the user's own confirmation; the user decides it with memorai approve rule-%d or memorai reject rule-%d", id, id)
}

// waitsForUser is the refusal an MCP client receives for an item that
// is not yet its to decide (design §6): with reviewer_agent
// configured, the reviewer agent may take it over after
// review_fallback_minutes or while the user is away; without it, the
// item waits for the user, full stop.
func waitsForUser(cfg store.Config) error {
	if cfg.ReviewerAgent == "" {
		return errors.New("memorai: this item waits for the user")
	}
	if cfg.ReviewFallbackMinutes == 0 {
		// The age fallback is off: the only waiting route is the
		// unattended mode, so no age is named.
		return errors.New("memorai: this item waits for the user; the reviewer agent may decide it while the user is away")
	}
	unit := "minutes"
	if cfg.ReviewFallbackMinutes == 1 {
		unit = "minute"
	}
	return fmt.Errorf("memorai: this item waits for the user; the reviewer agent may decide it after %d %s or while the user is away",
		cfg.ReviewFallbackMinutes, unit)
}

// MayDecide is the MCP decision rule (design §6): the user decides
// every item at any time through the CLI; an MCP client may decide
// only when it is the configured reviewer agent and the user is away
// — unattended mode on at now, or the item open at least
// review_fallback_minutes (0 disables the age fallback). An item
// proposed by a machine proposer (IsMachineProposer) is decided at
// once: the user's own words, reviewed at the moment they arrive
// (phase 2, task 3) — except one hold above the proposer rule
// (phase 3, task 5, design §7): an item of a flagged, not-cleared
// mine batch waits for the user, whatever the proposer is, until the
// user reviews the batch and clears the flag (memorai mine clear).
// A bucket that has earned trial or auto (phase 4, task 3, spec §4)
// lets the reviewer agent decide a new proposal in it at once, the
// way it decides the mined ones — the items without a bucket
// (pre-migration) excepted, which keep today's rules too. The
// reviewer agent's own item waits for the user on every permission
// path (phase 4, review round 1, C6): a rejection would reset the
// bucket, and an approval skips the proposer rule the user still has
// — the own-proposal hold comes before the trial, unattended and age
// routes. The scope of the item no longer matters for deciding; the
// proposer rule stays in Approve, so the reviewer agent's own
// proposals always wait for the user. A rule stated by the user over
// MCP (UserOnly) waits for the user's own confirmation above every
// route (phase rf, task 1, finding 1): the user-only hold comes
// before the reviewer identity, the trial shortcut, the
// machine-proposer route, the unattended mode and the age fallback,
// so the reviewer agent never decides it — a mined rule is not
// user-only (its quote is the user's own history), and the
// machine-proposer route decides it at once, as before. The CLI
// never calls this: the user is never refused.
func MayDecide(d *db.DB, cfg store.Config, it Item, decider string, now time.Time) error {
	// A rule stated by the user is the user's to decide alone:
	// refused with the user-only error before any permission route
	// (phase rf, task 1, finding 1).
	if UserOnly(it) {
		return userOnlyRefusal(it.ID)
	}
	if cfg.ReviewerAgent == "" || decider != cfg.ReviewerAgent {
		return waitsForUser(cfg)
	}
	// The reviewer's own item waits for the user, whatever the
	// permission path below would give it (C6).
	if it.Proposer == decider {
		return waitsForUser(cfg)
	}
	// The flagged-batch hold comes before the machine-proposer
	// shortcut: a memorai-model item of a flagged, not-cleared batch
	// waits for the user, whatever the proposer rule would give it.
	// Batch 0 (phase-2 items and runs that sent nothing) never
	// holds.
	if it.Batch > 0 {
		hold, rejectPct, err := batchHold(d, cfg, it.Batch)
		if err != nil {
			return err
		}
		if hold {
			return fmt.Errorf("memorai: this item waits for the user: batch %d flagged (%d%% rejected); review it, then memorai mine clear %d",
				it.Batch, rejectPct, it.Batch)
		}
	}
	// The trial shortcut (phase 4, task 3, spec §4): a bucket that
	// has earned trial or auto lets the reviewer agent decide a new
	// proposal in it at once, the way it decides the mined ones.
	// The reviewer's own proposal is excepted — a rejection would
	// reset the bucket, so it keeps today's rules — and so is an
	// item without a bucket (pre-migration).
	if it.Proposer != decider && it.Bucket != "" {
		st, err := BucketState(d.SQL(), cfg, it.Bucket, now)
		if err != nil {
			return err
		}
		if st.Level == "trial" || st.Level == "auto" {
			return nil
		}
	}
	if IsMachineProposer(it.Proposer) {
		return nil
	}
	_, on, err := Unattended(d, now)
	if err != nil {
		return err
	}
	if on {
		return nil
	}
	if cfg.ReviewFallbackMinutes > 0 {
		created, err := time.Parse(time.RFC3339, it.CreatedAt)
		if err != nil {
			return fmt.Errorf("memorai: parse created_at of review item %d: %w", it.ID, err)
		}
		if now.Sub(created) >= time.Duration(cfg.ReviewFallbackMinutes)*time.Minute {
			return nil
		}
	}
	return waitsForUser(cfg)
}

// targets are the review item targets: fact, edge, or the record
// kind a record item proposes (note, decision, lesson, rule). A
// target is the prefix of the item's id.
var targets = map[string]bool{
	"fact": true, "edge": true, "note": true,
	"decision": true, "lesson": true, "rule": true,
}

// ParseID parses the id form "<target>-<n>": the target (fact, edge,
// note, decision, lesson or rule) plus the item's numeric id. An id
// with an unknown target or no number is an error naming the
// expected forms.
func ParseID(id string) (string, int64, error) {
	i := strings.IndexByte(id, '-')
	if i <= 0 || !targets[id[:i]] {
		// A malformed id is caller input: redact it in the error.
		return "", 0, fmt.Errorf("memorai: invalid review item id %q (want fact-<n>, edge-<n>, note-<n>, decision-<n>, lesson-<n> or rule-<n>)", secrets.Redact(id))
	}
	n, err := strconv.ParseInt(id[i+1:], 10, 64)
	if err != nil || n <= 0 {
		return "", 0, fmt.Errorf("memorai: invalid review item id %q (want fact-<n>, edge-<n>, note-<n>, decision-<n>, lesson-<n> or rule-<n>)", secrets.Redact(id))
	}
	return id[:i], n, nil
}

// GetByID returns the review item addressed by its id "<target>-<n>"
// and refuses an id whose target prefix is not the item's target: an
// item is addressable only through its own target (design §6 — the
// id the user sees in pending is the only id that decides it).
func GetByID(d *db.DB, id string) (Item, error) {
	target, n, err := ParseID(id)
	if err != nil {
		return Item{}, err
	}
	it, err := Get(d, n)
	if err != nil {
		return Item{}, err
	}
	if it.Target != target {
		return Item{}, fmt.Errorf("memorai: %s is a %s item", id, it.Target)
	}
	return it, nil
}

// Open returns every open review item, oldest first.
func Open(d *db.DB) ([]Item, error) {
	rows, err := d.SQL().Query(`SELECT ` + itemColumns + ` FROM review_items WHERE state='open' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("memorai: list review items: %w", err)
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// OpenEdges returns the open edge proposals — the items that would
// become edges if a second party approved them — in item order.
// Impact lists the ones touching a reached node as unknown
// boundaries; the walk itself follows only the verified edges
// (design §4: a proposal is a boundary, never a road).
func OpenEdges(d *db.DB) ([]edges.Edge, error) {
	items, err := Open(d)
	if err != nil {
		return nil, err
	}
	var out []edges.Edge
	for _, it := range items {
		if it.Target == "edge" && it.Edge != nil {
			out = append(out, *it.Edge)
		}
	}
	return out, nil
}

// Counts splits the open queue in two (phase 2, task 3): forUser is
// the queue that waits on the user (the brief's "Pending review"
// line), mined the items proposed by a machine proposer that wait on
// the configured reviewer agent (the brief's "Mined candidates"
// line).
func Counts(d *db.DB) (forUser, mined int, err error) {
	items, err := Open(d)
	if err != nil {
		return 0, 0, err
	}
	for _, it := range items {
		if IsMachineProposer(it.Proposer) {
			mined++
		} else {
			forUser++
		}
	}
	return forUser, mined, nil
}

// MinedDecisionLines reduces the decided items to the count lines the
// brief's and the summary's "Decided for you by the reviewer agent:"
// section print for the mined ones (phase 2, task 3): one line per
// decider, "mined: <a> approved, <r> rejected by <agent>" — a queue
// of mined approvals never lists out, the user sees the numbers and
// can open the audit for the rest. Decided items without a
// machine-proposer origin are left to the line-per-item render. Every
// field goes through secrets.Redact: the store can be edited by
// hand.
func MinedDecisionLines(items []Item) []string {
	type count struct{ approved, rejected int }
	byDecider := map[string]*count{}
	for _, it := range items {
		if !IsMachineProposer(it.Proposer) {
			continue
		}
		c := byDecider[it.DecidedBy]
		if c == nil {
			c = &count{}
			byDecider[it.DecidedBy] = c
		}
		if it.State == "approved" {
			c.approved++
		} else {
			c.rejected++
		}
	}
	deciders := make([]string, 0, len(byDecider))
	for decider := range byDecider {
		deciders = append(deciders, decider)
	}
	sort.Strings(deciders)
	out := make([]string, 0, len(deciders))
	for _, decider := range deciders {
		c := byDecider[decider]
		out = append(out, fmt.Sprintf("mined: %d approved, %d rejected by %s",
			c.approved, c.rejected, secrets.Redact(decider)))
	}
	return out
}

// Get returns the review item with the given ID. An unknown ID is an
// error naming it. The undos-table EXISTS sets the derived Undone
// field the same way the decided-item lists do, so the detail views
// (memorai show, memorai_review_show) carry the (undone) mark
// (phase 4, review round 2, D2).
func Get(d *db.DB, id int64) (Item, error) {
	it, err := scanItemUndone(d.SQL().QueryRow(
		`SELECT `+itemColumns+`, `+
			`EXISTS(SELECT 1 FROM undos WHERE undos.item_id = review_items.id) `+
			`FROM review_items WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return Item{}, fmt.Errorf("memorai: no review item %d", id)
	}
	if err != nil {
		return Item{}, fmt.Errorf("memorai: read review item %d: %w", id, err)
	}
	return it, nil
}

// openItem reads the item id through the decision's write
// transaction and refuses it when it is missing or not open, so a
// concurrent decision cannot race the state check (design §3).
func openItem(tx *sql.Tx, id int64) (Item, error) {
	it, err := scanItem(tx.QueryRow(`SELECT `+itemColumns+` FROM review_items WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return Item{}, fmt.Errorf("memorai: no review item %d", id)
	}
	if err != nil {
		return Item{}, fmt.Errorf("memorai: read review item %d: %w", id, err)
	}
	if it.State != "open" {
		return Item{}, fmt.Errorf("memorai: %s-%d is not open (%s)", it.Target, id, it.State)
	}
	return it, nil
}

// afterPolicyWrite is a test hook (phase 4, task 3): approveTx
// calls it after the change is written and before the item closes,
// only when the decider is policy — a test makes it fail, to check
// that the applyAlone savepoint rolls the change back and the item
// stays open. It is nil in production.
var afterPolicyWrite func() error

// applyAlone applies it alone, in the proposal's own transaction,
// when the ledger has earned it (phase 4, task 3, spec §4): the
// bucket is auto (2N clean approvals), the item is not the reviewer
// agent's own (policy would let the reviewer decide its own
// proposal), the item is not a rule stated by the user (UserOnly —
// the user's standing instruction, the user's to decide alone,
// phase rf, task 1) and the ledger is on (a graduation threshold
// below 1 turns it off). The approval is the existing approval —
// every check included — run with the decider policy and the checked
// note naming the rule that allowed it, inside a savepoint: a
// failure of the approval rolls the savepoint back, the item stays
// open, and the proposal succeeds (the approval's error is dropped);
// only a failure of the rollback itself aborts the proposal. On
// success it returns the item as approved and the approval's events,
// which join the proposal's.
func applyAlone(tx *sql.Tx, cfg store.Config, it *Item, now time.Time) ([]db.Event, error) {
	if it.Bucket == "" || it.Proposer == cfg.ReviewerAgent || UserOnly(*it) || cfg.GraduationThreshold < 1 {
		return nil, nil
	}
	st, err := BucketState(tx, cfg, it.Bucket, now)
	if err != nil {
		return nil, err
	}
	if st.Level != "auto" {
		return nil, nil
	}
	checked := fmt.Sprintf("ledger: auto, %d clean approvals since %s",
		st.Clean, st.From.Format("2006-01-02"))
	if _, err := tx.Exec(`SAVEPOINT policy_apply`); err != nil {
		return nil, fmt.Errorf("memorai: save the policy apply of item %d: %w", it.ID, err)
	}
	decided, events, err := approveTx(tx, "policy", checked, it.ID, now)
	if err != nil {
		// The approval failed: the savepoint rolls back
		// everything it wrote, the item stays open, and the
		// approval's error is dropped — the proposal succeeded.
		// Only a failure of the rollback itself aborts the
		// proposal.
		if _, rbErr := tx.Exec(`ROLLBACK TO policy_apply`); rbErr != nil {
			return nil, fmt.Errorf("memorai: roll back the policy apply of item %d: %w", it.ID, rbErr)
		}
		if _, relErr := tx.Exec(`RELEASE policy_apply`); relErr != nil {
			return nil, fmt.Errorf("memorai: release the policy apply of item %d: %w", it.ID, relErr)
		}
		return nil, nil
	}
	if _, err := tx.Exec(`RELEASE policy_apply`); err != nil {
		return nil, fmt.Errorf("memorai: release the policy apply of item %d: %w", it.ID, err)
	}
	*it = decided
	return events, nil
}

// reposTx reads the tracked repos into a map keyed by repo ID,
// through the decision's write transaction (phase 4, task 3): the
// edge approval re-checks the ends' files inside its own
// transaction, and a repo saved earlier in that transaction must be
// visible to it — repos.Load(d) would read the other handle's
// snapshot, not the transaction's.
func reposTx(tx *sql.Tx) (map[string]repos.Repo, error) {
	rows, err := tx.Query(`SELECT id, name, role, remote, path FROM repos ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("memorai: load repos: %w", err)
	}
	defer rows.Close()
	out := map[string]repos.Repo{}
	for rows.Next() {
		var r repos.Repo
		if err := rows.Scan(&r.ID, &r.Name, &r.Role, &r.Remote, &r.Path); err != nil {
			return nil, err
		}
		out[r.ID] = r
	}
	return out, rows.Err()
}

// Approve stores the proposed change as the human decided and closes
// the item, all in one Write (design §3): the decision's metadata
// goes through the secret gate before the transaction writes, and
// the decision itself runs in approveTx — a refusal commits nothing,
// and the change's audit events and the item update event commit
// together, with the same timestamp.
func Approve(d *db.DB, decidedBy, checked string, id int64, now time.Time) error {
	// The decision's metadata is stored on the item (and in the
	// audit): both go through the secret gate before the
	// transaction writes.
	if secrets.Contains(decidedBy) {
		return errors.New("memorai: decided_by matches a secret pattern; not stored")
	}
	if secrets.Contains(checked) {
		return errors.New("memorai: checked matches a secret pattern; not stored")
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		_, events, err := approveTx(tx, decidedBy, checked, id, now)
		return events, err
	})
}

// baseMovedTx is the base check approve and approve --edit share
// (v1, task 3b, K): the proposal froze the fact's value (or the
// record's current row) at proposal time, and a base that moved on
// since — a new value, a new row, or a key whose row is gone — is a
// different change from the one the user was shown, refused with the
// approval's message. It runs on the row as it stands inside the
// caller's transaction, before anything is written. Edge items have
// their own re-check in approveTx; approve --edit refuses them.
func baseMovedTx(tx *sql.Tx, it Item) error {
	if it.Target == "fact" {
		cur, err := facts.CurrentRow(tx, it.FactKey)
		if err != nil {
			return err
		}
		if cur.Key != "" && cur.Value != it.BaseValue {
			return errors.New("memorai: the fact changed since this proposal; reject it and propose again")
		}
		if it.BaseValue != "" && cur.Key == "" {
			// The base froze a current value and the key has no
			// current row now — an undo of the add or a retraction
			// moved on. Approving would store the change as a new
			// add under the change bucket's authority (phase 4,
			// review round 1, C2).
			return errors.New("memorai: the fact changed since this proposal; reject it and propose again")
		}
		return nil
	}
	// The base-row check: the proposal froze the row of the
	// current record at proposal time (0 = still none), and a
	// record that moved on since — a new row — is a different
	// record from the one the human was shown.
	cur, err := records.CurrentRow(tx, it.Record.Kind, it.Record.Key, it.Record.Scope)
	if err != nil {
		return err
	}
	if cur.Row != it.BaseRow {
		return errors.New("memorai: the fact changed since this proposal; reject it and propose again")
	}
	return nil
}

// resultOf is the table and row the decision's change wrote (phase 4,
// task 1), shared by approveTx and approveEditedTx (v1, task 3b, J):
// the target table's first non-supersede change event — the change's
// own audit event, the facts/records set event, the edges add event,
// the retraction's retract event — never a supersede (that is the old
// row being closed, not the row the change wrote), never the change
// function's returned old. A decision with no change events changed
// nothing: "none", no row to undo.
func resultOf(target string, events []db.Event) (string, int64) {
	targetTbl := "facts"
	switch target {
	case "edge":
		targetTbl = "edges"
	default:
		if target != "fact" {
			targetTbl = "records"
		}
	}
	for i := range events {
		if ev := &events[i]; ev.Table == targetTbl && ev.Op != "supersede" {
			n, _ := strconv.ParseInt(ev.RecordID, 10, 64)
			return targetTbl, n
		}
	}
	return "none", 0
}

// approveTx is the decision of Approve inside the caller's write
// transaction (phase 4, task 3): it reads the item and the base
// through tx, refuses when the decider is the proposer (an agent can
// never approve its own change) or when the base has moved on since
// the proposal (the human must approve the change they were shown),
// re-runs the validation on the stored proposal — the proposal
// column can be edited by hand outside the propose checks, and a
// secret planted in it must not become a stored change (design §8) —
// and only then applies it (facts via facts.SetTx, records via
// records.AddTx) and marks the item approved with the decider, the
// decision time, the checked note and the row the change wrote. It
// returns the closed item with the events the caller commits with
// it: Approve commits them in its own Write, and applyAlone runs the
// decision under a savepoint of the proposal's transaction, where
// the events join the proposal's. When the decider is policy it
// calls afterPolicyWrite — the test hook — after the change is
// written and before the item closes.
func approveTx(tx *sql.Tx, decidedBy, checked string, id int64, now time.Time) (Item, []db.Event, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	it, err := openItem(tx, id)
	if err != nil {
		return Item{}, nil, err
	}
	if decidedBy == it.Proposer {
		return Item{}, nil, errors.New("memorai: the proposer of a change cannot approve it")
	}
	// The item as proposed: the audit Before field, taken before
	// the decision touches the item or its record.
	before := jsonOf(it)
	var changeEvents []db.Event
	if it.Target == "fact" {
		if err := baseMovedTx(tx, it); err != nil {
			return Item{}, nil, err
		}
		// The stored proposal is validated again, not trusted
		// from Propose time: the column is editable by hand, and
		// a refusal here must commit nothing.
		if err := facts.Validate(it.Proposal); err != nil {
			return Item{}, nil, err
		}
		// The one approval that verifies (phase 2, task 6): a
		// proposal from the probe stores the observed value with
		// status verified and last_checked the probe's time, in
		// the same write; every other proposer stores
		// stated-unverified, as before.
		if it.Proposer == ProbeProposer {
			_, changeEvents, err = facts.SetVerifiedTx(tx, decidedBy, it.Proposal, now)
		} else {
			_, changeEvents, err = facts.SetTx(tx, decidedBy, it.Proposal, now)
		}
	} else if it.Target == "edge" {
		// The base check runs on the row as it stands inside
		// this transaction: the proposal froze the row of the
		// current verified edge of the edge's key (0 = none),
		// and a key with a different current row since — a user
		// edge stored after the proposal — is a different edge
		// from the one the human was shown.
		if it.Edge == nil || len(it.Edge.Evidence) != 2 {
			return Item{}, nil, fmt.Errorf("memorai: review item %d has no complete edge proposal", id)
		}
		var curRow int64
		err = tx.QueryRow(`SELECT row FROM edges WHERE status='verified' AND `+edgeKeyWhere,
			it.Edge.Up.Repo, it.Edge.Up.Path, it.Edge.Up.Setting,
			it.Edge.Down.Repo, it.Edge.Down.Path, it.Edge.Down.Setting,
			it.Edge.Relation).Scan(&curRow)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Item{}, nil, err
		}
		if curRow != it.BaseRow {
			return Item{}, nil, errors.New("memorai: the edge changed since this proposal; reject it and propose again")
		}
		// The proposal's quotes are memorAI's own, taken at
		// proposal time; the approval re-reads both ends and
		// trusts them only while the files still say what was
		// quoted — an image reference swapped on the same line
		// number is refused. A whole-repo end has no file to
		// re-read: its statement evidence is frozen with the
		// proposal.
		// loadErr, not := on err: a new err here would shadow the
		// function's, and the base check's sql.ErrNoRows (no
		// current edge: the normal case for a new one) would leak
		// past the branch and read as a failure of the approval.
		rs, loadErr := reposTx(tx)
		if loadErr != nil {
			return Item{}, nil, loadErr
		}
		ends := []struct {
			name string
			end  edges.End
		}{
			{"up", it.Edge.Up},
			{"down", it.Edge.Down},
		}
		var fresh []facts.Evidence
		var filled []edges.End
		for i, part := range ends {
			if part.end.Path == "" {
				fresh = append(fresh, it.Edge.Evidence[i])
				filled = append(filled, part.end)
				continue
			}
			ev, e2, err := edges.EndEvidence(rs, part.end, now)
			if err != nil {
				return Item{}, nil, err
			}
			if ev.Quote != it.Edge.Evidence[i].Quote {
				return Item{}, nil, fmt.Errorf("memorai: the %s end of the edge changed since this proposal (the quoted line no longer holds); reject it and propose again", part.name)
			}
			fresh = append(fresh, ev)
			filled = append(filled, e2)
		}
		// The approved edge is the proposal re-checked: fresh
		// evidence, the filled ends, and the source class the
		// proposer's kind earns — the deterministic parser's
		// approved proposal is observed-in-a-file (S2), an
		// agent's is S3. The note is cleaned again: the stored
		// proposal can be edited by hand outside the propose
		// checks.
		e := *it.Edge
		e.SourceClass = "S3"
		if it.Proposer == ParserProposer {
			e.SourceClass = "S2"
		}
		e.Note, _ = secrets.Clean(e.Note)
		e.Up, e.Down = filled[0], filled[1]
		e.Evidence = fresh
		changeEvents, err = edges.AddTx(tx, decidedBy, e, now)
	} else {
		if err := baseMovedTx(tx, it); err != nil {
			return Item{}, nil, err
		}
		if err := records.Validate(it.Record); err != nil {
			return Item{}, nil, err
		}
		if it.Record.Status == "retracted" {
			// A retraction proposal (phase 2, task 4): the
			// record's only backing source line changed or was
			// removed. The approval marks the current row
			// retracted — supersede-style, with valid_to — so
			// the record leaves the current view, not the
			// store. The proposal's reason becomes the row's
			// why_changed (phase 2, fixes D), so the retraction
			// answers why in History.
			_, changeEvents, err = records.RetractTx(tx, decidedBy, it.Record.Kind, it.Record.Key, it.Record.Scope, it.Record.WhyChanged, now)
		} else {
			// The approver is the second party that decided the
			// change: record who made the decision, not only who
			// proposed it.
			it.Record.DecidedBy = decidedBy
			_, changeEvents, err = records.AddTx(tx, decidedBy, it.Record, now)
		}
	}
	if err != nil {
		return Item{}, nil, err
	}
	// The mined row of this item, if any, leaves the open queue
	// in the same transaction as the decision (phase 2, task 3):
	// a decided mined candidate is remembered by its state, and
	// the row change carries its own audit event.
	if ev, err := minedDecisionEvent(tx, decidedBy, id, "approved"); err != nil {
		return Item{}, nil, err
	} else if ev != nil {
		changeEvents = append(changeEvents, *ev)
	}
	// The row the approval wrote is stored on the item
	// (phase 4, task 1): see resultOf — the change's own audit
	// event, never a supersede, never the change function's
	// returned old; "none" when the approval changed nothing.
	resultTbl, resultRow := resultOf(it.Target, changeEvents)
	// The test hook (phase 4, task 3): a policy approval may
	// fail after the change is written and before the item
	// closes — the applyAlone savepoint then rolls both back.
	if decidedBy == "policy" && afterPolicyWrite != nil {
		if err := afterPolicyWrite(); err != nil {
			return Item{}, nil, err
		}
	}
	if _, err := tx.Exec(
		`UPDATE review_items SET state='approved', decided_by=?, decided_at=?, checked=?, `+
			`result_tbl=?, result_row=? WHERE id=?`,
		decidedBy, nowStr, checked, resultTbl, resultRow, id); err != nil {
		return Item{}, nil, err
	}
	it.State = "approved"
	it.DecidedBy = decidedBy
	it.DecidedAt = nowStr
	it.Checked = checked
	it.ResultTbl = resultTbl
	it.ResultRow = resultRow
	return it, append(changeEvents, db.Event{
		Actor: decidedBy, Op: "approve", Table: "review_items",
		RecordID: strconv.FormatInt(id, 10), Before: before, After: jsonOf(it),
	}), nil
}

// Reject closes the item as rejected with the reason as its checked
// note. The item is kept forever (design §4): a rejection is a
// decision, not a deletion.
func Reject(d *db.DB, decidedBy, reason string, id int64, now time.Time) error {
	// The decision's metadata is stored on the item (and in the
	// audit): both go through the secret gate before the
	// transaction writes.
	if secrets.Contains(decidedBy) {
		return errors.New("memorai: decided_by matches a secret pattern; not stored")
	}
	if secrets.Contains(reason) {
		return errors.New("memorai: reason matches a secret pattern; not stored")
	}
	nowStr := now.UTC().Format(time.RFC3339)
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		it, err := openItem(tx, id)
		if err != nil {
			return nil, err
		}
		before := jsonOf(it)
		if _, err := tx.Exec(
			`UPDATE review_items SET state='rejected', decided_by=?, decided_at=?, checked=? WHERE id=?`,
			decidedBy, nowStr, reason, id); err != nil {
			return nil, err
		}
		it.State = "rejected"
		it.DecidedBy = decidedBy
		it.DecidedAt = nowStr
		it.Checked = reason
		var events []db.Event
		if ev, err := minedDecisionEvent(tx, decidedBy, id, "rejected"); err != nil {
			return nil, err
		} else if ev != nil {
			events = append(events, *ev)
		}
		events = append(events, db.Event{
			Actor: decidedBy, Op: "reject", Table: "review_items",
			RecordID: strconv.FormatInt(id, 10), Before: before, After: jsonOf(it),
		})
		return events, nil
	})
}

// ApproveEdited closes item id as rejected with checked
// "replaced by your edit: <new-id>" and stores the edited content as
// the user's own record in one Write (v1, task 3): a correction, not
// an approval of the agent's change, so the item's rejected state
// keeps it out of the ledger's clean approvals (spec §6). Records are
// stored with actor "user" and facts with actor "cli", as the CLI's
// own record commands do; the record's evidence becomes "edited from
// proposal <kind>-<id>: <original evidence>". Edge items are refused:
// an edge's ends and quotes are memorAI's own, not the user's to
// restate. A refusal commits nothing — the item stays open and the
// audit is untouched. It returns the id of the stored record:
// <kind>-<row> for a record, the fact's key for a fact.
func ApproveEdited(d *db.DB, id int64, edited []byte, now time.Time) (string, error) {
	var newID string
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		nid, events, err := approveEditedTx(tx, id, edited, now)
		if err != nil {
			return nil, err
		}
		newID = nid
		return events, nil
	})
	if err != nil {
		return "", err
	}
	return newID, nil
}

// approveEditedTx is ApproveEdited inside the caller's write
// transaction. The edit must be valid JSON of the proposal's own
// shape: the proposal's identity (the fact's key; the record's kind,
// key and scope) may not move, an edit that changes nothing is a
// refusal (the user wanted to approve or reject, not restate) — the
// "changes nothing" check runs after the fields the edit itself
// overwrites (source class, validity, evidence, decider) are set on
// both sides to the values the edit will store, so an edit of those
// fields alone cannot pass (v1, task 3b, L) — and an edit that
// matches what is already stored is refused, not stored as a no-op
// pointing at the old row (v1, task 3b, L). The base check runs the
// way approve runs it, before anything is written (v1, task 3b, K),
// and the stored content is re-validated from scratch —
// records.Validate and facts.Validate run the secret gate over every
// stored string, edited text included — before anything is written.
// The stored record is the user's own: S1, decided by the user, with
// the single statement evidence linking it back to the proposal it
// replaced. The row the edit wrote is stored on the item the way an
// approval stores it (v1, task 3b, J), so the user's record can be
// undone with memorai undo.
func approveEditedTx(tx *sql.Tx, id int64, edited []byte, now time.Time) (string, []db.Event, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	it, err := openItem(tx, id)
	if err != nil {
		return "", nil, err
	}
	if it.Target == "edge" {
		return "", nil, fmt.Errorf("memorai: edge-%d is an edge; edges cannot be edited", id)
	}
	// The item as proposed: the audit Before field, taken before
	// the decision touches the item or its record.
	before := jsonOf(it)
	var changeEvents []db.Event
	var newID string
	if it.Target == "fact" {
		var f facts.Fact
		if err := json.Unmarshal(edited, &f); err != nil {
			return "", nil, fmt.Errorf("memorai: the edit is not valid fact JSON: %v", err)
		}
		if f.Key != it.FactKey {
			return "", nil, fmt.Errorf("memorai: the edit changes the fact's key; edit the value, never the identity")
		}
		if err := baseMovedTx(tx, it); err != nil {
			return "", nil, err
		}
		// The user's own statement of the value, not the
		// agent's guess: stated (S1), valid from now, with the
		// evidence linking back to the proposal. The fields the
		// edit overwrites are set on both sides to the values
		// the edit will store before the comparison, so an edit
		// that touches only them changes nothing that is stored.
		pf := it.Proposal
		ev := editedEvidence("fact", id, it.Proposal.Evidence)
		f.SourceClass, pf.SourceClass = "S1", "S1"
		f.ValidFrom, pf.ValidFrom = "", ""
		f.Evidence, pf.Evidence = ev, ev
		// The fields the store assigns itself are not the user's
		// words: the proposal's values are kept, so an edit of only
		// those changes nothing (v1, re-review).
		f.Row, f.Status, f.ValidTo, f.Supersedes, f.LastChecked =
			pf.Row, pf.Status, pf.ValidTo, pf.Supersedes, pf.LastChecked
		if sameProposal(f, pf) {
			return "", nil, errors.New("memorai: the edit changes nothing; approve or reject the proposal as proposed")
		}
		if err := facts.Validate(f); err != nil {
			return "", nil, err
		}
		_, evs, err := facts.SetTx(tx, "cli", f, now)
		if err != nil {
			return "", nil, err
		}
		if len(evs) == 0 {
			// A set to the current value is a no-op: refusing it
			// keeps the item open instead of closing it as
			// replaced while pointing at the old row.
			return "", nil, errors.New("memorai: your edit matches what is already stored; reject the proposal instead")
		}
		changeEvents = evs
		// The fact's id is its key: it is what the user
		// addresses it by, and what the checked line stores.
		newID = f.Key
	} else {
		var r records.Record
		if err := json.Unmarshal(edited, &r); err != nil {
			return "", nil, fmt.Errorf("memorai: the edit is not valid record JSON: %v", err)
		}
		// The record's identity is (kind, key, scope): the
		// open-proposal check and the current-row lookup both run
		// on that triple, so an edit that moves it is a different
		// record from the one proposed.
		switch {
		case r.Kind != it.Record.Kind:
			return "", nil, fmt.Errorf("memorai: the edit changes the record's kind; edit the content, never the identity")
		case r.Key != it.Record.Key:
			return "", nil, fmt.Errorf("memorai: the edit changes the record's key; edit the content, never the identity")
		case r.Scope != it.Record.Scope:
			return "", nil, fmt.Errorf("memorai: the edit changes the record's scope; edit the content, never the identity")
		}
		if err := baseMovedTx(tx, it); err != nil {
			return "", nil, err
		}
		// The stored record is the user's own: S1, decided by
		// the user, valid from now, with the single statement
		// evidence linking it back to the proposal. The fields
		// the edit overwrites are set on both sides to the
		// values the edit will store before the comparison, so
		// an edit that touches only them changes nothing that
		// is stored.
		pr := it.Record
		ev := editedEvidence(it.Target, id, it.Record.Evidence)
		r.SourceClass, pr.SourceClass = "S1", "S1"
		r.DecidedBy, pr.DecidedBy = "user", "user"
		r.ValidFrom, pr.ValidFrom = "", ""
		r.Evidence, pr.Evidence = ev, ev
		// The fields the store assigns itself are not the user's
		// words: the proposal's values are kept, so an edit of only
		// those changes nothing (v1, re-review).
		r.Row, r.Status, r.ValidTo, r.Supersedes = pr.Row, pr.Status, pr.ValidTo, pr.Supersedes
		if sameProposal(r, pr) {
			return "", nil, errors.New("memorai: the edit changes nothing; approve or reject the proposal as proposed")
		}
		if err := records.Validate(r); err != nil {
			return "", nil, err
		}
		// The actor is "user": the CLI's own record commands
		// store as the user, and this is the user's record.
		old, evs, err := records.AddTx(tx, "user", r, now)
		if err != nil {
			return "", nil, err
		}
		if len(evs) == 0 {
			// An add with the current row's content is a no-op:
			// refusing it keeps the item open instead of closing
			// it as replaced while pointing at the old row.
			return "", nil, errors.New("memorai: your edit matches what is already stored; reject the proposal instead")
		}
		changeEvents = evs
		// The row the edit stored: the set event's row, or —
		// the edit equalled the current row, a no-op Add — the
		// current row the edit pointed at.
		row := int64(0)
		for i := range evs {
			if evs[i].Table == "records" && evs[i].Op == "set" {
				if n, perr := strconv.ParseInt(evs[i].RecordID, 10, 64); perr == nil {
					row = n
				}
				break
			}
		}
		if row == 0 {
			row = old.Row
		}
		newID = fmt.Sprintf("%s-%d", r.Kind, row)
	}
	if ev, err := minedDecisionEvent(tx, "user", id, "rejected"); err != nil {
		return "", nil, err
	} else if ev != nil {
		changeEvents = append(changeEvents, *ev)
	}
	checked := "replaced by your edit: " + newID
	// The checked line is stored on the item and in the audit:
	// through the secret gate, as every decision's metadata is.
	if secrets.Contains(checked) {
		return "", nil, errors.New("memorai: checked matches a secret pattern; not stored")
	}
	// The row the edit wrote is stored on the item the way an
	// approval stores it: the user's record is undoable (v1,
	// task 3b, J).
	resultTbl, resultRow := resultOf(it.Target, changeEvents)
	if _, err := tx.Exec(
		`UPDATE review_items SET state='rejected', decided_by=?, decided_at=?, checked=?, `+
			`result_tbl=?, result_row=? WHERE id=?`,
		"user", nowStr, checked, resultTbl, resultRow, id); err != nil {
		return "", nil, err
	}
	it.State = "rejected"
	it.DecidedBy = "user"
	it.DecidedAt = nowStr
	it.Checked = checked
	it.ResultTbl = resultTbl
	it.ResultRow = resultRow
	return newID, append(changeEvents, db.Event{
		Actor: "user", Op: "reject", Table: "review_items",
		RecordID: strconv.FormatInt(id, 10), Before: before, After: jsonOf(it),
	}), nil
}

// sameProposal reports whether the edited content a, parsed back from
// the edit's JSON, is canonically the proposal b it came from —
// nothing changed: a refusal, the user wanted to approve or reject.
// Both sides marshal through the same struct, so field order and
// formatting cannot fool the comparison.
func sameProposal(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}

// editedEvidence is the single statement evidence of a record stored
// from an approve --edit: it names the proposal the edit replaced and
// carries the proposal's first evidence summary, so the stored record
// stays self-contained (design §2) and the link is answerable from
// the store alone.
func editedEvidence(target string, id int64, original []facts.Evidence) []facts.Evidence {
	summary := fmt.Sprintf("edited from proposal %s-%d", target, id)
	if len(original) > 0 && original[0].Summary != "" {
		summary += ": " + original[0].Summary
	}
	return []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: summary}}
}

// EditableJSON is what the editor shows: the proposal's Record or
// Fact as JSON, indented. Edge items are refused — they have no
// editable form (ApproveEdited refuses them, the editor never opens
// for one).
func EditableJSON(it Item) ([]byte, error) {
	var v any
	switch it.Target {
	case "edge":
		return nil, fmt.Errorf("memorai: edge-%d is an edge; edges cannot be edited", it.ID)
	case "fact":
		v = it.Proposal
	default:
		v = it.Record
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("memorai: encode the proposal of item %d for editing: %w", it.ID, err)
	}
	return append(b, '\n'), nil
}

// minedDecisionEvent records the decision on the mined row of item
// id, if one exists (phase 2, task 3): the backfill wrote a row
// next to every mined item it proposed, and the row leaves the open
// queue in the same transaction as the decision. It returns the
// row's audit event when a row moved, nil when the item is not a
// mined one (no row, or a row already decided): the event is what
// keeps db.Write's "every change carries its audit" rule satisfied
// either way.
func minedDecisionEvent(tx *sql.Tx, actor string, itemID int64, state string) (*db.Event, error) {
	res, err := tx.Exec(`UPDATE mined SET state=? WHERE item_id=? AND state='open'`, state, itemID)
	if err != nil {
		return nil, fmt.Errorf("memorai: update the mined row of item %d: %w", itemID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	return &db.Event{
		Actor: actor, Op: state, Table: "mined",
		RecordID: strconv.FormatInt(itemID, 10), After: `{"state":"` + state + `"}`,
	}, nil
}

// lineBody is the one-line body of a review item without the
// (undone) mark: Line, DecidedLine and DoneAloneLine build their
// lines from it and each appends the mark when the item's approval
// was undone. The approval ID, the proposed change and the evidence
// summary it was proposed with: fact items keep the phase-0 form;
// edge items show the change they propose in one line — up -> down
// (relation); record items carry the proposer's client name and the
// scope, which the decider needs to know (design §6). The text, the
// value, the proposer and the summary go through secrets.Redact: the
// line is shown to agents. An edge item's ends render with the
// repos' logical names from rs (the caller's repos.Load) — the human
// reviewing the queue reads names, not the 40-hex identity; ends
// that do not resolve keep it.
func lineBody(it Item, rs map[string]repos.Repo) string {
	if it.Target == "fact" {
		summary := ""
		if len(it.Proposal.Evidence) > 0 {
			summary = it.Proposal.Evidence[0].Summary
		}
		return fmt.Sprintf("fact-%d %s = %s (proposed by an agent, %s)",
			it.ID, it.FactKey, secrets.Redact(it.Proposal.Value), secrets.Redact(summary))
	}
	if it.Target == "edge" {
		if it.Edge == nil {
			return fmt.Sprintf("edge-%d (no edge proposal stored)", it.ID)
		}
		return fmt.Sprintf("edge-%d %s -> %s (%s) (proposed by %s)",
			it.ID, it.Edge.Up.String(rs), it.Edge.Down.String(rs),
			it.Edge.Relation, secrets.Redact(it.Proposer))
	}
	summary := ""
	if len(it.Record.Evidence) > 0 {
		summary = it.Record.Evidence[0].Summary
	}
	return fmt.Sprintf("%s-%d %s: %s (proposed by %s in %s, %s)",
		it.Target, it.ID, it.FactKey, secrets.Redact(it.Record.Text),
		secrets.Redact(it.Proposer), it.Scope, secrets.Redact(summary))
}

// Line is the one-line summary of a review item for the CLI and the
// MCP pending report: lineBody, with the (undone) mark when the
// item's approval was undone (the queries that set Item.Undone are
// the decided-item lists and the detail lookup; an open item is
// never undone).
func Line(it Item, rs map[string]repos.Repo) string {
	line := lineBody(it, rs)
	if it.Undone {
		line += " (undone)"
	}
	return line
}

// DecidedByOthers returns the items decided in the window —
// decided_at at or after since — by someone other than the user or
// the policy (phase 1, task 8, phase 4, task 5): the reviewer
// agent's decisions are reported to the user, the user's own are
// not, and the changes the ledger applied alone are not — they have
// their own section (DoneAlone). Newest first; open items are never
// listed. The undos-table EXISTS sets the derived Undone field: an
// undone decision is still reported, marked.
func DecidedByOthers(d *db.DB, since time.Time) ([]Item, error) {
	rows, err := d.SQL().Query(
		`SELECT ` + itemColumns + `, ` +
			`EXISTS(SELECT 1 FROM undos WHERE undos.item_id = review_items.id) ` +
			`FROM review_items ` +
			`WHERE state IN ('approved','rejected') AND decided_by NOT IN ('user','policy') ` +
			`ORDER BY id DESC`)
	if err != nil {
		return nil, fmt.Errorf("memorai: list decided review items: %w", err)
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		it, err := scanItemUndone(rows)
		if err != nil {
			return nil, err
		}
		decided, err := time.Parse(time.RFC3339, it.DecidedAt)
		if err != nil {
			continue
		}
		if !decided.Before(since) {
			out = append(out, it)
		}
	}
	return out, rows.Err()
}

// DecidedByUser returns the items the user decided themselves in the
// window — decided_at at or after since — approved and rejected
// alike, newest first; open items are never listed. The same query
// shape and scan as DecidedByOthers: the undos-table EXISTS sets the
// derived Undone field, so an undone decision is still reported,
// marked.
func DecidedByUser(d *db.DB, since time.Time) ([]Item, error) {
	rows, err := d.SQL().Query(
		`SELECT ` + itemColumns + `, ` +
			`EXISTS(SELECT 1 FROM undos WHERE undos.item_id = review_items.id) ` +
			`FROM review_items ` +
			`WHERE state IN ('approved','rejected') AND decided_by = 'user' ` +
			// The last decision first: an older proposal decided
			// later is the more recent thing the user did.
			`ORDER BY decided_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("memorai: list user-decided review items: %w", err)
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		it, err := scanItemUndone(rows)
		if err != nil {
			return nil, err
		}
		decided, err := time.Parse(time.RFC3339, it.DecidedAt)
		if err != nil {
			continue
		}
		if !decided.Before(since) {
			out = append(out, it)
		}
	}
	return out, rows.Err()
}

// DoneAlone returns the changes the ledger applied alone — the items
// the policy decided by itself that wrote a row (result_tbl not
// "none": a no-op approval is not a change) — decided at or after
// since, newest first. With scopes nil (the summary) every store
// change is listed; with scopes named (the brief) a record or fact
// is visible when its scope is named and an edge when one of its
// ends' repos is named — a global-only brief sees no edge, because
// an edge belongs to the repos its ends name. An approval the undo
// took back keeps its row: the undos-table EXISTS sets the derived
// Undone field the line renders as the (undone) mark.
func DoneAlone(d *db.DB, since time.Time, scopes []string) ([]Item, error) {
	rows, err := d.SQL().Query(
		`SELECT ` + itemColumns + `, ` +
			`EXISTS(SELECT 1 FROM undos WHERE undos.item_id = review_items.id) ` +
			`FROM review_items ` +
			`WHERE state='approved' AND decided_by='policy' AND result_tbl != 'none' ` +
			`ORDER BY id DESC`)
	if err != nil {
		return nil, fmt.Errorf("memorai: list the alone-applied items: %w", err)
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		it, err := scanItemUndone(rows)
		if err != nil {
			return nil, err
		}
		decided, err := time.Parse(time.RFC3339, it.DecidedAt)
		if err != nil {
			continue
		}
		if decided.Before(since) {
			continue
		}
		if scopes != nil && !VisibleInScopes(it, scopes) {
			continue
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// VisibleInScopes reports whether the decided item it is in the
// named scopes: a record or fact by its own scope (a fact scoped
// global is visible to every brief, which always names global), an
// edge by one of its ends' repos — the ends store the bare repo
// identity, the scopes carry it as repo:<identity> (a global-only
// brief sees no edge). The brief's "decided for you" section and
// the alone-applied listing filter with the same rule (phase 4,
// review round 1, C3).
func VisibleInScopes(it Item, scopes []string) bool {
	if it.Target == "edge" {
		if it.Edge == nil {
			return false
		}
		up := "repo:" + it.Edge.Up.Repo
		down := "repo:" + it.Edge.Down.Repo
		for _, sc := range scopes {
			if sc == up || sc == down {
				return true
			}
		}
		return false
	}
	for _, sc := range scopes {
		if it.Scope == sc {
			return true
		}
	}
	return false
}

// DoneAloneLine is one line of the "Done alone:" section: the
// item's id, the old -> new values — (new) where the change wrote a
// first row, the base row's text or note where it superseded, and
// for a same-text record change the first differing field, reason
// over outcome over conditions over question — the evidence summary
// the item was proposed with, and the rule that allowed it (the
// checked note). Every field goes through secrets.Redact (the store
// can be edited by hand); an undone item carries the mark. The q is
// the read handle the caller passes: the base row is read through
// it, and a base row the store lost is an error, not a guess.
func DoneAloneLine(q facts.Querier, it Item, rs map[string]repos.Repo) (string, error) {
	mid, err := doneAloneMid(q, it, rs)
	if err != nil {
		return "", err
	}
	summary := ""
	switch it.Target {
	case "fact":
		if len(it.Proposal.Evidence) > 0 {
			summary = it.Proposal.Evidence[0].Summary
		}
	case "edge":
		if it.Edge != nil && len(it.Edge.Evidence) > 0 {
			summary = it.Edge.Evidence[0].Summary
		}
	default:
		if len(it.Record.Evidence) > 0 {
			summary = it.Record.Evidence[0].Summary
		}
	}
	line := fmt.Sprintf("%s-%d %s (%s) [%s]",
		secrets.Redact(it.Target), it.ID, mid, secrets.Redact(summary), secrets.Redact(it.Checked))
	if it.Undone {
		line += " (undone)"
	}
	return line, nil
}

// doneAloneMid renders the old -> new middle of a DoneAloneLine
// line, redacted: (new) -> the new text for a first row, old -> new
// for a superseded one, and <field>: old -> new for a record change
// that kept its text and moved one of the other fields.
func doneAloneMid(q facts.Querier, it Item, rs map[string]repos.Repo) (string, error) {
	switch it.Target {
	case "fact":
		old := it.BaseValue
		if old == "" {
			old = "(new)"
		}
		return fmt.Sprintf("%s -> %s", secrets.Redact(old), secrets.Redact(it.Proposal.Value)), nil
	case "edge":
		if it.Edge == nil {
			return "", fmt.Errorf("memorai: edge item %d carries no edge proposal", it.ID)
		}
		old := "(new)"
		if it.BaseRow != 0 {
			var note string
			if err := q.QueryRow(`SELECT note FROM edges WHERE row=?`, it.BaseRow).Scan(&note); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return "", fmt.Errorf("memorai: the base edge row of item %d is gone", it.ID)
				}
				return "", fmt.Errorf("memorai: read the base edge of item %d: %w", it.ID, err)
			}
			if note != "" {
				old = note
			}
		}
		nw := it.Edge.Up.String(rs) + " -> " + it.Edge.Down.String(rs) + " (" + it.Edge.Relation + ")"
		if it.Edge.Note != "" {
			nw += " (note: " + it.Edge.Note + ")"
		}
		return fmt.Sprintf("%s -> %s", secrets.Redact(old), secrets.Redact(nw)), nil
	default:
		if it.BaseRow == 0 {
			return fmt.Sprintf("(new) -> %s", secrets.Redact(it.Record.Text)), nil
		}
		var baseText, question, reason, outcome, conditions string
		if err := q.QueryRow(
			`SELECT text, question, reason, outcome, conditions FROM records WHERE row=?`,
			it.BaseRow).Scan(&baseText, &question, &reason, &outcome, &conditions); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", fmt.Errorf("memorai: the base record row of item %d is gone", it.ID)
			}
			return "", fmt.Errorf("memorai: read the base record of item %d: %w", it.ID, err)
		}
		if baseText != it.Record.Text {
			return fmt.Sprintf("%s -> %s", secrets.Redact(baseText), secrets.Redact(it.Record.Text)), nil
		}
		for _, f := range [][3]string{
			{"reason", reason, it.Record.Reason},
			{"outcome", outcome, it.Record.Outcome},
			{"conditions", conditions, it.Record.Conditions},
			{"question", question, it.Record.Question},
		} {
			if f[1] != f[2] {
				return fmt.Sprintf("%s: %s -> %s", f[0], secrets.Redact(f[1]), secrets.Redact(f[2])), nil
			}
		}
		return fmt.Sprintf("%s -> %s", secrets.Redact(baseText), secrets.Redact(it.Record.Text)), nil
	}
}

// DecidedLine is one line of the summary's and the brief's
// "Decided for you by the reviewer agent:" section: the item's id,
// the verb, the decider, the stored decision time, the item's own
// line, the checked note, and the (undone) mark when the undo took
// the decision back. Every field goes through secrets.Redact (the
// store can be edited by hand).
func DecidedLine(it Item, rs map[string]repos.Repo) string {
	verb := "approved"
	if it.State == "rejected" {
		verb = "rejected"
	}
	line := fmt.Sprintf("%s-%d %s by %s at %s: %s — checked: %s",
		it.Target, it.ID, verb, secrets.Redact(it.DecidedBy), secrets.Redact(it.DecidedAt),
		lineBody(it, rs), secrets.Redact(it.Checked))
	if it.Undone {
		line += " (undone)"
	}
	return line
}

// Detail renders the review item in full: the Line header, every
// field of the proposed change, every evidence entry, and the
// current version the approval would replace (rendered the same
// way) — or "replaces: nothing (new)" when there is none. The
// reviewer must see everything they approve (design §6): Line
// reduces the proposal to its key and text, and an agent could
// otherwise change the question, the reason or the why_changed
// behind the decider's back. Every field goes through
// secrets.Redact: the store can be edited by hand, and this text
// is shown to agents and in terminals.
func Detail(d *db.DB, it Item, rs map[string]repos.Repo) (string, error) {
	var b strings.Builder
	b.WriteString(Line(it, rs))
	b.WriteString("\n")
	if it.Target == "fact" {
		detailField(&b, "", "kind", it.Proposal.Kind)
		detailField(&b, "", "value", it.Proposal.Value)
		for i := range it.Proposal.Evidence {
			evidenceDetail(&b, "", i+1, it.Proposal.Evidence[i])
		}
		cur, err := facts.CurrentRow(d.SQL(), it.FactKey)
		if err != nil {
			return "", err
		}
		if cur.Key == "" {
			b.WriteString("replaces: nothing (new)\n")
		} else {
			b.WriteString("replaces:\n")
			detailField(&b, "  ", "value", cur.Value)
		}
		return b.String(), nil
	}
	if it.Target == "edge" {
		if it.Edge == nil {
			return "", fmt.Errorf("memorai: review item %d has no edge proposal", it.ID)
		}
		edgeDetailFields(&b, "", it.Edge, rs)
		// The current verified edge of the same key, rendered the
		// same way: the approval supersedes it, and the reviewer
		// must see what they replace.
		all, err := edges.Current(d)
		if err != nil {
			return "", err
		}
		var cur *edges.Edge
		for i := range all {
			if all[i].Key() == it.Edge.Key() {
				cur = &all[i]
				break
			}
		}
		if cur == nil {
			b.WriteString("replaces: nothing (new)\n")
			return b.String(), nil
		}
		b.WriteString("replaces:\n")
		edgeDetailFields(&b, "  ", cur, rs)
		return b.String(), nil
	}
	recordDetailFields(&b, "", it.Record, rs)
	cur, err := records.CurrentRow(d.SQL(), it.Record.Kind, it.Record.Key, it.Record.Scope)
	if err != nil {
		return "", err
	}
	if cur.Key == "" {
		b.WriteString("replaces: nothing (new)\n")
		return b.String(), nil
	}
	b.WriteString("replaces:\n")
	recordDetailFields(&b, "  ", cur, rs)
	return b.String(), nil
}

// recordDetailFields appends the record's fields — every one of
// them, in a fixed order — and its evidence entries, redacted, with
// the given indent (the replaces: block is indented). A lesson also
// gets its subjects: where it applies, by the repos' logical names
// when the registry has them (rs may be nil: then the subjects stay
// verbatim — the names are unknown, not invented).
func recordDetailFields(b *strings.Builder, indent string, r records.Record, rs map[string]repos.Repo) {
	detailField(b, indent, "kind", r.Kind)
	detailField(b, indent, "key", r.Key)
	detailField(b, indent, "scope", r.Scope)
	detailField(b, indent, "text", r.Text)
	detailField(b, indent, "question", r.Question)
	detailField(b, indent, "reason", r.Reason)
	detailField(b, indent, "outcome", r.Outcome)
	detailField(b, indent, "conditions", r.Conditions)
	detailField(b, indent, "why_changed", r.WhyChanged)
	if r.Kind == "lesson" {
		detailField(b, indent, "subjects", lessonSubjects(r.Subjects, rs))
	}
	for i := range r.Evidence {
		evidenceDetail(b, indent, i+1, r.Evidence[i])
	}
}

// lessonSubjects renders a lesson's subjects (empty renders (none)
// through detailField), with each subject's repo identity replaced
// by the repo's logical name; a registry without the subject's repo
// leaves it verbatim — the names are unknown, not invented. A
// subject is <repo id>:<rest>: the repo part is replaced only when
// it equals a tracked ID exactly — a prefix replacement would mangle
// IDs that overlap as prefixes (a root commit and the same root's
// -name checkout).
func lessonSubjects(subjects []string, rs map[string]repos.Repo) string {
	if len(subjects) == 0 {
		return ""
	}
	out := make([]string, 0, len(subjects))
	for _, s := range subjects {
		if repoID, rest, ok := strings.Cut(s, ":"); ok {
			if r, ok := rs[repoID]; ok && r.Name != "" {
				s = r.Name + ":" + rest
			}
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

// edgeDetailFields appends the edge's fields — every one of them,
// in a fixed order — and its evidence entries (the up end's row
// first, then the down end's row), redacted, with the given indent
// (the replaces: block is indented).
func edgeDetailFields(b *strings.Builder, indent string, e *edges.Edge, rs map[string]repos.Repo) {
	detailField(b, indent, "relation", e.Relation)
	detailField(b, indent, "note", e.Note)
	detailField(b, indent, "up", e.Up.String(rs))
	detailField(b, indent, "down", e.Down.String(rs))
	detailField(b, indent, "up_via", e.UpVia)
	detailField(b, indent, "source_class", e.SourceClass)
	for i := range e.Evidence {
		evidenceDetail(b, indent, i+1, e.Evidence[i])
	}
}

// detailField appends one "label: value" line, redacted; an empty
// value renders as (none), so the absence of a field is visible to
// the reviewer, and a redacted one as [hidden], never the value.
func detailField(b *strings.Builder, indent, label, value string) {
	v := secrets.Redact(value)
	if v == "" {
		v = "(none)"
	}
	b.WriteString(indent + label + ": " + v + "\n")
}

// evidenceDetail appends one evidence entry — the summary, the
// quote, the kind and the locator — redacted.
func evidenceDetail(b *strings.Builder, indent string, n int, e facts.Evidence) {
	b.WriteString(indent + fmt.Sprintf("evidence %d:\n", n))
	detailField(b, indent+"  ", "summary", e.Summary)
	detailField(b, indent+"  ", "quote", e.Quote)
	detailField(b, indent+"  ", "kind", e.Kind)
	detailField(b, indent+"  ", "locator", evidenceLocator(e))
}

// evidenceLocator is the locator part of an evidence entry: the repo
// identity and path for a repo file, the adapter and session
// fingerprint for a session, none for a statement.
func evidenceLocator(e facts.Evidence) string {
	var parts []string
	if e.RepoID != "" {
		parts = append(parts, e.RepoID)
		if e.RelPath != "" {
			parts = append(parts, e.RelPath)
		}
	}
	if e.SessionFP != "" {
		parts = append(parts, e.Adapter+":"+e.SessionFP)
	}
	return strings.Join(parts, " ")
}

// --- the autonomy ledger (phase 4, task 2) ---

// BucketDecisions returns the stored decisions of a bucket: every
// approved or rejected item that carries the bucket's key,
// left-joined with the undos table, in item order. An undone
// approval carries the undo's time, and the undo's own retraction is
// not a correction — the row's valid_to is the undo's doing, so the
// undone approval's LeftAt stays zero. Every other decision whose
// approval wrote a row (result_tbl facts, records or edges) carries
// that row's valid_to as LeftAt: zero while the row is still
// current, and zero for a no-op approval (result_tbl "none"), which
// wrote nothing. Only an approval's undo is joined: the undo of an
// approve --edit (a rejected item) is the user taking back their own
// words, so it moves no reset and starts no cooldown — the rejection
// already reset the bucket (v1, task 3b follow-up). The table name comes from that fixed set, so it is
// safe to splice into the query; the store is the only writer of it.
func BucketDecisions(q facts.Querier, bucket string) ([]ledger.Decision, error) {
	rows, err := q.Query(
		`SELECT ri.id, ri.state, COALESCE(ri.decided_by, ''), COALESCE(ri.checked, ''), `+
			`ri.decided_at, ri.result_tbl, ri.result_row, COALESCE(u.at, '') `+
			`FROM review_items AS ri LEFT JOIN undos AS u ON u.item_id = ri.id AND ri.state = 'approved' `+
			`WHERE ri.state IN ('approved','rejected') AND ri.bucket = ? `+
			`ORDER BY ri.id`, bucket)
	if err != nil {
		return nil, fmt.Errorf("memorai: read the decisions of bucket %s: %w", bucket, err)
	}
	defer rows.Close()
	var out []ledger.Decision
	for rows.Next() {
		var d ledger.Decision
		var decidedAt, undoneAt string
		var resultTbl string
		var resultRow int64
		if err := rows.Scan(&d.ItemID, &d.State, &d.DecidedBy, &d.Checked, &decidedAt,
			&resultTbl, &resultRow, &undoneAt); err != nil {
			return nil, fmt.Errorf("memorai: scan a decision of bucket %s: %w", bucket, err)
		}
		d.NoOp = resultTbl == "none"
		t, err := time.Parse(time.RFC3339, decidedAt)
		if err != nil {
			return nil, fmt.Errorf("memorai: parse the decision time of review item %d: %w", d.ItemID, err)
		}
		d.DecidedAt = t
		if undoneAt != "" {
			ut, err := time.Parse(time.RFC3339, undoneAt)
			if err != nil {
				return nil, fmt.Errorf("memorai: parse the undo time of review item %d: %w", d.ItemID, err)
			}
			d.UndoneAt = ut
		} else if !d.NoOp && resultRow > 0 &&
			(resultTbl == "facts" || resultTbl == "records" || resultTbl == "edges") {
			var validTo string
			err := q.QueryRow(`SELECT COALESCE(valid_to, '') FROM `+resultTbl+` WHERE row=?`,
				resultRow).Scan(&validTo)
			if err != nil {
				return nil, fmt.Errorf("memorai: read the result row of review item %d: %w", d.ItemID, err)
			}
			if validTo != "" {
				lt, err := time.Parse(time.RFC3339, validTo)
				if err != nil {
					return nil, fmt.Errorf("memorai: parse the valid_to of the result row of review item %d: %w", d.ItemID, err)
				}
				d.LeftAt = lt
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// BucketState returns the state of a bucket at now under cfg
// (phase 4, task 2): the ledger's parameters from the config — the
// graduation threshold, the clean window and the cooldown, used as
// loaded (an explicit 0 is a value: no window, no cooldown — the
// default 7 days is applied by LoadConfig only when the key is
// absent), the reviewer agent and the configured floors — and
// ledger_since from the settings (the count starts there: the
// spec's Q2), over the bucket's stored decisions.
func BucketState(q facts.Querier, cfg store.Config, bucket string, now time.Time) (ledger.State, error) {
	b, err := ledger.ParseBucket(bucket)
	if err != nil {
		return ledger.State{}, err
	}
	var sinceStr string
	err = q.QueryRow(`SELECT value FROM settings WHERE key='ledger_since'`).Scan(&sinceStr)
	if err == sql.ErrNoRows {
		return ledger.State{}, errors.New("memorai: the database has no ledger_since; it is older than the ledger")
	}
	if err != nil {
		return ledger.State{}, fmt.Errorf("memorai: read ledger_since: %w", err)
	}
	since, err := time.Parse(time.RFC3339, sinceStr)
	if err != nil {
		return ledger.State{}, fmt.Errorf("memorai: parse ledger_since %q: %w", sinceStr, err)
	}
	// The config values as loaded: LoadConfig applies the default 7
	// days for an absent key, and an explicit 0 is a value — no
	// window (an approval is clean at once), no cooldown (phase 4,
	// review round 1, F2).
	window := time.Duration(cfg.CleanWindowDays) * 24 * time.Hour
	cooldown := time.Duration(cfg.CooldownDays) * 24 * time.Hour
	ds, err := BucketDecisions(q, bucket)
	if err != nil {
		return ledger.State{}, err
	}
	return ledger.Level(ds, b, ledger.Policy{
		Threshold:   cfg.GraduationThreshold,
		CleanWindow: window,
		Cooldown:    cooldown,
		Since:       since,
		Reviewer:    cfg.ReviewerAgent,
		Floors:      cfg.AutonomyFloors,
	}, now), nil
}
