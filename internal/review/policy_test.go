// The trial and auto levels of the autonomy ledger (phase 4, task
// 3, spec §4): a bucket that has earned N clean approvals (trial)
// lets the configured reviewer agent decide its new proposals at
// once, the way it decides the mined ones; at 2N (auto) the new
// proposals apply alone with the decider policy — the change the
// store sees, the audit row that finds it, the checked note that
// names the rule that allowed it, and the user's undo route intact.
// The floors hold through both levels: a floored bucket never
// applies alone, and the reviewer agent's own proposal never does
// either.
package review

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/store"
)

// policyNow is the fixed clock of the trial/auto tests, in UTC.
var policyNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

// policyCfg is the config the trial/auto tests run against (the
// brief's numbers): 2 clean approvals take a bucket to trial, 4 to
// auto, the clean window is one day, the reviewer agent is codex,
// and the age fallback stays at 15 minutes for the pre-migration
// item's rules.
func policyCfg() store.Config {
	return store.Config{
		GraduationThreshold:   2,
		CleanWindowDays:       1,
		ReviewerAgent:         "codex",
		ReviewFallbackMinutes: 15,
	}
}

// moveLedgerSince moves ledger_since, the ledger's counting start
// (the spec's Q2), back before the test's approvals: a fresh
// database stamps the setting with the migration time, not the
// test's clock. The write goes through d.Write like every other,
// with its audit event.
func moveLedgerSince(t *testing.T, d *db.DB) {
	t.Helper()
	const since = "2026-01-01T00:00:00Z"
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE settings SET value=? WHERE key='ledger_since'`, since); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "set", Table: "settings", RecordID: "ledger_since",
			After: `{"value":"` + since + `"}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("move ledger_since: %v", err)
	}
}

// policyNote is an S3 agent note for the ledger tests.
func policyNote(key, scope string) records.Record {
	return records.Record{
		Kind: "note", Key: key, Scope: scope, Text: "a note for the ledger test",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}
}

// cleanApprovals queues n S3 notes proposed by proposer in scope and
// approves them as the user, two days before policyNow — past the
// one-day clean window, so every one of them counts as clean at
// policyNow.
func cleanApprovals(t *testing.T, d *db.DB, cfg store.Config, proposer, keyPrefix, scope string, n int) {
	t.Helper()
	t0 := policyNow.AddDate(0, 0, -2)
	for i := 1; i <= n; i++ {
		key := keyPrefix + strconv.Itoa(i)
		it, err := ProposeRecord(d, cfg, proposer, policyNote(key, scope), t0)
		if err != nil {
			t.Fatalf("ProposeRecord (%s): %v", key, err)
		}
		if err := Approve(d, "user", "checked", it.ID, t0); err != nil {
			t.Fatalf("Approve (%s): %v", key, err)
		}
	}
}

// setItemBucket moves the item's stored bucket to bucket ("" for a
// pre-migration row) outside the proposal path: the ledger tests
// simulate a row that carries no bucket.
func setItemBucket(t *testing.T, d *db.DB, id int64, bucket string) {
	t.Helper()
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE review_items SET bucket=? WHERE id=?`, bucket, id); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "set", Table: "review_items", RecordID: strconv.FormatInt(id, 10),
			After: `{"bucket":"` + bucket + `"}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("set item bucket: %v", err)
	}
}

// TestTrialReviewerAtOnce (phase 4, task 3): a bucket at trial lets
// the reviewer agent decide a new proposal in it at once — no
// unattended mode, no age — but its own proposal keeps today's
// rules (a rejection would reset the bucket), and an item without a
// bucket (pre-migration) keeps today's rules exactly.
func TestTrialReviewerAtOnce(t *testing.T) {
	d := newDB(t)
	cfg := policyCfg()
	moveLedgerSince(t, d)
	root := t.TempDir()
	docsID := roleFixtureRepo(t, d, root, "docs", "docs", "docs", map[string]string{
		"readme.md": "the docs\n",
	})
	scope := "repo:" + docsID

	// With only 1 clean approval the bucket is at ask: the
	// reviewer's decision waits for the user, as today.
	cleanApprovals(t, d, cfg, "mcp", "trial.a", scope, 1)
	it1, err := ProposeRecord(d, cfg, "mcp", policyNote("trial.wait", scope), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord (one approval): %v", err)
	}
	if err := MayDecide(d, cfg, it1, "codex", policyNow); err == nil {
		t.Fatal("MayDecide let the reviewer decide with 1 approval, want the waits-for-user refusal")
	} else if want := waitsForUser(cfg).Error(); err.Error() != want {
		t.Fatalf("error = %q, want the waits-for-user refusal %q", err, want)
	}

	// A second clean approval takes the bucket to trial: a third
	// note, 0 minutes old, unattended off, is decided by the
	// reviewer at once.
	cleanApprovals(t, d, cfg, "mcp", "trial.b", scope, 1)
	it2, err := ProposeRecord(d, cfg, "mcp", policyNote("trial.three", scope), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord (third note): %v", err)
	}
	if it2.Bucket != "add|note|S3|repo|docs|normal|agent" {
		t.Fatalf("bucket = %q, want the docs note bucket", it2.Bucket)
	}
	if err := MayDecide(d, cfg, it2, "codex", policyNow); err != nil {
		t.Fatalf("MayDecide refused a trial-bucket item at once: %v", err)
	}

	// A note proposed by the reviewer itself is not decided at
	// once: a rejection would reset the bucket, so the reviewer's
	// own proposal keeps today's rules (it waits for the user).
	it3, err := ProposeRecord(d, cfg, "codex", policyNote("trial.own", scope), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord (codex note): %v", err)
	}
	if err := MayDecide(d, cfg, it3, "codex", policyNow); err == nil {
		t.Fatal("MayDecide let the reviewer decide its own trial-bucket proposal at once")
	} else if want := waitsForUser(cfg).Error(); err.Error() != want {
		t.Fatalf("error = %q, want the waits-for-user refusal %q", err, want)
	}

	// An item without a bucket (a row from before migration 12)
	// follows today's rules exactly: a fresh item waits, and the
	// 15-minute age fallback opens the door, as before.
	it4, err := ProposeRecord(d, cfg, "mcp", policyNote("trial.legacy", scope), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord (legacy): %v", err)
	}
	setItemBucket(t, d, it4.ID, "")
	it4, err = Get(d, it4.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if err := MayDecide(d, cfg, it4, "codex", policyNow); err == nil {
		t.Fatal("MayDecide let the reviewer decide a bucketless fresh item at once")
	}
	if err := MayDecide(d, cfg, it4, "codex", policyNow.Add(16*time.Minute)); err != nil {
		t.Fatalf("MayDecide refused a bucketless item past the 15-minute fallback: %v", err)
	}
}

// TestPolicyAppliesInAuto (phase 4, task 3): 4 clean user approvals
// take the bucket to auto, and the 5th proposal is applied alone:
// the item comes back approved by policy with the rule that allowed
// it, the record is current, and the audit carries the approval
// with actor policy — the change made alone is findable, and the
// undo will find its row.
func TestPolicyAppliesInAuto(t *testing.T) {
	d := newDB(t)
	cfg := policyCfg()
	moveLedgerSince(t, d)
	root := t.TempDir()
	docsID := roleFixtureRepo(t, d, root, "docs", "docs", "docs", map[string]string{
		"readme.md": "the docs\n",
	})
	scope := "repo:" + docsID

	cleanApprovals(t, d, cfg, "mcp", "auto.one", scope, 4)

	it, err := ProposeRecord(d, cfg, "mcp", policyNote("auto.five", scope), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord (fifth note): %v", err)
	}
	if it.State != "approved" || it.DecidedBy != "policy" {
		t.Fatalf("item state %q decided_by %q, want approved by policy", it.State, it.DecidedBy)
	}
	if !strings.HasPrefix(it.Checked, "ledger: auto, 4 clean approvals since") {
		t.Fatalf("checked note %q does not name the rule that allowed it", it.Checked)
	}
	cur, err := records.CurrentRow(d.SQL(), "note", "auto.five", scope)
	if err != nil {
		t.Fatalf("records.CurrentRow: %v", err)
	}
	if cur.Row == 0 || cur.Text != "a note for the ledger test" {
		t.Fatalf("current row %d %q, want the applied note", cur.Row, cur.Text)
	}
	rows, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	id := strconv.FormatInt(it.ID, 10)
	var found bool
	for _, r := range rows {
		if r.Table == "review_items" && r.Op == "approve" && r.Actor == "policy" && r.RecordID == id {
			found = true
		}
	}
	if !found {
		t.Fatal("the audit has no approve event with actor policy for the item")
	}
}

// TestPolicyFloors (phase 4, task 3, the phase's review focus): the
// floors hold through auto — each of these, with 4 clean approvals
// in its own bucket, leaves the 5th proposal open: a memorai-model
// record, the reviewer agent's own proposal, a .env evidence fact,
// a live_config_dirs home file, a kind=rule bucket, and a
// retraction.
func TestPolicyFloors(t *testing.T) {
	cfg := policyCfg()
	cfg.AutonomyFloors = []string{"kind=rule"}
	t0 := policyNow.AddDate(0, 0, -2)

	assertOpen := func(t *testing.T, it Item, why string) {
		t.Helper()
		if it.State != "open" {
			t.Fatalf("item %d state %q, want open (%s)", it.ID, it.State, why)
		}
	}

	t.Run("model", func(t *testing.T) {
		d := newDB(t)
		moveLedgerSince(t, d)
		cleanApprovals(t, d, cfg, "memorai-model", "floor.model", "global", 4)
		it, err := ProposeRecord(d, cfg, "memorai-model", policyNote("floor.model5", "global"), policyNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		assertOpen(t, it, "model output is a built-in floor")
	})

	t.Run("reviewer proposal", func(t *testing.T) {
		d := newDB(t)
		moveLedgerSince(t, d)
		cleanApprovals(t, d, cfg, "mcp", "floor.rev", "global", 4)
		it, err := ProposeRecord(d, cfg, "codex", policyNote("floor.rev5", "global"), policyNow)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		assertOpen(t, it, "the reviewer agent's own proposal never applies alone")
	})

	t.Run("protected env fact", func(t *testing.T) {
		d := newDB(t)
		moveLedgerSince(t, d)
		root := t.TempDir()
		appID := roleFixtureRepo(t, d, root, "app", "app", "service", map[string]string{
			".env": "FOO=bar\n",
		})
		fact := func(key string) facts.Fact {
			return facts.Fact{
				Key: key, Kind: "service", Value: "8080", SourceClass: "S3",
				Evidence: []facts.Evidence{{
					SourceClass: "S3", Kind: "repo_file", RepoID: appID, RelPath: ".env",
					LineStart: 1, ObservedAt: policyNow.UTC().Format(time.RFC3339),
					Summary: "the .env file", Quote: "FOO=bar",
				}},
			}
		}
		for i := 1; i <= 4; i++ {
			key := "floor.env" + strconv.Itoa(i)
			it, err := Propose(d, cfg, "mcp", fact(key), t0)
			if err != nil {
				t.Fatalf("Propose (%s): %v", key, err)
			}
			if err := Approve(d, "user", "checked", it.ID, t0); err != nil {
				t.Fatalf("Approve (%s): %v", key, err)
			}
		}
		it, err := Propose(d, cfg, "mcp", fact("floor.env5"), policyNow)
		if err != nil {
			t.Fatalf("Propose (fifth): %v", err)
		}
		assertOpen(t, it, "a protected path is a built-in floor")
	})

	t.Run("protected live config home file", func(t *testing.T) {
		d := newDB(t)
		moveLedgerSince(t, d)
		userHome := t.TempDir()
		t.Setenv("HOME", userHome)
		live := filepath.Join(userHome, "liveconf")
		if err := os.MkdirAll(live, 0o755); err != nil {
			t.Fatalf("mkdir liveconf: %v", err)
		}
		if err := os.WriteFile(filepath.Join(live, "app.toml"), []byte("a = 1\n"), 0o644); err != nil {
			t.Fatalf("write app.toml: %v", err)
		}
		lcfg := cfg
		lcfg.LiveConfigDirs = []string{live}
		fact := func(key string) facts.Fact {
			return facts.Fact{
				Key: key, Kind: "service", Value: "8080", SourceClass: "S3",
				Evidence: []facts.Evidence{{
					SourceClass: "S3", Kind: "home_file", RelPath: "liveconf/app.toml",
					ObservedAt: policyNow.UTC().Format(time.RFC3339),
					Summary:    "the live config", Quote: "a = 1",
				}},
			}
		}
		for i := 1; i <= 4; i++ {
			key := "floor.live" + strconv.Itoa(i)
			it, err := Propose(d, lcfg, "mcp", fact(key), t0)
			if err != nil {
				t.Fatalf("Propose (%s): %v", key, err)
			}
			if err := Approve(d, "user", "checked", it.ID, t0); err != nil {
				t.Fatalf("Approve (%s): %v", key, err)
			}
		}
		it, err := Propose(d, lcfg, "mcp", fact("floor.live5"), policyNow)
		if err != nil {
			t.Fatalf("Propose (fifth): %v", err)
		}
		assertOpen(t, it, "a live-config file is a protected path")
	})

	t.Run("configured floor kind=rule", func(t *testing.T) {
		d := newDB(t)
		moveLedgerSince(t, d)
		rule := func(key string) records.Record {
			return records.Record{
				Kind: "rule", Key: key, Scope: "global", Text: "keep the replies short",
				SourceClass: "S3",
				Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
			}
		}
		for i := 1; i <= 4; i++ {
			key := "floor.rule" + strconv.Itoa(i)
			it, err := ProposeRecord(d, cfg, "mcp", rule(key), t0)
			if err != nil {
				t.Fatalf("ProposeRecord (%s): %v", key, err)
			}
			if err := Approve(d, "user", "checked", it.ID, t0); err != nil {
				t.Fatalf("Approve (%s): %v", key, err)
			}
		}
		it, err := ProposeRecord(d, cfg, "mcp", rule("floor.rule5"), policyNow)
		if err != nil {
			t.Fatalf("ProposeRecord (fifth): %v", err)
		}
		assertOpen(t, it, "kind=rule is the default configured floor")
	})

	t.Run("retraction", func(t *testing.T) {
		d := newDB(t)
		moveLedgerSince(t, d)
		retract := func(key string) records.Record {
			return records.Record{
				Kind: "note", Key: key, Scope: "global", Text: "1.22",
				Status: "retracted", WhyChanged: "the source line changed", SourceClass: "S2",
				Evidence: []facts.Evidence{{SourceClass: "S2", Kind: "statement", Summary: "the source line changed"}},
			}
		}
		for i := 1; i <= 5; i++ {
			key := "floor.ret" + strconv.Itoa(i)
			base := records.Record{
				Kind: "note", Key: key, Scope: "global", Text: "1.22", SourceClass: "S1",
				Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
			}
			if _, _, err := records.Add(d, "cli", base, t0); err != nil {
				t.Fatalf("records.Add (%s): %v", key, err)
			}
		}
		for i := 1; i <= 4; i++ {
			key := "floor.ret" + strconv.Itoa(i)
			it, err := ProposeRecord(d, cfg, "mcp", retract(key), t0)
			if err != nil {
				t.Fatalf("ProposeRecord (retraction %s): %v", key, err)
			}
			if err := Approve(d, "user", "checked", it.ID, t0); err != nil {
				t.Fatalf("Approve (retraction %s): %v", key, err)
			}
		}
		it, err := ProposeRecord(d, cfg, "mcp", retract("floor.ret5"), policyNow)
		if err != nil {
			t.Fatalf("ProposeRecord (fifth): %v", err)
		}
		assertOpen(t, it, "a retraction is a deletion: a built-in floor")
	})
}

// TestPolicyApplyFailsOpen (phase 4, task 3, the phase's review
// focus 3): a policy approval that fails after it wrote leaves only
// the open proposal and its audit event committed — the change and
// the approval's events roll back with the savepoint, and the
// proposal succeeds: the approval's error is dropped. The hook-ran
// assertion pins the failure to the point after the change write, so
// the rollback assertions hold for that point and not for an early
// return before it (phase 4, review round 1, C9); the audit
// assertions cover every table, not just review_items (phase 4,
// review round 3, C9).
func TestPolicyApplyFailsOpen(t *testing.T) {
	d := newDB(t)
	cfg := policyCfg()
	moveLedgerSince(t, d)
	cleanApprovals(t, d, cfg, "mcp", "fails.one", "global", 4)

	hookRan := false
	afterPolicyWrite = func() error {
		hookRan = true
		return errors.New("the write failed after it touched the store")
	}
	t.Cleanup(func() { afterPolicyWrite = nil })

	var evBefore int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM evidence`).Scan(&evBefore); err != nil {
		t.Fatalf("count evidence: %v", err)
	}
	// The highest audit id before the call: the proposal's propose
	// event must be the only new row after it, in any table (phase 4,
	// review round 3, C9).
	var auditBefore int64
	if err := d.SQL().QueryRow(`SELECT COALESCE(MAX(id), 0) FROM audit`).Scan(&auditBefore); err != nil {
		t.Fatalf("max audit id: %v", err)
	}

	it, err := ProposeRecord(d, cfg, "mcp", policyNote("fails.five", "global"), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord returned an error, want the proposal to succeed: %v", err)
	}
	if !hookRan {
		t.Fatal("afterPolicyWrite never ran: the rollback assertions would hold for an early return, not a failed write")
	}
	if it.State != "open" {
		t.Fatalf("item state = %q, want open (the failed approval rolls back)", it.State)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM records WHERE kind='note' AND key='fails.five'`).Scan(&n); err != nil {
		t.Fatalf("count records: %v", err)
	}
	if n != 0 {
		t.Fatalf("records has %d rows for the key, want none (the change is rolled back)", n)
	}
	var evAfter int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM evidence`).Scan(&evAfter); err != nil {
		t.Fatalf("count evidence (after): %v", err)
	}
	if evAfter != evBefore {
		t.Fatalf("evidence rows %d -> %d, want none added (the change's evidence rolls back)", evBefore, evAfter)
	}
	// The proposal's propose event is the only new audit row of the
	// whole call, in any table: the failed approval's events rolled
	// back with the savepoint (phase 4, review round 3, C9).
	rows, err := d.SQL().Query(`SELECT id, tbl, op, actor, record_id FROM audit WHERE id > ? ORDER BY id`, auditBefore)
	if err != nil {
		t.Fatalf("new audit rows: %v", err)
	}
	var newRows []string
	for rows.Next() {
		var id int64
		var tbl, op, actor, recordID string
		if err := rows.Scan(&id, &tbl, &op, &actor, &recordID); err != nil {
			rows.Close()
			t.Fatalf("scan new audit rows: %v", err)
		}
		newRows = append(newRows, tbl+" "+op+" "+actor+" "+recordID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("new audit rows: %v", err)
	}
	want := "review_items propose mcp " + strconv.FormatInt(it.ID, 10)
	if len(newRows) != 1 || newRows[0] != want {
		t.Fatalf("new audit rows = %v, want [%s] only (the failed approval's events roll back)", newRows, want)
	}
	// The stored item is still open, reloaded from the store.
	got, err := Get(d, it.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.State != "open" {
		t.Fatalf("stored item state = %q, want open (the failed approval rolls back)", got.State)
	}
}

// TestBucketStateZeroCleanWindow (phase 4, review round 1, F2): the
// config values are used as loaded — an explicit clean_window_days 0
// makes an approval clean at once, while the key absent from the
// config keeps the default 7-day window, so the same approval does
// not count. The default is applied by LoadConfig for an absent key,
// never by the ledger for a zero.
func TestBucketStateZeroCleanWindow(t *testing.T) {
	d := newDB(t)
	moveLedgerSince(t, d)
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	// A config without the key: LoadConfig restores the default 7.
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.CleanWindowDays != 7 {
		t.Fatalf("CleanWindowDays = %d, want the default 7 for an absent key", cfg.CleanWindowDays)
	}
	cfg.GraduationThreshold = 2
	it, err := ProposeRecord(d, cfg, "mcp", policyNote("bw.zero", "global"), policyNow)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	if err := Approve(d, "user", "checked", it.ID, policyNow); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	st, err := BucketState(d.SQL(), cfg, it.Bucket, policyNow)
	if err != nil {
		t.Fatalf("BucketState (default window): %v", err)
	}
	if st.Clean != 0 {
		t.Fatalf("clean = %d with the 7-day window, want 0 (the approval made now is not 7 days old)", st.Clean)
	}
	zero := cfg
	zero.CleanWindowDays = 0
	st, err = BucketState(d.SQL(), zero, it.Bucket, policyNow)
	if err != nil {
		t.Fatalf("BucketState (zero window): %v", err)
	}
	if st.Clean != 1 {
		t.Fatalf("clean = %d with clean_window_days 0, want 1 (an approval made now is clean at once)", st.Clean)
	}
}
