// The MCP review_next tool (phase 2, task 3): the reviewer agent's
// batch entry point. It returns the oldest open items the client may
// decide now, each in full detail (review.Detail), capped at the
// limit — a mined candidate may be decided at once, a fresh user item
// waits for the user; a client that is not the configured reviewer
// agent gets the empty queue.
package mcpserver_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// minedProposal is the rule the mining backfill proposes: source
// class S1 (the user's own words, mined), one session evidence.
func minedProposal(key, text string) records.Record {
	return records.Record{
		Kind: "rule", Key: key, Scope: "global", Text: text,
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "session", Summary: "the user said", Quote: text}},
	}
}

// TestReviewNextBatch (review focus 4): the reviewer agent's
// memorai_review_next returns the oldest open items it may decide
// now, in full, capped at the limit — the mined candidates yes, the
// fresh user item never; a client that is not the reviewer agent gets
// the empty queue.
func TestReviewNextBatch(t *testing.T) {
	home, _, d := newEnv(t)
	setReviewerAgent(t, home, "codex")
	cs, ctx := connectAs(t, home, t.TempDir(), "codex", d)
	now := time.Now()

	// Three mined items (the backfill's machine proposer), then one
	// fresh user item (an agent's guess, which waits for the user).
	var minedIDs []int64
	for _, key := range []string{"mined.a", "mined.b", "mined.c"} {
		it, err := review.ProposeRecord(d, store.Config{}, review.MinerProposer,
			minedProposal(key, "Always run the tests in CI."), now)
		if err != nil {
			t.Fatalf("ProposeRecord %s: %v", key, err)
		}
		minedIDs = append(minedIDs, it.ID)
	}
	userIt, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "app.port", Kind: "service", Value: "9090", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("Propose (user item): %v", err)
	}

	// limit 2: the two oldest mined items, in full, oldest first —
	// the third mined item and the user item are not in the batch.
	text, isErr := callTool(t, ctx, cs, "memorai_review_next", map[string]any{"limit": 2})
	if isErr {
		t.Fatalf("review_next failed: %s", text)
	}
	id1 := "rule-" + strconv.FormatInt(minedIDs[0], 10)
	id2 := "rule-" + strconv.FormatInt(minedIDs[1], 10)
	if !strings.Contains(text, id1) || !strings.Contains(text, id2) {
		t.Errorf("review_next with limit 2 lacks %s or %s:\n%s", id1, id2, text)
	}
	if i1, i2 := strings.Index(text, id1), strings.Index(text, id2); i1 > i2 {
		t.Errorf("review_next is not oldest first: %s comes after %s", id1, id2)
	}
	id3 := "rule-" + strconv.FormatInt(minedIDs[2], 10)
	factID := "fact-" + strconv.FormatInt(userIt.ID, 10)
	if strings.Contains(text, id3) {
		t.Errorf("review_next with limit 2 carries the third item %s:\n%s", id3, text)
	}
	if strings.Contains(text, factID) {
		t.Errorf("review_next carried the user item %s (it waits for the user):\n%s", factID, text)
	}

	// The default limit (20) reaches the rest of the queue.
	all, isErr := callTool(t, ctx, cs, "memorai_review_next", nil)
	if isErr {
		t.Fatalf("review_next (default limit) failed: %s", all)
	}
	if !strings.Contains(all, id3) {
		t.Errorf("review_next with the default limit lacks %s:\n%s", id3, all)
	}
	if strings.Contains(all, factID) {
		t.Errorf("review_next carried the user item %s (it waits for the user):\n%s", factID, all)
	}

	// A client that is not the reviewer agent decides nothing.
	other, octx := connectAs(t, home, t.TempDir(), "other", d)
	none, isErr := callTool(t, octx, other, "memorai_review_next", nil)
	if isErr {
		t.Fatalf("review_next (non-reviewer) failed: %s", none)
	}
	if !strings.Contains(none, "no open items you may decide now") {
		t.Errorf("non-reviewer review_next = %q, want the empty queue", none)
	}
}
