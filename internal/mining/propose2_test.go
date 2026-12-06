// The proposal step for model results (phase 3, task 4, design §7
// pass 2): the parsed window answer — one summary per session and
// its mined items — becomes review candidates through the phase-2
// mined write path, inside the job's per-session transaction. The
// quotes in the evidence are the session's own turn text at the
// cited lines, never the model's words; a known hash is never
// re-proposed (a rejection is remembered, even after the session
// grows); a summary supersedes the current record of its key; the
// mined queue cap is checked for the whole session — overflow rolls
// the session back (it stays eligible) and stops the run. The model
// is a fake httptest server; nothing here talks to a real model.
package mining

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// mineRun is one Mine run against the fake model bound to cfg.
func mineRun(t *testing.T, d *db.DB, cfg store.Config) MineReport {
	t.Helper()
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	return rep
}

// seedAndRun writes one user turn per line under root/name (session
// id sid), backfills it and runs one Mine, returning the report.
func seedAndRun(t *testing.T, d *db.DB, cfg store.Config, m *fakeModel, sid string, lines ...string) MineReport {
	t.Helper()
	writeSession(t, cfg.History[0].Path, sid[:1]+".jsonl", sid, lines)
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	return mineRun(t, d, cfg)
}

// checkCitedEvidence checks one item's evidence: one entry per cited
// line, kind session, the line and the source class, the expected
// summary, and the quotes the session's own turn text at the lines.
func checkCitedEvidence(t *testing.T, it review.Item, lines []int, wantSummary string, wantQuotes []string) {
	t.Helper()
	evs := it.Record.Evidence
	if len(evs) != len(lines) {
		t.Fatalf("item %s-%d evidence = %d entries, want %d", it.Target, it.ID, len(evs), len(lines))
	}
	for i, e := range evs {
		if e.Kind != "session" || e.SourceClass != "S3" || e.LineStart != lines[i] {
			t.Errorf("item %s-%d evidence %d = kind %s class %s line %d, want session S3 line %d",
				it.Target, it.ID, i+1, e.Kind, e.SourceClass, e.LineStart, lines[i])
		}
		if e.Summary != wantSummary {
			t.Errorf("item %s-%d evidence %d summary = %q, want %q", it.Target, it.ID, i+1, e.Summary, wantSummary)
		}
		if e.Quote != wantQuotes[i] {
			t.Errorf("item %s-%d evidence %d quote = %q, want the session's own line %d text %q",
				it.Target, it.ID, i+1, e.Quote, lines[i], wantQuotes[i])
		}
	}
}

// TestProposeSummaryAndItems: one summary and two items become three
// open review items of the model proposer, source class S3, the
// quotes the session's own turn text at the cited lines — even where
// the model's text says something else — and the report and the
// pass2 row count the candidates.
func TestProposeSummaryAndItems(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	sid := strings.Repeat("a", 32)
	lines := []string{
		"marker-a please fix the parser",
		"the cache went stale under concurrent writes",
		"ok use sqlite instead",
	}
	const want = `{"summary":"They wanted the parser fixed; the cache failed so sqlite was chosen","summary_lines":[1,2],"items":[
		{"kind":"decision","text":"Use sqlite for the store","reason":"the cache went stale under concurrent writes","reason_stated":true,"lines":[1]},
		{"kind":"lesson","text":"Caching the parse","outcome":"It failed: the cache went stale","lines":[2,3]}
	]}`
	m := newFakeModel(t, func(string, string) string { return want })
	rep := seedAndRun(t, d, cfg, m, sid, lines...)
	if rep.Requests != 1 || rep.Summarized != 1 {
		t.Fatalf("report = %+v, want 1 request, 1 summarized", rep)
	}
	// The real proposal step: the report and the pass2 row count
	// the candidates the session proposed.
	if rep.Candidates != 3 {
		t.Errorf("report candidates = %d, want 3 (summary + 2 items)", rep.Candidates)
	}
	rows := pass2Rows(t, d)
	if r := rows["claude-code:"+sid]; r.Candidates != 3 {
		t.Errorf("pass2 row candidates = %d, want 3", r.Candidates)
	}
	items := openReviewItems(t, d)
	if len(items) != 3 {
		t.Fatalf("open items = %d, want 3", len(items))
	}
	byTarget := map[string]review.Item{}
	for _, it := range items {
		if it.Proposer != review.ModelProposer {
			t.Errorf("item %s-%d proposer = %q, want %s", it.Target, it.ID, it.Proposer, review.ModelProposer)
		}
		if _, dup := byTarget[it.Target]; dup {
			t.Fatalf("two open items with target %s", it.Target)
		}
		byTarget[it.Target] = it
	}
	// The summary: a note under the stable key, S3, the model's
	// summary in the text, one evidence per cited line with the
	// session's own turn text as the quote.
	sum, ok := byTarget["note"]
	if !ok {
		t.Fatalf("no open note item (the summary); targets: %v", byTarget)
	}
	sumKey := "summary.claude-code." + sid
	if sum.FactKey != sumKey {
		t.Errorf("summary key = %q, want %q", sum.FactKey, sumKey)
	}
	if sum.Record.SourceClass != "S3" {
		t.Errorf("summary source class = %q, want S3", sum.Record.SourceClass)
	}
	wantedText := "Session summary (claude-code, 2026-01-02): They wanted the parser fixed; the cache failed so sqlite was chosen"
	if sum.Record.Text != wantedText {
		t.Errorf("summary text = %q, want %q", sum.Record.Text, wantedText)
	}
	checkCitedEvidence(t, sum, []int{1, 2}, "claude-code session, 2026-01-02: model summary, cited line",
		[]string{lines[0], lines[1]})
	// The decision: the choice as text, the question not recorded,
	// the stated reason kept — and the quote the session's line 1
	// text, even though the model's text says "Use sqlite for the
	// store".
	dec, ok := byTarget["decision"]
	if !ok {
		t.Fatalf("no open decision item; targets: %v", byTarget)
	}
	if dec.Record.Text != "Use sqlite for the store" {
		t.Errorf("decision text = %q, want the model's choice", dec.Record.Text)
	}
	if dec.Record.Question != "not recorded (mined)" {
		t.Errorf("decision question = %q, want not recorded (mined)", dec.Record.Question)
	}
	if dec.Record.Reason != "the cache went stale under concurrent writes" {
		t.Errorf("decision reason = %q, want the stated reason", dec.Record.Reason)
	}
	if dec.Record.SourceClass != "S3" || !strings.HasPrefix(dec.FactKey, "mined.") {
		t.Errorf("decision = source class %s key %s, want S3 mined.*", dec.Record.SourceClass, dec.FactKey)
	}
	checkCitedEvidence(t, dec, []int{1}, "claude-code session, 2026-01-02: model-mined, cited line", []string{lines[0]})
	// The lesson: the tried as text, the outcome, one evidence per
	// cited line.
	les, ok := byTarget["lesson"]
	if !ok {
		t.Fatalf("no open lesson item; targets: %v", byTarget)
	}
	if les.Record.Text != "Caching the parse" || les.Record.Outcome != "It failed: the cache went stale" {
		t.Errorf("lesson = text %q outcome %q, want the model's tried and outcome", les.Record.Text, les.Record.Outcome)
	}
	checkCitedEvidence(t, les, []int{2, 3}, "claude-code session, 2026-01-02: model-mined, cited line",
		[]string{lines[1], lines[2]})
	// One open mined row per proposed candidate.
	if n := minedCount(t, d, "open"); n != 3 {
		t.Errorf("open mined rows = %d, want 3", n)
	}
}

// TestProposeReasonNotRecorded: the model gives a decision a reason
// without marking it stated: the parser blanks it (task 2) and the
// proposal writes "reason not recorded (mined)" — a reason nobody
// stated is never stored as if it were.
func TestProposeReasonNotRecorded(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	sid := strings.Repeat("a", 32)
	const want = `{"summary":"They chose sqlite","summary_lines":[1],"items":[{"kind":"decision","text":"Use sqlite","reason":"probably faster","reason_stated":false,"lines":[1]}]}`
	m := newFakeModel(t, func(string, string) string { return want })
	rep := seedAndRun(t, d, cfg, m, sid, "marker-a please fix the parser")
	if rep.Candidates != 2 {
		t.Fatalf("report = %+v, want 2 candidates (summary + item)", rep)
	}
	items := openReviewItems(t, d)
	for _, it := range items {
		if it.Target != "decision" {
			continue
		}
		if it.Record.Reason != "reason not recorded (mined)" {
			t.Errorf("decision reason = %q, want reason not recorded (mined)", it.Record.Reason)
		}
	}
}

// TestProposeSummarySupersedesOnGrowth: approve the summary, grow
// the session, re-mine — the new summary targets the same key with
// the current record as its base (the review detail shows the old
// version), and approving it supersedes, never deletes.
func TestProposeSummarySupersedesOnGrowth(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	sid := strings.Repeat("a", 32)
	writeSession(t, root, "a.jsonl", sid, []string{"marker-a please fix the parser"})
	backfillSeed(t, d, cfg)
	m := newFakeModel(t, func(string, user string) string {
		if strings.Contains(user, "the tests now pass") {
			return `{"summary":"They wanted the parser fixed, sqlite was chosen, and the tests now pass","summary_lines":[1,2],"items":[]}`
		}
		return `{"summary":"They wanted the parser fixed and sqlite was chosen","summary_lines":[1],"items":[]}`
	})
	cfg.Model.BaseURL = m.srv.URL
	rep1 := mineRun(t, d, cfg)
	if rep1.Candidates != 1 {
		t.Fatalf("run 1 = %+v, want 1 candidate (the summary)", rep1)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	sumKey := "summary.claude-code." + sid
	if items[0].FactKey != sumKey {
		t.Fatalf("open item key = %s, want %s", items[0].FactKey, sumKey)
	}
	if err := review.Approve(d, "user", "checked the quotes", items[0].ID, mineNow); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	var oldRow int64
	if err := d.SQL().QueryRow(
		`SELECT row FROM records WHERE kind='note' AND key=? AND scope='global' AND status NOT IN ('superseded','retracted')`,
		sumKey).Scan(&oldRow); err != nil {
		t.Fatalf("the approved summary is not a current record: %v", err)
	}
	// Grow the session and re-mine: a new summary, the same key.
	appendSessionLine(t, root, "a.jsonl", sid,
		"11111111-0000-4000-8000-0000000000aa", "2026-01-02T09:05:00.000Z",
		"marker-a the tests now pass")
	rep2 := mineRun(t, d, cfg)
	if rep2.Requests != 1 || rep2.Candidates != 1 {
		t.Fatalf("run 2 = %+v, want the grown session re-mined, 1 candidate", rep2)
	}
	items2 := openReviewItems(t, d)
	if len(items2) != 1 {
		t.Fatalf("open items after re-mine = %d, want 1 (the new summary)", len(items2))
	}
	it2 := items2[0]
	if it2.FactKey != sumKey {
		t.Fatalf("re-mine proposed key %s, want the same summary key %s", it2.FactKey, sumKey)
	}
	if it2.BaseRow != oldRow {
		t.Errorf("new summary base row = %d, want the current record's row %d (it supersedes it)", it2.BaseRow, oldRow)
	}
	// The review detail shows the old version the approval would
	// replace.
	detail, err := review.Detail(d, it2, nil)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if !strings.Contains(detail, "replaces:") ||
		!strings.Contains(detail, "They wanted the parser fixed and sqlite was chosen") {
		t.Errorf("detail does not show the old summary version:\n%s", detail)
	}
	// The approval supersedes, never deletes.
	if err := review.Approve(d, "user", "checked the quotes", it2.ID, mineNow); err != nil {
		t.Fatalf("Approve (new summary): %v", err)
	}
	var current, superseded int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM records WHERE kind='note' AND key=? AND scope='global' AND status='stated-unverified'`, sumKey).Scan(&current); err != nil {
		t.Fatalf("count current: %v", err)
	}
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM records WHERE kind='note' AND key=? AND scope='global' AND status='superseded'`, sumKey).Scan(&superseded); err != nil {
		t.Fatalf("count superseded: %v", err)
	}
	if current != 1 || superseded != 1 {
		t.Errorf("records = %d current, %d superseded, want 1 and 1 (supersede, never delete)", current, superseded)
	}
}

// TestProposeRejectedNeverAgain: a rejected candidate — its mined
// row closed rejected — is never re-proposed, even after the
// session grows and the model says the same thing again.
func TestProposeRejectedNeverAgain(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	sid := strings.Repeat("a", 32)
	const want = `{"summary":"They wanted the parser fixed and sqlite was chosen","summary_lines":[1],"items":[{"kind":"note","text":"The user prefers sqlite","lines":[1]}]}`
	m := newFakeModel(t, func(string, string) string { return want })
	writeSession(t, root, "a.jsonl", sid, []string{"marker-a please fix the parser"})
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	rep1 := mineRun(t, d, cfg)
	if rep1.Candidates != 2 {
		t.Fatalf("run 1 = %+v, want 2 candidates", rep1)
	}
	for _, it := range openReviewItems(t, d) {
		if err := review.Reject(d, "user", "not needed", it.ID, mineNow); err != nil {
			t.Fatalf("Reject: %v", err)
		}
	}
	// Grow the session and re-mine: the same answer, nothing new.
	appendSessionLine(t, root, "a.jsonl", sid,
		"11111111-0000-4000-8000-0000000000aa", "2026-01-02T09:05:00.000Z",
		"marker-a one more turn")
	rep2 := mineRun(t, d, cfg)
	if rep2.Requests != 1 {
		t.Fatalf("run 2 = %+v, want the grown session re-mined", rep2)
	}
	if rep2.Candidates != 0 {
		t.Errorf("run 2 candidates = %d, want 0 (both rejected: never re-proposed)", rep2.Candidates)
	}
	if items := openReviewItems(t, d); len(items) != 0 {
		t.Errorf("open items after re-mine = %d, want 0", len(items))
	}
	if n := minedCount(t, d, "rejected"); n != 2 {
		t.Errorf("rejected mined rows = %d, want 2", n)
	}
	if n := minedCount(t, d, "open"); n != 0 {
		t.Errorf("open mined rows = %d, want 0", n)
	}
}

// prefillMined puts n open mined rows into the table, as the phase-2
// backfill's queue would, so the cap's remaining slots are the cap
// minus n.
func prefillMined(t *testing.T, d *db.DB, n int) {
	t.Helper()
	nowStr := mineNow.UTC().Format(time.RFC3339)
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		evs := make([]db.Event, 0, n)
		for i := 0; i < n; i++ {
			h := fmt.Sprintf("%064x", i)
			if _, err := tx.Exec(
				`INSERT INTO mined(hash, kind, scope, item_id, state, first_seen) VALUES(?,?,?,?,?,?)`,
				h, "note", "global", 0, "open", nowStr); err != nil {
				return nil, err
			}
			evs = append(evs, db.Event{Actor: "test", Op: "prefill", Table: "mined", RecordID: h})
		}
		return evs, nil
	})
	if err != nil {
		t.Fatalf("prefill mined: %v", err)
	}
}

// TestProposeQueueFullStopsBeforeRequests: the mined queue at its
// cap (0 slots left) means no request is spent on a session whose
// work cannot be stored: the run stops with queue full and the
// session stays eligible (no pass2 row).
func TestProposeQueueFullStopsBeforeRequests(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	cfg.MiningQueueMax = 2
	prefillMined(t, d, 2) // 0 slots left
	m := newFakeModel(t, func(string, string) string { return validResult })
	rep := seedAndRun(t, d, cfg, m, strings.Repeat("a", 32), "marker-a please fix the parser")
	if rep.Requests != 0 || rep.Sessions != 0 || rep.Candidates != 0 {
		t.Fatalf("report = %+v, want nothing sent, nothing written, nothing proposed", rep)
	}
	if rep.Stopped != "queue full" {
		t.Errorf("Stopped = %q, want queue full", rep.Stopped)
	}
	if got := atomic.LoadInt32(&m.requests); got != 0 {
		t.Errorf("server requests = %d, want 0", got)
	}
	if rows := pass2Rows(t, d); len(rows) != 0 {
		t.Errorf("pass2 rows = %d, want 0 (the session stays eligible)", len(rows))
	}
}

// TestProposeQueueOverflowRollsBack: 2 slots left and a session
// yielding 4 candidates — nothing is committed (no pass2 row: the
// session stays eligible, no review item, no mined row beyond the
// prefill) and the job stops with queue full, the session after it
// never mined.
func TestProposeQueueOverflowRollsBack(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.MiningQueueMax = 6
	prefillMined(t, d, 4) // 2 slots left
	writeSession(t, root, "a.jsonl", strings.Repeat("a", 32), []string{"marker-a please fix the parser"})
	writeSession(t, root, "b.jsonl", strings.Repeat("b", 32), []string{"marker-b fix the parser please"})
	backfillSeed(t, d, cfg)
	m := newFakeModel(t, func(string, string) string {
		// Four candidates: the summary plus three items.
		return `{"summary":"They wanted a fix","summary_lines":[1],"items":[
			{"kind":"note","text":"The user prefers sqlite","lines":[1]},
			{"kind":"decision","text":"Use sqlite","reason":"","reason_stated":false,"lines":[1]},
			{"kind":"lesson","text":"Tried the cache","outcome":"It failed","lines":[1]}
		]}`
	})
	cfg.Model.BaseURL = m.srv.URL
	rep := mineRun(t, d, cfg)
	if rep.Requests != 1 {
		t.Fatalf("requests = %d, want 1 (the overflow is found at the session's commit)", rep.Requests)
	}
	if rep.Stopped != "queue full" {
		t.Errorf("Stopped = %q, want queue full", rep.Stopped)
	}
	if rows := pass2Rows(t, d); len(rows) != 0 {
		t.Errorf("pass2 rows = %d, want 0 (the session's transaction rolled back)", len(rows))
	}
	if items := openReviewItems(t, d); len(items) != 0 {
		t.Errorf("open items = %d, want 0 (the session's transaction rolled back)", len(items))
	}
	if n := minedCount(t, d, "open"); n != 4 {
		t.Errorf("open mined rows = %d, want 4 (the prefill, nothing new)", n)
	}
	if got := atomic.LoadInt32(&m.requests); got != 1 {
		t.Errorf("server requests = %d, want 1 (the job stopped at the first session)", got)
	}
}

// TestProposeRejectedSummaryNotResurrected: reject a summary, grow
// the session, re-mine with the same summary text — nothing is
// proposed: the summary's hash is the fingerprint plus the text (the
// digest is tracked in pass2, not in the hash), so the rejection is
// remembered across the growth.
func TestProposeRejectedSummaryNotResurrected(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	sid := strings.Repeat("a", 32)
	const same = `{"summary":"They wanted the parser fixed and sqlite was chosen","summary_lines":[1],"items":[]}`
	m := newFakeModel(t, func(string, string) string { return same })
	writeSession(t, root, "a.jsonl", sid, []string{"marker-a please fix the parser"})
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	rep1 := mineRun(t, d, cfg)
	if rep1.Candidates != 1 {
		t.Fatalf("run 1 = %+v, want 1 candidate (the summary)", rep1)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	if err := review.Reject(d, "user", "too vague", items[0].ID, mineNow); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	appendSessionLine(t, root, "a.jsonl", sid,
		"11111111-0000-4000-8000-0000000000aa", "2026-01-02T09:05:00.000Z",
		"marker-a one more turn")
	rep2 := mineRun(t, d, cfg)
	if rep2.Requests != 1 {
		t.Fatalf("run 2 = %+v, want the grown session re-mined", rep2)
	}
	if rep2.Candidates != 0 {
		t.Errorf("run 2 candidates = %d, want 0 (a rejected summary is never re-proposed)", rep2.Candidates)
	}
	if items := openReviewItems(t, d); len(items) != 0 {
		t.Errorf("open items after re-mine = %d, want 0", len(items))
	}
	if n := minedCount(t, d, "rejected"); n != 1 {
		t.Errorf("rejected mined rows = %d, want 1", n)
	}
}

// TestModelItemsRoutedToReviewer: the model's items sit in the
// reviewer agent's queue, not the user's — the counts the brief
// prints split them as mined — and the reviewer agent may decide
// them at once, as with the mined ones, no age fallback and no
// unattended mode.
func TestModelItemsRoutedToReviewer(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	sid := strings.Repeat("a", 32)
	const want = `{"summary":"They wanted the parser fixed","summary_lines":[1],"items":[{"kind":"note","text":"The user prefers sqlite","lines":[1]}]}`
	m := newFakeModel(t, func(string, string) string { return want })
	rep := seedAndRun(t, d, cfg, m, sid, "marker-a please fix the parser")
	if rep.Candidates != 2 {
		t.Fatalf("report = %+v, want 2 candidates", rep)
	}
	// The brief's counts: the model's items are the mined queue
	// (the reviewer agent's), not items for the user.
	forUser, mined, err := review.Counts(d)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if forUser != 0 || mined != 2 {
		t.Errorf("counts = %d for the user, %d mined, want 0 and 2", forUser, mined)
	}
	// The reviewer agent may decide them at once: the machine
	// proposer rule, no age fallback, no unattended mode.
	rcfg := store.Config{ReviewerAgent: "reviewer", ReviewFallbackMinutes: 0}
	for _, it := range openReviewItems(t, d) {
		if err := review.MayDecide(d, rcfg, it, "reviewer", mineNow); err != nil {
			t.Errorf("MayDecide refused item %s-%d: %v", it.Target, it.ID, err)
		}
	}
	// And the decision lands: the record is stored, the mined row
	// closes.
	items := openReviewItems(t, d)
	if err := review.Approve(d, "reviewer", "checked the quotes", items[0].ID, mineNow); err != nil {
		t.Fatalf("the reviewer agent could not approve the item: %v", err)
	}
	if n := minedCount(t, d, "open"); n != 1 {
		t.Errorf("open mined rows = %d, want 1 (the approved one closed)", n)
	}
}

// TestSummaryRecordUncitedLabel (finding 12): a summary the parser
// could not back with a model citation carries the fallback label
// in its evidence, and a cited one keeps today's label.
func TestSummaryRecordUncitedLabel(t *testing.T) {
	s := history.Session{
		Adapter: "claude-code", ID: strings.Repeat("a", 32), Origin: history.Interactive,
		Started: "2026-01-02T10:00:00Z",
		Turns:   []history.Turn{{Line: 1, Kind: history.User, Time: "2026-01-02T10:00:00Z", Text: "please fix the parser"}},
	}
	turns := turnAtLine(s)

	cited := summaryRecord(s, "global", "They chose sqlite", []int{1}, turns, true)
	if len(cited.Evidence) != 1 {
		t.Fatalf("cited evidence = %d entries, want 1", len(cited.Evidence))
	}
	if want := "claude-code session, 2026-01-02: model summary, cited line"; cited.Evidence[0].Summary != want {
		t.Errorf("cited evidence summary = %q, want %q", cited.Evidence[0].Summary, want)
	}

	uncited := summaryRecord(s, "global", "They chose sqlite", []int{1}, turns, false)
	if len(uncited.Evidence) != 1 {
		t.Fatalf("uncited evidence = %d entries, want 1", len(uncited.Evidence))
	}
	if want := "claude-code session, 2026-01-02: model summary, no citation (first line)"; uncited.Evidence[0].Summary != want {
		t.Errorf("uncited evidence summary = %q, want %q", uncited.Evidence[0].Summary, want)
	}
}
