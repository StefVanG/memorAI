// Package facts tests: facts, copies and repos on SQLite (phase 0,
// task 3). Every write goes through db.Write (change plus audit event
// in one transaction); facts supersede, never delete (design §4);
// evidence is self-contained (design §2): a record answers from the
// store alone, its source gone or not.
package facts

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/repos"
)

// git runs a git command in dir with a fixed test author and signing
// disabled, so the tests never depend on the machine's global git
// config.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir,
		"-c", "user.name=test",
		"-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// newRepo creates a git repo at dir containing the given files and
// returns its root commit hash.
func newRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	git(t, dir, "init")
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-m", "initial")
	return git(t, dir, "rev-parse", "HEAD")
}

// newDB opens a fresh database for the test and closes it on cleanup.
func newDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "memorai.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// tableCount returns the number of rows in name.
func tableCount(t *testing.T, d *db.DB, name string) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM ` + name).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", name, err)
	}
	return n
}

// statement returns one statement evidence with the summary.
func statement(summary string) []Evidence {
	return []Evidence{{Kind: "statement", Summary: summary}}
}

// mustSet stores f with actor cli at now and fails the test on error.
func mustSet(t *testing.T, d *db.DB, f Fact, now time.Time) Fact {
	t.Helper()
	old, err := Set(d, "cli", f, now)
	if err != nil {
		t.Fatalf("Set %s: %v", f.Key, err)
	}
	return old
}

// newTrackedRepo creates a repo under root with the given files,
// tracks it through repos.Save, and returns the repo ID.
func newTrackedRepo(t *testing.T, d *db.DB, root string, files map[string]string) string {
	t.Helper()
	rs, errs := repos.Scan([]string{root}, nil, nil)
	if len(rs) != 1 || len(errs) != 0 {
		t.Fatalf("Scan = %d repos, %d errs, want 1, 0: %+v %v", len(rs), len(errs), rs, errs)
	}
	if err := repos.Save(d, "cli", rs); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	return rs[0].ID
}

// TestSetSupersedesNeverDeletes: a changed fact is a new row; the old
// row becomes superseded with valid_to set — "what was it before, and
// when did it change" stays answerable (design §4).
func TestSetSupersedesNeverDeletes(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	mustSet(t, d, Fact{Key: "omlx.version", Kind: "version", Value: "1.0",
		SourceClass: "S1", Evidence: statement("user said oMLX is 1.0")}, now)
	first, err := Get(d, "omlx.version")
	if err != nil {
		t.Fatalf("Get after first Set: %v", err)
	}
	mustSet(t, d, Fact{Key: "omlx.version", Kind: "version", Value: "1.1",
		SourceClass: "S1", Evidence: statement("user said oMLX is 1.1")}, now.Add(time.Hour))

	cur, err := Get(d, "omlx.version")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Value != "1.1" {
		t.Errorf("Value = %q, want %q", cur.Value, "1.1")
	}
	if cur.Status != "stated-unverified" {
		t.Errorf("Status = %q, want stated-unverified (nothing is verified in phase 0)", cur.Status)
	}
	if cur.Supersedes != first.Row {
		t.Errorf("Supersedes = %d, want %d (the row it replaced)", cur.Supersedes, first.Row)
	}

	h, err := History(d, "omlx.version")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(h) != 2 {
		t.Fatalf("History has %d rows, want 2 (superseded rows are kept, never deleted): %+v", len(h), h)
	}
	if h[0].Value != "1.1" || h[1].Value != "1.0" {
		t.Errorf("History = %q then %q, want newest first (1.1 then 1.0)", h[0].Value, h[1].Value)
	}
	if h[1].Status != "superseded" {
		t.Errorf("older row Status = %q, want superseded", h[1].Status)
	}
	if h[1].ValidTo == "" {
		t.Errorf("older row ValidTo is empty, want the time it was replaced")
	}
	if n := tableCount(t, d, "facts"); n != 2 {
		t.Errorf("facts table has %d rows, want 2 (nothing is deleted)", n)
	}
}

// TestSetSameValueIsNoop: a Set with the same value as the current row
// changes nothing: no new row, no audit event.
func TestSetSameValueIsNoop(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	mustSet(t, d, Fact{Key: "app.port", Kind: "service", Value: "8080",
		SourceClass: "S1", Evidence: statement("test")}, now)
	cur, err := Get(d, "app.port")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	auditBefore := tableCount(t, d, "audit")

	old, err := Set(d, "cli", Fact{Key: "app.port", Kind: "service", Value: "8080",
		SourceClass: "S1", Evidence: statement("test again")}, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("second Set: %v", err)
	}
	if old.Value != "8080" || old.Row != cur.Row {
		t.Errorf("no-op Set returned value %q row %d, want the current fact (8080, row %d)",
			old.Value, old.Row, cur.Row)
	}
	if n := tableCount(t, d, "facts"); n != 1 {
		t.Errorf("facts table has %d rows, want 1 (the no-op adds no row)", n)
	}
	if n := tableCount(t, d, "audit"); n != auditBefore {
		t.Errorf("audit has %d rows, want %d (the no-op adds no audit event)", n, auditBefore)
	}
}

// TestConcurrentSetSameKeySerializes: two processes setting the same
// key at once must serialize, not fail. Set reads the current row
// inside its write transaction (BEGIN IMMEDIATE), so each writer sees
// the row the previous one committed and supersedes it; with the read
// outside the transaction, two writers see the same "current" and the
// second insert hits the facts_current unique index (constraint
// failed).
func TestConcurrentSetSameKeySerializes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memorai.db")
	// Two handles on the same file, like two memorai processes.
	var ds [2]*db.DB
	for i := range ds {
		d, err := db.Open(path)
		if err != nil {
			t.Fatalf("db.Open %d: %v", i, err)
		}
		ds[i] = d
	}
	for _, d := range ds {
		t.Cleanup(func() { d.Close() })
	}

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f := Fact{Key: "k", Kind: "service", Value: fmt.Sprintf("v%d", i),
				SourceClass: "S1", Evidence: statement(fmt.Sprintf("concurrent set %d", i))}
			if _, err := Set(ds[i%2], "cli", f, time.Now()); err != nil {
				errs[i] = err
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent Set %d failed (want all %d serialized, none failing): %v", i, n, err)
		}
	}

	h, err := History(ds[0], "k")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(h) != n {
		t.Fatalf("History has %d rows, want %d (every concurrent Set must land): %+v", len(h), n, h)
	}
	current := 0
	rows := make(map[int64]bool, len(h))
	for _, f := range h {
		rows[f.Row] = true
		if f.Status != "superseded" {
			current++
		}
	}
	if current != 1 {
		t.Errorf("History has %d current rows, want exactly 1 (one current row per key)", current)
	}
	for _, f := range h {
		if f.Supersedes == 0 {
			continue // the first-ever row supersedes nothing
		}
		if !rows[f.Supersedes] {
			t.Errorf("row %d supersedes %d, which is not a row of k: %+v", f.Row, f.Supersedes, h)
		}
	}
}

// TestSetRefusesSecretInEvidence (Review Focus 4): a fact proposal
// whose evidence quote holds a token is refused; nothing is stored and
// the error names the field only, never the value.
func TestSetRefusesSecretInEvidence(t *testing.T) {
	d := newDB(t)
	// Built at runtime so the source line itself matches no rule.
	quote := "token: " + "abcdef" + "123456"
	_, err := Set(d, "cli", Fact{Key: "app.port", Kind: "service", Value: "8080",
		SourceClass: "S1",
		Evidence:    []Evidence{{Kind: "statement", Summary: "the port", Quote: quote}},
	}, time.Now())
	if err == nil {
		t.Fatal("Set accepted a quote matching a secret pattern, want an error")
	}
	if !strings.Contains(err.Error(), "quote matches a secret pattern") {
		t.Fatalf("error %q does not name the field", err)
	}
	if strings.Contains(err.Error(), "abcdef") {
		t.Fatalf("error %q carries the secret text", err)
	}
	if n := tableCount(t, d, "facts"); n != 0 {
		t.Errorf("facts table has %d rows, want 0 (the refused fact is not stored)", n)
	}
	if n := tableCount(t, d, "audit"); n != 0 {
		t.Errorf("audit has %d rows, want 0 (a refusal commits nothing)", n)
	}
}

// TestSetRequiresEvidenceSummary: a fact without evidence that can
// answer for it is refused — self-contained records (design §2).
func TestSetRequiresEvidenceSummary(t *testing.T) {
	d := newDB(t)
	_, err := Set(d, "cli", Fact{Key: "app.port", Kind: "service", Value: "8080",
		SourceClass: "S1"}, time.Now())
	if err == nil {
		t.Fatal("Set accepted a fact without evidence, want an error")
	}
	if err.Error() != "memorai: a fact needs evidence with a summary" {
		t.Fatalf("error = %q, want memorai: a fact needs evidence with a summary", err)
	}
	// Evidence without a summary is the same: the record could not
	// answer from the store alone.
	_, err = Set(d, "cli", Fact{Key: "app.port", Kind: "service", Value: "8080",
		SourceClass: "S1", Evidence: []Evidence{{Kind: "statement"}}}, time.Now())
	if err == nil || err.Error() != "memorai: a fact needs evidence with a summary" {
		t.Fatalf("error = %v, want the same refusal for evidence without a summary", err)
	}
	if n := tableCount(t, d, "facts"); n != 0 {
		t.Errorf("facts table has %d rows, want 0", n)
	}
}

// TestEvidenceIsSelfContained: the record answers without its source —
// Get returns the summary and quote verbatim, long after the session
// they came from is gone.
func TestEvidenceIsSelfContained(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	mustSet(t, d, Fact{Key: "omlx.concurrency", Kind: "behavior",
		Value: "one request at a time", SourceClass: "S1",
		Evidence: []Evidence{{
			SourceClass: "S1",
			Kind:        "session",
			Adapter:     "claude",
			SessionFP:   "fp1",
			Summary:     "user said oMLX serves one request at a time",
			Quote:       "one request at a time",
		}},
	}, now)

	f, err := Get(d, "omlx.concurrency")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(f.Evidence) != 1 {
		t.Fatalf("Get returned %d evidence rows, want 1: %+v", len(f.Evidence), f.Evidence)
	}
	e := f.Evidence[0]
	if e.Summary != "user said oMLX serves one request at a time" {
		t.Errorf("Summary = %q, want it verbatim (the record answers without its source)", e.Summary)
	}
	if e.Quote != "one request at a time" {
		t.Errorf("Quote = %q, want it verbatim", e.Quote)
	}
	if e.Kind != "session" || e.Adapter != "claude" || e.SessionFP != "fp1" {
		t.Errorf("evidence locator = kind %q adapter %q session %q, want session/claude/fp1",
			e.Kind, e.Adapter, e.SessionFP)
	}
}

// TestDriftFromDB: the ported drift scenario — uses added through
// AddUse, repos through repos.Save, all read from the DB: the same
// copies are reported as before.
func TestDriftFromDB(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	repoPath := filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{"README.md": "The app is on `1.0`\n"})
	id := newTrackedRepo(t, d, root, nil)

	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	mustSet(t, d, Fact{Key: "app.version", Kind: "version", Value: "1.0", SourceClass: "S2",
		Evidence: []Evidence{{Kind: "repo_file", RepoID: id, RelPath: "README.md",
			LineStart: 1, LineEnd: 1, Summary: "README.md says the app is on 1.0"}}}, now)
	pattern := "The app is on `(?P<v>[^`]+)`"
	if err := AddUse(d, "cli", "app.version", Use{Repo: id, Path: "README.md", Pattern: pattern}); err != nil {
		t.Fatalf("AddUse: %v", err)
	}
	mustSet(t, d, Fact{Key: "app.version", Kind: "version", Value: "1.1", SourceClass: "S2",
		Evidence: []Evidence{{Kind: "repo_file", RepoID: id, RelPath: "README.md",
			LineStart: 1, LineEnd: 1, Summary: "user said the app moved to 1.1"}}}, now.Add(time.Hour))

	copies, errs := Drift(d)
	if len(errs) != 0 {
		t.Fatalf("Drift returned errors: %v", errs)
	}
	if len(copies) != 1 {
		t.Fatalf("Drift returned %d copies, want 1 (file still says 1.0, fact says 1.1): %+v", len(copies), copies)
	}
	if copies[0].Value != "1.0" {
		t.Errorf("Copy Value = %q, want %q (the stale value in the repo file)", copies[0].Value, "1.0")
	}
	if copies[0].Line != 1 {
		t.Errorf("Copy Line = %d, want 1", copies[0].Line)
	}
	if copies[0].Use.Repo != id || copies[0].Use.Path != "README.md" {
		t.Errorf("Copy Use = %+v, want the registered use (repo %s, README.md)", copies[0].Use, id)
	}
}

// setVerified simulates the phase-2 verifier: it sets the current row
// of key to status='verified' through a plain database/sql connection
// to the file, outside db.Write — phase 0 has no write path that sets
// verified (only a check verifies), and the test must not invent one.
func setVerified(t *testing.T, path, key string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	if _, err := raw.Exec(
		`UPDATE facts SET status='verified' WHERE key=? AND status NOT IN ('superseded','retracted')`, key); err != nil {
		t.Fatalf("set verified: %v", err)
	}
}

// newPortEnv builds the stale-copy scenario shared by the two report
// forms: a tracked repo app with notes.txt "the port is 8080", the
// fact app.port = 9090 (S1 stated, stated-unverified) and its
// registered copy.
func newPortEnv(t *testing.T) (d *db.DB, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "memorai.db")
	var err error
	d, err = db.Open(path)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	root := t.TempDir()
	repoPath := filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{"notes.txt": "the port is 8080\n"})
	id := newTrackedRepo(t, d, root, nil)
	mustSet(t, d, Fact{Key: "app.port", Kind: "service", Value: "9090",
		SourceClass: "S1", Evidence: statement("the user said the port is 9090")}, time.Now())
	if err := AddUse(d, "cli", "app.port", Use{Repo: id, Path: "notes.txt",
		Pattern: "port is (?P<v>[0-9]+)"}); err != nil {
		t.Fatalf("AddUse: %v", err)
	}
	return d, path
}

// TestStaleCopiesUnverifiedReportsConflict (design §5): a value that
// is not verified must not mark a copy stale — an unverified 9090
// claim against a file holding 8080 is a possible conflict with both
// sources, not a fix to apply.
func TestStaleCopiesUnverifiedReportsConflict(t *testing.T) {
	d, _ := newPortEnv(t)
	f, err := Get(d, "app.port")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if f.Status != "stated-unverified" {
		t.Fatalf("Status = %q, want stated-unverified (the test premise)", f.Status)
	}
	lines, errs := StaleCopies(d, f)
	if len(errs) != 0 {
		t.Fatalf("StaleCopies returned errors: %v", errs)
	}
	if len(lines) != 1 {
		t.Fatalf("StaleCopies returned %d lines, want 1: %v", len(lines), lines)
	}
	want := "conflict: app:notes.txt:1: the file has 8080, memorAI has 9090 " +
		"(unverified; evidence: the user said the port is 9090)"
	if lines[0] != want {
		t.Fatalf("line = %q, want %q", lines[0], want)
	}
	if strings.Contains(lines[0], "stale:") {
		t.Fatalf("unverified fact reported as stale: %q", lines[0])
	}
}

// TestStaleCopiesVerifiedMarksStale (design §5): only a verified value
// can mark another copy stale — the exact-fix line, old -> new.
func TestStaleCopiesVerifiedMarksStale(t *testing.T) {
	d, path := newPortEnv(t)
	setVerified(t, path, "app.port")
	f, err := Get(d, "app.port")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if f.Status != "verified" {
		t.Fatalf("Status = %q, want verified (the test premise)", f.Status)
	}
	lines, errs := StaleCopies(d, f)
	if len(errs) != 0 {
		t.Fatalf("StaleCopies returned errors: %v", errs)
	}
	if len(lines) != 1 {
		t.Fatalf("StaleCopies returned %d lines, want 1: %v", len(lines), lines)
	}
	if lines[0] != "stale: app:notes.txt:1: 8080 -> 9090" {
		t.Fatalf("line = %q, want \"stale: app:notes.txt:1: 8080 -> 9090\"", lines[0])
	}
}

// TestPatternLostIsReported: a use whose pattern matches nothing is
// reported (the surrounding text changed), never dropped silently.
func TestPatternLostIsReported(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	repoPath := filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{"README.md": "no version string here\n"})
	id := newTrackedRepo(t, d, root, nil)

	mustSet(t, d, Fact{Key: "app.version", Kind: "version", Value: "1.0",
		SourceClass: "S2", Evidence: statement("observed earlier")}, time.Now())
	pattern := "The app is on `(?P<v>[^`]+)`"
	if err := AddUse(d, "cli", "app.version", Use{Repo: id, Path: "README.md", Pattern: pattern}); err != nil {
		t.Fatalf("AddUse: %v", err)
	}

	f, err := Get(d, "app.version")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if _, errs := Copies(d, f); len(errs) == 0 {
		t.Fatal("Copies returned no error for a use with zero matches, want one containing 'pattern lost'")
	} else {
		var joined strings.Builder
		for _, e := range errs {
			joined.WriteString(e.Error())
			joined.WriteByte('\n')
		}
		if !strings.Contains(joined.String(), "pattern lost") {
			t.Errorf("Copies errors do not mention 'pattern lost': %s", joined.String())
		}
	}
}

// TestAddUseRefusesEscapingPath: a use path must be relative and stay
// inside its repo; a refused use leaves the store untouched.
func TestAddUseRefusesEscapingPath(t *testing.T) {
	d := newDB(t)
	mustSet(t, d, Fact{Key: "app.version", Kind: "version", Value: "1.0",
		SourceClass: "S1", Evidence: statement("test")}, time.Now())
	for _, p := range []string{"../outside.md", "/etc/hosts", ""} {
		if err := AddUse(d, "cli", "app.version", Use{Repo: "abc123", Path: p, Pattern: "(?P<v>[^`]+)"}); err == nil {
			t.Errorf("AddUse accepted path %q, want an error", p)
		}
	}
	if n := tableCount(t, d, "copies"); n != 0 {
		t.Errorf("copies table has %d rows, want 0 (refused uses are not stored)", n)
	}
	if n := tableCount(t, d, "facts"); n != 1 {
		t.Errorf("facts table has %d rows, want 1 (the fact is untouched)", n)
	}
}

// TestAddUseRefusesSecretFields: a registered copy's repo, path and
// pattern are persisted strings too — a secret in any of them would
// reach the copies table and the audit, so AddUse refuses it before
// the write (design §8). The error names the field only.
func TestAddUseRefusesSecretFields(t *testing.T) {
	d := newDB(t)
	mustSet(t, d, Fact{Key: "app.version", Kind: "version", Value: "1.0",
		SourceClass: "S1", Evidence: statement("test")}, time.Now())
	secret := "sk-" + strings.Repeat("a", 24)
	cases := []struct {
		name string
		u    Use
		want string
	}{
		{"repo", Use{Repo: secret, Path: "README.md", Pattern: "(?P<v>[^`]+)"},
			"memorai: where-used repo matches a secret pattern; not stored"},
		{"path", Use{Repo: "abc123", Path: secret, Pattern: "(?P<v>[^`]+)"},
			"memorai: where-used path matches a secret pattern; not stored"},
		{"pattern", Use{Repo: "abc123", Path: "README.md", Pattern: "(?P<v>" + secret + ")"},
			"memorai: where-used pattern matches a secret pattern; not stored"},
	}
	for _, tc := range cases {
		if err := AddUse(d, "cli", "app.version", tc.u); err == nil {
			t.Errorf("AddUse accepted a %s field matching a secret pattern, want an error", tc.name)
		} else if err.Error() != tc.want {
			t.Errorf("error for %s = %q, want %q", tc.name, err, tc.want)
		}
	}
	if n := tableCount(t, d, "copies"); n != 0 {
		t.Errorf("copies table has %d rows, want 0 (refused uses are not stored)", n)
	}
}

// TestCopiesSkipsEscapingPath: a store row holding an escaping path
// (edited outside the write path) is reported as an error and never
// read: the match must stay inside the repo.
func TestCopiesSkipsEscapingPath(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	repoPath := filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{"README.md": "The app is on `1.0`\n"})
	id := newTrackedRepo(t, d, root, nil)
	mustSet(t, d, Fact{Key: "app.version", Kind: "version", Value: "1.0",
		SourceClass: "S2", Evidence: statement("observed")}, time.Now())
	// A real file outside the repo that the escaping path resolves to:
	// without the check, Copies reads it and reports copies from it.
	if err := os.WriteFile(filepath.Join(root, "outside.md"), []byte("The app is on `9.9`\n"), 0o644); err != nil {
		t.Fatalf("write outside.md: %v", err)
	}
	// Simulate a store row written outside the write path (the DB
	// analogue of a hand-edited phase-1 fact file).
	escPattern := "(?P<v>[^" + "`" + "]+)"
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(
			`INSERT INTO copies(fact_key, repo_id, rel_path, pattern) VALUES ('app.version', ?, '../outside.md', ?)`,
			id, escPattern); err != nil {
			return nil, err
		}
		return []db.Event{{Actor: "test", Op: "hand-edit", Table: "copies", RecordID: "app.version"}}, nil
	})
	if err != nil {
		t.Fatalf("hand-edit insert: %v", err)
	}

	f, err := Get(d, "app.version")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	copies, errs := Copies(d, f)
	if len(errs) == 0 {
		t.Fatal("Copies returned no error for a use with an escaping path, want one")
	}
	var joined strings.Builder
	for _, e := range errs {
		joined.WriteString(e.Error())
		joined.WriteByte('\n')
	}
	if !strings.Contains(joined.String(), "../outside.md") {
		t.Errorf("Copies errors do not refer to the escaping path: %s", joined.String())
	}
	if len(copies) != 0 {
		t.Errorf("Copies returned %d copies for an escaping path, want none: %+v", len(copies), copies)
	}
}

// TestSetRejectsSecretValue: a value matching a secret pattern is
// refused and nothing is stored (design §8: secrets never stored).
func TestSetRejectsSecretValue(t *testing.T) {
	d := newDB(t)
	secret := "sk-" + strings.Repeat("a", 24)
	_, err := Set(d, "cli", Fact{Key: "app.key", Kind: "key", Value: secret,
		SourceClass: "S1", Evidence: statement("test")}, time.Now())
	if err == nil {
		t.Fatal("Set accepted a value matching the openai_style_key rule, want an error")
	}
	if !strings.Contains(err.Error(), "value matches a secret pattern") {
		t.Fatalf("error %q does not name the field", err)
	}
	if n := tableCount(t, d, "facts"); n != 0 {
		t.Errorf("facts table has %d rows, want 0 (the refused fact is not stored)", n)
	}
}

// TestSetRefusesSecretFields: a secret in ANY string field that is
// stored (value, kind, an evidence summary or quote) is refused: the
// rows are agent-facing storage, and a hand-crafted field must not
// carry a credential past the Set boundary.
func TestSetRefusesSecretFields(t *testing.T) {
	d := newDB(t)
	secret := "sk-" + strings.Repeat("a", 24)
	base := Fact{Key: "app.port", Kind: "service", Value: "8080",
		SourceClass: "S1", Evidence: statement("test")}
	cases := []struct {
		name   string
		mutate func(*Fact)
	}{
		{"value", func(f *Fact) { f.Value = secret }},
		{"kind", func(f *Fact) { f.Kind = secret }},
		{"evidence summary", func(f *Fact) {
			f.Evidence = []Evidence{{Kind: "statement", Summary: secret}}
		}},
		{"evidence quote", func(f *Fact) {
			f.Evidence = []Evidence{{Kind: "statement", Summary: "test", Quote: secret}}
		}},
	}
	for _, tc := range cases {
		f := base
		tc.mutate(&f)
		if _, err := Set(d, "cli", f, time.Now()); err == nil {
			t.Errorf("Set accepted a %s field matching a secret pattern, want an error", tc.name)
		}
	}
	if n := tableCount(t, d, "facts"); n != 0 {
		t.Errorf("facts table has %d rows, want 0 (rejected Sets store nothing)", n)
	}
}

// TestValidateRefusesSecretLocatorFields: the secret gate covers
// every persisted string, not just the value — the fact's scope and
// every evidence locator (repo id, path, adapter, session
// fingerprint, fingerprint) is stored and reaches the audit and
// agent-facing output, so a secret in any of them is refused the same
// way (design §8). The error names the field only, never the value.
func TestValidateRefusesSecretLocatorFields(t *testing.T) {
	d := newDB(t)
	secret := "sk-" + strings.Repeat("a", 24)
	base := Fact{Key: "app.port", Kind: "service", Value: "8080",
		SourceClass: "S1", Evidence: statement("test")}
	cases := []struct {
		name   string
		mutate func(*Fact)
	}{
		{"scope", func(f *Fact) { f.Scope = secret }},
		{"evidence repo_id", func(f *Fact) {
			f.Evidence = []Evidence{{Kind: "repo_file", RepoID: secret, Summary: "test"}}
		}},
		{"evidence rel_path", func(f *Fact) {
			f.Evidence = []Evidence{{Kind: "repo_file", RelPath: secret, Summary: "test"}}
		}},
		{"evidence adapter", func(f *Fact) {
			f.Evidence = []Evidence{{Kind: "session", Adapter: secret, Summary: "test"}}
		}},
		{"evidence session_fp", func(f *Fact) {
			f.Evidence = []Evidence{{Kind: "session", SessionFP: secret, Summary: "test"}}
		}},
		{"evidence fingerprint", func(f *Fact) {
			f.Evidence = []Evidence{{Kind: "repo_file", Fingerprint: secret, Summary: "test"}}
		}},
	}
	for _, tc := range cases {
		f := base
		tc.mutate(&f)
		if err := Validate(f); err == nil {
			t.Errorf("Validate accepted a %s field matching a secret pattern, want an error", tc.name)
		} else {
			want := "memorai: " + tc.name + " matches a secret pattern; not stored"
			if err.Error() != want {
				t.Errorf("error for %s = %q, want %q", tc.name, err, want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error for %s carries the secret text: %q", tc.name, err)
			}
		}
	}
	if n := tableCount(t, d, "facts"); n != 0 {
		t.Errorf("facts table has %d rows, want 0 (refused facts are not stored)", n)
	}
}

// TestGetMissingFact: a key that was never stored is an error naming
// the key.
func TestGetMissingFact(t *testing.T) {
	d := newDB(t)
	_, err := Get(d, "app.port")
	if err == nil {
		t.Fatal("Get returned no error for a fact that was never stored")
	}
	if !strings.Contains(err.Error(), "no fact app.port") {
		t.Errorf("error %q does not name the missing fact", err)
	}
}

func TestFindLiteralDotIsLiteral(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"a.txt": "released 0.7.3rc1 on tuesday\n",
		"b.txt": "released 0X7X3rc1 on tuesday\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	hits, err := FindLiteral([]string{root}, "0.7.3rc1")
	if err != nil {
		t.Fatalf("FindLiteral: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("FindLiteral returned %d hits, want 1 (a regex dot would also match b.txt): %+v", len(hits), hits)
	}
	if !strings.HasSuffix(hits[0].File, "a.txt") {
		t.Errorf("hit File = %q, want the file containing the literal", hits[0].File)
	}
	if hits[0].Line != 1 {
		t.Errorf("hit Line = %d, want 1", hits[0].Line)
	}
}

func TestFindLiteralHidesSecretLines(t *testing.T) {
	root := t.TempDir()
	// Built at runtime so the source line itself matches no rule.
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("api_key = abcdef"+"gh12345 version 0.7.3rc1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	hits, err := FindLiteral([]string{root}, "0.7.3rc1")
	if err != nil {
		t.Fatalf("FindLiteral: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("FindLiteral returned %d hits, want 1: %+v", len(hits), hits)
	}
	if strings.Contains(hits[0].Text, "abcdefgh12345") {
		t.Errorf("hit Text leaks the secret from the line: %q", hits[0].Text)
	}
	if hits[0].Text != "[line hidden: matches a secret pattern]" {
		t.Errorf("hit Text = %q, want the hidden-line marker", hits[0].Text)
	}
}

func TestFindLiteralRefusesEmpty(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := FindLiteral([]string{root}, ""); err == nil {
		t.Fatal("FindLiteral accepted an empty literal, want an error (it would match every line)")
	}
}
