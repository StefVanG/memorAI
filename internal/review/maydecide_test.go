// The MCP decision rule (phase 1, task 8, design §6): the user
// decides every item at any time through the CLI; an MCP client may
// decide only when it is the configured reviewer agent and the user
// is away — unattended mode on, or the item open at least
// review_fallback_minutes (0 disables the age fallback). Scope no
// longer matters for deciding. The proposer rule stays in
// review.Approve: the reviewer agent's own proposals always wait for
// the user.
package review

import (
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// mayDecideNow is the fixed clock of the decision-rule tests, in UTC.
var mayDecideNow = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

// reviewerConfig is the config the decision-rule tests run against:
// the client "reviewer" is the reviewer agent, the fallback is on.
func reviewerConfig(fallbackMinutes int) store.Config {
	return store.Config{ReviewerAgent: "reviewer", ReviewFallbackMinutes: fallbackMinutes}
}

// TestMayDecideRefusesTooYoungItem: the reviewer agent, an item 14
// minutes old, unattended off, fallback 15: refused. At exactly 15
// minutes old ("at least"), allowed.
func TestMayDecideRefusesTooYoungItem(t *testing.T) {
	d := newDB(t)
	cfg := reviewerConfig(15)

	young := mustPropose(t, d, store.Config{}, "mcp", proposedFact("young.key", "1", "guessed"), mayDecideNow.Add(-14*time.Minute))
	if err := MayDecide(d, cfg, young, "reviewer", mayDecideNow); err == nil {
		t.Fatal("MayDecide allowed a 14-minute-old item with the fallback at 15, want the refusal")
	} else if want := "memorai: this item waits for the user; the reviewer agent may decide it after 15 minutes or while the user is away"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}

	old := mustPropose(t, d, store.Config{}, "mcp", proposedFact("old.key", "1", "guessed"), mayDecideNow.Add(-15*time.Minute))
	if err := MayDecide(d, cfg, old, "reviewer", mayDecideNow); err != nil {
		t.Fatalf("MayDecide refused a 15-minute-old item with the fallback at 15: %v", err)
	}
}

// TestMayDecideUnattendedAllowsYoungItem: unattended on, an item 1
// minute old: allowed. Unattended expired (and the item still younger
// than the fallback): refused again.
func TestMayDecideUnattendedAllowsYoungItem(t *testing.T) {
	d := newDB(t)
	cfg := reviewerConfig(15)
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed"), mayDecideNow.Add(-time.Minute))

	if err := SetUnattended(d, mayDecideNow.Add(5*time.Minute), mayDecideNow); err != nil {
		t.Fatalf("SetUnattended: %v", err)
	}
	if err := MayDecide(d, cfg, it, "reviewer", mayDecideNow); err != nil {
		t.Fatalf("MayDecide refused a 1-minute-old item while unattended is on: %v", err)
	}
	// One second past the end time: the mode is off, and the item is
	// still younger than the 15-minute fallback.
	if err := MayDecide(d, cfg, it, "reviewer", mayDecideNow.Add(5*time.Minute+time.Second)); err == nil {
		t.Fatal("MayDecide allowed an item after the unattended mode expired")
	}
}

// TestMayDecideRefusesAnotherClient: a client that is not the
// reviewer agent is refused even when the item is old and unattended
// is on: the backup is one named client, not any session.
func TestMayDecideRefusesAnotherClient(t *testing.T) {
	d := newDB(t)
	cfg := reviewerConfig(15)
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed"), mayDecideNow.Add(-time.Hour))
	if err := SetUnattended(d, mayDecideNow.Add(time.Hour), mayDecideNow); err != nil {
		t.Fatalf("SetUnattended: %v", err)
	}
	if err := MayDecide(d, cfg, it, "other", mayDecideNow); err == nil {
		t.Fatal("MayDecide allowed a client that is not the reviewer agent")
	} else if want := "memorai: this item waits for the user; the reviewer agent may decide it after 15 minutes or while the user is away"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

// TestMayDecideRefusesWithoutReviewerAgent: reviewer_agent empty —
// the refusal names that the item waits for the user, without the
// reviewer-agent clause.
func TestMayDecideRefusesWithoutReviewerAgent(t *testing.T) {
	d := newDB(t)
	it := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed"), mayDecideNow.Add(-time.Hour))
	if err := SetUnattended(d, mayDecideNow.Add(time.Hour), mayDecideNow); err != nil {
		t.Fatalf("SetUnattended: %v", err)
	}
	for _, decider := range []string{"reviewer", "mcp"} {
		err := MayDecide(d, store.Config{ReviewFallbackMinutes: 15}, it, decider, mayDecideNow)
		if err == nil {
			t.Fatalf("MayDecide allowed %q with reviewer_agent empty", decider)
		}
		if want := "memorai: this item waits for the user"; err.Error() != want {
			t.Fatalf("error for %q = %q, want %q", decider, err, want)
		}
	}
}

// TestMayDecideRefusesWithFallbackZero: review_fallback_minutes 0
// turns the age fallback off: the reviewer agent is refused at any
// age while unattended is off, and allowed once it is on.
func TestMayDecideRefusesWithFallbackZero(t *testing.T) {
	d := newDB(t)
	cfg := reviewerConfig(0)
	old := mustPropose(t, d, store.Config{}, "mcp", proposedFact("app.port", "9090", "guessed"), mayDecideNow.Add(-100*time.Hour))

	if err := MayDecide(d, cfg, old, "reviewer", mayDecideNow); err == nil {
		t.Fatal("MayDecide allowed a 100-hour-old item with the fallback off")
	}
	if err := SetUnattended(d, mayDecideNow.Add(time.Hour), mayDecideNow); err != nil {
		t.Fatalf("SetUnattended: %v", err)
	}
	if err := MayDecide(d, cfg, old, "reviewer", mayDecideNow); err != nil {
		t.Fatalf("MayDecide refused the reviewer agent while unattended is on: %v", err)
	}
}

// TestMayDecideRefusesOwnProposal (phase 4, review round 1, C6): the
// reviewer agent's own item waits for the user on every permission
// path — unattended mode on, or the age fallback past — before the
// trial, unattended and age routes run, so the reviewer can neither
// approve nor reject it while it is its own: a rejection would reset
// the bucket, and an approval skips the proposer rule the user still
// has.
func TestMayDecideRefusesOwnProposal(t *testing.T) {
	d := newDB(t)
	cfg := reviewerConfig(15)
	want := waitsForUser(cfg).Error()

	t.Run("unattended on", func(t *testing.T) {
		it := mustPropose(t, d, store.Config{}, "reviewer", proposedFact("own.app.port", "9090", "guessed"), mayDecideNow.Add(-time.Minute))
		if err := SetUnattended(d, mayDecideNow.Add(time.Hour), mayDecideNow); err != nil {
			t.Fatalf("SetUnattended: %v", err)
		}
		// The approve route: MayDecide, the gate the review_approve
		// tool runs before its write.
		if err := MayDecide(d, cfg, it, "reviewer", mayDecideNow); err == nil {
			t.Fatal("MayDecide let the reviewer approve its own item while unattended is on")
		} else if err.Error() != want {
			t.Fatalf("error = %q, want the waits-for-user refusal %q", err, want)
		}
		// The reject route: the same gate, the review_reject tool.
		if err := MayDecide(d, cfg, it, "reviewer", mayDecideNow); err == nil {
			t.Fatal("MayDecide let the reviewer reject its own item while unattended is on")
		} else if err.Error() != want {
			t.Fatalf("error = %q, want the waits-for-user refusal %q", err, want)
		}
		// The proposer rule still refuses the approval itself.
		if err := Approve(d, "reviewer", "checked the notes", it.ID, mayDecideNow); err == nil {
			t.Fatal("Approve accepted the reviewer agent's own proposal")
		} else if want := "memorai: the proposer of a change cannot approve it"; err.Error() != want {
			t.Fatalf("Approve error = %q, want the proposer refusal %q", err, want)
		}
		got, gerr := Get(d, it.ID)
		if gerr != nil {
			t.Fatalf("Get: %v", gerr)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open (the refusal changes nothing)", got.State)
		}
	})

	t.Run("age fallback past", func(t *testing.T) {
		if err := ClearUnattended(d, mayDecideNow); err != nil {
			t.Fatalf("ClearUnattended: %v", err)
		}
		// One hour old, past the 15-minute fallback: the age route
		// would open the door — the own-proposal hold comes first.
		it := mustPropose(t, d, store.Config{}, "reviewer", proposedFact("own.app.timeout", "30s", "guessed"), mayDecideNow.Add(-time.Hour))
		if err := MayDecide(d, cfg, it, "reviewer", mayDecideNow); err == nil {
			t.Fatal("MayDecide let the reviewer decide its own item by age")
		} else if err.Error() != want {
			t.Fatalf("error = %q, want the waits-for-user refusal %q", err, want)
		}
	})
}

// TestWaitsForUserWording: the refusal says the waiting route in
// human-readable form — "1 minute" when the fallback is 1, the age
// clause left out entirely when the fallback is off (0), "N minutes"
// otherwise.
func TestWaitsForUserWording(t *testing.T) {
	for _, tc := range []struct {
		fallback int
		want     string
	}{
		{0, "memorai: this item waits for the user; the reviewer agent may decide it while the user is away"},
		{1, "memorai: this item waits for the user; the reviewer agent may decide it after 1 minute or while the user is away"},
		{15, "memorai: this item waits for the user; the reviewer agent may decide it after 15 minutes or while the user is away"},
	} {
		cfg := reviewerConfig(tc.fallback)
		err := waitsForUser(cfg)
		if err.Error() != tc.want {
			t.Errorf("fallback %d: error = %q, want %q", tc.fallback, err, tc.want)
		}
	}
}
