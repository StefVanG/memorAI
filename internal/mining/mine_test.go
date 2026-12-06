// The mine job (phase 3, task 3): the pass-1-parsed sessions become
// bounded, secret-cleaned windows for the local model — off by
// default, one request at a time, pausable between requests, one run
// at a time across processes, a per-session transaction so a stop
// mid-session leaves nothing behind. The model is a fake httptest
// server that answers valid JSON, counts its requests and records the
// maximum number in flight; nothing here talks to a real model.
package mining

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// mineNow is the fixed "now" the mine test runs are recorded with.
var mineNow = time.Date(2026, 11, 19, 22, 0, 0, 0, time.UTC)

// mineEnv creates a temp data home (MEMORAI_HOME, the mine.lock
// lives there), a claude history root under it, a config pointing at
// the root with an enabled model block, and a fresh database inside
// the home, as in production.
func mineEnv(t *testing.T) (home, root string, cfg store.Config, d *db.DB) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	root = filepath.Join(home, "claude")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg = store.Config{
		History:           []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude", Path: root}},
		Pass2AgentMarkers: []string{"decided", "failed"},
		Model: store.ModelConfig{
			Enabled: true, BaseURL: "http://127.0.0.1:0/v1", Model: "test",
			TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
		},
	}
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return
}

// seedSessions writes one session file per name under root, each
// carrying one user turn whose text marks the session (marker-<name>).
// The session ids derive from the name, so the fingerprints sort the
// way the names sort and the scan order is deterministic.
func seedSessions(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		sid := make([]byte, 32)
		for i := range sid {
			sid[i] = name[0]
		}
		writeSession(t, root, name+".jsonl", string(sid),
			[]string{"marker-" + name + " fix the parser please"})
	}
}

// backfillSeed runs one coverage-only backfill over the root so the
// sessions have pass-1 parsed rows to mine from.
func backfillSeed(t *testing.T, d *db.DB, cfg store.Config) {
	t.Helper()
	if _, err := Backfill(d, cfg, "", Options{}, mineNow); err != nil {
		t.Fatalf("backfill seed: %v", err)
	}
}

// seedAndMine seeds n single-window sessions, backfills them and runs
// one Mine against m, returning the report and the client.
func seedAndMine(t *testing.T, d *db.DB, cfg store.Config, m *fakeModel, names ...string) (MineReport, *model.Client) {
	t.Helper()
	seedSessions(t, cfg.History[0].Path, names...)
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
	return rep, c
}

// validResult is a window answer the parser accepts: a summary
// citing line 1, no items.
const validResult = `{"summary":"They wanted a parser fix and chose sqlite","summary_lines":[1],"items":[]}`

// validMerge is a merge answer the parser accepts.
const validMerge = `{"summary":"Merged: tried the cache, it failed, chose sqlite","summary_lines":[1]}`

// fakeModel is an httptest OpenAI-compatible model endpoint: it
// counts its requests and the maximum number in flight, and hands
// each request's system and user message to respond (whose return is
// the model's content). The window requests' user messages are kept
// in order so a test can say which session a run sent.
type fakeModel struct {
	srv         *httptest.Server
	requests    int32
	inFlight    int32
	maxInFlight int32
	mu          sync.Mutex
	users       []string
	merges      int
	respond     func(system, user string) string
}

func newFakeModel(t *testing.T, respond func(system, user string) string) *fakeModel {
	t.Helper()
	m := &fakeModel{respond: respond}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&m.requests, 1)
		cur := atomic.AddInt32(&m.inFlight, 1)
		defer atomic.AddInt32(&m.inFlight, -1)
		for {
			old := atomic.LoadInt32(&m.maxInFlight)
			if cur <= old || atomic.CompareAndSwapInt32(&m.maxInFlight, old, cur) {
				break
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		system, user := "", ""
		if len(req.Messages) >= 2 {
			system, user = req.Messages[0].Content, req.Messages[1].Content
		}
		m.mu.Lock()
		if system == MergePrompt {
			m.merges++
		} else {
			m.users = append(m.users, user)
		}
		m.mu.Unlock()
		quoted, err := json.Marshal(m.respond(system, user))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, quoted)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// TestMineOffMakesNoRequest (design test 6): a disabled model block
// builds no client (ErrDisabled), Mine with no client answers the
// exact off message and the fake server sees nothing.
func TestMineOffMakesNoRequest(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	_ = m

	cfg.Model = store.ModelConfig{} // disabled: no base_url, no model
	if _, err := model.New(cfg.Model, nil); err != model.ErrDisabled {
		t.Fatalf("model.New(disabled) err = %v, want ErrDisabled", err)
	}
	_, err := Mine(context.Background(), d, cfg, nil, "", MineOptions{}, func() time.Time { return mineNow })
	if err == nil || err.Error() != "mining is off: run memorai setup model, or set model.enabled with model.base_url and model.model, or with model.agent, in config.json" {
		t.Fatalf("Mine err = %v, want the exact off message", err)
	}
	if got := atomic.LoadInt32(&m.requests); got != 0 {
		t.Errorf("requests = %d, want 0 (off by default)", got)
	}
	if rows := pass2Rows(t, d); len(rows) != 0 {
		t.Errorf("pass2 rows = %d, want 0", len(rows))
	}
}

// TestMineOneAtATime: five sessions are mined sequentially — the
// fake server never sees more than one request in flight.
func TestMineOneAtATime(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	rep, c := seedAndMine(t, d, cfg, m, "a", "b", "c", "d", "e")

	if rep.Requests != 5 || c.Requests() != 5 {
		t.Fatalf("requests = %d (client %d), want 5", rep.Requests, c.Requests())
	}
	if got := atomic.LoadInt32(&m.maxInFlight); got != 1 {
		t.Errorf("max in flight = %d, want 1", got)
	}
	if rep.Summarized != 5 || rep.Failed != 0 || rep.Skipped != 0 || rep.Sessions != 5 {
		t.Errorf("report = %+v, want 5 summarized, nothing else", rep)
	}
	rows := pass2Rows(t, d)
	if len(rows) != 5 {
		t.Fatalf("pass2 rows = %d, want 5", len(rows))
	}
	for src, r := range rows {
		if r.State != "summarized" || r.Requests != 1 || r.Windows != 1 || r.Batch != 1 {
			t.Errorf("row %s = %+v, want summarized, 1 request, 1 window, batch 1", src, r)
		}
	}
}

// TestMinePauseStopsNewRequests: the fake server sets mine_paused
// (through the store, like memorai mine pause in another shell)
// during request 1; the run checks the key before every request and
// stops — the server sees exactly one request, and the first
// session is committed while the second is left for a later run.
func TestMinePauseStopsNewRequests(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	var first bool
	m := newFakeModel(t, func(system, user string) string {
		if system == SystemPrompt && !first {
			first = true
			if err := SetPaused(d, true); err != nil {
				t.Errorf("SetPaused: %v", err)
			}
		}
		return validResult
	})
	seedSessions(t, cfg.History[0].Path, "a", "b")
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
	if got := atomic.LoadInt32(&m.requests); got != 1 {
		t.Fatalf("requests = %d, want exactly 1 (paused during request 1)", got)
	}
	if rep.Stopped != "paused" {
		t.Errorf("Stopped = %q, want paused", rep.Stopped)
	}
	if rep.Summarized != 1 || rep.Requests != 1 {
		t.Errorf("report = %+v, want 1 summarized, 1 request", rep)
	}
	rows := pass2Rows(t, d)
	if len(rows) != 1 {
		t.Fatalf("pass2 rows = %d, want 1 (the second session is left un-mined)", len(rows))
	}
	for src, r := range rows {
		if r.State != "summarized" || !strings.Contains(src, strings.Repeat("a", 8)) {
			t.Errorf("row %s = %+v, want the first (a) session summarized", src, r)
		}
	}
}

// TestMineSkipsUnchangedAndRedoesGrown: a second run sends no
// requests and writes no rows; appending a turn to one session and
// backfilling re-mines exactly that one, with a new batch.
func TestMineSkipsUnchangedAndRedoesGrown(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })

	seedSessions(t, root, "a", "b")
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	run := func() MineReport {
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

	rep1 := run()
	if rep1.Requests != 2 || rep1.Summarized != 2 || rep1.Batch != 1 {
		t.Fatalf("run 1 = %+v, want 2 requests, 2 summarized, batch 1", rep1)
	}
	rows1 := pass2Rows(t, d)

	rep2 := run()
	if rep2.Requests != 0 || rep2.Sessions != 0 || rep2.Summarized+rep2.Failed+rep2.Skipped != 0 {
		t.Errorf("run 2 = %+v, want 0 requests and nothing counted", rep2)
	}
	if got := atomic.LoadInt32(&m.requests); got != 2 {
		t.Errorf("server requests = %d, want 2 (run 2 sent none)", got)
	}
	rows2 := pass2Rows(t, d)
	if !rowsEqual(rows1, rows2) {
		t.Errorf("run 2 changed the pass2 table")
	}

	// Decide a's open summary before the re-mine: a grown session
	// whose summary is still under review waits for the decision
	// instead of spending a request that the proposal step would
	// throw away (Codex review E.10).
	for _, it := range openReviewItems(t, d) {
		if err := review.Approve(d, "user", "checked the quotes", it.ID, mineNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
	}

	// Grow session a: a new user turn, then the backfill updates its
	// coverage row.
	appendSessionLine(t, root, "a.jsonl", strings.Repeat("a", 32),
		"11111111-0000-4000-8000-0000000000aa", "2026-01-02T09:05:00.000Z",
		"marker-a one more turn to the session")
	backfillSeed(t, d, cfg)

	rep3 := run()
	if rep3.Requests != 1 || rep3.Summarized != 1 || rep3.Batch != 2 {
		t.Fatalf("run 3 = %+v, want exactly the grown session re-mined, batch 2", rep3)
	}
	users := m.windowUsers()
	if len(users) != 3 {
		t.Fatalf("window requests = %d, want 3 (2 + 1 re-mine)", len(users))
	}
	if !strings.Contains(users[2], "one more turn to the session") {
		t.Errorf("re-mined window = %q, want the grown session with its new turn", users[2])
	}
	rows3 := pass2Rows(t, d)
	grown := rows3["claude-code:"+strings.Repeat("a", 32)]
	if grown.State != "summarized" || grown.Requests != 1 || grown.Batch != 2 ||
		grown.Digest == rows1["claude-code:"+strings.Repeat("a", 32)].Digest {
		t.Errorf("grown row = %+v, want summarized, batch 2, the new digest", grown)
	}
	if b := rows3["claude-code:"+strings.Repeat("b", 32)]; b != rows1["claude-code:"+strings.Repeat("b", 32)] {
		t.Errorf("untouched row changed: %+v", b)
	}
}

// rowsEqual reports whether two pass2 row maps are identical in
// every field, scan time included.
func rowsEqual(a, b map[string]pass2Row) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if bv, ok := b[k]; !ok || bv != av {
			return false
		}
	}
	return true
}

// TestMineFailureIsolated: one session the server answers with
// non-JSON is failed with the parser's reason and the job goes on —
// the others are summarized. Three failures in a row stop the job
// with the last reason and the sessions after it are left alone.
func TestMineFailureIsolated(t *testing.T) {
	t.Run("one failure", func(t *testing.T) {
		_, _, cfg, d := mineEnv(t)
		m := newFakeModel(t, func(system, user string) string {
			if strings.Contains(user, "marker-b") {
				return "no json here at all"
			}
			return validResult
		})
		rep, _ := seedAndMine(t, d, cfg, m, "a", "b", "c")
		if rep.Summarized != 2 || rep.Failed != 1 || rep.Requests != 3 {
			t.Fatalf("report = %+v, want 2 summarized, 1 failed, 3 requests", rep)
		}
		if rep.Stopped != "" {
			t.Errorf("Stopped = %q, want empty (one failure is isolated)", rep.Stopped)
		}
		if rep.ModelFailed {
			t.Errorf("ModelFailed = true, want false (an isolated failure does not stop the run)")
		}
		rows := pass2Rows(t, d)
		if r := rows["claude-code:"+strings.Repeat("b", 32)]; r.State != "failed" ||
			r.Reason != "unparseable model output" {
			t.Errorf("failed row = %+v, want failed with the parser's reason", r)
		}
		for name, want := range map[string]string{"a": "summarized", "c": "summarized"} {
			if r := rows["claude-code:"+strings.Repeat(name, 32)]; r.State != want {
				t.Errorf("row %s = %+v, want %s", name, r, want)
			}
		}
	})

	t.Run("three in a row stop the job", func(t *testing.T) {
		_, _, cfg, d := mineEnv(t)
		m := newFakeModel(t, func(string, string) string { return "no json here at all" })
		rep, _ := seedAndMine(t, d, cfg, m, "a", "b", "c", "d")
		if rep.Failed != 3 || rep.Requests != 3 {
			t.Fatalf("report = %+v, want 3 failed, 3 requests (one per session)", rep)
		}
		want := "model keeps failing: unparseable model output"
		if rep.Stopped != want {
			t.Errorf("Stopped = %q, want %q", rep.Stopped, want)
		}
		if !rep.ModelFailed {
			t.Errorf("ModelFailed = false, want true (model keeps failing is a model stop)")
		}
		rows := pass2Rows(t, d)
		if len(rows) != 3 {
			t.Fatalf("pass2 rows = %d, want 3 (the fourth session is left un-mined)", len(rows))
		}
		if _, ok := rows["claude-code:"+strings.Repeat("d", 32)]; ok {
			t.Errorf("the fourth session was mined after three failures in a row")
		}
	})
}

// TestMineFailedSessionRetried (regression, task rf 2 review): a
// FAILED pass2 row is not terminal — the unchanged digest is re-sent
// on the next run, because the failure (a bad model answer, a 503)
// says nothing about the session's content. Only summarized rows and
// unchanged skipped rows (source-gone and the too-long exception
// aside) are terminal.
func TestMineFailedSessionRetried(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	failing := true
	m := newFakeModel(t, func(string, string) string {
		if failing {
			return "no json here at all"
		}
		return validResult
	})
	writeSession(t, root, "a.jsonl", strings.Repeat("a", 32),
		[]string{"marker-a fix the parser please"})
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}

	rep1, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Failed != 1 || rep1.Requests != 1 {
		t.Fatalf("run 1 = %+v, want 1 failed, 1 request", rep1)
	}
	want := "claude-code:" + strings.Repeat("a", 32)
	if r := pass2Rows(t, d)[want]; r.State != "failed" || r.Reason != "unparseable model output" {
		t.Fatalf("row after run 1 = %+v, want failed with the parser's reason", r)
	}

	// The endpoint is fixed: same digest, the failed row must be
	// re-sent and become summarized.
	failing = false
	rep2, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Summarized != 1 || rep2.Requests != 1 {
		t.Fatalf("run 2 = %+v, want 1 summarized, 1 request (a failed row is retryable)", rep2)
	}
	if r := pass2Rows(t, d)[want]; r.State != "summarized" {
		t.Errorf("row after run 2 = %+v, want summarized", r)
	}
}

// TestMineMultiWindowMerges: a session that needs four windows sends
// four window requests and one merge request, and the merge's summary
// is what the session is summarized with.
func TestMineMultiWindowMerges(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.WindowChars = 400
	// Four user turns, each just under the window cap: one turn per
	// window, four windows.
	turn := "marker-a " + strings.Repeat("word ", 50)
	writeSession(t, root, "a.jsonl", strings.Repeat("a", 32),
		[]string{turn, turn, turn, turn})
	backfillSeed(t, d, cfg)
	m := newFakeModel(t, func(system, string string) string {
		if system == MergePrompt {
			return validMerge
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
	if rep.Requests != 5 || c.Requests() != 5 {
		t.Fatalf("requests = %d, want 5 (4 windows + 1 merge)", rep.Requests)
	}
	if m.merges != 1 {
		t.Errorf("merge requests = %d, want 1", m.merges)
	}
	if rep.Summarized != 1 {
		t.Errorf("report = %+v, want 1 summarized", rep)
	}
	rows := pass2Rows(t, d)
	if r := rows["claude-code:"+strings.Repeat("a", 32)]; r.State != "summarized" ||
		r.Windows != 4 || r.Requests != 5 {
		t.Errorf("row = %+v, want summarized, 4 windows, 5 requests", r)
	}
}

// TestMineUntil: an Until in the past means no request is sent and
// the run says it stopped.
func TestMineUntil(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	seedSessions(t, cfg.History[0].Path, "a", "b")
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "",
		MineOptions{Until: mineNow.Add(-time.Hour)}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if got := atomic.LoadInt32(&m.requests); got != 0 {
		t.Errorf("requests = %d, want 0 (until in the past)", got)
	}
	if rep.Requests != 0 || rep.Sessions != 0 || rep.Stopped == "" {
		t.Errorf("report = %+v, want nothing done and a stop reason", rep)
	}
	if rows := pass2Rows(t, d); len(rows) != 0 {
		t.Errorf("pass2 rows = %d, want 0", len(rows))
	}
}

// TestMineSecondRunRefused: while one run holds the lock (its first
// request is blocked on the fake server), a second run returns
// "another mine run is active" at once and sends nothing.
func TestMineSecondRunRefused(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	gate := make(chan struct{})
	var blocked bool
	m := newFakeModel(t, func(system, string string) string {
		if system == SystemPrompt && !blocked {
			blocked = true
			<-gate
		}
		return validResult
	})
	seedSessions(t, cfg.History[0].Path, "a")
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = m.srv.URL

	type result struct {
		rep MineReport
		err error
	}
	resCh := make(chan result, 1)
	first, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	go func() {
		rep, err := Mine(context.Background(), d, cfg, first, "", MineOptions{}, func() time.Time { return mineNow })
		resCh <- result{rep, err}
	}()

	// Wait until the first run is inside request 1.
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&m.requests) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first run never reached its first request")
		}
		time.Sleep(time.Millisecond)
	}

	second, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New (second): %v", err)
	}
	// The first run holds the lock inside request 1: the second run
	// is refused at once, before sending anything.
	_, err2 := Mine(context.Background(), d, cfg, second, "", MineOptions{}, func() time.Time { return mineNow })
	if err2 == nil || !strings.Contains(err2.Error(), "another mine run is active") {
		t.Fatalf("second run err = %v, want another mine run is active", err2)
	}
	if second.Requests() != 0 {
		t.Errorf("second run sent %d requests, want 0", second.Requests())
	}
	if got := atomic.LoadInt32(&m.maxInFlight); got != 1 {
		t.Errorf("max in flight = %d, want 1", got)
	}

	// Release the first run's request and wait for it to finish.
	close(gate)
	res := <-resCh
	if res.err != nil {
		t.Fatalf("first run: %v", res.err)
	}
	if res.rep.Requests != 1 || res.rep.Summarized != 1 {
		t.Errorf("first run report = %+v, want 1 request, 1 summarized", res.rep)
	}
}

// TestMineTooLongSkipped: a session whose windows pass max_windows is
// skipped with the reason, counted, and sends no request — the
// shorter session after it is still mined.
func TestMineTooLongSkipped(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.WindowChars = 400
	cfg.Model.MaxWindows = 2
	turn := "marker-a " + strings.Repeat("word ", 50)
	writeSession(t, root, "a.jsonl", strings.Repeat("a", 32),
		[]string{turn, turn, turn, turn})
	writeSession(t, root, "b.jsonl", strings.Repeat("b", 32),
		[]string{"marker-b fix the parser please"})
	backfillSeed(t, d, cfg)
	m := newFakeModel(t, func(string, string) string { return validResult })
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if rep.Skipped != 1 || rep.Summarized != 1 || rep.Requests != 1 {
		t.Fatalf("report = %+v, want 1 skipped, 1 summarized, 1 request", rep)
	}
	rows := pass2Rows(t, d)
	want := "claude-code:" + strings.Repeat("a", 32)
	if r := rows[want]; r.State != "skipped" || r.Reason != "too long (4 windows)" || r.Windows != 4 {
		t.Errorf("long row = %+v, want skipped, too long (4 windows), 4 windows", r)
	}
	if r := rows["claude-code:"+strings.Repeat("b", 32)]; r.State != "summarized" {
		t.Errorf("short row = %+v, want summarized", r)
	}
}

// TestMineTooLongReconsideredAfterLimitRaised (finding 11): a
// session skipped as too long under max_windows is terminal while
// the limit holds — the next run with the same digest sends nothing
// — but a raised limit re-sends it: the same digest, the windows go
// out, the row becomes summarized.
func TestMineTooLongReconsideredAfterLimitRaised(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.WindowChars = 400
	cfg.Model.MaxWindows = 1
	turn := "marker-a " + strings.Repeat("word ", 50)
	writeSession(t, root, "a.jsonl", strings.Repeat("a", 32),
		[]string{turn, turn, turn})
	backfillSeed(t, d, cfg)
	m := newFakeModel(t, func(system, string string) string {
		if system == MergePrompt {
			return validMerge
		}
		return validResult
	})
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}

	rep1, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Skipped != 1 || rep1.Requests != 0 {
		t.Fatalf("run 1 = %+v, want 1 skipped, 0 requests", rep1)
	}
	want := "claude-code:" + strings.Repeat("a", 32)
	rows1 := pass2Rows(t, d)
	if r := rows1[want]; r.State != "skipped" || r.Reason != "too long (3 windows)" || r.Windows != 3 {
		t.Fatalf("row after run 1 = %+v, want skipped, too long (3 windows), 3 windows", r)
	}

	// The limit unchanged: the shortcut still holds — nothing sent,
	// no row touched.
	rep2, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Sessions != 0 || rep2.Requests != 0 {
		t.Fatalf("run 2 = %+v, want nothing sent (the limit still holds)", rep2)
	}
	if rows2 := pass2Rows(t, d); !rowsEqual(rows1, rows2) {
		t.Errorf("run 2 changed the pass2 rows (the shortcut must leave them alone)")
	}

	// The limit raised to 5: the same digest is re-sent — three
	// windows plus the merge — and the row becomes summarized.
	cfg.Model.MaxWindows = 5
	rep3, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep3.Summarized != 1 || rep3.Requests != 4 {
		t.Fatalf("run 3 = %+v, want 1 summarized, 4 requests (3 windows + 1 merge)", rep3)
	}
	if r := pass2Rows(t, d)[want]; r.State != "summarized" || r.Requests != 4 {
		t.Errorf("row after run 3 = %+v, want summarized with 4 requests", r)
	}
}

// TestMineGrownWithoutBackfill: a session that grew after the last
// backfill is re-mined by mine alone — the job re-reads the file and
// compares the current digest against its own pass2 row; the coverage
// row is left for the backfill.
func TestMineGrownWithoutBackfill(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	rep1, _ := seedAndMine(t, d, cfg, m, "a", "b")
	if rep1.Requests != 2 {
		t.Fatalf("run 1 = %+v, want 2 requests", rep1)
	}
	covBefore := coverageRows(t, d)
	cfg.Model.BaseURL = m.srv.URL

	// Decide the open summaries before the re-mine: a grown session
	// whose summary is still under review waits for the decision
	// instead of spending a request (Codex review E.10).
	for _, it := range openReviewItems(t, d) {
		if err := review.Approve(d, "user", "checked the quotes", it.ID, mineNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
	}

	appendSessionLine(t, root, "a.jsonl", strings.Repeat("a", 32),
		"11111111-0000-4000-8000-0000000000bb", "2026-01-02T09:06:00.000Z",
		"marker-a a turn added without the backfill")

	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep2, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Requests != 1 || rep2.Summarized != 1 {
		t.Fatalf("run 2 = %+v, want only the grown session re-mined", rep2)
	}
	users := m.windowUsers()
	if len(users) != 3 || !strings.Contains(users[2], "a turn added without the backfill") {
		t.Errorf("run 2 windows = %d, want the grown session re-read with its new turn", len(users))
	}
	// The coverage rows are the backfill's: mine did not touch them.
	if after := coverageRows(t, d); !reflectEqualMaps(covBefore, after) {
		t.Errorf("run 2 changed the coverage table (that is the backfill's job)")
	}
}

// windowUsers returns the window requests' user messages in order.
func (m *fakeModel) windowUsers() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.users...)
}

// reflectEqualMaps is rowsEqual over coverage rows: identical in
// every field, scan time included.
func reflectEqualMaps(a, b map[string]covRow) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if bv, ok := b[k]; !ok || bv != av {
			return false
		}
	}
	return true
}

// pass2Rows reads the whole pass-2 table, keyed by source.
func pass2Rows(t *testing.T, d *db.DB) map[string]pass2Row {
	t.Helper()
	rows, err := d.SQL().Query(`SELECT source, digest, state, reason, windows, requests, candidates,
		invalid, dropped_certain, dropped_uncertain, batch, scanned_at, model FROM pass2 ORDER BY source`)
	if err != nil {
		t.Fatalf("query pass2: %v", err)
	}
	defer rows.Close()
	out := map[string]pass2Row{}
	for rows.Next() {
		var r pass2Row
		if err := rows.Scan(&r.Source, &r.Digest, &r.State, &r.Reason, &r.Windows, &r.Requests,
			&r.Candidates, &r.Invalid, &r.DroppedCertain, &r.DroppedUncertain, &r.Batch, &r.ScannedAt,
			&r.Model); err != nil {
			t.Fatalf("scan pass2: %v", err)
		}
		out[r.Source] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate pass2: %v", err)
	}
	return out
}

// fakeAgentCLI writes a fake agent CLI named name into dir (the test
// points PATH at dir). Each call it records its argv (one argument
// per line) into argv-<n>, its stdin into stdin-<n>, its working
// directory into cwd-<n>, and only whether the synthetic
// MEMORAI_TEST_ENV_MARK= environment marker is present into
// env-hit-<n> — the environment itself is never dumped, so a
// developer's real key can never reach the disk. It bumps the
// counter file in dir and runs body — which may branch on $n, the
// call number. The script is bash and uses no external command (the
// test's PATH holds the fake and nothing else); /bin/sleep,
// /usr/bin/env and /usr/bin/grep are the exceptions, by absolute
// path.
func fakeAgentCLI(t *testing.T, dir, name, body string) {
	t.Helper()
	script := "#!/bin/bash\n" +
		"R=" + dir + "\n" +
		"n=0\n" +
		"[ -f \"$R/counter\" ] && n=$(<\"$R/counter\")\n" +
		"n=$((n+1))\n" +
		"printf '%s\\n' \"$n\" > \"$R/counter\"\n" +
		": > \"$R/argv-$n\"\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\" >> \"$R/argv-$n\"; done\n" +
		"IFS= read -r -d '' data || true\n" +
		"printf '%s' \"$data\" > \"$R/stdin-$n\"\n" +
		"pwd > \"$R/cwd-$n\"\n" +
		"/usr/bin/env | /usr/bin/grep -qF \"MEMORAI_TEST_ENV_MARK=\" && echo hit > \"$R/env-hit-$n\"\n" +
		body
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
}

// agentCallCount is the calls the fake CLI in dir has seen, 0 when
// it was never called.
func agentCallCount(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "counter"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read the fake's counter: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse the fake's counter: %v", err)
	}
	return n
}

// assertEnvHits proves the fake CLI actually saw the synthetic
// environment marker on every call it made: the env itself is never
// dumped, only the marker's presence, so this is also the proof the
// recording path works.
func assertEnvHits(t *testing.T, dir string) {
	t.Helper()
	n := agentCallCount(t, dir)
	for i := 1; i <= n; i++ {
		if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("env-hit-%d", i))); err != nil {
			t.Fatalf("call %d of %d: the synthetic env marker was not recorded: %v", i, n, err)
		}
	}
}

// seedAndMineAgent seeds single-window sessions, backfills them and
// runs one Mine through the agent transport: the model block is the
// enabled agent named by agent, the fake CLI is on PATH through
// t.Setenv, and the client is what model.Open builds for it.
func seedAndMineAgent(t *testing.T, home, root string, cfg store.Config, d *db.DB, agent, body string, names ...string) (MineReport, string) {
	t.Helper()
	seedSessions(t, root, names...)
	backfillSeed(t, d, cfg)
	cfg.Model = store.ModelConfig{
		Enabled: true, Agent: agent,
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("MEMORAI_TEST_ENV_MARK", "mark-1")
	fakeAgentCLI(t, binDir, agent, body)
	c, err := model.Open(cfg.Model, home)
	if err != nil {
		t.Fatalf("model.Open: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	assertEnvHits(t, binDir)
	return rep, binDir
}

// TestMineStopsOnAgentErrors (phase 5b, task 3): a canary that
// fails — the CLI not logged in, or tool evidence in the canary —
// stops the run with the fixed reason after exactly one call (the
// canary), no session row written.
func TestMineStopsOnAgentErrors(t *testing.T) {
	t.Run("canary not logged in", func(t *testing.T) {
		home, root, cfg, d := mineEnv(t)
		body := "printf '{\"is_error\":true,\"result\":\"Not logged in \\u00b7 Please run /login\"}'; exit 1\n"
		rep, binDir := seedAndMineAgent(t, home, root, cfg, d, "claude", body, "a", "b")
		if rep.Stopped != "not logged in" {
			t.Errorf("Stopped = %q, want not logged in", rep.Stopped)
		}
		if !rep.ModelFailed {
			t.Errorf("ModelFailed = false, want true (a failed canary stops the run through the model)")
		}
		if rep.Sessions != 0 || rep.Requests != 1 {
			t.Errorf("report = %+v, want 0 sessions and 1 request (the canary)", rep)
		}
		if n := agentCallCount(t, binDir); n != 1 {
			t.Errorf("the fake saw %d call(s), want exactly 1 (the canary)", n)
		}
		if rows := pass2Rows(t, d); len(rows) != 0 {
			t.Errorf("pass2 rows = %d, want 0 (no session row is written)", len(rows))
		}
	})

	t.Run("canary finds tools", func(t *testing.T) {
		home, root, cfg, d := mineEnv(t)
		body := "printf '{\"is_error\":false,\"num_turns\":2,\"result\":\"NO_TOOLS\"}'\n"
		rep, binDir := seedAndMineAgent(t, home, root, cfg, d, "claude", body, "a")
		if rep.Stopped != "agent can use tools" {
			t.Errorf("Stopped = %q, want agent can use tools", rep.Stopped)
		}
		if rep.Sessions != 0 || rep.Requests != 1 {
			t.Errorf("report = %+v, want 0 sessions and 1 request (the canary)", rep)
		}
		if n := agentCallCount(t, binDir); n != 1 {
			t.Errorf("the fake saw %d call(s), want exactly 1 (the canary)", n)
		}
		if rows := pass2Rows(t, d); len(rows) != 0 {
			t.Errorf("pass2 rows = %d, want 0 (no session row is written)", len(rows))
		}
	})
}

// TestMineStopsAfterCanary (phase 5b, task 3, review focus 4): the
// canary passes, then the first window call fails — the session is
// failed with the fixed reason, the run stops (the second session is
// untouched), and the CLI's failure output (which carries a planted
// secret) is in no table and no report field.
func TestMineStopsAfterCanary(t *testing.T) {
	t.Run("window exits 1 with a limit message", func(t *testing.T) {
		home, root, cfg, d := mineEnv(t)
		body := "if [ \"$n\" -eq 1 ]; then\n" +
			"  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
			"else\n" +
			"  printf 'usage limit reached'\n" +
			"  printf 'usage limit reached' >&2\n" +
			"  exit 1\n" +
			"fi\n"
		rep, binDir := seedAndMineAgent(t, home, root, cfg, d, "claude", body, "a", "b")
		if rep.Stopped != "agent failed" {
			t.Errorf("Stopped = %q, want agent failed", rep.Stopped)
		}
		if !rep.ModelFailed {
			t.Errorf("ModelFailed = false, want true (an agent failure stops the run through the model)")
		}
		if rep.Failed != 1 || rep.Sessions != 1 || rep.Requests != 2 {
			t.Errorf("report = %+v, want 1 failed, 1 session, 2 requests (the canary and 1 window)", rep)
		}
		if n := agentCallCount(t, binDir); n != 2 {
			t.Errorf("the fake saw %d call(s), want 2 (the canary and exactly 1 window)", n)
		}
		rows := pass2Rows(t, d)
		if len(rows) != 1 {
			t.Fatalf("pass2 rows = %d, want 1 (the second session is untouched)", len(rows))
		}
		r := rows["claude-code:"+strings.Repeat("a", 32)]
		if r.State != "failed" || r.Reason != "agent failed" {
			t.Errorf("failed row = %+v, want failed with the fixed reason agent failed", r)
		}
	})

	t.Run("window failure output stays out of the run", func(t *testing.T) {
		const canary = "SECRETCANARY-55"
		home, root, cfg, d := mineEnv(t)
		body := "if [ \"$n\" -eq 1 ]; then\n" +
			"  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
			"else\n" +
			"  printf '%s' '" + canary + "'; printf '%s' '" + canary + "' >&2; exit 3\n" +
			"fi\n"
		rep, binDir := seedAndMineAgent(t, home, root, cfg, d, "claude", body, "a", "b")
		if rep.Stopped != "agent failed" {
			t.Errorf("Stopped = %q, want agent failed", rep.Stopped)
		}
		if n := agentCallCount(t, binDir); n != 2 {
			t.Errorf("the fake saw %d call(s), want 2 (the canary and exactly 1 window)", n)
		}
		if strings.Contains(rep.Stopped, canary) {
			t.Errorf("the stop reason %q carries the CLI output", rep.Stopped)
		}
		for src, r := range pass2Rows(t, d) {
			data, err := json.Marshal(r)
			if err != nil {
				t.Fatalf("marshal row %s: %v", src, err)
			}
			if strings.Contains(string(data), canary) {
				t.Errorf("pass2 row %s carries the CLI output: %s", src, data)
			}
		}
	})
}

// TestMinePauseDuringCanary (phase 5b, task 3): a pause set while
// the canary is waiting (as mine pause would from another shell)
// stops the run before the first window: zero window calls, the
// pause as the stop reason, no session row.
func TestMinePauseDuringCanary(t *testing.T) {
	home, root, cfg, d := mineEnv(t)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("MEMORAI_TEST_ENV_MARK", "mark-1")
	// The canary writes a started file, waits for a go file, then
	// answers NO_TOOLS: the test sets the pause while it waits.
	body := "if [ \"$n\" -eq 1 ]; then\n" +
		"  : > \"$R/started\"\n" +
		"  while [ ! -f \"$R/go\" ]; do /bin/sleep 0.01; done\n" +
		"fi\n" +
		"printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n"
	fakeAgentCLI(t, binDir, "claude", body)
	seedSessions(t, root, "a", "b")
	backfillSeed(t, d, cfg)
	cfg.Model = store.ModelConfig{
		Enabled: true, Agent: "claude",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	c, err := model.Open(cfg.Model, home)
	if err != nil {
		t.Fatalf("model.Open: %v", err)
	}

	resCh := make(chan MineReport, 1)
	go func() {
		rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
		if err != nil {
			t.Errorf("Mine: %v", err)
		}
		resCh <- rep
	}()

	// Wait until the canary is running (started), then set the
	// pause and release the canary.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(binDir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the canary never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := SetPaused(d, true); err != nil {
		t.Fatalf("SetPaused: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "go"), nil, 0o600); err != nil {
		t.Fatalf("write the go file: %v", err)
	}
	rep := <-resCh

	if rep.Stopped != "paused" {
		t.Errorf("Stopped = %q, want paused (the pause set during the canary)", rep.Stopped)
	}
	if n := agentCallCount(t, binDir); n != 1 {
		t.Errorf("the fake saw %d call(s), want exactly 1 (the canary: 0 window calls)", n)
	}
	assertEnvHits(t, binDir)
	if rows := pass2Rows(t, d); len(rows) != 0 {
		t.Errorf("pass2 rows = %d, want 0 (no session row is written)", len(rows))
	}
}

// TestMineKeyCommandFailureIsNotARequest (Codex review round 1):
// an endpoint whose key command fails spends no request — the
// session row and the report both say zero requests and batch zero,
// the run stops with the fixed reason, and the second session is
// untouched.
func TestMineKeyCommandFailureIsNotARequest(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	m := newFakeModel(t, func(string, string) string { return validResult })
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := filepath.Join(dir, "keycmd")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write the key command: %v", err)
	}
	cfg.Model.BaseURL = m.srv.URL
	cfg.Model.KeyCommand = []string{script}
	seedSessions(t, root, "a", "b")
	backfillSeed(t, d, cfg)
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if rep.Stopped != "key command failed" {
		t.Errorf("Stopped = %q, want key command failed", rep.Stopped)
	}
	if rep.Requests != 0 || rep.Batch != 0 {
		t.Errorf("report = %+v, want 0 requests and batch 0 (a failed key command spends nothing)", rep)
	}
	if n := atomic.LoadInt32(&m.requests); n != 0 {
		t.Errorf("the endpoint saw %d request(s), want 0", n)
	}
	rows := pass2Rows(t, d)
	if len(rows) != 1 {
		t.Fatalf("pass2 rows = %d, want exactly 1 (the failed session; the second is untouched)", len(rows))
	}
	var row pass2Row
	for _, r := range rows {
		row = r
	}
	if row.State != "failed" || row.Reason != "key command failed" {
		t.Errorf("row = state %q reason %q, want failed / key command failed", row.State, row.Reason)
	}
	if row.Requests != 0 || row.Batch != 0 {
		t.Errorf("row requests = %d batch = %d, want 0 and 0", row.Requests, row.Batch)
	}
}

// TestMineRecordsModel (finding 8): every pass2 row the run writes
// carries the model that produced it — the configured model name for
// the endpoint transport, the agent name plus the configured model
// for the agent transport, or the agent name plus default when the
// agent block names no model.
func TestMineRecordsModel(t *testing.T) {
	t.Run("endpoint", func(t *testing.T) {
		_, root, cfg, d := mineEnv(t)
		m := newFakeModel(t, func(string, string) string { return validResult })
		seedSessions(t, cfg.History[0].Path, "a", "b")
		backfillSeed(t, d, cfg)
		// b's file goes away after the backfill: its row is the
		// source-gone skip, written by the run — it carries the
		// model too.
		if err := os.Remove(filepath.Join(root, "b.jsonl")); err != nil {
			t.Fatalf("remove b.jsonl: %v", err)
		}
		cfg.Model.BaseURL = m.srv.URL
		c, err := model.New(cfg.Model, nil)
		if err != nil {
			t.Fatalf("model.New: %v", err)
		}
		rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
		if err != nil {
			t.Fatalf("Mine: %v", err)
		}
		if rep.Summarized != 1 || rep.Skipped != 1 {
			t.Fatalf("report = %+v, want 1 summarized and 1 skipped", rep)
		}
		rows := pass2Rows(t, d)
		if len(rows) != 2 {
			t.Fatalf("pass2 rows = %d, want 2", len(rows))
		}
		for src, r := range rows {
			if r.Model != "test" {
				t.Errorf("row %s (%s) model = %q, want %q (the configured model name)", src, r.State, r.Model, "test")
			}
		}
	})

	t.Run("agent, no model set", func(t *testing.T) {
		home, root, cfg, d := mineEnv(t)
		body := "if [ \"$n\" -eq 1 ]; then\n" +
			"  printf '%s' '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
			"else\n" +
			"  printf '%s' '{\"is_error\":false,\"num_turns\":1,\"result\":" + strconv.Quote(validResult) + "}'\n" +
			"fi\n"
		rep, _ := seedAndMineAgent(t, home, root, cfg, d, "claude", body, "a")
		if rep.Summarized != 1 {
			t.Fatalf("report = %+v, want 1 summarized", rep)
		}
		rows := pass2Rows(t, d)
		if len(rows) != 1 {
			t.Fatalf("pass2 rows = %d, want 1", len(rows))
		}
		for src, r := range rows {
			if r.Model != "claude:default" {
				t.Errorf("row %s model = %q, want claude:default (no model set)", src, r.Model)
			}
		}
	})

	t.Run("agent, model set", func(t *testing.T) {
		home, root, cfg, d := mineEnv(t)
		seedSessions(t, root, "a")
		backfillSeed(t, d, cfg)
		cfg.Model = store.ModelConfig{
			Enabled: true, Agent: "claude", Model: "qwen3.8-27b",
			TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
		}
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		body := "if [ \"$n\" -eq 1 ]; then\n" +
			"  printf '%s' '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
			"else\n" +
			"  printf '%s' '{\"is_error\":false,\"num_turns\":1,\"result\":" + strconv.Quote(validResult) + "}'\n" +
			"fi\n"
		fakeAgentCLI(t, binDir, "claude", body)
		c, err := model.Open(cfg.Model, home)
		if err != nil {
			t.Fatalf("model.Open: %v", err)
		}
		rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
		if err != nil {
			t.Fatalf("Mine: %v", err)
		}
		if rep.Summarized != 1 {
			t.Fatalf("report = %+v, want 1 summarized", rep)
		}
		rows := pass2Rows(t, d)
		if len(rows) != 1 {
			t.Fatalf("pass2 rows = %d, want 1", len(rows))
		}
		for src, r := range rows {
			if r.Model != "claude:qwen3.8-27b" {
				t.Errorf("row %s model = %q, want claude:qwen3.8-27b (the agent plus its configured model)", src, r.Model)
			}
		}
	})
}

// TestBatchModelSurvivesRemine (Codex #2): the run's model is stored
// against the batch the run takes — a re-mine with a different model
// moves the pass2 row to the new batch, and the old batch's model
// would be lost with it: BatchQuality must report each batch's own
// model, whatever the pass2 rows carry now.
func TestBatchModelSurvivesRemine(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	// The answer carries a note item: only the model's items carry
	// the batch on the review items, so without one the batch would
	// not appear in the quality report at all. The note text differs
	// between the two runs: a repeated item is a known hash and is
	// not proposed again, so the second batch needs its own item.
	var sent int32
	itemResult := func() string {
		text := "The user prefers sqlite"
		if atomic.AddInt32(&sent, 1) > 1 {
			text = "The user prefers a single store"
		}
		return `{"summary":"They wanted a parser fix and chose sqlite","summary_lines":[1],"items":[{"kind":"note","text":"` + text + `","lines":[1]}]}`
	}
	m := newFakeModel(t, func(string, string) string { return itemResult() })
	seedSessions(t, cfg.History[0].Path, "a")
	backfillSeed(t, d, cfg)
	cfg.Model.Model = "a"
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep1, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Summarized != 1 || rep1.Batch != 1 {
		t.Fatalf("run 1 = %+v, want 1 summarized, batch 1", rep1)
	}
	// Decide the summary, let the session grow, mine it with a
	// different model: the pass2 row moves to batch 2.
	for _, it := range openReviewItems(t, d) {
		if err := review.Approve(d, "user", "checked the quotes", it.ID, mineNow); err != nil {
			t.Fatalf("Approve: %v", err)
		}
	}
	appendSessionLine(t, root, "a.jsonl", strings.Repeat("a", 32),
		"11111111-0000-4000-8000-0000000000bb", "2026-01-02T09:06:00.000Z",
		"marker-a a turn added after the first mine")
	cfg.Model.Model = "b"
	rep2, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Summarized != 1 || rep2.Batch != 2 {
		t.Fatalf("run 2 = %+v, want 1 summarized, batch 2", rep2)
	}
	if r := pass2Rows(t, d)["claude-code:"+strings.Repeat("a", 32)]; r.Batch != 2 || r.Model != "b" {
		t.Fatalf("row = %+v, want the single pass2 row in batch 2 with model b", r)
	}
	batches, err := BatchQuality(d, cfg)
	if err != nil {
		t.Fatalf("BatchQuality: %v", err)
	}
	models := map[int]string{}
	for _, b := range batches {
		models[b.ID] = b.Model
	}
	if models[1] != "a" {
		t.Errorf("batch 1 model = %q, want %q (the model of the run that opened it)", models[1], "a")
	}
	if models[2] != "b" {
		t.Errorf("batch 2 model = %q, want %q", models[2], "b")
	}
}

// TestMineRefusesSecretModelName (Codex #5): a configured model name
// matching a secret pattern is not used at all — the run refuses
// before any request or row write, with the fixed field-only
// message (no value), and neither pass2 nor the audit carries the
// value.
func TestMineRefusesSecretModelName(t *testing.T) {
	_, _, cfg, d := mineEnv(t)
	// The canary is built at runtime so no source line itself
	// matches a rule: this repo will be public.
	modelName := "sk-" + strings.Repeat("a", 20)
	m := newFakeModel(t, func(string, string) string { return validResult })
	seedSessions(t, cfg.History[0].Path, "a")
	backfillSeed(t, d, cfg)
	cfg.Model.Model = modelName
	cfg.Model.BaseURL = m.srv.URL
	c, err := model.New(cfg.Model, nil)
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	_, err = Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err == nil || err.Error() != "memorai: model.model matches a secret pattern; not used" {
		t.Fatalf("Mine err = %v, want the fixed secret-model message", err)
	}
	if got := atomic.LoadInt32(&m.requests); got != 0 {
		t.Errorf("requests = %d, want 0 (the run refuses before any request)", got)
	}
	if rows := pass2Rows(t, d); len(rows) != 0 {
		t.Errorf("pass2 rows = %d, want 0 (no row write)", len(rows))
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM audit WHERE before LIKE ? OR after LIKE ?`,
		"%"+modelName+"%", "%"+modelName+"%").Scan(&n); err != nil {
		t.Fatalf("query the audit: %v", err)
	}
	if n != 0 {
		t.Errorf("audit events carrying the model value = %d, want 0", n)
	}
}
