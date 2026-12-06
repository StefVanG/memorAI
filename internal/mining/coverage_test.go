// Package mining's coverage tests (phase 2, task 2). The synthetic
// history roots are the checked-in Claude Code fixtures, copied under
// their real names into a temp dir — nothing about any real machine
// or person is hardcoded, and no canary secret appears anywhere.
package mining

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/store"
)

// fixtureProj is the checked-in Claude Code fixture tree.
func fixtureProj() string {
	return filepath.Join("..", "history", "testdata", "claude", "proj")
}

// copyTree copies the file tree at src to dst (test setup only).
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
}

// testNow is the fixed "now" the test runs are recorded with.
func testNow() time.Time { return time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC) }

// env copies the Claude fixture under userHome/claude and returns the
// user home, the root, a config pointing at the root and a fresh
// database.
func env(t *testing.T) (userHome, root string, cfg store.Config, d *db.DB) {
	t.Helper()
	userHome = t.TempDir()
	root = filepath.Join(userHome, "claude")
	copyTree(t, fixtureProj(), root)
	cfg = store.Config{History: []store.HistoryRoot{
		{Adapter: "claude-code", Root: "~/claude", Path: root},
	}}
	d, err := db.Open(filepath.Join(t.TempDir(), "memorai.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return
}

// coverageRows reads the whole coverage table, keyed by source.
func coverageRows(t *testing.T, d *db.DB) map[string]covRow {
	t.Helper()
	rows, err := d.SQL().Query(`SELECT source, kind, adapter, digest, state, reason, units,
		candidates, dropped_certain, dropped_uncertain, scanned_at FROM coverage ORDER BY source`)
	if err != nil {
		t.Fatalf("query coverage: %v", err)
	}
	defer rows.Close()
	out := map[string]covRow{}
	for rows.Next() {
		var r covRow
		if err := rows.Scan(&r.Source, &r.Kind, &r.Adapter, &r.Digest, &r.State, &r.Reason,
			&r.Units, &r.Candidates, &r.DroppedCertain, &r.DroppedUncertain, &r.ScannedAt); err != nil {
			t.Fatalf("scan coverage: %v", err)
		}
		out[r.Source] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate coverage: %v", err)
	}
	return out
}

// setting reads one settings value, failing the test when the key is
// absent.
func setting(t *testing.T, d *db.DB, key string) string {
	t.Helper()
	var v string
	if err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); err != nil {
		t.Fatalf("setting %s: %v", key, err)
	}
	return v
}

// userTurns counts the user turns of a parsed session.
func userTurns(s history.Session) int {
	n := 0
	for _, tr := range s.Turns {
		if tr.Kind == history.User {
			n++
		}
	}
	return n
}

// parseFixture parses one fixture session and fails the test when it
// does not parse.
func parseFixture(t *testing.T, root, rel string) history.Session {
	t.Helper()
	s, err := history.ClaudeCode().Parse(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	return s
}

// uniqueS1 copies s1.jsonl to dst with its session id replaced by id,
// so several copies of the same conversation carry distinct
// fingerprints.
func uniqueS1(t *testing.T, src, dst, id string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	const orig = "c8f1a2b4-3d5e-4f6a-8b7c-9d0e1f2a3b4c"
	if !strings.Contains(string(data), orig) {
		t.Fatalf("s1.jsonl fixture no longer carries %s", orig)
	}
	data = []byte(strings.ReplaceAll(string(data), orig, id))
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// userLine renders one synthetic Claude Code user turn as a JSONL line:
// an interactive user turn whose text carries no secret, so it parses to
// exactly one user turn.
func userLine(id, uuid, ts, text string) string {
	return userLineCWD(id, uuid, ts, text, "/tmp/proj")
}

// userLineCWD is userLine with a recorded working folder: the
// memorai-run skip matches the session's cwd, so the synthetic
// sessions must carry the folders the test lays down.
func userLineCWD(id, uuid, ts, text, cwd string) string {
	return fmt.Sprintf(
		`{"type":"user","sessionId":%q,"uuid":%q,"parentUuid":"","timestamp":%q,`+
			`"cwd":%q,"gitBranch":"main","version":"2.1.325",`+
			`"message":{"role":"user","content":%q}}`, id, uuid, ts, cwd, text)
}

// writeSessionCWD is writeSession (candidates_test.go) with the
// recorded working folder: one user turn per line, the cwd in every
// entry.
func writeSessionCWD(t *testing.T, root, name, sid, cwd string, lines ...string) {
	t.Helper()
	var b strings.Builder
	for i, l := range lines {
		uuid := fmt.Sprintf("11111111-0000-4000-8000-%012d", i+1)
		ts := fmt.Sprintf("2026-01-02T09:00:%02d.000Z", i)
		b.WriteString(userLineCWD(sid, uuid, ts, l, cwd))
		b.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(root, name), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// codexSessionFile writes a synthetic Codex session at path (a name
// the codex adapter recognizes): one session_meta (id, cwd) and one
// user input_text turn, interactive origin.
func codexSessionFile(t *testing.T, path, id, cwd, text string) {
	t.Helper()
	lines := []map[string]any{
		{
			"timestamp": "2026-01-02T09:00:00.000Z", "type": "session_meta",
			"payload": map[string]any{
				"id": id, "cwd": cwd, "cli_version": "0.1.0", "source": "vscode",
			},
		},
		{
			"timestamp": "2026-01-02T09:00:01.000Z", "type": "response_item",
			"payload": map[string]any{
				"type": "message", "role": "user",
				"content": []map[string]any{{"type": "input_text", "text": text}},
			},
		},
	}
	var b strings.Builder
	for _, l := range lines {
		data, err := json.Marshal(l)
		if err != nil {
			t.Fatalf("marshal session line: %v", err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// clearRoot removes every entry under root (files and subdirs), leaving
// the empty root dir, so a test can lay down exactly the files it needs.
func clearRoot(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

// TestBackfillCoverageStates: one run over the fixture root records
// every session by its fingerprint — parsed with its user-turn count,
// skipped with its origin as the reason (delegated, subagent) and
// failed on the unknown shapes under their file path with the
// adapter's safe error. One audited write per row; the last run's
// time, discovered count and root errors land in settings.
func TestBackfillCoverageStates(t *testing.T) {
	userHome, root, cfg, d := env(t)
	// tail.jsonl shares s1.jsonl's session id (a fixture
	// convenience); drop it so every fingerprint here is unique.
	if err := os.Remove(filepath.Join(root, "tail.jsonl")); err != nil {
		t.Fatal(err)
	}
	now := testNow()
	nowStr := now.UTC().Format(time.RFC3339)

	rep, err := Backfill(d, cfg, userHome, Options{}, now)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Sources != 5 || rep.Parsed != 1 || rep.Skipped != 2 || rep.Failed != 2 ||
		rep.Pending != 0 || rep.Candidates != 0 || rep.DroppedCertain != 0 || rep.DroppedUncertain != 0 {
		t.Errorf("report = %+v, want 5 sources: 1 parsed, 2 skipped, 2 failed, nothing else", rep)
	}
	if len(rep.RootErrors) != 0 {
		t.Errorf("RootErrors = %v, want none", rep.RootErrors)
	}

	rows := coverageRows(t, d)
	if len(rows) != 5 {
		t.Fatalf("coverage rows = %d, want 5", len(rows))
	}

	s1 := parseFixture(t, root, "s1.jsonl")
	if r := rows[s1.Fingerprint()]; r.State != "parsed" || r.Digest != s1.Digest ||
		r.Units != userTurns(s1) || r.Reason != "" || r.Kind != "session" ||
		r.Adapter != "claude-code" || r.ScannedAt != nowStr {
		t.Errorf("s1 row = %+v, want parsed, its digest, %d user turns, no reason", r, userTurns(s1))
	}

	sdk := parseFixture(t, root, "sdk.jsonl")
	if r := rows[sdk.Fingerprint()]; r.State != "skipped" || r.Reason != "delegated" || r.Units != 0 {
		t.Errorf("sdk row = %+v, want skipped as delegated", r)
	}

	sub := parseFixture(t, root, filepath.Join("s1", "subagents", "agent-a1.jsonl"))
	if r := rows[sub.Fingerprint()]; r.State != "skipped" || r.Reason != "subagent" {
		t.Errorf("subagent row = %+v, want skipped as subagent", r)
	}

	for _, name := range []string{"badblock.jsonl", "unknown.jsonl"} {
		p := filepath.Join(root, name)
		_, perr := history.ClaudeCode().Parse(p)
		if perr == nil {
			t.Fatalf("%s: expected a parse failure", name)
		}
		if r := rows[p]; r.State != "failed" || r.Reason != perr.Error() || r.Digest != "" || r.Units != 0 {
			t.Errorf("%s row = %+v, want failed under its path with the adapter's error", name, r)
		}
	}

	// Five rows plus the five settings keys: ten audited writes,
	// all by the job itself.
	evs, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 10 {
		t.Fatalf("audit events = %d, want 10 (5 rows + 5 settings)", len(evs))
	}
	for _, ev := range evs {
		if ev.Actor != "memorai" || ev.Op != "backfill" || (ev.Table != "coverage" && ev.Table != "settings") {
			t.Errorf("audit event %+v, want actor memorai, op backfill, table coverage or settings", ev)
		}
	}
	if got := setting(t, d, "backfill_last_run"); got != nowStr {
		t.Errorf("backfill_last_run = %q, want %q", got, nowStr)
	}
	if got := setting(t, d, "backfill_discovered"); got != "5" {
		t.Errorf("backfill_discovered = %q, want \"5\"", got)
	}
	if got := setting(t, d, "backfill_root_errors"); got != "[]" {
		t.Errorf("backfill_root_errors = %q, want \"[]\"", got)
	}
}

// TestSymlinkHistoryRootIsIncomplete (Codex fix A.3): a history root
// that is a symlink — even to a directory that parses fine — is a
// root error, like an unreadable one: the sessions it serves are read
// through a path the user did not configure, and a root that swaps
// from a directory to a symlink would silently change what is
// covered. The verdict says so; the hole closes when the root is a
// directory again.
func TestSymlinkHistoryRootIsIncomplete(t *testing.T) {
	_, root, cfg, d := env(t)
	clearRoot(t, root)
	// The sessions live in a plain directory; the root is a symlink
	// to it.
	real := filepath.Join(filepath.Dir(root), "claude-real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	const sid = "c8f1a2b4-3d5e-4f6a-8b7c-9d0e1f2a3b4c"
	writeSession(t, real, "s1.jsonl", sid, []string{userLine(sid, "11111111-0000-4000-8000-000000000011",
		"2026-01-02T09:00:00.000Z", "fix the failing test")})
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}

	now := testNow()
	rep, err := Backfill(d, cfg, "", Options{}, now)
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	want := root + ": symlink root"
	if len(rep.RootErrors) != 1 || rep.RootErrors[0] != want {
		t.Errorf("RootErrors = %v, want [%q]", rep.RootErrors, want)
	}
	if rep.Sources != 0 || rep.Parsed != 0 {
		t.Errorf("report = %+v, want nothing read through the symlink", rep)
	}
	if got := setting(t, d, "backfill_root_errors"); got != `["`+want+`"]` {
		t.Errorf("backfill_root_errors = %s, want %q", got, `["`+want+`"]`)
	}
	sum, err := Coverage(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Complete {
		t.Fatalf("coverage complete with a symlink root, Why = %v", sum.Why)
	}
	found := false
	for _, w := range sum.Why {
		if w == "a root failed to read in the last run: "+want {
			found = true
		}
	}
	if !found {
		t.Errorf("Why = %v, want the symlink root error named", sum.Why)
	}

	// The root back to a plain directory: the hole closes and the
	// sessions are covered.
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(real, root); err != nil {
		t.Fatal(err)
	}
	if _, err := Backfill(d, cfg, "", Options{}, now.Add(time.Hour)); err != nil {
		t.Fatalf("Backfill run 2: %v", err)
	}
	sum, err = Coverage(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Complete || len(sum.Why) != 0 {
		t.Errorf("after the root is a directory again: Complete = %v, Why = %v, want complete", sum.Complete, sum.Why)
	}
}

// TestBackfillResumesAndSkipsUnchanged (review focus 3): a second run
// over unchanged sources writes nothing — no coverage row, no audit
// event — and appending a line to one session re-reads exactly that
// one.
func TestBackfillResumesAndSkipsUnchanged(t *testing.T) {
	userHome, root, cfg, d := env(t)
	if err := os.Remove(filepath.Join(root, "tail.jsonl")); err != nil {
		t.Fatal(err)
	}
	now := testNow()
	if _, err := Backfill(d, cfg, userHome, Options{}, now); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	rows1 := coverageRows(t, d)
	evs1, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}

	rep, err := Backfill(d, cfg, userHome, Options{}, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep.Sources != 5 || rep.Parsed != 0 || rep.Skipped != 0 || rep.Failed != 0 ||
		rep.Pending != 0 || rep.Candidates != 0 || len(rep.RootErrors) != 0 {
		t.Errorf("run 2 report = %+v, want 5 sources discovered and nothing touched", rep)
	}
	if rows2 := coverageRows(t, d); !reflect.DeepEqual(rows1, rows2) {
		t.Errorf("run 2 changed the coverage table")
	}
	evs2, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs2) != len(evs1)+5 {
		t.Errorf("run 2 audit events = %d, want %d (the 5 settings writes only)", len(evs2), len(evs1)+5)
	}

	// Grow one session: a new user line under its own session id.
	s1Path := filepath.Join(root, "s1.jsonl")
	added := `{"type":"user","sessionId":"c8f1a2b4-3d5e-4f6a-8b7c-9d0e1f2a3b4c","uuid":"11111111-0000-4000-8000-0000000000ff","parentUuid":"11111111-0000-4000-8000-000000000011","timestamp":"2026-01-02T09:02:00.000Z","cwd":"/tmp/proj","gitBranch":"main","version":"2.1.325","message":{"role":"user","content":"one more line"}}`
	data, err := os.ReadFile(s1Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s1Path, append(data, []byte(added+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	grown := parseFixture(t, root, "s1.jsonl")

	rep, err = Backfill(d, cfg, userHome, Options{}, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep.Sources != 5 || rep.Parsed != 1 || rep.Skipped != 0 || rep.Failed != 0 ||
		rep.Pending != 0 || rep.Candidates != 0 || len(rep.RootErrors) != 0 {
		t.Errorf("run 3 report = %+v, want only the grown session re-read", rep)
	}
	rows3 := coverageRows(t, d)
	if r := rows3[grown.Fingerprint()]; r.Digest != grown.Digest || r.Units != userTurns(grown) {
		t.Errorf("grown session row = %+v, want the new digest and %d user turns", r, userTurns(grown))
	}
	for src, r1 := range rows1 {
		if src == grown.Fingerprint() {
			continue
		}
		if r3 := rows3[src]; r3 != r1 {
			t.Errorf("row %s changed by run 3", src)
		}
	}
}

// TestCoverageCannotProveComplete (review focus 5): each hole in the
// coverage — no run at all, an unreadable root, a failed session, a
// run that stopped early at --max — shows "cannot prove complete"
// with the reason.
func TestCoverageCannotProveComplete(t *testing.T) {
	t.Run("never run", func(t *testing.T) {
		_, _, cfg, d := env(t)
		s, err := Coverage(d, cfg)
		if err != nil {
			t.Fatalf("Coverage: %v", err)
		}
		if s.Complete {
			t.Fatal("Complete = true, want false")
		}
		if len(s.Why) != 1 || s.Why[0] != "no backfill has run yet" {
			t.Errorf("Why = %v, want [no backfill has run yet]", s.Why)
		}
	})

	t.Run("unreadable root", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permissions")
		}
		_, root, cfg, d := env(t)
		if err := os.Chmod(root, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(root, 0o755) })

		rep, err := Backfill(d, cfg, "", Options{}, testNow())
		if err != nil {
			t.Fatalf("Backfill: %v", err)
		}
		if len(rep.RootErrors) != 1 {
			t.Fatalf("RootErrors = %v, want one", rep.RootErrors)
		}
		s, err := Coverage(d, cfg)
		if err != nil {
			t.Fatalf("Coverage: %v", err)
		}
		if s.Complete || len(s.Why) != 1 || !strings.Contains(s.Why[0], "a root failed to read in the last run: ") {
			t.Errorf("Complete = %v, Why = %v, want not complete naming the root read failure", s.Complete, s.Why)
		}
	})

	t.Run("failed session", func(t *testing.T) {
		_, root, cfg, d := env(t)
		if err := os.Remove(filepath.Join(root, "tail.jsonl")); err != nil {
			t.Fatal(err)
		}
		if _, err := Backfill(d, cfg, "", Options{}, testNow()); err != nil {
			t.Fatalf("Backfill: %v", err)
		}
		s, err := Coverage(d, cfg)
		if err != nil {
			t.Fatalf("Coverage: %v", err)
		}
		if s.Complete || len(s.Why) != 1 || s.Why[0] != "2 source(s) failed to read" {
			t.Errorf("Complete = %v, Why = %v, want not complete naming the failed sources", s.Complete, s.Why)
		}
		if s.ByState["failed"] != 2 || s.ByState["parsed"] != 1 || s.ByState["skipped"] != 2 {
			t.Errorf("ByState = %v, want failed 2, parsed 1, skipped 2", s.ByState)
		}
		if s.Reasons["delegated"] != 1 || s.Reasons["subagent"] != 1 {
			t.Errorf("Reasons = %v, want delegated 1, subagent 1", s.Reasons)
		}
	})

	t.Run("max 1 of 3", func(t *testing.T) {
		userHome, root, cfg, d := env(t)
		for _, name := range []string{"badblock.jsonl", "s1.jsonl", "sdk.jsonl", "tail.jsonl", "unknown.jsonl", "notes.md"} {
			if err := os.Remove(filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.RemoveAll(filepath.Join(root, "s1")); err != nil {
			t.Fatal(err)
		}
		for i, name := range []string{"a.jsonl", "b.jsonl", "c.jsonl"} {
			uniqueS1(t, filepath.Join(fixtureProj(), "s1.jsonl"), filepath.Join(root, name),
				string(rune('a'+i))+strings.Repeat("a", 35))
		}

		rep, err := Backfill(d, cfg, userHome, Options{MaxSources: 1}, testNow())
		if err != nil {
			t.Fatalf("Backfill: %v", err)
		}
		if rep.Sources != 3 || rep.Parsed != 1 || rep.Pending != 2 {
			t.Errorf("report = %+v, want 3 sources: 1 parsed, 2 pending", rep)
		}
		s, err := Coverage(d, cfg)
		if err != nil {
			t.Fatalf("Coverage: %v", err)
		}
		if s.Complete || len(s.Why) != 2 ||
			s.Why[0] != "2 source(s) are pending" ||
			s.Why[1] != "the last run stopped early: discovered 3 sources, 1 recorded as done" {
			t.Errorf("Complete = %v, Why = %v, want not complete naming the pending sources and the early stop", s.Complete, s.Why)
		}
	})
}

// TestBackfillMaxStopsAndResumes: --max 1 over three sessions
// processes one per run — the rest stay pending, are re-read in full
// on a later run, and nothing is duplicated. The end state is
// complete coverage.
func TestBackfillMaxStopsAndResumes(t *testing.T) {
	userHome, root, cfg, d := env(t)
	for _, name := range []string{"badblock.jsonl", "s1.jsonl", "sdk.jsonl", "tail.jsonl", "unknown.jsonl", "notes.md"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "s1")); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"a.jsonl", "b.jsonl", "c.jsonl"} {
		uniqueS1(t, filepath.Join(fixtureProj(), "s1.jsonl"), filepath.Join(root, name),
			string(rune('a'+i))+strings.Repeat("a", 35))
	}
	opt := Options{MaxSources: 1}
	now := testNow()

	rep, err := Backfill(d, cfg, userHome, opt, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep.Sources != 3 || rep.Parsed != 1 || rep.Pending != 2 {
		t.Fatalf("run 1 report = %+v, want 3 sources: 1 parsed, 2 pending", rep)
	}
	rows1 := coverageRows(t, d)
	var firstFp string
	for src, r := range rows1 {
		switch r.State {
		case "parsed":
			firstFp = src
		case "pending":
			if r.Reason != "max reached" || r.Digest == "" {
				t.Errorf("pending row %s = %+v, want reason max reached and the session digest", src, r)
			}
		default:
			t.Fatalf("run 1 row %s = %+v, want parsed or pending", src, r)
		}
	}
	if firstFp == "" {
		t.Fatal("run 1: no parsed row")
	}

	rep, err = Backfill(d, cfg, userHome, opt, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep.Sources != 3 || rep.Parsed != 1 || rep.Pending != 0 {
		t.Errorf("run 2 report = %+v, want 3 sources: 1 parsed, nothing else", rep)
	}
	rows2 := coverageRows(t, d)
	// The first session was already covered: its row is untouched,
	// scan time included. The remaining pending row is already
	// current: it is left untouched too.
	if r := rows2[firstFp]; r.ScannedAt != rows1[firstFp].ScannedAt || r.State != "parsed" {
		t.Errorf("first session row after run 2 = %+v, want untouched", r)
	}
	for src, r := range rows2 {
		if r.State == "pending" && r.ScannedAt != rows1[src].ScannedAt {
			t.Errorf("pending row %s after run 2 = %+v, want untouched", src, r)
		}
	}

	rep, err = Backfill(d, cfg, userHome, opt, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep.Sources != 3 || rep.Parsed != 1 {
		t.Errorf("run 3 report = %+v, want 3 sources: 1 parsed", rep)
	}
	rows3 := coverageRows(t, d)
	for src, r := range rows3 {
		if r.State != "parsed" {
			t.Errorf("final row %s = %+v, want parsed", src, r)
		}
	}

	s, err := Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if !s.Complete || len(s.Why) != 0 {
		t.Errorf("final coverage: Complete = %v, Why = %v, want complete", s.Complete, s.Why)
	}
}

// TestBackfillDuplicateSessionIDStable (phase 2, task 2b): two files that
// share one session id (a resumed session) must not flap the coverage row
// between the two digests on every run. The longest file wins; on a tie the
// path that sorts last wins. The loser is a duplicate: counted, never
// written, never re-read.
func TestBackfillDuplicateSessionIDStable(t *testing.T) {
	userHome, root, cfg, d := env(t)
	// Replace the fixture with exactly two files that share one
	// session id: a.jsonl (2 user turns) and b.jsonl (1 user turn).
	// b.jsonl sorts after a.jsonl, so on a tie b wins.
	clearRoot(t, root)
	const sid = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	aFile := userLine(sid, "11111111-0000-4000-8000-000000000001", "2026-01-02T09:00:00.000Z", "first line") + "\n" +
		userLine(sid, "11111111-0000-4000-8000-000000000002", "2026-01-02T09:00:05.000Z", "second line") + "\n"
	bFile := userLine(sid, "22222222-0000-4000-8000-000000000001", "2026-01-02T10:00:00.000Z", "only line") + "\n"
	if err := os.WriteFile(filepath.Join(root, "a.jsonl"), []byte(aFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.jsonl"), []byte(bFile), 0o644); err != nil {
		t.Fatal(err)
	}
	now := testNow()

	// Run 1: a.jsonl is longer (2 turns vs 1): it wins, its digest is
	// stored, b.jsonl is the duplicate.
	rep, err := Backfill(d, cfg, userHome, Options{}, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep.Sources != 2 || rep.Parsed != 1 || rep.Duplicates != 1 ||
		rep.Skipped != 0 || rep.Failed != 0 || rep.Pending != 0 {
		t.Fatalf("run 1 report = %+v, want 2 sources: 1 parsed (a), 1 duplicate (b)", rep)
	}
	aSess := parseFixture(t, root, "a.jsonl")
	rows1 := coverageRows(t, d)
	if len(rows1) != 1 {
		t.Fatalf("run 1 coverage rows = %d, want 1 (the shared fingerprint)", len(rows1))
	}
	if r := rows1[aSess.Fingerprint()]; r.State != "parsed" || r.Digest != aSess.Digest || r.Units != 2 {
		t.Errorf("run 1 row = %+v, want a.jsonl parsed with its digest and 2 units", r)
	}
	if got := setting(t, d, "backfill_duplicates"); got != "1" {
		t.Errorf("backfill_duplicates = %q, want \"1\"", got)
	}

	// Run 2: nothing changed: a still wins, 0 sources processed, the
	// row is untouched (no write), b is still the duplicate.
	rep, err = Backfill(d, cfg, userHome, Options{}, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep.Sources != 2 || rep.Parsed != 0 || rep.Duplicates != 1 ||
		rep.Skipped != 0 || rep.Failed != 0 || rep.Pending != 0 {
		t.Fatalf("run 2 report = %+v, want 2 sources discovered and nothing processed", rep)
	}
	if rows2 := coverageRows(t, d); !reflect.DeepEqual(rows1, rows2) {
		t.Errorf("run 2 changed the coverage table")
	}

	// Grow b.jsonl by one user turn: it ties a at 2 turns, and the tie
	// goes to the path that sorts last (b.jsonl), so b becomes the
	// winner with a new digest.
	data, err := os.ReadFile(filepath.Join(root, "b.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	added := userLine(sid, "22222222-0000-4000-8000-000000000002", "2026-01-02T10:00:10.000Z", "one more line")
	if err := os.WriteFile(filepath.Join(root, "b.jsonl"), append(data, []byte(added+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	bSess := parseFixture(t, root, "b.jsonl")

	// Run 3: b is now the winner: exactly one write, with b's new
	// digest. a is now the duplicate.
	rep, err = Backfill(d, cfg, userHome, Options{}, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep.Sources != 2 || rep.Parsed != 1 || rep.Duplicates != 1 ||
		rep.Skipped != 0 || rep.Failed != 0 || rep.Pending != 0 {
		t.Fatalf("run 3 report = %+v, want 2 sources: 1 parsed (b), 1 duplicate (a)", rep)
	}
	rows3 := coverageRows(t, d)
	if len(rows3) != 1 {
		t.Fatalf("run 3 coverage rows = %d, want 1 (the shared fingerprint)", len(rows3))
	}
	if r := rows3[bSess.Fingerprint()]; r.State != "parsed" || r.Digest != bSess.Digest || r.Units != 2 {
		t.Errorf("run 3 row = %+v, want b.jsonl parsed with its new digest and 2 units", r)
	}
	if got := setting(t, d, "backfill_duplicates"); got != "1" {
		t.Errorf("run 3 backfill_duplicates = %q, want \"1\"", got)
	}

	// The duplicates do not make the coverage incomplete: the content
	// is in the winner, and nothing failed or stopped early.
	s, err := Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if !s.Complete || len(s.Why) != 0 {
		t.Errorf("coverage: Complete = %v, Why = %v, want complete (duplicates are not a hole)", s.Complete, s.Why)
	}
	if s.Duplicates != 1 {
		t.Errorf("coverage Duplicates = %d, want 1", s.Duplicates)
	}
}

// TestBackfillSkipsAgentRuns (phase 5b, task 3): a new session
// recorded in memorAI's own agent run folder — or under it — is
// skipped with reason memorai run, for the claude and the codex
// adapters, in the folder's literal form and its symlink-resolved
// form (macOS records /private/var/... for /var/...); a session in a
// sibling folder (the same name prefix, not under the run dir) is
// parsed. New sessions only: a row parsed before this phase cannot
// come from a memorai run, so the skip meets no stored row.
func TestBackfillSkipsAgentRuns(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("MEMORAI_HOME", dataHome)
	runDir := store.AgentRunDir(dataHome)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		t.Fatalf("resolve the run dir: %v", err)
	}
	sibling := filepath.Join(dataHome, "agent-run-other")
	if err := os.MkdirAll(sibling, 0o700); err != nil {
		t.Fatal(err)
	}

	userHome := t.TempDir()
	claudeRoot := filepath.Join(userHome, "claude")
	codexRoot := filepath.Join(userHome, "codex")
	if err := os.MkdirAll(claudeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(codexRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		claudeRun     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		claudeUnder   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		claudeSibling = "cccccccccccccccccccccccccccccccc"
		codexRun      = "99999999-9999-9999-9999-999999999999"
		codexUnder    = "88888888-8888-8888-8888-888888888888"
	)
	writeSessionCWD(t, claudeRoot, "claude-run.jsonl", claudeRun, runDir,
		"a turn recorded in the run folder")
	writeSessionCWD(t, claudeRoot, "claude-under.jsonl", claudeUnder, filepath.Join(runDir, "x"),
		"a turn recorded under the run folder")
	writeSessionCWD(t, claudeRoot, "claude-sibling.jsonl", claudeSibling, sibling,
		"a turn recorded in the sibling folder")
	codexSessionFile(t, filepath.Join(codexRoot, "rollout-run.jsonl"),
		codexRun, resolved, "a turn recorded in the resolved run folder")
	codexSessionFile(t, filepath.Join(codexRoot, "rollout-under.jsonl"),
		codexUnder, filepath.Join(resolved, "x"), "a turn recorded under the resolved run folder")

	cfg := store.Config{History: []store.HistoryRoot{
		{Adapter: "claude-code", Root: "~/claude", Path: claudeRoot},
		{Adapter: "codex", Root: "~/codex", Path: codexRoot},
	}}
	d, err := db.Open(filepath.Join(t.TempDir(), "memorai.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	rep, err := Backfill(d, cfg, "", Options{AgentRunDir: runDir}, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Skipped != 4 || rep.Parsed != 1 {
		t.Fatalf("report = %+v, want 4 skipped (memorai run) and 1 parsed (the sibling)", rep)
	}
	rows := coverageRows(t, d)
	for src, want := range map[string]string{
		"claude-code:" + claudeRun:   "memorai run",
		"claude-code:" + claudeUnder: "memorai run",
		"codex:" + codexRun:          "memorai run",
		"codex:" + codexUnder:        "memorai run",
	} {
		r, ok := rows[src]
		if !ok {
			t.Fatalf("no coverage row for %s", src)
		}
		if r.State != "skipped" || r.Reason != want {
			t.Errorf("row %s = %s/%s, want skipped/%s", src, r.State, r.Reason, want)
		}
	}
	sib, ok := rows["claude-code:"+claudeSibling]
	if !ok {
		t.Fatalf("no coverage row for the sibling session")
	}
	if sib.State != "parsed" || sib.Reason != "" {
		t.Errorf("sibling row = %s/%s, want parsed with no reason (the name prefix must not match)", sib.State, sib.Reason)
	}
}

// TestCoverageCountsRetryableTooLong (Codex #3): the
// eligible-not-yet-done count uses the same terminal rule mine uses,
// with the current config: a too-long skip is counted not-yet-done
// once a raised window limit fits the session (mine would re-send
// it), and done while the limit still does not.
func TestCoverageCountsRetryableTooLong(t *testing.T) {
	_, root, cfg, d := mineEnv(t)
	cfg.Model.WindowChars = 400
	cfg.Model.MaxWindows = 1
	turn := "marker-a " + strings.Repeat("word ", 50)
	writeSession(t, root, "a.jsonl", strings.Repeat("a", 32),
		[]string{turn, turn, turn})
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
	if rep.Skipped != 1 || rep.Requests != 0 {
		t.Fatalf("report = %+v, want 1 skipped, 0 requests", rep)
	}
	want := "claude-code:" + strings.Repeat("a", 32)
	if r := pass2Rows(t, d)[want]; r.State != "skipped" || r.Reason != "too long (3 windows)" || r.Windows != 3 {
		t.Fatalf("row = %+v, want skipped, too long (3 windows), 3 windows", r)
	}

	// The limit still 1: the skip is terminal, the session is done.
	s, err := Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if s.Pass2 == nil || s.Pass2.NotDone != 0 {
		t.Fatalf("limit 1: Pass2 = %+v, want not-yet-done 0 (the skip is terminal)", s.Pass2)
	}

	// The limit raised to 5: the same rule mine uses re-sends the
	// session — coverage counts it under eligible, not yet done.
	cfg.Model.MaxWindows = 5
	s, err = Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if s.Pass2 == nil || s.Pass2.NotDone != 1 {
		t.Fatalf("limit 5: Pass2 = %+v, want not-yet-done 1 (mine would re-send it)", s.Pass2)
	}
}
