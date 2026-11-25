// The mining quality per batch (phase 3, task 5, design §7): a
// batch's output is measured over its review items — proposed,
// approved, rejected, open — and a batch with at least
// pass2_min_decided decisions and a reject rate above
// pass2_max_reject_rate is flagged: the reviewer agent is refused on
// the batch's open items (they wait for the user) and a new mine run
// refuses to start until the user reviews the batch and clears the
// flag (memorai mine clear). The model is a fake httptest server, as
// in every mine test; nothing here talks to a real model.
package mining

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// batchEnv mines nSessions synthetic sessions (one summary and one
// decision per session — 2n review items, all in batch 1) and returns
// the env: the root, the config, the database and the fake model.
func batchEnv(t *testing.T, nSessions int) (string, store.Config, *db.DB, *fakeModel) {
	t.Helper()
	_, root, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(system, user string) string {
		name := markerName(user)
		return fmt.Sprintf(
			`{"summary":"Session %s tried the cache, it failed, so it chose sqlite",`+
				`"summary_lines":[1],"items":[{"kind":"decision","text":"session %s: use sqlite for the store","reason":"","reason_stated":false,"lines":[1]}]}`,
			name, name)
	})
	names := make([]string, 0, nSessions)
	for i := 0; i < nSessions; i++ {
		names = append(names, string(rune('a'+i)))
	}
	seedSessions(t, root, names...)
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if rep.Candidates != 2*nSessions || rep.Batch != 1 {
		t.Fatalf("first run = %+v, want %d candidates in batch 1", rep, 2*nSessions)
	}
	return root, cfg, d, m
}

// markerName is the synthetic session name the window's marker turn
// carries ("marker-<name> ...").
func markerName(user string) string {
	i := strings.Index(user, "marker-")
	if i < 0 {
		return ""
	}
	j := strings.IndexByte(user[i+7:], ' ')
	if j < 0 {
		return user[i+7:]
	}
	return user[i+7 : i+7+j]
}

// decideModelItems closes nApprove open model items as approved and
// the following nReject as rejected (in id order, decided as the
// user) and returns the model's remaining open items.
func decideModelItems(t *testing.T, d *db.DB, nApprove, nReject int) []review.Item {
	t.Helper()
	modelItems := openModelItems(t, d)
	if len(modelItems) < nApprove+nReject {
		t.Fatalf("open model items = %d, want at least %d", len(modelItems), nApprove+nReject)
	}
	for i := 0; i < nApprove; i++ {
		if err := review.Approve(d, "user", "checked the quote", modelItems[i].ID, mineNow); err != nil {
			t.Fatalf("approve item %d: %v", modelItems[i].ID, err)
		}
	}
	for i := 0; i < nReject; i++ {
		if err := review.Reject(d, "user", "the quote does not say that", modelItems[nApprove+i].ID, mineNow); err != nil {
			t.Fatalf("reject item %d: %v", modelItems[nApprove+i].ID, err)
		}
	}
	return openModelItems(t, d)
}

// openModelItems is the open review items of a mine batch (batch > 0),
// oldest first.
func openModelItems(t *testing.T, d *db.DB) []review.Item {
	t.Helper()
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	var out []review.Item
	for _, it := range items {
		if it.Batch > 0 {
			out = append(out, it)
		}
	}
	return out
}

// TestBatchFlaggedStopsReviewerAndMine (design §7): 10 decided items
// with 4 rejected (40%, above the 0.3 threshold) flag the batch — the
// reviewer agent is refused on the batch's open items (they wait for
// the user), and a new mine run refuses to start: zero requests, zero
// rows, the exact stop message.
func TestBatchFlaggedStopsReviewerAndMine(t *testing.T) {
	root, cfg, d, m := batchEnv(t, 10)
	open := decideModelItems(t, d, 6, 4)

	batches, err := BatchQuality(d, cfg)
	if err != nil {
		t.Fatalf("BatchQuality: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("batches = %+v, want exactly 1", batches)
	}
	b := batches[0]
	if b.ID != 1 || b.Proposed != 20 || b.Approved != 6 || b.Rejected != 4 || b.Open != 10 {
		t.Fatalf("batch = %+v, want id 1, 20 proposed, 6 approved, 4 rejected, 10 open", b)
	}
	if !b.Flagged || b.Cleared {
		t.Fatalf("batch = %+v, want flagged, not cleared", b)
	}

	// The reviewer agent is refused for the batch's open items even
	// though they are model items: the machine-proposer shortcut must
	// not bypass the flag. They wait for the user.
	rcfg := cfg
	rcfg.ReviewerAgent = "reviewer"
	rcfg.ReviewFallbackMinutes = 15
	if err := review.MayDecide(d, rcfg, open[0], "reviewer", mineNow); err == nil {
		t.Fatal("MayDecide allowed the reviewer agent on a flagged batch's open item, want the refusal")
	} else if !strings.Contains(err.Error(), "batch 1 flagged") {
		t.Fatalf("refusal = %q, want it to name the flagged batch", err.Error())
	}

	// The flag holds the batch, not every item: an old batch-0 item
	// the age fallback already allows is not refused by it.
	it, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "batch0.key", Kind: "service", Value: "1", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed"}},
	}, mineNow.Add(-time.Hour))
	if err != nil {
		t.Fatalf("Propose batch-0 item: %v", err)
	}
	if err := review.MayDecide(d, rcfg, it, "reviewer", mineNow); err != nil {
		t.Fatalf("MayDecide refused a batch-0 item the age fallback allows: %v", err)
	}

	// A new mine run refuses to start while the batch is flagged and
	// not cleared — even though there is work to do: the grown
	// session would otherwise have been re-mined.
	appendSessionLine(t, root, "a.jsonl", strings.Repeat("a", 32),
		"11111111-0000-4000-8000-0000000000c1", "2026-01-02T09:07:00.000Z",
		"marker-a the session grew while the batch is flagged")
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if got := atomic.LoadInt32(&m.requests); got != 10 {
		t.Fatalf("server requests = %d, want 10 (the run sent nothing)", got)
	}
	if rep.Requests != 0 || rep.Sessions != 0 {
		t.Fatalf("run = %+v, want zero requests and zero rows", rep)
	}
	want := "batch 1 flagged (40% rejected); review it, then memorai mine clear 1"
	if rep.Stopped != want {
		t.Fatalf("Stopped = %q, want %q", rep.Stopped, want)
	}
	if rows := pass2Rows(t, d); len(rows) != 10 {
		t.Fatalf("pass2 rows = %d, want 10 (the refusal wrote nothing)", len(rows))
	}
}

// TestBatchClearRestores: mine clear stores pass2_cleared_<id> — the
// reviewer agent may decide the batch's open items again, and a new
// mine run starts again. An id that is not a stored batch is refused.
func TestBatchClearRestores(t *testing.T) {
	root, cfg, d, m := batchEnv(t, 10)
	open := decideModelItems(t, d, 6, 4)
	batches, err := BatchQuality(d, cfg)
	if err != nil {
		t.Fatalf("BatchQuality: %v", err)
	}
	if len(batches) != 1 || !batches[0].Flagged || batches[0].Cleared {
		t.Fatalf("batches = %+v, want the flagged, not-cleared batch before the clear", batches)
	}

	if err := SetCleared(d, 1); err != nil {
		t.Fatalf("SetCleared(1): %v", err)
	}
	if v, err := settingOf(d.SQL(), "pass2_cleared_1"); err != nil || v != "1" {
		t.Fatalf("setting pass2_cleared_1 = %q (err %v), want 1", v, err)
	}
	batches, err = BatchQuality(d, cfg)
	if err != nil {
		t.Fatalf("BatchQuality (after): %v", err)
	}
	if len(batches) != 1 || !batches[0].Flagged || !batches[0].Cleared {
		t.Fatalf("batches = %+v, want the flagged batch cleared", batches)
	}

	// The reviewer agent may decide the batch's open items again.
	rcfg := cfg
	rcfg.ReviewerAgent = "reviewer"
	rcfg.ReviewFallbackMinutes = 15
	if err := review.MayDecide(d, rcfg, open[0], "reviewer", mineNow); err != nil {
		t.Fatalf("MayDecide refused a cleared batch's open item: %v", err)
	}

	// An id that is not a stored batch is refused.
	for _, id := range []int{0, 2, 99} {
		if err := SetCleared(d, id); err == nil {
			t.Errorf("SetCleared(%d) succeeded, want the not-a-stored-batch refusal", id)
		}
	}

	// A new mine run starts again: the grown session is re-mined.
	appendSessionLine(t, root, "a.jsonl", strings.Repeat("a", 32),
		"11111111-0000-4000-8000-0000000000c2", "2026-01-02T09:08:00.000Z",
		"marker-a the session grew after the clear")
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if rep.Requests != 1 || rep.Summarized != 1 || rep.Stopped != "" {
		t.Fatalf("run after the clear = %+v, want the grown session re-mined, no stop", rep)
	}
	if got := atomic.LoadInt32(&m.requests); got != 11 {
		t.Errorf("server requests = %d, want 11 (10 + 1 re-mine)", got)
	}
}

// TestBatchBelowMinDecidedNotFlagged: below pass2_min_decided
// decisions the reject rate is too coarse to act on, and a rate at the
// threshold (not above it) does not flag either: the reviewer agent
// keeps its shortcut and a new mine run keeps running.
func TestBatchBelowMinDecidedNotFlagged(t *testing.T) {
	t.Run("below the minimum decisions", func(t *testing.T) {
		root, cfg, d, _ := batchEnv(t, 5)    // 10 items
		open := decideModelItems(t, d, 5, 4) // 9 decided, 44% rejected
		batches, err := BatchQuality(d, cfg)
		if err != nil {
			t.Fatalf("BatchQuality: %v", err)
		}
		if len(batches) != 1 || batches[0].Flagged {
			t.Fatalf("batches = %+v, want the 9-decided batch not flagged (min is 10)", batches)
		}
		rcfg := cfg
		rcfg.ReviewerAgent = "reviewer"
		rcfg.ReviewFallbackMinutes = 15
		if err := review.MayDecide(d, rcfg, open[0], "reviewer", mineNow); err != nil {
			t.Fatalf("MayDecide refused an unflagged batch's open item: %v", err)
		}
		// A new mine run keeps running: the grown session is
		// re-mined, no stop.
		appendSessionLine(t, root, "a.jsonl", strings.Repeat("a", 32),
			"11111111-0000-4000-8000-0000000000c3", "2026-01-02T09:09:00.000Z",
			"marker-a the session grew under an unflagged batch")
		c, err := model.New(cfg.Model, nil)
		if err != nil {
			t.Fatalf("model.New: %v", err)
		}
		rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
		if err != nil {
			t.Fatalf("Mine: %v", err)
		}
		if rep.Requests != 1 || rep.Stopped != "" {
			t.Fatalf("run = %+v, want the grown session re-mined, no stop", rep)
		}
	})
	t.Run("rate at the threshold does not flag", func(t *testing.T) {
		_, cfg, d, _ := batchEnv(t, 10)
		decideModelItems(t, d, 7, 3) // 30% rejected: not above 0.3
		batches, err := BatchQuality(d, cfg)
		if err != nil {
			t.Fatalf("BatchQuality: %v", err)
		}
		if len(batches) != 1 || batches[0].Flagged {
			t.Fatalf("batches = %+v, want the at-threshold batch not flagged", batches)
		}
	})
}
