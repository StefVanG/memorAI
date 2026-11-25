// The mined counts in the brief (phase 2, task 3): the brief's
// pending queue is split in two — the "Pending review" line counts
// only the items that wait for the user, and the mined candidates
// waiting on the reviewer agent get their own line, each printed
// only when its count is greater than zero. The decided section
// counts the mined decisions in one line per decider instead of
// listing them.
package recall

import (
	"strconv"
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// minedItem proposes a rule the backfill would propose (machine
// proposer, S1, session evidence) and fails the test on error.
func minedItem(t *testing.T, d *db.DB, key string) review.Item {
	t.Helper()
	it, err := review.ProposeRecord(d, store.Config{}, review.MinerProposer, records.Record{
		Kind: "rule", Key: key, Scope: "global",
		Text: "Always run the tests", SourceClass: "S1",
		Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "session", Summary: "the user said"}},
	}, now0)
	if err != nil {
		t.Fatalf("ProposeRecord %s: %v", key, err)
	}
	return it
}

// TestBriefMinedCounts: the two pending counts — the user's queue and
// the mined queue — are each printed only when greater than zero, and
// a decided mined item leaves the count as one line in the decided
// section, never listed.
func TestBriefMinedCounts(t *testing.T) {
	d := newDB(t)

	// An empty store: neither line is printed.
	b, err := Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	if strings.Contains(b, "Pending review:") {
		t.Fatalf("empty brief carries the pending line:\n%s", b)
	}
	if strings.Contains(b, "Mined candidates") {
		t.Fatalf("empty brief carries the mined line:\n%s", b)
	}

	// One user item (an agent's guess): the pending line counts it;
	// no mined line.
	_, err = review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "app.port", Kind: "service", Value: "9090", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed"}},
	}, now0)
	if err != nil {
		t.Fatalf("Propose (user item): %v", err)
	}
	b, err = Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	if !strings.Contains(b, "Pending review: 1") {
		t.Fatalf("brief lacks the pending count for the user item:\n%s", b)
	}
	if strings.Contains(b, "Mined candidates") {
		t.Fatalf("brief carries the mined line with no mined item:\n%s", b)
	}

	// A mined item: the mined line appears, the user's count is
	// unchanged — the mined queue is not the user's queue.
	minedIt := minedItem(t, d, "mined.style")
	b, err = Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	if !strings.Contains(b, "Pending review: 1") {
		t.Fatalf("brief's pending count changed with a mined item:\n%s", b)
	}
	if !strings.Contains(b, "Mined candidates with the reviewer agent: 1") {
		t.Fatalf("brief lacks the mined count:\n%s", b)
	}

	// The reviewer agent approves the mined item: the mined count
	// falls to zero, and the decided section counts it in one line
	// per decider — the item is never listed.
	if err := review.Approve(d, "codex", "checked the quote", minedIt.ID, now0); err != nil {
		t.Fatalf("Approve (mined): %v", err)
	}
	b, err = Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	if strings.Contains(b, "Mined candidates") {
		t.Fatalf("brief carries the mined line after the decision:\n%s", b)
	}
	if want := "mined: 1 approved, 0 rejected by codex"; !strings.Contains(b, want) {
		t.Fatalf("brief lacks the mined decision count line %q:\n%s", want, b)
	}
	if got := "rule-" + strconv.FormatInt(minedIt.ID, 10); strings.Contains(b, got) {
		t.Fatalf("brief lists the decided mined item %s instead of counting it:\n%s", got, b)
	}
	if !strings.Contains(b, "Pending review: 1") {
		t.Fatalf("brief lost the user's pending count:\n%s", b)
	}
}
