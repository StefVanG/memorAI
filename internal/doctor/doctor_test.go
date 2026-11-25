package doctor_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/backup"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/doctor"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// testHome builds a data home at home the way init would: a 0700
// directory (an existing one chmodded to 0700, like init), a
// config.json (0600) and the database (0600). The returned handle
// is closed by the caller.
func testHome(t *testing.T, home string) *db.DB {
	t.Helper()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatalf("chmod home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	return d
}

// entropyToken builds a canary of the uncertain class at runtime:
// 32 distinct chars mixing upper, lower and digits, so the Shannon
// entropy is log2(32) = 5.0 bits/char, above the 4.3 floor. The
// pieces are joined at runtime so no source line itself carries the
// token (this repo goes public). Out of context, the token trips no
// certain pattern, which is what makes it an "older backup" secret:
// the staged scan's certain-pattern check does not see it, only
// Clean's uncertain rule does.
func entropyToken(t *testing.T) string {
	t.Helper()
	tok := "ABCDEFGH" + "abcdefghijkl" + "mnop" + "23456789"
	if len(tok) != 32 {
		t.Fatalf("canary is %d chars, want 32", len(tok))
	}
	return tok
}

// contextToken builds a canary of the in-context uncertain class at
// runtime: 24 distinct letters and digits, entropy log2(22) ≈ 4.5,
// above the 3.5 floor, judged by rule (a) when a context word is
// near.
func contextToken(t *testing.T) string {
	t.Helper()
	tok := "abcdefghijklmn" + "2345678901"
	if len(tok) != 24 {
		t.Fatalf("canary is %d chars, want 24", len(tok))
	}
	return tok
}

// rawWrite opens a plain write connection on the store file: the
// hand-edit path, where an external process writes the database
// directly, bypassing db.Write and its audit.
func rawWrite(t *testing.T, home string) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	return raw
}

// plantRecord inserts one note record by raw SQL — the hand-edit
// scenario the doctor exists for — with text as the stored text.
func plantRecord(t *testing.T, home, key, text string) {
	t.Helper()
	raw := rawWrite(t, home)
	defer raw.Close()
	if _, err := raw.Exec(
		`INSERT INTO records(kind, key, scope, text, source_class, status, valid_from, decided_by)
		 VALUES ('note', ?, 'global', ?, 'S1', 'stated-unverified', ?, 'user')`,
		key, text, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("plant record: %v", err)
	}
}

// dbFileBytes returns the bytes of the store file and its WAL/SHM
// sidecars, joined: the canary must be gone from all of them, not
// just the committed rows.
func dbFileBytes(t *testing.T, home string) string {
	t.Helper()
	var all []byte
	for _, name := range []string{"memorai.db", "memorai.db-wal", "memorai.db-shm"} {
		b, err := os.ReadFile(filepath.Join(home, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("read %s: %v", name, err)
		}
		all = append(all, b...)
	}
	return string(all)
}

// contains reports whether ss carries s.
func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// TestDoctorScrubsHandEditedSecret: a canary written into a record
// by raw SQL is gone from the table, the FTS index (MATCH finds
// nothing) and the database file bytes after doctor; the scrub is
// audited without the value. The canary inside a review item's
// proposal JSON (Claude, after task 6b) is scrubbed too, and the
// item still loads afterwards.
func TestDoctorScrubsHandEditedSecret(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	canary := entropyToken(t)
	plantRecord(t, home, "canary-note", "the checksum was "+canary)

	// The JSON case: the canary inside a review item's proposal —
	// a TEXT column that holds JSON. After the scrub the value must
	// still parse and the item must still load.
	prop, err := json.Marshal(records.Record{
		Kind: "note", Key: "canary-json", Scope: "global",
		Text:        "remember the checksum was " + canary,
		SourceClass: "S1", Status: "stated-unverified",
	})
	if err != nil {
		t.Fatalf("marshal proposal: %v", err)
	}
	raw := rawWrite(t, home)
	if _, err := raw.Exec(
		`INSERT INTO review_items(kind, fact_key, proposal, proposer, created_at, state, target, scope, base_row)
		 VALUES ('note', ?, ?, 'user', ?, 'open', 'note', 'global', 0)`,
		"canary-json", string(prop), time.Now().UTC().Format(time.RFC3339)); err != nil {
		raw.Close()
		t.Fatalf("plant review item: %v", err)
	}
	raw.Close()

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	rep, err := doctor.Run(d, home, cfg, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	if len(rep.CanaryFailures) != 0 {
		t.Errorf("CanaryFailures = %v, want none", rep.CanaryFailures)
	}
	if len(rep.Problems) != 0 {
		t.Errorf("Problems = %v, want none", rep.Problems)
	}
	if rep.Scrubbed["records"] != 1 {
		t.Errorf("Scrubbed[records] = %d, want 1", rep.Scrubbed["records"])
	}
	if rep.Scrubbed["review_items"] != 1 {
		t.Errorf("Scrubbed[review_items] = %d, want 1", rep.Scrubbed["review_items"])
	}

	// The table: the canary is gone, the scrub marker is in its place.
	var text string
	if err := d.SQL().QueryRow(`SELECT text FROM records WHERE key=?`, "canary-note").Scan(&text); err != nil {
		t.Fatalf("read record: %v", err)
	}
	if strings.Contains(text, canary) {
		t.Errorf("record text still carries the canary: %q", text)
	}
	if !strings.Contains(text, "[removed by doctor]") {
		t.Errorf("record text %q, want the scrub marker", text)
	}

	// The FTS index: a MATCH on the canary finds nothing.
	var fts int
	if err := d.SQL().QueryRow(`SELECT count(*) FROM records_fts WHERE records_fts MATCH ?`, canary).Scan(&fts); err != nil {
		t.Fatalf("FTS MATCH: %v", err)
	}
	if fts != 0 {
		t.Errorf("FTS MATCH on the canary = %d, want 0", fts)
	}

	// The review item: the scrubbed proposal still parses and loads.
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("review.Open = %d items, want 1 (the scrubbed proposal must still load)", len(items))
	}
	if strings.Contains(items[0].Record.Text, canary) {
		t.Errorf("scrubbed proposal still carries the canary: %q", items[0].Record.Text)
	}
	if !strings.Contains(items[0].Record.Text, "[removed by doctor]") {
		t.Errorf("scrubbed proposal text %q, want the scrub marker", items[0].Record.Text)
	}

	// The audit: one doctor_scrub event per scrubbed cell, naming
	// table, row and column — and never the value.
	rows, err := d.SQL().Query(`SELECT op, tbl, record_id, before, after FROM audit WHERE op='doctor_scrub'`)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	var evs int
	for rows.Next() {
		var op, tbl, rid, before, after string
		if err := rows.Scan(&op, &tbl, &rid, &before, &after); err != nil {
			rows.Close()
			t.Fatalf("scan audit: %v", err)
		}
		evs++
		if before != "" || after != "" {
			t.Errorf("doctor_scrub event %s/%s carries before=%q after=%q, want both empty", tbl, rid, before, after)
		}
		if !strings.Contains(rid, ":") {
			t.Errorf("doctor_scrub event record_id %q, want row and column named", rid)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("audit rows: %v", err)
	}
	if evs != 2 {
		t.Errorf("doctor_scrub events = %d, want 2", evs)
	}

	// The file bytes: the canary is gone from the DB, the WAL and
	// the SHM, not just the committed rows.
	if b := dbFileBytes(t, home); strings.Contains(b, canary) {
		t.Errorf("the database file bytes still carry the canary")
	}
}

// TestDoctorCanariesPass: on a clean store the self-test drops every
// built-in canary through the mining path, and the canary list is
// not empty (an empty list would pass silently).
func TestDoctorCanariesPass(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()
	if len(doctor.Canaries()) == 0 {
		t.Fatal("doctor.Canaries() is empty: the self-test has nothing to check")
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	rep, err := doctor.Run(d, home, cfg, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	if len(rep.CanaryFailures) != 0 {
		t.Fatalf("CanaryFailures = %v, want none", rep.CanaryFailures)
	}
}

// TestDoctorCanaryNotExtractedFails (Codex fix C.6): a canary the
// extractor never turns into a candidate — a marker set no sentence
// carries — is a self-test failure (canary <name>: not extracted),
// not a pass: its absence would hold even if the cleaner leaked it.
func TestDoctorCanaryNotExtractedFails(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()
	// A marker phrase no canary sentence carries: Extract yields
	// zero candidates for every fixture.
	none := []string{"zzz-not-a-marker"}
	cfg := store.Config{MiningMarkers: map[string][]string{
		"rule": none, "decision": none, "correction": none, "note": none,
	}}
	rep, err := doctor.Run(d, home, cfg, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	for _, name := range doctor.Canaries() {
		if !contains(rep.CanaryFailures, "canary "+name+": not extracted") {
			t.Errorf("CanaryFailures = %v, want canary %s: not extracted", rep.CanaryFailures, name)
		}
	}
}

// TestDoctorDataFolderProblems: a 0755 home, a home inside a
// configured root, a home inside a tracked repo and a .git folder in
// the home are each a problem.
func TestDoctorDataFolderProblems(t *testing.T) {
	now := time.Now()

	t.Run("home mode 0755", func(t *testing.T) {
		home := t.TempDir()
		d := testHome(t, home)
		defer d.Close()
		if err := os.Chmod(home, 0o755); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		rep, err := doctor.Run(d, home, store.Config{}, now)
		if err != nil {
			t.Fatalf("doctor.Run: %v", err)
		}
		want := "data home " + home + " is mode 755, want 700"
		if !contains(rep.Problems, want) {
			t.Errorf("Problems = %v, want %q", rep.Problems, want)
		}
	})

	t.Run("home inside a configured root", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		d := testHome(t, home)
		defer d.Close()
		rep, err := doctor.Run(d, home, store.Config{Roots: []string{root}}, now)
		if err != nil {
			t.Fatalf("doctor.Run: %v", err)
		}
		if !contains(rep.Problems, "the data home "+home+" is inside configured root "+root) {
			t.Errorf("Problems = %v, want the root problem", rep.Problems)
		}
	})

	t.Run("home inside a tracked repo", func(t *testing.T) {
		repoDir := t.TempDir()
		home := filepath.Join(repoDir, "home")
		d := testHome(t, home)
		defer d.Close()
		if err := repos.Save(d, "test", []repos.Repo{{ID: "root-abc123", Name: "x", Path: repoDir, Role: "unknown"}}); err != nil {
			t.Fatalf("repos.Save: %v", err)
		}
		rep, err := doctor.Run(d, home, store.Config{}, now)
		if err != nil {
			t.Fatalf("doctor.Run: %v", err)
		}
		if !contains(rep.Problems, "the data home "+home+" is inside tracked repo "+repoDir) {
			t.Errorf("Problems = %v, want the tracked repo problem", rep.Problems)
		}
	})

	t.Run(".git in the home", func(t *testing.T) {
		home := t.TempDir()
		d := testHome(t, home)
		defer d.Close()
		if err := os.Mkdir(filepath.Join(home, ".git"), 0o700); err != nil {
			t.Fatalf("mkdir .git: %v", err)
		}
		rep, err := doctor.Run(d, home, store.Config{}, now)
		if err != nil {
			t.Fatalf("doctor.Run: %v", err)
		}
		if !contains(rep.Problems, "the data home contains a .git folder") {
			t.Errorf("Problems = %v, want the .git problem", rep.Problems)
		}
	})
}

// TestDoctorAuditHasNoValue: a secret in an old audit row is scrubbed
// too, and the doctor_scrub events themselves carry only table, row
// and column — never the value, in the table or the file bytes.
func TestDoctorAuditHasNoValue(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	canary := entropyToken(t)
	// An old audit row that a hand edit carried a secret in: its
	// before and after are TEXT columns like any other.
	raw := rawWrite(t, home)
	if _, err := raw.Exec(
		`INSERT INTO audit(at, actor, op, tbl, record_id, before, after)
		 VALUES (?, 'user', 'set', 'facts', 'old', ?, ?)`,
		time.Now().UTC().Format(time.RFC3339),
		`{"value":"the checksum was `+canary+`"}`,
		`{"value":"`+canary+`"}`); err != nil {
		raw.Close()
		t.Fatalf("plant audit row: %v", err)
	}
	raw.Close()

	rep, err := doctor.Run(d, home, store.Config{}, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	if rep.Scrubbed["audit"] < 2 {
		t.Errorf("Scrubbed[audit] = %d, want at least 2 (before and after)", rep.Scrubbed["audit"])
	}
	// Every doctor_scrub event carries nothing from the store.
	rows, err := d.SQL().Query(`SELECT before, after FROM audit WHERE op='doctor_scrub'`)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	for rows.Next() {
		var b, a string
		if err := rows.Scan(&b, &a); err != nil {
			rows.Close()
			t.Fatalf("scan audit: %v", err)
		}
		if b != "" || a != "" {
			t.Errorf("doctor_scrub event carries before=%q after=%q, want both empty", b, a)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("audit rows: %v", err)
	}
	// And the canary is gone from the whole file.
	if b := dbFileBytes(t, home); strings.Contains(b, canary) {
		t.Errorf("the database file bytes still carry the canary from the audit row")
	}
}

// TestDoctorReportsConfigSecret: a secret in config.json is a problem
// that names the key; the file is the user's and is not edited, and a
// config hit is not a scrub.
func TestDoctorReportsConfigSecret(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	canary := entropyToken(t)
	cfgJSON := `{"private_terms": ["remember the checksum was ` + canary + `"]}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer d.Close()

	rep, err := doctor.Run(d, home, store.Config{}, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	if len(rep.Problems) != 1 {
		t.Fatalf("Problems = %v, want exactly one", rep.Problems)
	}
	if !strings.Contains(rep.Problems[0], `"private_terms"`) {
		t.Errorf("problem %q, want the key named", rep.Problems[0])
	}
	// The file is untouched.
	b, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if string(b) != cfgJSON {
		t.Errorf("config.json was edited by doctor:\n got %s\nwant %s", b, cfgJSON)
	}
	// A config hit is reported, not scrubbed.
	if len(rep.Scrubbed) != 0 {
		t.Errorf("Scrubbed = %v, want empty (config is reported, not edited)", rep.Scrubbed)
	}
}

// TestRestoreRunsDoctor: a backup carrying an uncertain secret — the
// kind the staged scan's certain-pattern check does not refuse — is
// scrubbed with the current rules right after the install, and the
// report carries the scrub count.
func TestRestoreRunsDoctor(t *testing.T) {
	src := t.TempDir()
	ds := testHome(t, src)
	canary := entropyToken(t)
	// Out of context: secrets.Contains (the certain patterns only)
	// does not flag it, so the backup passes the staged scan — and
	// the doctor's scrub is what removes it, with today's rules.
	plantRecord(t, src, "old-note", "the checksum was "+canary)
	if err := ds.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	backupFile := filepath.Join(t.TempDir(), "backup.age")
	const passphrase = "test-passphrase"
	if err := backup.Write(src, backupFile, passphrase); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}

	dst := filepath.Join(t.TempDir(), "home")
	rep, err := backup.Restore(backupFile, dst, passphrase, false)
	if err != nil {
		t.Fatalf("backup.Restore: %v", err)
	}
	if rep.Scrubbed["records"] != 1 {
		t.Errorf("Report.Scrubbed[records] = %d, want 1", rep.Scrubbed["records"])
	}

	// The installed store is scrubbed: the canary is gone from the
	// rows and from the file bytes.
	d, err := db.Open(filepath.Join(dst, "memorai.db"))
	if err != nil {
		t.Fatalf("open restored store: %v", err)
	}
	defer d.Close()
	var text string
	if err := d.SQL().QueryRow(`SELECT text FROM records WHERE key=?`, "old-note").Scan(&text); err != nil {
		t.Fatalf("read restored record: %v", err)
	}
	if strings.Contains(text, canary) {
		t.Errorf("restored record text still carries the canary: %q", text)
	}
	if !strings.Contains(text, "[removed by doctor]") {
		t.Errorf("restored record text %q, want the scrub marker", text)
	}
	if b := dbFileBytes(t, dst); strings.Contains(b, canary) {
		t.Errorf("the restored database file bytes still carry the canary")
	}
}

// TestDoctorRetriesFailedCleanup (Codex fix C.1): a scrub commits
// and the maintenance fails — the pending flag is stored with the
// scrub and survives the failed run; the next run, with nothing to
// scrub, still runs the maintenance and clears the flag.
func TestDoctorRetriesFailedCleanup(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	canary := entropyToken(t)
	plantRecord(t, home, "note-1", "the checksum was "+canary)

	// The maintenance seam, failed exactly once: the first run's
	// sweep, the retry on the next run succeeds.
	orig := doctor.Maintenance
	calls := 0
	doctor.Maintenance = func(dbPath string) error {
		calls++
		if calls == 1 {
			return errors.New("synthetic: the WAL checkpoint was not exclusive")
		}
		return orig(dbPath)
	}
	t.Cleanup(func() { doctor.Maintenance = orig })

	// First run: the scrub commits, the maintenance fails, the run
	// fails — the pending flag is stored with the scrub.
	if _, err := doctor.Run(d, home, store.Config{}, time.Now()); err == nil {
		t.Fatal("first doctor run: want the maintenance failure")
	}
	if !cleanupFlag(t, d) {
		t.Fatal("the pending cleanup flag is not stored with the scrub")
	}

	// Second run: nothing to scrub, the maintenance still runs and
	// clears the flag.
	rep, err := doctor.Run(d, home, store.Config{}, time.Now())
	if err != nil {
		t.Fatalf("second doctor run: %v", err)
	}
	total := 0
	for _, n := range rep.Scrubbed {
		total += n
	}
	if total != 0 {
		t.Errorf("second run scrubbed %d spans, want 0", total)
	}
	if calls != 2 {
		t.Errorf("the maintenance ran %d time(s), want 2 (the first run's, plus the retry)", calls)
	}
	if cleanupFlag(t, d) {
		t.Error("the pending cleanup flag is still set after the successful maintenance")
	}
}

// cleanupFlag reports the doctor_cleanup_pending setting of d.
func cleanupFlag(t *testing.T, d *db.DB) bool {
	t.Helper()
	var v string
	err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key='doctor_cleanup_pending'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		t.Fatalf("read the pending cleanup flag: %v", err)
	}
	return v == "1"
}

// TestDoctorSummaryLine: the last run's time and scrub count are
// stored in settings and rendered by the summary line; a store that
// never ran the doctor says so.
func TestDoctorSummaryLine(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	line, err := doctor.SummaryLine(d)
	if err != nil {
		t.Fatalf("SummaryLine: %v", err)
	}
	if line != "doctor: never run" {
		t.Errorf("SummaryLine = %q, want %q", line, "doctor: never run")
	}

	// Run the doctor with one scrubbed record and check the line
	// carries the run day and the count.
	canary := entropyToken(t)
	plantRecord(t, home, "note-1", "the checksum was "+canary)
	if _, err := doctor.Run(d, home, store.Config{}, time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	line, err = doctor.SummaryLine(d)
	if err != nil {
		t.Fatalf("SummaryLine: %v", err)
	}
	if line != "doctor: last run 2026-11-17, 1 secret spans removed" {
		t.Errorf("SummaryLine = %q, want the run day and the scrub count", line)
	}

	// A second run with nothing left to scrub keeps the line with a
	// count of 0 and the new run day.
	if _, err := doctor.Run(d, home, store.Config{}, time.Now()); err != nil {
		t.Fatalf("doctor.Run again: %v", err)
	}
	line, err = doctor.SummaryLine(d)
	if err != nil {
		t.Fatalf("SummaryLine: %v", err)
	}
	if !strings.HasPrefix(line, "doctor: last run ") || !strings.HasSuffix(line, "0 secret spans removed") {
		t.Errorf("SummaryLine = %q, want the new run day and 0 spans removed", line)
	}
}

// TestDoctorStoreIsIdempotent: a second run over a clean store
// scrubs nothing: no scrub counts, and the only new audit rows are
// the two settings writes.
func TestDoctorStoreIsIdempotent(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	canary := entropyToken(t)
	plantRecord(t, home, "note-1", "the checksum was "+canary)
	if _, err := doctor.Run(d, home, store.Config{}, time.Now()); err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	var before int
	if err := d.SQL().QueryRow(`SELECT count(*) FROM audit`).Scan(&before); err != nil {
		t.Fatalf("count audit: %v", err)
	}

	rep, err := doctor.Run(d, home, store.Config{}, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run again: %v", err)
	}
	total := 0
	for _, n := range rep.Scrubbed {
		total += n
	}
	if total != 0 {
		t.Errorf("second run scrubbed %d spans, want 0", total)
	}
	var after int
	if err := d.SQL().QueryRow(`SELECT count(*) FROM audit`).Scan(&after); err != nil {
		t.Fatalf("count audit again: %v", err)
	}
	if after != before+2 {
		t.Errorf("audit rows grew from %d to %d, want exactly the two settings writes", before, after)
	}
}

// TestDoctorLeavesCleanedQuotesAlone (Codex re-review): a stored
// quote Clean already marked — ENV DB_PASSWORD [dropped] — is not a
// secret to the store scan: the docker ENV/ARG rule must not match
// its own marker, or the scrub would rewrite a clean quote on every
// run and the quote would grow with the scrub marker.
func TestDoctorLeavesCleanedQuotesAlone(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	quote := "ENV DB_PASSWORD " + "[dropped]"
	plantRecord(t, home, "cleaned-quote", quote)
	for i := 1; i <= 2; i++ {
		rep, err := doctor.Run(d, home, store.Config{}, time.Now())
		if err != nil {
			t.Fatalf("doctor.Run %d: %v", i, err)
		}
		total := 0
		for _, n := range rep.Scrubbed {
			total += n
		}
		if total != 0 {
			t.Errorf("run %d scrubbed %d spans over an already-cleaned quote, want 0", i, total)
		}
		var text string
		if err := d.SQL().QueryRow(`SELECT text FROM records WHERE key=?`, "cleaned-quote").Scan(&text); err != nil {
			t.Fatalf("read record: %v", err)
		}
		if text != quote {
			t.Errorf("run %d changed the cleaned quote:\n got  %q\n want %q", i, text, quote)
		}
	}
}

// TestDoctorUsesItsOwnMarker: a scrubbed value carries the doctor's
// marker, never the [dropped] marker that belongs to the Clean
// boundary.
func TestDoctorUsesItsOwnMarker(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	canary := entropyToken(t)
	plantRecord(t, home, "marker-note", "the checksum was "+canary)
	if _, err := doctor.Run(d, home, store.Config{}, time.Now()); err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	var text string
	if err := d.SQL().QueryRow(`SELECT text FROM records WHERE key=?`, "marker-note").Scan(&text); err != nil {
		t.Fatalf("read record: %v", err)
	}
	if strings.Contains(text, "[dropped]") {
		t.Errorf("scrubbed text %q carries the Clean marker, want [removed by doctor]", text)
	}
	if !strings.Contains(text, "[removed by doctor]") {
		t.Errorf("scrubbed text %q, want the doctor's marker", text)
	}
}

// TestDoctorNoFalsePositivesOnLegitText: a store of legit text
// (commit IDs, paths, prose) is untouched by the doctor: no scrubs,
// no problems, no canary failures.
func TestDoctorNoFalsePositivesOnLegitText(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	plantRecord(t, home, "ok-1", "commit 6d1c958dc054e357e90d603856a9db50204531ce was fine")
	plantRecord(t, home, "ok-2", "see /Users/x/Documents/Foundation/StefVanG/memorAI/internal/history/history.go")
	plantRecord(t, home, "ok-3", "always keep the tests green before a release")

	rep, err := doctor.Run(d, home, store.Config{}, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	total := 0
	for k, n := range rep.Scrubbed {
		total += n
		if n > 0 {
			t.Errorf("Scrubbed[%s] = %d, want 0 (legit text must survive)", k, n)
		}
	}
	if total != 0 {
		t.Errorf("doctor scrubbed %d spans over legit text", total)
	}
	if len(rep.Problems) != 0 {
		t.Errorf("Problems = %v, want none", rep.Problems)
	}
	if len(rep.CanaryFailures) != 0 {
		t.Errorf("CanaryFailures = %v, want none", rep.CanaryFailures)
	}
}

// TestDoctorContextTokenScrubbed: the in-context uncertain class is
// scrubbed too (the context rule of Clean applies to the store scan,
// Claude after task 6b — no new patterns are added).
func TestDoctorContextTokenScrubbed(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()

	tok := contextToken(t)
	plantRecord(t, home, "ctx-note", "my key is "+tok)
	rep, err := doctor.Run(d, home, store.Config{}, time.Now())
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	if rep.Scrubbed["records"] != 1 {
		t.Errorf("Scrubbed[records] = %d, want 1", rep.Scrubbed["records"])
	}
	var text string
	if err := d.SQL().QueryRow(`SELECT text FROM records WHERE key=?`, "ctx-note").Scan(&text); err != nil {
		t.Fatalf("read record: %v", err)
	}
	if strings.Contains(text, tok) {
		t.Errorf("record text still carries the context token: %q", text)
	}
}

// TestDoctorKeepsMinedKeysInJSON (Codex fix A.9): a mined key is
// built from the user's own words, and the words can read as a
// context token — the whole-cell scan flags them, because the JSON
// field name "key" is a context word within 40 chars of the slug.
// The doctor must not scrub the key out of the proposal: a cell that
// is valid JSON is judged one string value at a time, where the
// field name is not context, and the item stays approvable with its
// key.
func TestDoctorKeepsMinedKeysInJSON(t *testing.T) {
	home := t.TempDir()
	d := testHome(t, home)
	defer d.Close()
	now := time.Now()

	// The mined key: a long slug plus a six-hex tail, 37 chars of
	// the tail mixing letters and digits (entropy above the 3.5
	// floor) — a context token to the whole-cell scan, no token at
	// all judged alone (no context word before it, no uppercase).
	key := "mined.always-use-tabs-in-this-project-ab12cd"
	text := "Always use tabs in this project."
	rec := records.Record{
		Kind: "rule", Key: key, Scope: "global", Text: text,
		SourceClass: "S1",
		Evidence: []facts.Evidence{{
			SourceClass: "S1", Kind: "session", Adapter: "claude",
			ObservedAt: now.UTC().Format(time.RFC3339),
			Summary:    "claude session: the user said",
			Quote:      text,
		}},
	}
	prop, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal proposal: %v", err)
	}
	// Premise: the whole-cell scan flags the key — the bug this
	// fix removes.
	if _, dropped := secrets.CleanWith(string(prop), "[x]"); dropped.Certain+dropped.Uncertain == 0 {
		t.Fatalf("premise: the whole-cell scan finds no span in %s", prop)
	}
	// The real mined proposal path: the mining proposer, the item
	// open, the mined row planted open as the backfill leaves it.
	it, err := review.ProposeRecord(d, store.Config{}, review.MinerProposer, rec, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	raw := rawWrite(t, home)
	if _, err := raw.Exec(
		`INSERT INTO mined(hash, kind, scope, item_id, state, first_seen)
		 VALUES (?, 'rule', 'global', ?, 'open', ?)`,
		strings.Repeat("ab", 32), it.ID, now.UTC().Format(time.RFC3339)); err != nil {
		raw.Close()
		t.Fatalf("plant mined row: %v", err)
	}
	raw.Close()

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	rep, err := doctor.Run(d, home, cfg, now)
	if err != nil {
		t.Fatalf("doctor.Run: %v", err)
	}
	total := 0
	for table, n := range rep.Scrubbed {
		total += n
		if n > 0 {
			t.Errorf("Scrubbed[%s] = %d, want 0 (the mined key is the user's words, not a secret)", table, n)
		}
	}
	if total != 0 {
		t.Errorf("doctor scrubbed %d spans, want 0", total)
	}
	if len(rep.Problems) != 0 {
		t.Errorf("Problems = %v, want none", rep.Problems)
	}

	// The stored proposal still carries the key intact.
	var proposal string
	if err := d.SQL().QueryRow(`SELECT proposal FROM review_items WHERE id=?`, it.ID).Scan(&proposal); err != nil {
		t.Fatalf("read proposal: %v", err)
	}
	if !strings.Contains(proposal, key) {
		t.Errorf("stored proposal %q, want the key intact", proposal)
	}

	// The item is still approvable, and the record lands on its key.
	if err := review.Approve(d, "user", "checked the quote", it.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	var storedKey string
	if err := d.SQL().QueryRow(`SELECT key FROM records WHERE kind=? AND scope=?`, "rule", "global").Scan(&storedKey); err != nil {
		t.Fatalf("read record: %v", err)
	}
	if storedKey != key {
		t.Errorf("record key = %q, want %q", storedKey, key)
	}
}
