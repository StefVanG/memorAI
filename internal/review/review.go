// Package review stores the items a human must decide: fact
// proposals made by agents. The proposals live in the database, not
// in files: every change and its audit event commit in one
// transaction (design §3), and decided items are kept forever —
// supersede, never delete (design §4). Approvals are human-only,
// through the CLI (memorai approve|reject): the MCP server has no
// approve or reject tool, so an agent can never approve its own
// proposal.
package review

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/secrets"
)

// Item is one decision that awaits or has received a human answer:
// the proposed fact, the fact's value at proposal time (BaseValue,
// empty for a new fact) and the decision itself. Proposal is the
// proposed facts.Fact stored in the proposal column, secret-checked
// by facts.Validate at propose time.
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
	Proposal  facts.Fact
}

// itemColumns is the column list every review_items scan shares; the
// nullable columns are COALESCEd so the row scans into plain fields.
const itemColumns = `id, kind, fact_key, proposal, base_value, proposer, created_at, state, ` +
	`COALESCE(decided_by, ''), COALESCE(decided_at, ''), COALESCE(checked, '')`

type rowScanner interface {
	Scan(dest ...any) error
}

// scanItem scans one review_items row into an Item, decoding the
// proposal column back into a facts.Fact.
func scanItem(s rowScanner) (Item, error) {
	var it Item
	var proposal string
	if err := s.Scan(&it.ID, &it.Kind, &it.FactKey, &proposal, &it.BaseValue, &it.Proposer,
		&it.CreatedAt, &it.State, &it.DecidedBy, &it.DecidedAt, &it.Checked); err != nil {
		return Item{}, err
	}
	if err := json.Unmarshal([]byte(proposal), &it.Proposal); err != nil {
		return Item{}, fmt.Errorf("memorai: parse review item %d proposal: %w", it.ID, err)
	}
	return it, nil
}

// itemJSON is the JSON shape of a review_items row in audit
// Before/After fields.
type itemJSON struct {
	ID        int64      `json:"id"`
	Kind      string     `json:"kind"`
	FactKey   string     `json:"fact_key"`
	Proposal  facts.Fact `json:"proposal"`
	BaseValue string     `json:"base_value"`
	Proposer  string     `json:"proposer"`
	CreatedAt string     `json:"created_at"`
	State     string     `json:"state"`
	DecidedBy string     `json:"decided_by,omitempty"`
	DecidedAt string     `json:"decided_at,omitempty"`
	Checked   string     `json:"checked,omitempty"`
}

// jsonOf renders it as the JSON kept in audit Before/After fields.
func jsonOf(it Item) string {
	b, _ := json.Marshal(itemJSON{
		ID: it.ID, Kind: it.Kind, FactKey: it.FactKey, Proposal: it.Proposal,
		BaseValue: it.BaseValue, Proposer: it.Proposer, CreatedAt: it.CreatedAt,
		State: it.State, DecidedBy: it.DecidedBy, DecidedAt: it.DecidedAt,
		Checked: it.Checked,
	})
	return string(b)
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
func Propose(d *db.DB, proposer string, f facts.Fact, now time.Time) (Item, error) {
	if err := facts.Validate(f); err != nil {
		return Item{}, err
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
		if err := tx.QueryRow(`SELECT COUNT(*) FROM review_items WHERE fact_key=? AND state='open'`,
			f.Key).Scan(&n); err != nil {
			return nil, fmt.Errorf("memorai: read open proposals for %s: %w", f.Key, err)
		}
		if n > 0 {
			return nil, fmt.Errorf("memorai: a proposal for %s is already pending; ask the user to approve or reject it first", f.Key)
		}
		res, err := tx.Exec(
			`INSERT INTO review_items(kind, fact_key, proposal, base_value, proposer, created_at, state) `+
				`VALUES ('fact', ?, ?, ?, ?, ?, 'open')`,
			f.Key, string(proposal), cur.Value, proposer, nowStr)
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
		}
		return []db.Event{{
			Actor: proposer, Op: "propose", Table: "review_items",
			RecordID: strconv.FormatInt(id, 10), After: jsonOf(it),
		}}, nil
	})
	if err != nil {
		return Item{}, err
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

// Get returns the review item with the given ID. An unknown ID is an
// error naming it.
func Get(d *db.DB, id int64) (Item, error) {
	it, err := scanItem(d.SQL().QueryRow(`SELECT `+itemColumns+` FROM review_items WHERE id=?`, id))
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
		return Item{}, fmt.Errorf("memorai: fact-%d is not open (%s)", id, it.State)
	}
	return it, nil
}

// Approve stores the proposed fact as the human decided and closes
// the item, all in one Write (design §3): it reads the item and the
// current fact through the write transaction, refuses when the
// decider is the proposer (an agent can never approve its own
// change) or when the fact has moved on since the proposal (the
// human must approve the value they were shown), then re-runs
// facts.Validate on the stored proposal — the proposal column can be
// edited by hand outside Propose's checks, and a secret planted in it
// must not become a stored fact (design §8) — and only then sets the
// fact (S3 source class kept, status stated-unverified) and marks the
// item approved with the decider, the decision time and the checked
// note. The fact's audit events and the item update event commit
// together, with the same timestamp.
func Approve(d *db.DB, decidedBy, checked string, id int64, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339)
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		it, err := openItem(tx, id)
		if err != nil {
			return nil, err
		}
		if decidedBy == it.Proposer {
			return nil, errors.New("memorai: the proposer of a change cannot approve it")
		}
		// The base-value check runs on the row as it stands
		// inside this transaction: the proposal froze the fact's
		// value at proposal time, and a fact that moved on since is
		// a different value from the one the human was shown.
		cur, err := facts.CurrentRow(tx, it.FactKey)
		if err != nil {
			return nil, err
		}
		if cur.Key != "" && cur.Value != it.BaseValue {
			return nil, errors.New("memorai: the fact changed since this proposal; reject it and propose again")
		}
		// The stored proposal is validated again, not trusted from
		// Propose time: the column is editable by hand, and a
		// refusal here must commit nothing.
		if err := facts.Validate(it.Proposal); err != nil {
			return nil, err
		}
		before := jsonOf(it)
		_, factEvents, err := facts.SetTx(tx, decidedBy, it.Proposal, now)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(
			`UPDATE review_items SET state='approved', decided_by=?, decided_at=?, checked=? WHERE id=?`,
			decidedBy, nowStr, checked, id); err != nil {
			return nil, err
		}
		it.State = "approved"
		it.DecidedBy = decidedBy
		it.DecidedAt = nowStr
		it.Checked = checked
		return append(factEvents, db.Event{
			Actor: decidedBy, Op: "approve", Table: "review_items",
			RecordID: strconv.FormatInt(id, 10), Before: before, After: jsonOf(it),
		}), nil
	})
}

// Reject closes the item as rejected with the reason as its checked
// note. The item is kept forever (design §4): a rejection is a
// decision, not a deletion.
func Reject(d *db.DB, decidedBy, reason string, id int64, now time.Time) error {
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
		return []db.Event{{
			Actor: decidedBy, Op: "reject", Table: "review_items",
			RecordID: strconv.FormatInt(id, 10), Before: before, After: jsonOf(it),
		}}, nil
	})
}

// Line is the one-line summary of a review item for the CLI and the
// MCP pending report: the approval ID, the fact's value and the
// evidence summary it was proposed with. The value and the summary go
// through secrets.Redact: the line is shown to agents.
func Line(it Item) string {
	summary := ""
	if len(it.Proposal.Evidence) > 0 {
		summary = it.Proposal.Evidence[0].Summary
	}
	return fmt.Sprintf("fact-%d %s = %s (proposed by an agent, %s)",
		it.ID, it.FactKey, secrets.Redact(it.Proposal.Value), secrets.Redact(summary))
}
