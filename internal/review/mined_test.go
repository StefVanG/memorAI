// The mined routing (phase 2, task 3): an item proposed by a machine
// proposer (the mining backfill, later the probe) is decided by the
// configured reviewer agent at once — no age fallback, no unattended
// mode — while everything else keeps waiting for the user. The
// user's queue and the reviewer agent's queue are counted
// separately, and a decision on a mined item closes its mined row in
// the same write.
package review

import (
	"context"
	"database/sql"
	"strconv"
	"testing"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/store"
)

// minedRecord is the rule the backfill proposes: source class S1 (the
// user's own words, mined), one session evidence.
func minedRecord(key, text string) records.Record {
	return records.Record{
		Kind: "rule", Key: key, Scope: "global", Text: text,
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "session", Summary: "the user said", Quote: text}},
	}
}

// insertMinedRow plants the mined row the backfill writes next to a
// proposed item: state open, the stable hash, the review item it
// belongs to — through the write path, like every other row change.
func insertMinedRow(t *testing.T, d *db.DB, itemID int64, hash string) {
	t.Helper()
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(
			`INSERT INTO mined(hash, kind, scope, item_id, state, first_seen) VALUES(?, 'rule', 'global', ?, 'open', ?)`,
			hash, itemID, "2026-11-16T12:00:00Z"); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "plant", Table: "mined",
			RecordID: strconv.FormatInt(itemID, 10), After: `{"state":"open"}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("insert mined row: %v", err)
	}
}

// minedState returns the mined row's state for the review item.
func minedState(t *testing.T, d *db.DB, itemID int64) string {
	t.Helper()
	var state string
	if err := d.SQL().QueryRow(`SELECT state FROM mined WHERE item_id=?`, itemID).Scan(&state); err != nil {
		t.Fatalf("mined row for item %d: %v", itemID, err)
	}
	return state
}

// TestMinedRoutingAndCounts (review focus 4): the reviewer agent
// decides a mined item immediately — fresh, fallback off, unattended
// off — and nothing else; the brief's two counts split the queue, and
// a decision closes the mined row in the same write.
func TestMinedRoutingAndCounts(t *testing.T) {
	d := newDB(t)
	now := mayDecideNow
	cfg := store.Config{ReviewerAgent: "codex", ReviewFallbackMinutes: 0}

	// A mined item: proposed by the machine proposer...
	minedIt, err := ProposeRecord(d, store.Config{}, MinerProposer, minedRecord("mined.style", "Always run the tests"), now)
	if err != nil {
		t.Fatalf("ProposeRecord (mined): %v", err)
	}
	insertMinedRow(t, d, minedIt.ID, "hash-aaaaaa")

	// ...and a fresh user item that is not mined.
	userIt := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed"), now)

	// The reviewer agent decides the mined item at once...
	if err := MayDecide(d, cfg, minedIt, "codex", now); err != nil {
		t.Fatalf("MayDecide refused a fresh mined item: %v (machine proposers decide at once)", err)
	}
	// ...the same agent, the same instant, the user item: still
	// waiting for the user.
	if err := MayDecide(d, cfg, userIt, "codex", now); err == nil {
		t.Fatal("MayDecide allowed a fresh user item with the fallback off and unattended off")
	}

	// The counts split the queue: one for the user, one for the
	// reviewer agent.
	forUser, mined, err := Counts(d)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if forUser != 1 || mined != 1 {
		t.Fatalf("Counts = (%d, %d), want (1, 1)", forUser, mined)
	}

	// Approving the mined item closes its mined row in the same
	// write; the mined count drops to zero.
	if err := Approve(d, "codex", "checked the quote", minedIt.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if got := minedState(t, d, minedIt.ID); got != "approved" {
		t.Fatalf("mined state after approve = %q, want approved", got)
	}
	forUser, mined, err = Counts(d)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if forUser != 1 || mined != 0 {
		t.Fatalf("Counts after approve = (%d, %d), want (1, 0)", forUser, mined)
	}

	// A rejected mined item leaves both counts: decided is decided.
	recIt, err := ProposeRecord(d, store.Config{}, MinerProposer, minedRecord("mined.creds", "Never hardcode credentials"), now)
	if err != nil {
		t.Fatalf("ProposeRecord (mined): %v", err)
	}
	insertMinedRow(t, d, recIt.ID, "hash-bbbbbb")
	if err := Reject(d, "codex", "not worth it", recIt.ID, now); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if got := minedState(t, d, recIt.ID); got != "rejected" {
		t.Fatalf("mined state after reject = %q, want rejected", got)
	}
	forUser, mined, err = Counts(d)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if forUser != 1 || mined != 0 {
		t.Fatalf("Counts after reject = (%d, %d), want (1, 0)", forUser, mined)
	}
}
