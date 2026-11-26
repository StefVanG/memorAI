package ledger

import (
	"testing"
	"time"
)

// levelNow is the clock the level tests freeze: every decision is
// placed against this instant, and no test touches the wall clock.
var levelNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

// levelPolicy is the policy the level tests run: N = 2, a clean
// window and a cooldown of 7 days each, counting from a month ago
// (ledger_since, the spec's Q2), and "codex" as the reviewer agent
// whose approvals count with a checked note (the spec's Q1).
func levelPolicy() Policy {
	return Policy{
		Threshold:   2,
		CleanWindow: 7 * 24 * time.Hour,
		Cooldown:    7 * 24 * time.Hour,
		Since:       levelNow.AddDate(0, 0, -30),
		Reviewer:    "codex",
	}
}

// levelBucket is a bucket no floor holds: an agent's note for a docs
// repo, nothing protected, nothing unknown.
var levelBucket = Bucket{
	Op: "add", Kind: "note", Source: "S3", Scope: "repo",
	RepoClass: "docs", Sensitivity: "normal", Proposer: "agent",
}

func userDecision(at time.Time) Decision {
	return Decision{State: "approved", DecidedBy: "user", DecidedAt: at}
}

func reviewerDecision(at time.Time, checked string) Decision {
	return Decision{State: "approved", DecidedBy: "codex", Checked: checked, DecidedAt: at}
}

func policyDecision(at time.Time) Decision {
	return Decision{State: "approved", DecidedBy: "policy", DecidedAt: at}
}

func noOpDecision(at time.Time) Decision {
	return Decision{State: "approved", DecidedBy: "user", DecidedAt: at, NoOp: true}
}

func rejectionDecision(at time.Time) Decision {
	return Decision{State: "rejected", DecidedBy: "user", DecidedAt: at}
}

// TestLevelThresholds (phase 4, task 2): the level is computed from
// the stored decisions alone (spec §4) — a clean approval is an
// approval at least the clean window old, not a no-op, not undone,
// whose row left the current view no earlier than the window, by the
// user or the reviewer agent with a checked note (policy never
// counts), after ledger_since itself included and strictly after the
// last reset and the cooldown an undo starts — and the levels follow
// the count: ask under N, trial under 2N, auto from 2N.
func TestLevelThresholds(t *testing.T) {
	d := 24 * time.Hour
	since := levelPolicy().Since
	cases := []struct {
		name  string
		pol   Policy
		ds    []Decision
		level string
		clean int
		need  int
		reset time.Time
		cool  time.Time
	}{
		{
			name:  "one clean user approval is ask",
			ds:    []Decision{userDecision(levelNow.Add(-8 * d))},
			level: "ask", clean: 1, need: 2,
		},
		{
			name:  "two clean user approvals are trial",
			ds:    []Decision{userDecision(levelNow.Add(-9 * d)), userDecision(levelNow.Add(-8 * d))},
			level: "trial", clean: 2, need: 4,
		},
		{
			name: "four clean user approvals are auto",
			ds: []Decision{
				userDecision(levelNow.Add(-11 * d)), userDecision(levelNow.Add(-10 * d)),
				userDecision(levelNow.Add(-9 * d)), userDecision(levelNow.Add(-8 * d)),
			},
			level: "auto", clean: 4, need: 4,
		},
		{
			name:  "an approval inside the clean window does not count",
			ds:    []Decision{userDecision(levelNow.Add(-6 * d))},
			level: "ask", clean: 0, need: 2,
		},
		{
			name:  "a reviewer approval without a checked note does not count",
			ds:    []Decision{userDecision(levelNow.Add(-9 * d)), reviewerDecision(levelNow.Add(-8*d), "")},
			level: "ask", clean: 1, need: 2,
		},
		{
			name:  "a reviewer approval with a checked note counts",
			ds:    []Decision{userDecision(levelNow.Add(-9 * d)), reviewerDecision(levelNow.Add(-8*d), "read the source")},
			level: "trial", clean: 2, need: 4,
		},
		{
			name:  "policy and no-op approvals do not count",
			ds:    []Decision{userDecision(levelNow.Add(-10 * d)), policyDecision(levelNow.Add(-9 * d)), noOpDecision(levelNow.Add(-8 * d))},
			level: "ask", clean: 1, need: 2,
		},
		{
			name: "an approval before ledger_since does not count",
			pol: Policy{
				Threshold:   2,
				CleanWindow: time.Hour,
				Since:       since,
				Reviewer:    "codex",
			},
			ds:    []Decision{userDecision(since.Add(-time.Hour))},
			level: "ask", clean: 0, need: 2,
		},
		{
			name: "a rejection after four approvals resets the bucket",
			ds: []Decision{
				userDecision(levelNow.Add(-29 * d)), userDecision(levelNow.Add(-28 * d)),
				userDecision(levelNow.Add(-27 * d)), userDecision(levelNow.Add(-26 * d)),
				rejectionDecision(levelNow.Add(-25 * d)),
			},
			level: "ask", clean: 0, need: 2, reset: levelNow.Add(-25 * d),
		},
		{
			name: "an undo resets the bucket and starts the cooldown",
			pol: Policy{
				Threshold:   2,
				CleanWindow: 7 * 24 * time.Hour,
				Cooldown:    2 * d,
				Since:       since,
				Reviewer:    "codex",
			},
			ds: []Decision{
				// Undone: the approval itself never counts, and the
				// undo is the reset.
				{State: "approved", DecidedBy: "user",
					DecidedAt: levelNow.Add(-30 * d), UndoneAt: levelNow.Add(-10 * d)},
				// Old enough to be clean, but inside the cooldown:
				// the cooldown, not the window, excludes it.
				userDecision(levelNow.Add(-9 * d)),
			},
			level: "ask", clean: 0, need: 2,
			reset: levelNow.Add(-10 * d), cool: levelNow.Add(-8 * d),
		},
		{
			name: "a row corrected inside the clean window does not count",
			ds: []Decision{{
				State: "approved", DecidedBy: "user",
				DecidedAt: levelNow.Add(-10 * d), LeftAt: levelNow.Add(-8 * d),
			}},
			level: "ask", clean: 0, need: 2,
		},
		{
			name: "a row corrected after the clean window counts",
			ds: []Decision{{
				State: "approved", DecidedBy: "user",
				DecidedAt: levelNow.Add(-10 * d), LeftAt: levelNow.Add(-2 * d),
			}},
			level: "ask", clean: 1, need: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pol := tc.pol
			if pol.Threshold == 0 {
				pol = levelPolicy()
			}
			st := Level(tc.ds, levelBucket, pol, levelNow)
			if st.Level != tc.level {
				t.Errorf("level = %q, want %q", st.Level, tc.level)
			}
			if st.Clean != tc.clean {
				t.Errorf("clean = %d, want %d", st.Clean, tc.clean)
			}
			if st.Need != tc.need {
				t.Errorf("need = %d, want %d", st.Need, tc.need)
			}
			if !st.LastReset.Equal(tc.reset) {
				t.Errorf("last reset = %v, want %v", st.LastReset, tc.reset)
			}
			if !st.CooldownEnd.Equal(tc.cool) {
				t.Errorf("cooldown end = %v, want %v", st.CooldownEnd, tc.cool)
			}
		})
	}
}

// TestLevelZeroCooldown (phase 4, review round 3, F2): a zero
// cooldown is a value — the undo still resets the bucket, but it
// starts no cooldown: CooldownEnd stays zero and LastReset is the
// undo's time.
func TestLevelZeroCooldown(t *testing.T) {
	pol := levelPolicy()
	pol.Cooldown = 0
	undoAt := levelNow.Add(-10 * 24 * time.Hour)
	ds := []Decision{{
		State: "approved", DecidedBy: "user",
		DecidedAt: levelNow.Add(-30 * 24 * time.Hour), UndoneAt: undoAt,
	}}
	st := Level(ds, levelBucket, pol, levelNow)
	if !st.CooldownEnd.IsZero() {
		t.Fatalf("cooldown end = %v, want zero (a zero cooldown starts nothing)", st.CooldownEnd)
	}
	if !st.LastReset.Equal(undoAt) {
		t.Fatalf("last reset = %v, want the undo's time %v", st.LastReset, undoAt)
	}
}

// TestLevelFloors (phase 4, task 2): the floors hold a bucket at ask
// no matter its history (spec §3) — the built-in floors in the order
// the spec lists them (a retraction is a deletion, the model output,
// the mined and the undo lesson, a protected path, an unknown repo
// role), a label the spec does not know, and the configured
// autonomy_floors — and a threshold below 1 turns the ledger off.
// A floored bucket trains nothing: its approvals never count.
func TestLevelFloors(t *testing.T) {
	base := levelBucket
	with := func(mutate func(*Bucket)) Bucket {
		b := base
		mutate(&b)
		return b
	}
	cases := []struct {
		name   string
		b      Bucket
		floors []string
		want   string
	}{
		{"no floor", base, nil, ""},
		{"a retraction is a deletion", with(func(b *Bucket) { b.Op = "retract" }), nil, "deletion"},
		{"model output is floored", with(func(b *Bucket) { b.Proposer = "model" }), nil, "model output"},
		{"mined is floored", with(func(b *Bucket) { b.Proposer = "mining" }), nil, "mined (the reviewer agent decides it)"},
		{"an undo lesson is floored", with(func(b *Bucket) { b.Proposer = "undo" }), nil, "undo lesson"},
		{"a protected path is floored", with(func(b *Bucket) { b.Sensitivity = "protected" }), nil, "protected path"},
		{"an edge to an unknown role is floored", with(func(b *Bucket) { b.RepoClass = "docs>unknown" }), nil, "unknown repo role"},
		{"an unknown scope repo is floored", with(func(b *Bucket) { b.RepoClass = "unknown" }), nil, "unknown repo role"},
		{"an unknown op is named", with(func(b *Bucket) { b.Op = "delete" }), nil, "unknown label op=delete"},
		{"an unknown kind is named", with(func(b *Bucket) { b.Kind = "memo" }), nil, "unknown label kind=memo"},
		{"an unknown source is named", with(func(b *Bucket) { b.Source = "S9" }), nil, "unknown label source=S9"},
		{"an unknown scope is named", with(func(b *Bucket) { b.Scope = "team" }), nil, "unknown label scope=team"},
		{"an unknown repo class is named", with(func(b *Bucket) { b.RepoClass = "weird" }), nil, "unknown label repo_class=weird"},
		{"an unknown sensitivity is named", with(func(b *Bucket) { b.Sensitivity = "hot" }), nil, "unknown label sensitivity=hot"},
		{"an unknown proposer is named", with(func(b *Bucket) { b.Proposer = "robot" }), nil, "unknown label proposer=robot"},
		{"the op floor wins over the proposer floor", with(func(b *Bucket) { b.Op = "retract"; b.Proposer = "model" }), nil, "deletion"},
		{"a configured floor is named", with(func(b *Bucket) { b.Kind = "rule" }), []string{"kind=rule"}, "autonomy_floors kind=rule"},
		{"a configured floor that does not match leaves the bucket", base, []string{"kind=rule"}, ""},
		{"a configured repo class floor matches", with(func(b *Bucket) { b.RepoClass = "site" }), []string{"repo_class=site"}, "autonomy_floors repo_class=site"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Floor(tc.b, tc.floors); got != tc.want {
				t.Errorf("Floor = %q, want %q", got, tc.want)
			}
		})
	}

	// The floor holds the level at ask and trains nothing: four
	// clean approvals in a rule bucket (the default floor) keep it
	// ask with nothing counted.
	pol := levelPolicy()
	pol.Floors = []string{"kind=rule"}
	rule := Bucket{Op: "add", Kind: "rule", Source: "S1", Scope: "global", RepoClass: "-", Sensitivity: "normal", Proposer: "agent"}
	ds := []Decision{
		userDecision(levelNow.AddDate(0, 0, -11)),
		userDecision(levelNow.AddDate(0, 0, -10)),
		userDecision(levelNow.AddDate(0, 0, -9)),
		userDecision(levelNow.AddDate(0, 0, -8)),
	}
	st := Level(ds, rule, pol, levelNow)
	if st.Level != "ask" || st.Clean != 0 || st.Need != 2 {
		t.Errorf("floored rule bucket = %s %d/%d, want ask 0/2 (a floor trains nothing)", st.Level, st.Clean, st.Need)
	}
	if st.Floor != "autonomy_floors kind=rule" {
		t.Errorf("floor = %q, want the configured rule floor", st.Floor)
	}

	// A threshold below 1 turns the ledger off: every bucket is
	// ask, and the ledger names it.
	off := levelPolicy()
	off.Threshold = 0
	st = Level([]Decision{userDecision(levelNow.AddDate(0, 0, -8))}, levelBucket, off, levelNow)
	if st.Level != "ask" || st.Floor != "ledger off" {
		t.Errorf("ledger off = %s (floor %q), want ask with the ledger off", st.Level, st.Floor)
	}
}
