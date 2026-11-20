// The Codex review F fixes (phase 3): a body-read timeout that
// stops the run like any timeout, the timeout's stop reason winning
// over the three-failures-in-a-row reason, and a grown session over
// max_windows that waits for its open summary's decision instead of
// being skipped with the new digest. The fake model is the same
// httptest endpoint as the other mine tests: nothing here talks to a
// real model.
package mining

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/model"
)

// TestMineBodyReadTimeoutStopsRun (Codex fix F.2): the endpoint
// sends the headers, then the body stalls past the client's own
// timeout while the model's context is still live: the body read
// fails with a timeout — the session is failed with the fixed code
// and the run stops at once, no second request.
func TestMineBodyReadTimeoutStopsRun(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.TimeoutSeconds = 30
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.(http.Flusher).Flush()
		time.Sleep(2 * time.Second)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()
	seedSessions(t, root, "a", "b")
	backfillSeed(t, d, cfg)
	cfg.Model.BaseURL = srv.URL
	c, err := model.New(cfg.Model, &http.Client{Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatalf("model.New: %v", err)
	}
	rep, err := Mine(context.Background(), d, cfg, c, "", MineOptions{}, func() time.Time { return mineNow })
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("the server saw %d request(s), want exactly 1 (the run stops after the timeout)", hits)
	}
	if rep.Failed != 1 || rep.Stopped != "model timeout" {
		t.Errorf("report = %+v, want 1 failed and stopped with model timeout", rep)
	}
	rows := pass2Rows(t, d)
	if r := rows["claude-code:"+strings.Repeat("a", 32)]; r.State != "failed" || r.Reason != "timeout" {
		t.Errorf("row a = %+v, want failed with the fixed code timeout", r)
	}
	if _, ok := rows["claude-code:"+strings.Repeat("b", 32)]; ok {
		t.Errorf("the second session was mined after the timeout stop")
	}
}

// TestMineTimeoutThirdInARowIsModelTimeout (Codex fix F.2): two
// failures for any reason, then a timeout — the stop reason is
// model timeout, not the three-failures-in-a-row reason: a slow
// local model is the run's reason to stop.
func TestMineTimeoutThirdInARowIsModelTimeout(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.TimeoutSeconds = 1
	m := newFakeModel(t, func(string, user string) string {
		if strings.Contains(user, "marker-c") {
			time.Sleep(2 * time.Second)
		}
		return "no json here at all"
	})
	seedSessions(t, root, "a", "b", "c")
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
	if rep.Failed != 3 || rep.Requests != 3 {
		t.Fatalf("report = %+v, want 3 failed, 3 requests", rep)
	}
	if rep.Stopped != "model timeout" {
		t.Errorf("Stopped = %q, want model timeout (the timeout wins over the three-in-a-row reason)", rep.Stopped)
	}
	rows := pass2Rows(t, d)
	if r := rows["claude-code:"+strings.Repeat("c", 32)]; r.State != "failed" || r.Reason != "timeout" {
		t.Errorf("row c = %+v, want failed with the fixed code timeout", r)
	}
}

// TestMineGrownTooLongWaitsForReview (Codex fix F.3): a summarized
// session that grows past max_windows while its summary is still
// under review waits for the decision — the too-long skip must not
// write the row first, or the new digest would sit marked skipped
// for that digest after the approval.
func TestMineGrownTooLongWaitsForReview(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	sid := strings.Repeat("a", 32)
	cfg.Model.WindowChars = 400
	cfg.Model.MaxWindows = 1
	turn := "marker-a " + strings.Repeat("word ", 50)
	writeSession(t, root, "a.jsonl", sid, []string{turn})
	backfillSeed(t, d, cfg)
	m := newFakeModel(t, func(string, string) string { return validResult })
	cfg.Model.BaseURL = m.srv.URL
	rep1 := mineRun(t, d, cfg)
	if rep1.Requests != 1 || rep1.Candidates != 1 {
		t.Fatalf("run 1 = %+v, want 1 request, 1 candidate (the summary)", rep1)
	}
	rows1 := pass2Rows(t, d)

	// Grow to two windows while the summary is still open.
	appendSessionLine(t, root, "a.jsonl", sid,
		"11111111-0000-4000-8000-0000000000aa", "2026-01-02T09:05:00.000Z",
		"marker-a "+strings.Repeat("word ", 50))
	rep2 := mineRun(t, d, cfg)
	if rep2.Requests != 0 || rep2.Waiting != 1 || rep2.Skipped != 0 || rep2.Sessions != 0 {
		t.Errorf("run 2 = %+v, want no request, 1 waiting, nothing written (the summary is under review)", rep2)
	}
	if !rowsEqual(rows1, pass2Rows(t, d)) {
		t.Errorf("run 2 changed the pass2 row (a grown session over max_windows must not be skipped while its summary is open)")
	}
}
