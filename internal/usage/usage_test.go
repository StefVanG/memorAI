// Package usage_test drives the tool call counts: a record
// increments one row per (client, repo, tool, UTC day), rows older
// than 90 days are pruned by the next record, bad names are dropped
// (never an error), and concurrent records lose no increment.
package usage_test

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/usage"
)

func openDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// countToolCall reads the stored n for the key from the table.
func countToolCall(t *testing.T, d *db.DB, client, repo, tool, day string) int {
	t.Helper()
	var n int
	err := d.SQL().QueryRow(
		`SELECT n FROM tool_calls WHERE client=? AND repo=? AND tool=? AND day=?`,
		client, repo, tool, day).Scan(&n)
	if err != nil {
		t.Fatalf("read tool_calls (%s, %s, %s, %s): %v", client, repo, tool, day, err)
	}
	return n
}

// testNow is a fixed UTC instant: every test compares stored days
// against it, so the suite never races the wall clock across a day
// boundary.
var testNow = time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

// TestRecordAndCounts: three calls of memorai_query and one of
// memorai_brief count per tool for the client, over all repos, in
// the 7-day window; a call 8 days ago is stored, but outside it.
func TestRecordAndCounts(t *testing.T) {
	d := openDB(t)
	for i := 0; i < 3; i++ {
		if err := usage.Record(d, "codex-mcp-client", "repo-id", "memorai_query", testNow); err != nil {
			t.Fatalf("Record memorai_query: %v", err)
		}
	}
	if err := usage.Record(d, "codex-mcp-client", "repo-id", "memorai_brief", testNow); err != nil {
		t.Fatalf("Record memorai_brief: %v", err)
	}
	old := testNow.AddDate(0, 0, -8)
	if err := usage.Record(d, "codex-mcp-client", "repo-id", "memorai_query", old); err != nil {
		t.Fatalf("Record the 8-day-old call: %v", err)
	}
	got, err := usage.Counts(d, []string{"codex-mcp-client"}, testNow, 7)
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	want := map[string]int{"memorai_query": 3, "memorai_brief": 1}
	if len(got) != len(want) {
		t.Fatalf("Counts = %#v, want %#v (the 8-day-old call is outside the 7-day window)", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("Counts[%q] = %d, want %d", k, got[k], v)
		}
	}
}

// TestRecordPrunesAfter90Days: a row 91 days old is dropped by the
// next record — the counts are kept 90 days, no more.
func TestRecordPrunesAfter90Days(t *testing.T) {
	d := openDB(t)
	oldDay := testNow.AddDate(0, 0, -91)
	if err := usage.Record(d, "codex-mcp-client", "repo-id", "memorai_query", oldDay); err != nil {
		t.Fatalf("Record the old call: %v", err)
	}
	if n := countToolCall(t, d, "codex-mcp-client", "repo-id", "memorai_query", oldDay.UTC().Format("2006-01-02")); n != 1 {
		t.Fatalf("before the new record: n = %d, want 1", n)
	}
	if err := usage.Record(d, "codex-mcp-client", "repo-id", "memorai_query", testNow); err != nil {
		t.Fatalf("Record the new call: %v", err)
	}
	var n int
	err := d.SQL().QueryRow(
		`SELECT COUNT(*) FROM tool_calls WHERE client=? AND repo=? AND tool=? AND day=?`,
		"codex-mcp-client", "repo-id", "memorai_query", oldDay.UTC().Format("2006-01-02")).Scan(&n)
	if err != nil {
		t.Fatalf("read the old row: %v", err)
	}
	if n != 0 {
		t.Fatalf("the 91-day-old row survived a new record: n = %d, want 0", n)
	}
}

// TestRecordRefusesBadNames: a client that fails sightings.Valid —
// a secret, over 64 bytes, a control character — or a tool name
// without the memorai_ prefix, is not stored and Record returns nil:
// a count must never fail the call that triggered it.
func TestRecordRefusesBadNames(t *testing.T) {
	d := openDB(t)
	cases := []struct {
		client, tool string
	}{
		{"sk-" + strings.Repeat("a1b2c3", 10), "memorai_query"}, // a secret
		{strings.Repeat("n", 65), "memorai_query"},              // 65 bytes
		{"a\x07b", "memorai_query"},                             // a control character
		{"", "memorai_query"},                                   // empty
		{"codex-mcp-client", "memoraiquery"},                    // no memorai_ prefix
		{"codex-mcp-client", "query"},                           // no memorai_ prefix
	}
	for _, c := range cases {
		if err := usage.Record(d, c.client, "repo-id", c.tool, testNow); err != nil {
			t.Fatalf("Record(%q, %q) = %v, want nil (a bad name is dropped, not an error)", c.client, c.tool, err)
		}
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM tool_calls`).Scan(&n); err != nil {
		t.Fatalf("count tool_calls: %v", err)
	}
	if n != 0 {
		t.Fatalf("tool_calls holds %d rows, want none", n)
	}
}

// TestRecordConcurrent (review focus 4): eight goroutines × 25
// records of the same key into one store — every increment lands,
// and -race is clean.
func TestRecordConcurrent(t *testing.T) {
	d := openDB(t)
	const (
		goroutines   = 8
		perGoroutine = 25
	)
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*perGoroutine)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if err := usage.Record(d, "codex-mcp-client", "repo-id", "memorai_query", testNow); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Record: %v", err)
	}
	if n := countToolCall(t, d, "codex-mcp-client", "repo-id", "memorai_query", testNow.UTC().Format("2006-01-02")); n != goroutines*perGoroutine {
		t.Fatalf("n = %d, want %d (no lost increment)", n, goroutines*perGoroutine)
	}
}
