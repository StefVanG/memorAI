package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// setLedgerSince moves the ledger_since setting (spec Q2) so the
// fixture's times sit after it: a fresh database stamps the setting
// with the migration's wall clock, not the test's injected one.
func setLedgerSince(t *testing.T, d *db.DB, s string) {
	t.Helper()
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE settings SET value=? WHERE key='ledger_since'`, s); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "set", Table: "settings", RecordID: "ledger_since",
			After: fmt.Sprintf(`{"value":%q}`, s),
		}}, nil
	})
	if err != nil {
		t.Fatalf("move ledger_since: %v", err)
	}
}

// cliRunOut runs the CLI with the injected clock and returns the
// captured stdout, failing the test on a non-zero exit.
func cliRunOut(t *testing.T, args []string, now time.Time) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
		t.Fatalf("memorai %v exited %d: %s", args, rc, errOut.String())
	}
	return out.String()
}

// autoNoteBucket brings one note bucket to auto with four clean user
// approvals, proposed and approved at seed (older than the 7-day
// clean window, so they count as clean at now): the next agent note
// of the class in that scope then applies alone.
func autoNoteBucket(t *testing.T, d *db.DB, cfg store.Config, prefix, scope string, seed time.Time, change bool) {
	t.Helper()
	for i := 1; i <= 4; i++ {
		key := prefix + strconv.Itoa(i)
		if change {
			if _, _, err := records.Add(d, "cli", records.Record{
				Kind: "note", Key: key, Scope: scope, Text: "the old text", SourceClass: "S1",
				Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
			}, seed); err != nil {
				t.Fatalf("records.Add (%s): %v", key, err)
			}
		}
		it, err := review.ProposeRecord(d, cfg, "mcp", records.Record{
			Kind: "note", Key: key, Scope: scope,
			Text: "the first text", SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}, seed)
		if err != nil {
			t.Fatalf("ProposeRecord (%s): %v", key, err)
		}
		cliRunOut(t, []string{"approve", it.Target + "-" + strconv.FormatInt(it.ID, 10)}, seed)
	}
}

// TestSummaryDoneAlone (phase 4, task 5): the summary reports the
// changes the ledger applied alone — under "Done alone:", each with
// the id, the old -> new values ((new) for a first version), the
// evidence summary and the rule that allowed it — after "Needs your
// eye:" and before the change lines and the reviewer section, which
// no longer lists the policy items; an undone item keeps its line and
// carries the (undone) mark; a store with no alone changes is quiet
// about them.
func TestSummaryDoneAlone(t *testing.T) {
	home, repoPath, realNow := mainEnv(t)
	d := openDB(t, home)
	setLedgerSince(t, d, "2026-01-01T00:00:00Z")

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.GraduationThreshold = 2
	cfg.CleanWindowDays = 0
	cfg.ReviewerAgent = "codex"
	cfg.ReviewFallbackMinutes = 0
	writeConfigFile(t, home, cfg)

	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	repoID, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	scope := "repo:" + repoID
	note := func(key, scope, text string) records.Record {
		return records.Record{
			Kind: "note", Key: key, Scope: scope, Text: text, SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}
	}

	// Two buckets to auto — the add class (first versions) and the
	// change class (superseded ones): four clean user approvals each,
	// seeded older than the clean window so they count as clean at
	// now — then the next of each applies alone: the new note and a
	// change of a seeded record.
	seed := now.AddDate(0, 0, -8)
	autoNoteBucket(t, d, cfg, "sum.add.", scope, seed, false)
	autoNoteBucket(t, d, cfg, "sum.chg.", scope, seed, true)
	newIt, err := review.ProposeRecord(d, cfg, "mcp", note("sum.alone.new", scope, "the new alone note"), now)
	if err != nil {
		t.Fatalf("ProposeRecord (alone new): %v", err)
	}
	if newIt.State != "approved" || newIt.DecidedBy != "policy" {
		t.Fatalf("alone new note = %s/%s, want approved by policy", newIt.State, newIt.DecidedBy)
	}
	chgIt, err := review.ProposeRecord(d, cfg, "mcp", note("sum.chg.1", scope, "the policy change"), now)
	if err != nil {
		t.Fatalf("ProposeRecord (alone change): %v", err)
	}
	if chgIt.State != "approved" || chgIt.DecidedBy != "policy" {
		t.Fatalf("alone change = %s/%s, want approved by policy", chgIt.State, chgIt.DecidedBy)
	}
	// The new note is undone: its line keeps its place, marked.
	cliRunOut(t, []string{"undo", "note-" + strconv.FormatInt(newIt.ID, 10), "--reason", "the note was wrong"}, now)
	// An open global note past review_max_age_days: "Needs your eye:"
	// (global, so its ask-level bucket keeps it open).
	oldIt, err := review.ProposeRecord(d, cfg, "mcp", note("sum.old", "global", "waiting a long time"), now.AddDate(0, 0, -30))
	if err != nil {
		t.Fatalf("ProposeRecord (old): %v", err)
	}
	if oldIt.State != "open" {
		t.Fatalf("old note state %q, want open", oldIt.State)
	}
	// A reviewer-agent decision in the window: the reviewer section
	// is not empty, and the policy items must not be in it.
	codexIt, err := review.ProposeRecord(d, cfg, "mcp", note("sum.codex", "global", "a global note"), now)
	if err != nil {
		t.Fatalf("ProposeRecord (codex): %v", err)
	}
	if err := review.Approve(d, "codex", "read the source", codexIt.ID, now); err != nil {
		t.Fatalf("Approve (codex): %v", err)
	}

	s := cliRunOut(t, []string{"summary"}, now)

	// The order: Needs your eye, Done alone, the change lines, the
	// reviewer section, the doctor line. The anchor change line is
	// the codex approval's audit event, the newest one in the window.
	idxEye := strings.Index(s, "Needs your eye:")
	idxDone := strings.Index(s, "Done alone:")
	idxChange := strings.Index(s, "set note sum.codex: a global note")
	idxDecided := strings.Index(s, "Decided for you by the reviewer agent:")
	idxDoctor := strings.Index(s, "doctor:")
	for name, i := range map[string]int{"Needs your eye:": idxEye, "Done alone:": idxDone, "change lines": idxChange, "decided section": idxDecided, "doctor line": idxDoctor} {
		if i < 0 {
			t.Fatalf("summary lacks %s:\n%s", name, s)
		}
	}
	if !(idxEye < idxDone && idxDone < idxChange && idxChange < idxDecided && idxDecided < idxDoctor) {
		t.Fatalf("summary sections out of order (eye %d, done %d, change %d, decided %d, doctor %d):\n%s",
			idxEye, idxDone, idxChange, idxDecided, idxDoctor, s)
	}

	// The Done alone section: both policy lines, (new) -> text and
	// old -> new, each with the evidence summary and the rule that
	// allowed it; the undone item carries the mark.
	done := s[idxDone:idxChange]
	newID := "note-" + strconv.FormatInt(newIt.ID, 10)
	chgID := "note-" + strconv.FormatInt(chgIt.ID, 10)
	rule := "[ledger: auto, 4 clean approvals since 2026-01-01]"
	if want := newID + " (new) -> the new alone note (mined from a session) " + rule + " (undone)"; !strings.Contains(done, want) {
		t.Fatalf("Done alone section lacks the undone new-note line:\n%s", done)
	}
	if want := chgID + " the first text -> the policy change (mined from a session) " + rule; !strings.Contains(done, want) {
		t.Fatalf("Done alone section lacks the old -> new change line:\n%s", done)
	}

	// The reviewer section no longer lists the policy items: it
	// carries the codex decision and names the undo to reverse one.
	dec := s[idxDecided:idxDoctor]
	if want := "note-" + strconv.FormatInt(codexIt.ID, 10) + " approved by codex"; !strings.Contains(dec, want) {
		t.Fatalf("reviewer section lacks the codex line:\n%s", dec)
	}
	for _, id := range []string{newID, chgID} {
		if strings.Contains(dec, id+" ") {
			t.Fatalf("reviewer section lists the policy item %s:\n%s", id, dec)
		}
	}
	if !strings.Contains(dec, `To reverse an approval: memorai undo <id> --reason "<why>"`) {
		t.Fatalf("reviewer section lacks the undo closing line:\n%s", dec)
	}

	// Quiet when there are none.
	t.Run("quiet", func(t *testing.T) {
		home2 := t.TempDir()
		t.Setenv("MEMORAI_HOME", home2)
		s2 := cliRunOut(t, []string{"init"}, realNow)
		_ = s2
		s2 = cliRunOut(t, []string{"summary"}, realNow)
		for _, hdr := range []string{"Needs your eye:", "Done alone:", "Decided for you by the reviewer agent:"} {
			if strings.Contains(s2, hdr) {
				t.Fatalf("quiet summary carries %q:\n%s", hdr, s2)
			}
		}
		if !strings.Contains(s2, "doctor:") {
			t.Fatalf("quiet summary lacks the doctor line:\n%s", s2)
		}
	})
}

// ledgerTestEnv is the acceptance-test 7 environment (spec §8): a
// synthetic home with three repos of different roles — docs (the
// bucket the trust grows in), site and host-config — tracked with
// the roles the bucket's repo_class reads.
func ledgerTestEnv(t *testing.T) (home string, cfg store.Config, docsID, siteID, hostID string) {
	t.Helper()
	// The fixture commits to git: pin the identity (a CI runner has
	// no global git config, and Linux git will not invent one).
	setTestIdentity(t)
	home = t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	d := openDB(t, home)
	root := t.TempDir()
	mk := func(name, role string) string {
		t.Helper()
		p := filepath.Join(root, name)
		newRepo(t, p, map[string]string{
			"Makefile": "all:\n\techo " + name + "\n",
		})
		id, err := repos.Identity(p, nil)
		if err != nil {
			t.Fatalf("repos.Identity(%s): %v", name, err)
		}
		if err := repos.Save(d, "test", []repos.Repo{{ID: id, Name: name, Path: p, Role: role}}); err != nil {
			t.Fatalf("repos.Save(%s): %v", name, err)
		}
		return id
	}
	docsID = mk("docs", "docs")
	siteID = mk("site", "site")
	hostID = mk("host", "host-config")

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.GraduationThreshold = 2
	cfg.ReviewerAgent = "codex"
	cfg.ReviewFallbackMinutes = 0
	// A one-day clean window (the 7-day cooldown keeps its default):
	// step 4's cooldown approvals must mature before the cooldown
	// ends, which the equal defaults would not allow (review round
	// 2, D5).
	cfg.CleanWindowDays = 1
	writeConfigFile(t, home, cfg)
	return home, cfg, docsID, siteID, hostID
}

// TestAcceptanceLedger (phase 4, task 5, acceptance test 7, spec
// §8): the whole ledger path on a synthetic home with the injected
// clock — N=2, one-day clean window (step 4's cooldown approvals must
// mature inside the 7-day cooldown; review round 2, D5): trial at two
// clean user approvals, the reviewer agent deciding at once on trial,
// trial 3/4 before the fourth approval, auto at four, the trust not
// leaking to other buckets, the policy applying alone, the summary
// and brief reporting it, the undo reverting it with the ledger back
// at ask and cooling down, the cooldown approvals contributing
// nothing, and the floors holding.
func TestAcceptanceLedger(t *testing.T) {
	home, cfg, docsID, siteID, hostID := ledgerTestEnv(t)
	d := openDB(t, home)

	// The fixture times sit after the stored ledger_since (spec
	// Q2): the migration stamps it with the creation time, so the
	// clock starts one minute after it.
	var sinceStr string
	if err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key='ledger_since'`).Scan(&sinceStr); err != nil {
		t.Fatalf("read ledger_since: %v", err)
	}
	since, err := time.Parse(time.RFC3339, sinceStr)
	if err != nil {
		t.Fatalf("parse ledger_since: %v", err)
	}
	t0 := since.Add(time.Minute)

	docs := "repo:" + docsID
	site := "repo:" + siteID
	host := "repo:" + hostID
	note := func(key, scope, text string) records.Record {
		return records.Record{
			Kind: "note", Key: key, Scope: scope, Text: text, SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}
	}

	// 1. Two clean user approvals of agent notes in the docs repo
	// take the docs note bucket to trial.
	cleanApproveNote(t, d, cfg, "acc.docs.1", docs, t0)
	cleanApproveNote(t, d, cfg, "acc.docs.2", docs, t0)
	now1 := t0.AddDate(0, 0, 7).Add(time.Hour)
	if s := cliRunOut(t, []string{"ledger"}, now1); !strings.Contains(s, "add|note|S3|repo|docs|normal|agent  trial  2/4") {
		t.Fatalf("ledger does not show the docs bucket at trial:\n%s", s)
	}

	// A third note, decided at once by the reviewer agent: the same
	// calls the MCP approve tool makes — MayDecide must be nil, then
	// Approve with the checked note.
	it3, err := review.ProposeRecord(d, cfg, "mcp", note("acc.docs.3", docs, "the third docs note"), now1)
	if err != nil {
		t.Fatalf("ProposeRecord (third): %v", err)
	}
	if err := review.MayDecide(d, cfg, it3, "codex", now1); err != nil {
		t.Fatalf("MayDecide refused the trial-bucket note: %v", err)
	}
	if err := review.Approve(d, "codex", "read the source", it3.ID, now1); err != nil {
		t.Fatalf("Approve (third): %v", err)
	}
	// The third approval matures on its own, before the fourth is
	// decided: three clean approvals hold the bucket at trial 3/4 —
	// a graduation at three would not be caught otherwise (review
	// round 2, D4).
	now1b := now1.AddDate(0, 0, 7).Add(time.Hour)
	if s := cliRunOut(t, []string{"ledger"}, now1b); !strings.Contains(s, "add|note|S3|repo|docs|normal|agent  trial  3/4") {
		t.Fatalf("ledger does not show the docs bucket at trial 3/4:\n%s", s)
	}
	// One more makes four: auto.
	cleanApproveNote(t, d, cfg, "acc.docs.4", docs, now1b)
	now2 := now1b.AddDate(0, 0, 7).Add(time.Hour)
	if s := cliRunOut(t, []string{"ledger"}, now2); !strings.Contains(s, "add|note|S3|repo|docs|normal|agent  auto  4/4") {
		t.Fatalf("ledger does not show the docs bucket at auto:\n%s", s)
	}

	// 2. While docs is auto, the same note class in the site, the
	// host-config and global stays open and waits as today: the
	// reviewer agent may not decide them at once.
	for _, c := range []struct{ key, scope string }{
		{"acc.site", site}, {"acc.host", host}, {"acc.global", "global"},
	} {
		it, err := review.ProposeRecord(d, cfg, "mcp", note(c.key, c.scope, "a note outside docs"), now2)
		if err != nil {
			t.Fatalf("ProposeRecord (%s): %v", c.key, err)
		}
		if it.State != "open" {
			t.Fatalf("%s state %q, want open (the trust does not leak between buckets)", c.key, it.State)
		}
		err = review.MayDecide(d, cfg, it, "codex", now2)
		if err == nil {
			t.Fatalf("MayDecide let the reviewer decide %s at once", c.key)
		}
		if !strings.Contains(err.Error(), "waits for the user") {
			t.Fatalf("MayDecide (%s) = %q, want the waits-for-user refusal", c.key, err.Error())
		}
	}

	// 3. The next docs note is applied by policy...
	it5, err := review.ProposeRecord(d, cfg, "mcp", note("acc.docs.5", docs, "the fifth docs note"), now2)
	if err != nil {
		t.Fatalf("ProposeRecord (fifth): %v", err)
	}
	if it5.State != "approved" || it5.DecidedBy != "policy" {
		t.Fatalf("fifth docs note = %s/%s, want applied alone by policy", it5.State, it5.DecidedBy)
	}
	// ...and shows in the summary...
	s := cliRunOut(t, []string{"summary"}, now2)
	if !strings.Contains(s, "Done alone:") {
		t.Fatalf("summary lacks the Done alone section:\n%s", s)
	}
	if want := "note-" + strconv.FormatInt(it5.ID, 10) + " (new) -> the fifth docs note"; !strings.Contains(s, want) {
		t.Fatalf("summary does not carry the alone-applied line:\n%s", s)
	}
	// ...and in a docs-repo brief...
	bDocs, err := recall.Brief(d, []string{"global", docs}, 8192, now2)
	if err != nil {
		t.Fatalf("Brief (docs): %v", err)
	}
	if !strings.Contains(bDocs, "Done alone (memorai summary):") || !strings.Contains(bDocs, "the fifth docs note") {
		t.Fatalf("docs brief lacks the alone-applied change:\n%s", bDocs)
	}
	// ...but not in a site-repo brief.
	bSite, err := recall.Brief(d, []string{"global", site}, 8192, now2)
	if err != nil {
		t.Fatalf("Brief (site): %v", err)
	}
	if strings.Contains(bSite, "Done alone (memorai summary):") || strings.Contains(bSite, "the fifth docs note") {
		t.Fatalf("site brief carries the alone-applied docs note:\n%s", bSite)
	}

	// 4. The undo reverts it...
	undone := cliRunOut(t, []string{"undo", "note-" + strconv.FormatInt(it5.ID, 10), "--reason", "the note was wrong"}, now2)
	if want := "undone note-" + strconv.FormatInt(it5.ID, 10) + ": note acc.docs.5 retracted"; !strings.Contains(undone, want) {
		t.Fatalf("undo output lacks the retraction line:\n%s", undone)
	}
	if !strings.Contains(undone, "lesson queued: lesson-") {
		t.Fatalf("undo output lacks the queued lesson:\n%s", undone)
	}
	// The undone key has no current record...
	cur, err := records.Current(d, "note", []string{docs})
	if err != nil {
		t.Fatalf("records.Current: %v", err)
	}
	for i := range cur {
		if cur[i].Key == "acc.docs.5" {
			t.Fatalf("the undone note is still current:\n%s", cur[i].Text)
		}
	}
	// ...and the lesson the undo queued is open in the queue —
	// floored, for the reviewer agent (review round 2, D5).
	open, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	lessonKey := "undo.note-" + strconv.FormatInt(it5.ID, 10)
	lessonOpen := false
	for i := range open {
		if open[i].FactKey != lessonKey {
			continue
		}
		lessonOpen = true
		if open[i].Target != "lesson" {
			t.Fatalf("the undo lesson's target = %q, want lesson", open[i].Target)
		}
		if open[i].Proposer != review.UndoProposer {
			t.Fatalf("the undo lesson's proposer = %q, want %q", open[i].Proposer, review.UndoProposer)
		}
	}
	if !lessonOpen {
		t.Fatalf("the queued lesson %s is not open in the review queue", lessonKey)
	}
	// ...and the ledger shows docs back at ask with the cooldown.
	led := cliRunOut(t, []string{"ledger"}, now2)
	if want := "add|note|S3|repo|docs|normal|agent  ask  0/2"; !strings.Contains(led, want) {
		t.Fatalf("ledger does not show docs back at ask:\n%s", led)
	}
	if want := "  reset " + now2.Format("2006-01-02"); !strings.Contains(led, want) {
		t.Fatalf("ledger does not show the reset:\n%s", led)
	}
	if want := "  cooldown until " + now2.AddDate(0, 0, 7).Format("2006-01-02"); !strings.Contains(led, want) {
		t.Fatalf("ledger does not show the cooldown:\n%s", led)
	}
	// A fresh docs note stays open.
	it6, err := review.ProposeRecord(d, cfg, "mcp", note("acc.docs.6", docs, "a fresh docs note"), now2)
	if err != nil {
		t.Fatalf("ProposeRecord (sixth): %v", err)
	}
	if it6.State != "open" {
		t.Fatalf("fresh docs note state %q, want open (the cooldown holds)", it6.State)
	}
	// Two more approvals made during the cooldown mature before it
	// ends (the clean window is one day): the cooldown holds — they
	// contribute nothing to the bucket, which stays at 0/ (review
	// round 2, D5: a broken cooldown would let them graduate it to
	// trial at two clean approvals).
	coolAt := now2.AddDate(0, 0, 1)
	cleanApproveNote(t, d, cfg, "acc.docs.7", docs, coolAt)
	cleanApproveNote(t, d, cfg, "acc.docs.8", docs, coolAt)
	coolCheck := now2.AddDate(0, 0, 3)
	if s := cliRunOut(t, []string{"ledger"}, coolCheck); !strings.Contains(s, "add|note|S3|repo|docs|normal|agent  ask  0/2") {
		t.Fatalf("ledger counts the cooldown approvals:\n%s", s)
	}

	// 5. The floors hold: a kind=rule bucket with four clean
	// approvals stays at ask, and so does a memorai-model proposal
	// in a bucket with four clean approvals.
	now3 := now2.AddDate(0, 0, 7).Add(time.Hour)
	ruleRec := func(key string) records.Record {
		return records.Record{
			Kind: "rule", Key: key, Scope: "global", Text: "keep the replies short",
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}
	}
	for i := 1; i <= 4; i++ {
		it, err := review.ProposeRecord(d, cfg, "mcp", ruleRec("acc.rule."+strconv.Itoa(i)), t0)
		if err != nil {
			t.Fatalf("ProposeRecord (rule %d): %v", i, err)
		}
		cliRunOut(t, []string{"approve", it.Target + "-" + strconv.FormatInt(it.ID, 10)}, t0)
	}
	for i := 1; i <= 4; i++ {
		it, err := review.ProposeRecord(d, cfg, "memorai-model", note("acc.model."+strconv.Itoa(i), "global", "a model note"), t0)
		if err != nil {
			t.Fatalf("ProposeRecord (model %d): %v", i, err)
		}
		cliRunOut(t, []string{"approve", it.Target + "-" + strconv.FormatInt(it.ID, 10)}, t0)
	}
	led = cliRunOut(t, []string{"ledger"}, now3)
	if want := "add|rule|S3|global|-|normal|agent  ask  0/2"; !strings.Contains(led, want) {
		t.Fatalf("ledger does not show the floored rule bucket at ask:\n%s", led)
	}
	if want := "  floor: autonomy_floors kind=rule"; !strings.Contains(led, want) {
		t.Fatalf("ledger does not show the configured floor:\n%s", led)
	}
	if want := "add|note|S3|global|-|normal|model  ask  0/2"; !strings.Contains(led, want) {
		t.Fatalf("ledger does not show the model bucket at ask:\n%s", led)
	}
	if want := "  floor: model output"; !strings.Contains(led, want) {
		t.Fatalf("ledger does not show the built-in model-output floor:\n%s", led)
	}
	// And the fifth of each stays open.
	itR, err := review.ProposeRecord(d, cfg, "mcp", ruleRec("acc.rule.5"), now3)
	if err != nil {
		t.Fatalf("ProposeRecord (rule 5): %v", err)
	}
	if itR.State != "open" {
		t.Fatalf("fifth rule state %q, want open (the floor holds)", itR.State)
	}
	itM, err := review.ProposeRecord(d, cfg, "memorai-model", note("acc.model.5", "global", "a model note"), now3)
	if err != nil {
		t.Fatalf("ProposeRecord (model 5): %v", err)
	}
	if itM.State != "open" {
		t.Fatalf("fifth model note state %q, want open (the floor holds)", itM.State)
	}
}

// TestLedgerZeroCooldown (phase 4, review round 3, F2): a config
// with an explicit cooldown_days 0 — after an undo the ledger still
// shows the reset line, but no cooldown line: a zero is a value, not
// the default's absence.
func TestLedgerZeroCooldown(t *testing.T) {
	home, cfg, docsID, _, _ := ledgerTestEnv(t)
	cfg.CooldownDays = 0
	writeConfigFile(t, home, cfg)
	d := openDB(t, home)

	var sinceStr string
	if err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key='ledger_since'`).Scan(&sinceStr); err != nil {
		t.Fatalf("read ledger_since: %v", err)
	}
	since, err := time.Parse(time.RFC3339, sinceStr)
	if err != nil {
		t.Fatalf("parse ledger_since: %v", err)
	}
	t0 := since.Add(time.Minute)
	docs := "repo:" + docsID
	note := func(key string) records.Record {
		return records.Record{
			Kind: "note", Key: key, Scope: docs, Text: "a zero-cooldown note", SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}
	}

	// Two clean user approvals take the docs bucket to trial, the
	// reviewer agent decides the third note at once, and the user
	// undoes it.
	cleanApproveNote(t, d, cfg, "zc.1", docs, t0)
	cleanApproveNote(t, d, cfg, "zc.2", docs, t0)
	now1 := t0.AddDate(0, 0, 7).Add(time.Hour)
	it3, err := review.ProposeRecord(d, cfg, "mcp", note("zc.3"), now1)
	if err != nil {
		t.Fatalf("ProposeRecord (third): %v", err)
	}
	if err := review.MayDecide(d, cfg, it3, "codex", now1); err != nil {
		t.Fatalf("MayDecide refused the trial-bucket note: %v", err)
	}
	if err := review.Approve(d, "codex", "read the source", it3.ID, now1); err != nil {
		t.Fatalf("Approve (third): %v", err)
	}
	cliRunOut(t, []string{"undo", "note-" + strconv.FormatInt(it3.ID, 10), "--reason", "the note was wrong"}, now1)

	led := cliRunOut(t, []string{"ledger"}, now1)
	if want := "add|note|S3|repo|docs|normal|agent  ask  0/2"; !strings.Contains(led, want) {
		t.Fatalf("ledger does not show docs back at ask:\n%s", led)
	}
	if want := "  reset " + now1.Format("2006-01-02"); !strings.Contains(led, want) {
		t.Fatalf("ledger does not show the reset:\n%s", led)
	}
	if strings.Contains(led, "cooldown until") {
		t.Fatalf("ledger prints a cooldown line with cooldown_days 0:\n%s", led)
	}
}

// cleanApproveNote proposes an agent note and approves it at the CLI
// (the user's decider) at at — one clean approval in its bucket.
func cleanApproveNote(t *testing.T, d *db.DB, cfg store.Config, key, scope string, at time.Time) {
	t.Helper()
	it, err := review.ProposeRecord(d, cfg, "mcp", records.Record{
		Kind: "note", Key: key, Scope: scope, Text: "a note for " + scope, SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}, at)
	if err != nil {
		t.Fatalf("ProposeRecord (%s): %v", key, err)
	}
	cliRunOut(t, []string{"approve", it.Target + "-" + strconv.FormatInt(it.ID, 10)}, at)
}
