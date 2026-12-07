// The Codex review E fixes (phase 3): the tests for the triaged
// items — in-session duplicate items, gone sessions and the run
// budget, a grown session's summary under review, batch ids that
// must not be reused, the stop after a model timeout, the fail-
// closed pause, fixed error codes on the stored reasons, the
// clean-before-cut order of the parser, and the eligible session
// re-check. The fake model is the same httptest endpoint as the
// other mine tests: nothing here talks to a real model.
package mining

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
)

// firstLineTag is the number of the first [L<n>] tag in a window
// request's user message: the line the fake model cites back.
func firstLineTag(user string) string {
	i := strings.Index(user, "[L")
	if i < 0 {
		return "1"
	}
	j := strings.Index(user[i:], "]")
	if j < 0 {
		return "1"
	}
	return user[i+2 : i+j]
}

// mustJSON quotes s as a JSON string literal.
func mustJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// tableText is every cell of one table, rendered: the canary checks
// over the whole store scan it for a fragment that must not be
// stored.
func tableText(t *testing.T, d *db.DB, table string) string {
	t.Helper()
	rows, err := d.SQL().Query(fmt.Sprintf("SELECT * FROM %s", table))
	if err != nil {
		t.Fatalf("query %s: %v", table, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns of %s: %v", table, err)
	}
	var b strings.Builder
	for rows.Next() {
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan %s: %v", table, err)
		}
		for i, v := range vals {
			switch x := v.(type) {
			case string:
				fmt.Fprintf(&b, "%s%s;", cols[i], x)
			case []byte:
				fmt.Fprintf(&b, "%s%s;", cols[i], x)
			case int64:
				fmt.Fprintf(&b, "%s%d;", cols[i], x)
			case float64:
				fmt.Fprintf(&b, "%s%v;", cols[i], x)
			case bool:
				fmt.Fprintf(&b, "%s%t;", cols[i], x)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %s: %v", table, err)
	}
	return b.String()
}

// TestMineDuplicateItemAcrossWindows (Codex review E.11): two
// windows that answer with the same item (the model repeats itself
// across windows) must not abort the run — every candidate was
// classified before any insert, so the second write of the same hash
// hit the mined table's unique constraint. The first one is kept,
// the rest are dropped; different items that land on the same short
// key move to the full-digest key, like the database check.
func TestMineDuplicateItemAcrossWindows(t *testing.T) {
	t.Run("same item in two windows", func(t *testing.T) {
		_, root, cfg, d := mineEnv(t)
		cfg.Model.WindowChars = 400
		turn := "marker-a " + strings.Repeat("word ", 60)
		writeSession(t, root, "a.jsonl", strings.Repeat("a", 32),
			[]string{turn, turn, turn, turn})
		backfillSeed(t, d, cfg)
		m := newFakeModel(t, func(system, user string) string {
			if system == MergePrompt {
				return validMerge
			}
			line := firstLineTag(user)
			return fmt.Sprintf(
				`{"summary":"They wanted a parser fix","summary_lines":[%s],"items":[{"kind":"note","text":"The user prefers sqlite","lines":[%s]}]}`,
				line, line)
		})
		cfg.Model.BaseURL = m.srv.URL
		rep := mineRun(t, d, cfg)
		if rep.Requests != 5 {
			t.Fatalf("requests = %d, want 5 (4 windows + 1 merge)", rep.Requests)
		}
		if rep.Candidates != 2 {
			t.Errorf("candidates = %d, want 2 (summary + the one item — the repeated item counts once)", rep.Candidates)
		}
		if items := openReviewItems(t, d); len(items) != 2 {
			t.Errorf("open review items = %d, want 2", len(items))
		}
		if n := minedCount(t, d, "open"); n != 2 {
			t.Errorf("open mined rows = %d, want 2", n)
		}
	})

	t.Run("different items, one short key", func(t *testing.T) {
		_, root, cfg, d := mineEnv(t)
		cfg.Model.WindowChars = 400
		turn := "marker-a " + strings.Repeat("word ", 60)
		writeSession(t, root, "a.jsonl", strings.Repeat("a", 32), []string{turn, turn})
		backfillSeed(t, d, cfg)
		// Force a six-hex suffix collision: every hash starts with
		// the same six chars, so the two items with the same slug
		// land on the same short key.
		old := minedHashFn
		minedHashFn = func(s string) string {
			h := old(s)
			return "aaaabb" + h[6:]
		}
		t.Cleanup(func() { minedHashFn = old })
		textA := "The user prefers sqlite over mysql"
		textB := "The user prefers sqlite over postgres"
		var call int32
		m := newFakeModel(t, func(system, user string) string {
			if system == MergePrompt {
				return validMerge
			}
			text := textA
			if atomic.AddInt32(&call, 1)%2 == 0 {
				text = textB
			}
			line := firstLineTag(user)
			return fmt.Sprintf(
				`{"summary":"They wanted a parser fix","summary_lines":[%s],"items":[{"kind":"note","text":%s,"lines":[%s]}]}`,
				line, mustJSON(t, text), line)
		})
		cfg.Model.BaseURL = m.srv.URL
		rep := mineRun(t, d, cfg)
		if rep.Candidates != 3 {
			t.Errorf("candidates = %d, want 3 (summary + both items, the second on its full-digest key)", rep.Candidates)
		}
		items := openReviewItems(t, d)
		if len(items) != 3 {
			t.Fatalf("open review items = %d, want 3", len(items))
		}
		keys := map[string]bool{}
		for _, it := range items {
			if !strings.HasPrefix(it.FactKey, "mined.") {
				continue // the summary is a note too
			}
			if keys[it.FactKey] {
				t.Errorf("two items share key %s", it.FactKey)
			}
			keys[it.FactKey] = true
		}
		if len(keys) != 2 {
			t.Errorf("distinct item keys = %d, want 2 (the short key and the full-digest key)", len(keys))
		}
		if n := minedCount(t, d, "open"); n != 3 {
			t.Errorf("open mined rows = %d, want 3", n)
		}
	})
}

// TestMineGoneHistoryNoBudget (Codex review E.14): a gone session
// that is already recorded as skipped with reason source-gone is
// left alone — no row write, no count — so it cannot eat the run's
// --max budget on every run; the present sessions get mined.
func TestMineGoneHistoryNoBudget(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	seedSessions(t, root, "a", "b", "c")
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	for _, name := range []string{"a.jsonl", "b.jsonl"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatalf("remove %s: %v", name, err)
		}
	}
	run := func() MineReport {
		c, err := model.New(cfg.Model, nil)
		if err != nil {
			t.Fatalf("model.New: %v", err)
		}
		rep, err := Mine(context.Background(), d, cfg, c, "",
			MineOptions{MaxSessions: 1}, func() time.Time { return mineNow })
		if err != nil {
			t.Fatalf("Mine: %v", err)
		}
		return rep
	}
	rep1 := run()
	if rep1.Skipped != 1 || rep1.Requests != 0 || rep1.Sessions != 1 {
		t.Errorf("run 1 = %+v, want the first gone session recorded, nothing sent", rep1)
	}
	rep2 := run()
	if rep2.Skipped != 1 || rep2.Requests != 0 {
		t.Errorf("run 2 = %+v, want the second gone session recorded — the first is not counted again", rep2)
	}
	rep3 := run()
	if rep3.Summarized != 1 || rep3.Requests != 1 || rep3.Skipped != 0 {
		t.Errorf("run 3 = %+v, want the present session summarized, the gone ones uncounted", rep3)
	}
	if got := atomic.LoadInt32(&m.requests); got != 1 {
		t.Errorf("server requests = %d, want 1 (gone sessions eat no budget)", got)
	}
	rows := pass2Rows(t, d)
	if len(rows) != 3 {
		t.Errorf("pass2 rows = %d, want 3 (two gone, one summarized)", len(rows))
	}
}

// TestMineGoneReturnsIsMined (Codex review E.14): a source-gone
// session is eligible again when its file comes back — whatever its
// digest: the stored skipped/source-gone row must not read as
// unchanged.
func TestMineGoneReturnsIsMined(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	sid := strings.Repeat("a", 32)
	rep1, _ := seedAndMine(t, d, cfg, m, "a")
	if rep1.Requests != 1 || rep1.Summarized != 1 {
		t.Fatalf("run 1 = %+v, want 1 request, 1 summarized", rep1)
	}
	cfg.Model.BaseURL = m.srv.URL
	if err := os.Remove(filepath.Join(root, "a.jsonl")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	rep2 := mineRun(t, d, cfg)
	if rep2.Skipped != 1 || rep2.Requests != 0 {
		t.Fatalf("run 2 = %+v, want the gone session skipped, nothing sent", rep2)
	}
	// The first run's summary is still under review: decide it, so
	// the re-mine is not the waiting case.
	for _, it := range openReviewItems(t, d) {
		if err := review.Approve(d, "user", "checked the quotes", it.ID, mineNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
	}
	// The file comes back with the same content (same digest): the
	// session is eligible again and is mined.
	writeSession(t, root, "a.jsonl", sid, []string{"marker-a fix the parser please"})
	rep3 := mineRun(t, d, cfg)
	if rep3.Requests != 1 || rep3.Summarized != 1 {
		t.Errorf("run 3 = %+v, want the returned session re-mined", rep3)
	}
	if rep3.Candidates != 0 {
		t.Errorf("run 3 candidates = %d, want 0 (the summary's hash is known)", rep3.Candidates)
	}
}

// TestMineGrownSummaryWaitsForReview (Codex review E.10): a grown
// session whose summary still has an open proposal is skipped
// without a request and without writing or changing its pass2 row —
// re-mining now would spend a request and write the new digest
// while the proposal step no-ops, losing the new summary. The run
// counts it under waiting; the re-mine after the decision proposes
// the new summary as the supersede.
func TestMineGrownSummaryWaitsForReview(t *testing.T) {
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
	if rep1.Requests != 1 || rep1.Candidates != 1 {
		t.Fatalf("run 1 = %+v, want 1 request, 1 candidate (the summary)", rep1)
	}
	rows1 := pass2Rows(t, d)

	appendSessionLine(t, root, "a.jsonl", sid,
		"11111111-0000-4000-8000-0000000000aa", "2026-01-02T09:05:00.000Z",
		"marker-a the tests now pass")
	rep2 := mineRun(t, d, cfg)
	if rep2.Requests != 0 || rep2.Waiting != 1 || rep2.Sessions != 0 {
		t.Errorf("run 2 = %+v, want no request, 1 waiting, nothing written (the summary is under review)", rep2)
	}
	if !rowsEqual(rows1, pass2Rows(t, d)) {
		t.Errorf("run 2 changed the pass2 row (the session must stay eligible)")
	}

	sumKey := "summary.claude-code." + sid
	var itemID int64
	if err := d.SQL().QueryRow(
		`SELECT id FROM review_items WHERE fact_key=? AND state='open'`, sumKey).Scan(&itemID); err != nil {
		t.Fatalf("open summary item: %v", err)
	}
	if err := review.Approve(d, "user", "checked the quotes", itemID, mineNow); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	var baseRow int64
	if err := d.SQL().QueryRow(
		`SELECT row FROM records WHERE kind='note' AND key=? AND status NOT IN ('superseded','retracted')`,
		sumKey).Scan(&baseRow); err != nil {
		t.Fatalf("approved summary record: %v", err)
	}
	rep3 := mineRun(t, d, cfg)
	if rep3.Requests != 1 || rep3.Candidates != 1 || rep3.Waiting != 0 {
		t.Errorf("run 3 = %+v, want the re-mine proposing the new summary", rep3)
	}
	items := openReviewItems(t, d)
	if len(items) != 1 {
		t.Fatalf("open items after run 3 = %d, want 1 (the new summary)", len(items))
	}
	if items[0].FactKey != sumKey {
		t.Errorf("new summary key = %s, want %s", items[0].FactKey, sumKey)
	}
	if items[0].BaseRow != baseRow {
		t.Errorf("new summary base row = %d, want %d (it supersedes the approved first summary)", items[0].BaseRow, baseRow)
	}
}

// TestMineBatchIDsNotReused (Codex review E.8): the next batch is 1
// plus the highest batch stored anywhere — the pass2 rows and the
// review items' batches: a pass2 row rewritten by a no-request run
// carries 0, so the pass2 table alone under-reports.
func TestMineBatchIDsNotReused(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	rep1, _ := seedAndMine(t, d, cfg, m, "a")
	if rep1.Batch != 1 {
		t.Fatalf("run 1 = %+v, want batch 1", rep1)
	}
	cfg.Model.BaseURL = m.srv.URL
	// The file goes: the next run rewrites the row with batch 0
	// (a run that sends nothing stores 0 on its rows).
	if err := os.Remove(filepath.Join(root, "a.jsonl")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	rep2 := mineRun(t, d, cfg)
	if rep2.Requests != 0 || rep2.Skipped != 1 {
		t.Fatalf("run 2 = %+v, want the gone session skipped, nothing sent", rep2)
	}
	if rows := pass2Rows(t, d); rows["claude-code:"+strings.Repeat("a", 32)].Batch != 0 {
		t.Fatalf("the gone run rewrote the row with a non-zero batch: %+v", rows)
	}
	// The batch ids now live only on the review items: batch 3.
	if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE review_items SET batch=3 WHERE batch=1`); err != nil {
			return nil, err
		}
		return []db.Event{{Actor: "test", Op: "batch-move", Table: "review_items", RecordID: "1-3"}}, nil
	}); err != nil {
		t.Fatalf("move the batch: %v", err)
	}
	seedSessions(t, root, "b")
	backfillSeed(t, d, cfg)
	rep3 := mineRun(t, d, cfg)
	if rep3.Batch != 4 {
		t.Errorf("run 3 batch = %d, want 4 (1 + the highest stored batch, 3 — not reused)", rep3.Batch)
	}
	rows := pass2Rows(t, d)
	if r := rows["claude-code:"+strings.Repeat("b", 32)]; r.Batch != 4 {
		t.Errorf("run 3 row batch = %d, want 4", r.Batch)
	}
	var n int
	if err := d.SQL().QueryRow(
		`SELECT COUNT(*) FROM review_items WHERE batch=4 AND state='open'`).Scan(&n); err != nil {
		t.Fatalf("count batch 4 items: %v", err)
	}
	if n != 1 {
		t.Errorf("open items in batch 4 = %d, want 1 (the run's summary)", n)
	}
}

// TestMineTimeoutStopsRun (Codex review E.6): a request that times
// out marks the session failed with the fixed code and stops the
// run — a slow local model will only slow the later requests too.
func TestMineTimeoutStopsRun(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.TimeoutSeconds = 1
	m := newFakeModel(t, func(string, string) string {
		time.Sleep(2 * time.Second)
		return validResult
	})
	seedSessions(t, root, "a", "b")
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
	if c.Requests() != 1 || atomic.LoadInt32(&m.requests) != 1 {
		t.Errorf("requests = %d (%d server-side), want exactly 1 (the run stops after the timeout)",
			c.Requests(), m.requests)
	}
	if rep.Failed != 1 || rep.Stopped != "model timeout" {
		t.Errorf("report = %+v, want 1 failed and stopped at the timeout", rep)
	}
	rows := pass2Rows(t, d)
	if r := rows["claude-code:"+strings.Repeat("a", 32)]; r.State != "failed" || r.Reason != "timeout" {
		t.Errorf("row a = %+v, want failed with the fixed code timeout", r)
	}
	if _, ok := rows["claude-code:"+strings.Repeat("b", 32)]; ok {
		t.Errorf("the second session was mined after the timeout stop")
	}
}

// TestStoppedPauseUnreadable (Codex review E.5): an unreadable pause
// flag fails the run closed — a paused run must not send new
// requests just because the settings key cannot be read.
func TestStoppedPauseUnreadable(t *testing.T) {
	_, _, _, d := mineEnv(t)
	d.Close()
	stop, reason := stopped(context.Background(), time.Time{}, d, func() time.Time { return mineNow })
	if !stop {
		t.Fatal("stopped = false on an unreadable pause flag; want the run stopped")
	}
	if reason != "pause unreadable" {
		t.Errorf("reason = %q, want pause unreadable", reason)
	}
}

// TestMinePauseBeforeMerge (Codex review E.5): the pause set during
// the last window request is read before the merge request — no
// merge is sent. A regression guard for the check that already
// exists before the merge.
func TestMinePauseBeforeMerge(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.WindowChars = 400
	turn := func(word string) string { return "marker-a " + word + " " + strings.Repeat("word ", 50) }
	writeSession(t, root, "a.jsonl", strings.Repeat("a", 32),
		[]string{turn("one"), turn("two"), turn("three")})
	backfillSeed(t, d, cfg)
	m := newFakeModel(t, func(system, user string) string {
		if system != MergePrompt && strings.Contains(user, "marker-a three") {
			if err := SetPaused(d, true); err != nil {
				t.Errorf("SetPaused: %v", err)
			}
		}
		return validResult
	})
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if c.Requests() != 3 {
		t.Errorf("requests = %d, want 3 (the three windows, no merge)", c.Requests())
	}
	if m.merges != 0 {
		t.Errorf("merge requests = %d, want 0 (paused before the merge)", m.merges)
	}
	if rep.Stopped != "paused" {
		t.Errorf("Stopped = %q, want paused", rep.Stopped)
	}
	if rep.Sessions != 0 {
		t.Errorf("report = %+v, want nothing written (the session stays eligible)", rep)
	}
}

// TestMineModelErrorsFixedCode (Codex review E.1): a model failure
// stores the fixed diagnostic code, never the raw Go error — which
// the HTTP parser fills with fragments of the malformed response.
// The canary in the status line is not in the row, the audit or
// any table.
func TestMineModelErrorsFixedCode(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	const canary = "synthetic" + "-canary-" + "mc"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(buf, "HTTP/1.1 %s\r\n\r\n", canary)
		buf.Flush()
	}))
	defer srv.Close()
	cfg.Model.BaseURL = srv.URL
	seedSessions(t, root, "a")
	backfillSeed(t, d, cfg)
	rep := mineRun(t, d, cfg)
	if rep.Failed != 1 {
		t.Fatalf("report = %+v, want 1 failed", rep)
	}
	rows := pass2Rows(t, d)
	if r := rows["claude-code:"+strings.Repeat("a", 32)]; r.State != "failed" || r.Reason != "other" {
		t.Errorf("failed row = %+v, want failed with the fixed code other", r)
	}
	for _, table := range []string{
		"pass2", "audit", "review_items", "records", "mined",
		"coverage", "settings", "evidence", "facts",
	} {
		if strings.Contains(tableText(t, d, table), canary) {
			t.Errorf("table %s carries the canary from the raw error", table)
		}
	}
}

// TestEligibleMismatch (Codex review E.4): the eligible session's
// fingerprint must be the session the run re-parsed — a re-parse
// that gives another source skips the session with the reason, no
// request. The mismatch only occurs when the file changes mid-run
// (the fingerprint is stable across content changes), so the check
// is tested directly, not through a pre-run file swap.
func TestEligibleMismatch(t *testing.T) {
	s := history.Session{Adapter: "claude-code", ID: strings.Repeat("a", 32)}
	if got := eligibleMismatch("claude-code:"+strings.Repeat("a", 32), s); got != "" {
		t.Errorf("same fingerprint: reason = %q, want empty", got)
	}
	if got := eligibleMismatch("claude-code:"+strings.Repeat("b", 32), s); got != "changed during run" {
		t.Errorf("different fingerprint: reason = %q, want changed during run", got)
	}
}

// TestParseResultCleansBeforeCut (Codex review E.2): the parser cuts
// model strings to the caps — and a cut can lose a PEM footer,
// leaving the key's body lines behind. The cleaning runs before the
// cut, on the complete text: the whole PEM block is dropped and no
// body line is stored.
func TestParseResultCleansBeforeCut(t *testing.T) {
	body := strings.Repeat("YWJj", 110) // 440 chars, letters only: no secret rule on the body alone
	pemMark := "-----BEGIN OPENSSH " + "PRIVATE KEY-----"
	text := "The staging credential block is:\n  " + pemMark + "\n  " + body +
		"\n  -----END OPENSSH " + "PRIVATE KEY-----\nRotate it after the release."
	if len(text) <= maxItemChars {
		t.Fatalf("test text is %d chars, want over the %d cap so the cut matters", len(text), maxItemChars)
	}
	raw := `{"summary":"They rotated the key","summary_lines":[1],"items":[` +
		fmt.Sprintf(`{"kind":"note","text":%s,"lines":[1]}`, mustJSON(t, text)) + "]}"
	res, inv, drop, err := ParseResult(raw, promptWindow())
	if err != nil {
		t.Fatalf("ParseResult: %v", err)
	}
	if len(inv) != 0 {
		t.Errorf("Invalid = %v, want none", inv)
	}
	if len(res.Items) != 1 {
		t.Fatalf("Items = %d, want 1", len(res.Items))
	}
	stored := res.Items[0].Text
	if strings.Contains(stored, "YWJjYWJj") {
		t.Errorf("stored item text carries a key body line (the cut lost the footer before the cleaning ran):\n%s", stored)
	}
	if strings.Contains(stored, "BEGIN OPENSSH") || strings.Contains(stored, "END OPENSSH") {
		t.Errorf("stored item text carries a PEM marker:\n%s", stored)
	}
	if want := (secrets.Dropped{Certain: 1}); drop != want {
		t.Errorf("Dropped = %+v, want %+v (the whole PEM block)", drop, want)
	}
}
