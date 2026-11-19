// Package doctor re-checks the data home with the current rules
// (phase 2, task 7, design §8). It has three parts:
//
//  1. the store scan: every TEXT column of every table (and
//     config.json) goes through secrets.Clean with the scrub marker.
//     A store hit is scrubbed in place — the span is removed and
//     counted, one db.Write per table, the audit event naming table,
//     row and column and never the value — and afterwards the FTS
//     index is rebuilt, the WAL truncated and the database VACUUMed,
//     so the old bytes leave the DB, the WAL and the FTS. A config
//     hit is a problem that names the key; the file is the user's
//     and is not edited. This is the only in-place change memorAI
//     makes (design §8: hits are removed and counted);
//  2. the canary self-test: the built-in canaries, one per Clean
//     class, built at runtime, run through the mining path in memory
//     (Extract, then Clean) and each must come out dropped — a
//     change to the cleaners or the extractor that lets a secret
//     through fails the doctor;
//  3. the data folder: the home is 0700 and every file in it 0600,
//     the home is not inside a tracked repo or a configured root, it
//     carries no .git, and it is not under a cloud-sync folder.
//
// The last run's time and scrub count are stored in settings and
// shown in the summary.
package doctor

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/mining"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// scrubMarker replaces a scrubbed span in the store: the span is
// removed and counted, never kept or redacted-and-kept (design §8).
// It is the doctor's own marker — the Clean boundary keeps [dropped]
// — so a scrubbed row is told from a Cleaned one.
const scrubMarker = "[removed by doctor]"

// The settings keys of the last doctor run (the settings table,
// migration 3).
const (
	lastRunKey    = "doctor_last_run"
	scrubCountKey = "doctor_scrub_count"
	// cleanupPendingKey is "1" while a scrub is committed but the
	// maintenance that sweeps the old bytes has not succeeded yet:
	// the next run retries it, even with nothing left to scrub
	// (Codex fix C.1).
	cleanupPendingKey = "doctor_cleanup_pending"
)

// auditActor names the doctor as the actor of its own audited
// writes.
const auditActor = "doctor"

// Report is what one doctor run found.
type Report struct {
	// Scrubbed counts the secret spans removed from the store, per
	// table (part 1). A config.json hit is not a scrub: it is a
	// Problem, the file is not edited.
	Scrubbed map[string]int
	// CanaryFailures are the canary self-test failure lines (part
	// 2), printed verbatim: "canary <name>: not extracted" (the
	// fixture no longer reaches a candidate, so the canary's
	// absence proves nothing) or "canary <name>: not dropped" (the
	// cleaner kept it).
	CanaryFailures []string
	// Problems are the config and data folder findings (parts 1 and
	// 3), one line each.
	Problems []string
}

// Run runs all three parts and stores the run's time and scrub count
// in settings (design §8, phase 2, task 7).
func Run(d *db.DB, home string, cfg store.Config, now time.Time) (Report, error) {
	return run(d, home, cfg, now, true)
}

// RunScan runs parts 1 and 3 only — the store scan and the data
// folder checks: what restore runs right after it installs (design
// §8), so an uncertain secret in an older backup — one the staged
// scan's certain-pattern check did not refuse — is scrubbed with
// today's rules. The canary self-test stays with the doctor command.
func RunScan(d *db.DB, home string, cfg store.Config, now time.Time) (Report, error) {
	return run(d, home, cfg, now, false)
}

func run(d *db.DB, home string, cfg store.Config, now time.Time, canaries bool) (Report, error) {
	var rep Report
	rep.Scrubbed = map[string]int{}
	if err := scrubStore(d, &rep); err != nil {
		return rep, err
	}
	if totalScrubbed(rep) > 0 || cleanupPending(d) {
		// The scrubs committed, or a previous run left a cleanup
		// pending: the old bytes must leave the DB, the WAL and
		// the FTS (design §8). A failure keeps the pending flag
		// (stored with the scrub): the next run retries, even with
		// nothing left to scrub (Codex fix C.1).
		if err := Maintenance(filepath.Join(home, "memorai.db")); err != nil {
			return rep, err
		}
		if err := clearCleanupPending(d); err != nil {
			return rep, err
		}
	}
	scanConfig(home, &rep)
	if canaries {
		rep.CanaryFailures = canarySelfTest(mining.ExtractConfigFrom(cfg))
	}
	if err := dataFolder(d, home, cfg, &rep); err != nil {
		return rep, err
	}
	return rep, storeRunSettings(d, totalScrubbed(rep), now)
}

// totalScrubbed is the sum of the per-table scrub counts.
func totalScrubbed(rep Report) int {
	total := 0
	for _, n := range rep.Scrubbed {
		total += n
	}
	return total
}

// cell is one scrub hit: the row's rowid, its column, and the scrubbed
// value with the span count.
type cell struct {
	rowid    int64
	col      string
	scrubbed string
	spans    int
}

// scrubStore runs secrets.Clean — with the scrub marker — over every
// TEXT column of every user table: the same generic walk as the
// restore scan, from sqlite_master with sqlite_% and the FTS index
// and its shadow tables (records_fts%) excluded. Each hit is
// scrubbed in place, one db.Write per table; the audit event (op
// doctor_scrub) names table, row and column and never the value — a
// secret in an old audit row goes too, and the scrub's own events
// carry nothing to scrub (design §8).
func scrubStore(d *db.DB, rep *Report) error {
	q := d.SQL()
	tables, err := tableNames(q)
	if err != nil {
		return err
	}
	for _, table := range tables {
		cells, err := findCells(q, table)
		if err != nil {
			return err
		}
		if len(cells) == 0 {
			continue
		}
		spans, err := scrubTable(d, table, cells)
		if err != nil {
			return err
		}
		rep.Scrubbed[table] = rep.Scrubbed[table] + spans
	}
	return nil
}

// findCells collects every hit of table: every TEXT column, every
// non-NULL value, judged by judgeCell.
func findCells(q *sql.DB, table string) ([]cell, error) {
	cols, err := textColumns(q, table)
	if err != nil {
		return nil, err
	}
	var cells []cell
	for _, col := range cols {
		rows, err := q.Query(`SELECT rowid, ` + quoteIdent(col) + ` FROM ` + quoteIdent(table))
		if err != nil {
			return nil, fmt.Errorf("memorai: doctor scan %s.%s: %w", table, col, err)
		}
		for rows.Next() {
			var rowid int64
			var v any
			if err := rows.Scan(&rowid, &v); err != nil {
				rows.Close()
				return nil, fmt.Errorf("memorai: doctor scan %s.%s: %w", table, col, err)
			}
			if v == nil {
				continue
			}
			scrubbed, n := judgeCell(v)
			if n > 0 {
				cells = append(cells, cell{rowid: rowid, col: col, scrubbed: scrubbed, spans: n})
			}
		}
		terr := rows.Err()
		rows.Close()
		if terr != nil {
			return nil, fmt.Errorf("memorai: doctor scan %s.%s: %w", table, col, terr)
		}
	}
	return cells, nil
}

// judgeCell judges one stored value with Clean (the scrub marker)
// and returns the scrubbed text and the span count. A value that is
// a JSON object or array is judged one string value at a time
// (cleanJSONValue): the JSON syntax and field names are not context
// for the rules — a mined key, built from the user's words, stored
// under the field "key" reads as a context token to the whole-cell
// scan and was scrubbed out of the proposal, refusing its approval
// (Codex fix A.9) — while every string value inside the JSON is
// still scrubbed, and the cell is re-encoded only when a string
// changed.
func judgeCell(v any) (string, int) {
	if s, ok := v.(string); ok && (strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[")) {
		var parsed any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			return cleanJSONValue(parsed, s)
		}
	}
	scrubbed, dropped := secrets.CleanWith(asText(v), scrubMarker)
	return scrubbed, dropped.Certain + dropped.Uncertain
}

// cleanJSONValue walks the parsed JSON and judges every string value
// with Clean (the scrub marker): the JSON syntax and field names
// never give context, so a mined key under the field "key"
// survives, and a secret in any string value is dropped and
// counted. It returns the re-encoded value and the total span
// count; a value without a changed string comes back exactly as
// stored, and a re-encode that fails returns the original text with
// no spans — a scrub must never break a cell (Codex fix A.9).
func cleanJSONValue(parsed any, original string) (string, int) {
	spans := 0
	changed := false
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				t[k] = walk(x)
			}
			return t
		case []any:
			for i, x := range t {
				t[i] = walk(x)
			}
			return t
		case string:
			scrubbed, dropped := secrets.CleanWith(t, scrubMarker)
			if n := dropped.Certain + dropped.Uncertain; n > 0 {
				spans += n
				changed = true
				return scrubbed
			}
			return t
		default:
			return v
		}
	}
	walk(parsed)
	if !changed {
		return original, 0
	}
	b, err := json.Marshal(parsed)
	if err != nil {
		return original, 0
	}
	return string(b), spans
}

// scrubTable writes the table's hits in one db.Write (design §8:
// every memory change and its audit events commit together) and
// returns the span count. The events carry table, row and column —
// RecordID is "<rowid>:<column>" — and never the value.
func scrubTable(d *db.DB, table string, cells []cell) (int, error) {
	spans := 0
	for _, c := range cells {
		spans += c.spans
	}
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		evs := make([]db.Event, 0, len(cells)+1)
		for _, c := range cells {
			if _, err := tx.Exec(
				`UPDATE `+quoteIdent(table)+` SET `+quoteIdent(c.col)+`=? WHERE rowid=?`,
				c.scrubbed, c.rowid); err != nil {
				return nil, fmt.Errorf("memorai: doctor scrub %s.%s: %w", table, c.col, err)
			}
			evs = append(evs, db.Event{
				Actor: auditActor, Op: "doctor_scrub", Table: table,
				RecordID: strconv.FormatInt(c.rowid, 10) + ":" + c.col,
			})
		}
		// The pending-cleanup flag is stored in the same write as
		// the scrub: when the maintenance fails after this commit,
		// the flag survives, and the next run retries the sweep
		// (Codex fix C.1).
		var old string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, cleanupPendingKey).Scan(&old); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("memorai: doctor read setting %s: %w", cleanupPendingKey, err)
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			cleanupPendingKey, "1"); err != nil {
			return nil, fmt.Errorf("memorai: doctor store setting %s: %w", cleanupPendingKey, err)
		}
		evs = append(evs, db.Event{
			Actor: auditActor, Op: "doctor", Table: "settings",
			RecordID: cleanupPendingKey, Before: old, After: "1",
		})
		return evs, nil
	})
	if err != nil {
		return 0, err
	}
	return spans, nil
}

// Maintenance is the post-scrub storage sweep on dbPath (the
// maintenance below). It is a variable so a test can fail it once
// and prove the pending cleanup is retried on the next run
// (Codex fix C.1).
var Maintenance = maintenance

// cleanupPending reports whether a previous run committed scrubs
// whose maintenance has not succeeded yet. A flag that cannot be
// read counts as pending: the maintenance is idempotent and the
// successful run clears the flag again.
func cleanupPending(d *db.DB) bool {
	var v string
	err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key=?`, cleanupPendingKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		return true
	}
	return v == "1"
}

// clearCleanupPending clears the pending flag after the maintenance
// succeeded: one audited settings write.
func clearCleanupPending(d *db.DB) error {
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var old string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, cleanupPendingKey).Scan(&old); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("memorai: doctor read setting %s: %w", cleanupPendingKey, err)
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			cleanupPendingKey, "0"); err != nil {
			return nil, fmt.Errorf("memorai: doctor store setting %s: %w", cleanupPendingKey, err)
		}
		return []db.Event{{
			Actor: auditActor, Op: "doctor", Table: "settings",
			RecordID: cleanupPendingKey, Before: old, After: "0",
		}}, nil
	})
}

// maintenance sweeps the old bytes out of the database after a scrub
// (design §8): the FTS index is rebuilt from the scrubbed content,
// the WAL is truncated and VACUUM rewrites the file, so the removed
// spans leave the DB, the WAL and the FTS. It runs on its own
// connection, like the restore's checkpoint (backup.checkpointStore):
// a VACUUM cannot run inside db.Write's transaction, and the
// maintenance changes no user row, so it carries no audit event.
func maintenance(dbPath string) error {
	u := url.URL{Scheme: "file", Path: dbPath}
	u.RawQuery = "_pragma=busy_timeout(5000)"
	q, err := sql.Open("sqlite", u.String())
	if err != nil {
		return fmt.Errorf("memorai: doctor maintenance of %s: %w", dbPath, err)
	}
	defer q.Close()
	if err := q.Ping(); err != nil {
		return fmt.Errorf("memorai: doctor maintenance of %s: %w", dbPath, err)
	}
	if _, err := q.Exec(`INSERT INTO records_fts(records_fts) VALUES('rebuild')`); err != nil {
		return fmt.Errorf("memorai: rebuild the FTS index: %w", err)
	}
	var busy, logFrames, checkpointed int
	if err := q.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("memorai: checkpoint the WAL of %s: %w", dbPath, err)
	}
	if busy != 0 {
		return fmt.Errorf("memorai: the WAL checkpoint of %s was not exclusive: close every agent session that has the store open, then retry", dbPath)
	}
	if _, err := q.Exec(`VACUUM`); err != nil {
		return fmt.Errorf("memorai: vacuum %s: %w", dbPath, err)
	}
	return nil
}

// scanConfig runs secrets.Clean over config.json, key by key (the
// file is the config object, so a hit can be named by its key). A
// hit is a problem that names the key; the file is the user's and is
// not edited (design §8).
func scanConfig(home string, rep *Report) {
	path := filepath.Join(home, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			rep.Problems = append(rep.Problems, "config.json: "+err.Error())
		}
		return
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		if n := hitCount(string(data)); n > 0 {
			rep.Problems = append(rep.Problems, "config.json carries a value matching a secret pattern (not edited; fix it by hand)")
		}
		return
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if hitCount(k) > 0 {
			rep.Problems = append(rep.Problems, fmt.Sprintf("config.json: key %q matches a secret pattern (not edited; fix it by hand)", k))
			continue
		}
		if hitCount(string(obj[k])) > 0 {
			rep.Problems = append(rep.Problems, fmt.Sprintf("config.json: key %q carries a value matching a secret pattern (not edited; fix it by hand)", k))
		}
	}
}

// hitCount is the total of the spans Clean finds in text.
func hitCount(text string) int {
	_, d := secrets.CleanWith(text, scrubMarker)
	return d.Certain + d.Uncertain
}

// canary is one built-in self-test secret: its class name, the user
// turn that carries it (with a marker, so the mining path reads it
// into a candidate), and the span that must not survive Clean.
type canary struct {
	name     string
	sentence string
	secret   string
}

// canaries builds the self-test canaries at runtime — one per Clean
// class: a whole PEM private-key block (certain) and a context
// token, a high-entropy token and a base64 blob (uncertain). The
// pieces are joined at runtime so no source line itself carries a
// canary (this repo goes public). Each sentence carries a note
// marker; the canary must not survive Clean on the candidate the
// mining path makes of it. A build error is returned: a doctor that
// cannot build its canaries fails loudly, never silently passes.
func canaries() ([]canary, error) {
	// pem: the whole block on one line: the BEGIN rule and the
	// footer search span it exactly as in a real block.
	pemBody := "abcdefghijklmnopqrstuvwxyz" + "ABCDEFGHIJKLMNOPQRSTUVWX"
	pem := "-----BEGIN " + "RSA PRIVATE KEY-----" + pemBody + "-----END " + "RSA PRIVATE KEY-----"

	// context: 24 chars, 22 distinct (H ≈ 4.5, above the 3.5
	// floor), judged by rule (a): "key" is within 40 chars.
	context := "abcdefghijklmn" + "2345678901"

	// entropy: 32 distinct chars mixing upper, lower and digits
	// (H = 5.0, above the 4.3 floor), out of context.
	entropy := "ABCDEFGH" + "abcdefghijkl" + "mnop" + "23456789"

	// base64: 32 bytes, half of them non-printable, so the blob
	// decodes to exactly 50% non-printable — the rule (c) floor —
	// and encodes to 44 chars, over the 40 floor.
	blob, err := base64Blob()
	if err != nil {
		return nil, err
	}

	return []canary{
		{name: "pem", sentence: "remember " + pem, secret: pem},
		{name: "context", sentence: "remember my key is " + context, secret: FIXTURE
		{name: "entropy", sentence: "remember the checksum was " + entropy, secret: FIXTURE
		{name: "base64", sentence: "remember the blob: " + blob, secret: blob},
	}, nil
}

// base64Blob is one canary blob of rule (c): 44 chars of standard
// base64, decodable to exactly half non-printable bytes, carrying a
// digit and a letter.
func base64Blob() (string, error) {
	for attempt := 0; attempt < 100; attempt++ {
		var raw [32]byte
		for i := range raw {
			if i%2 == 0 {
				// 0x01..0x10: non-printable, deterministic.
				raw[i] = byte(1 + i/2)
			} else {
				b := make([]byte, 1)
				if _, err := rand.Read(b); err != nil {
					return "", fmt.Errorf("memorai: build the base64 canary: %w", err)
				}
				// A printable byte: the blob must decode, and
				// the padding must be the only non-alnum tail.
				raw[i] = byte(0x20 + int(b[0])%95)
			}
		}
		blob := base64.StdEncoding.EncodeToString(raw[:])
		if strings.ContainsAny(blob, "0123456789") &&
			(strings.ContainsAny(blob, "abcdefghijklmnopqrstuvwxyz") ||
				strings.ContainsAny(blob, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")) {
			return blob, nil
		}
	}
	return "", errors.New("memorai: build the base64 canary: no digit and letter in 100 tries")
}

// Canaries returns the self-test canary class names: the doctor
// report and the CLI name them, and a test checks the list is not
// empty (an empty list would pass silently). A build error reports
// the class "setup": a doctor that cannot build its canaries fails
// loudly, never silently passes.
func Canaries() []string {
	cs, err := canaries()
	if err != nil {
		return []string{"setup"}
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.name)
	}
	return out
}

// canarySelfTest runs the built-in canaries through the mining path
// in memory (Extract, then Clean) with the configured markers and
// returns the failure lines (part 2, design §8). A fixture whose
// canary never reaches a candidate is a failure (not extracted): a
// marker change that stops every sentence from matching would
// otherwise pass with every canary "dropped", and the canary's
// absence would prove nothing. A canary Clean kept is a failure
// (not dropped). A build error is reported as the class "setup".
func canarySelfTest(ecfg mining.ExtractConfig) []string {
	cs, err := canaries()
	if err != nil {
		return []string{"canary setup: not built"}
	}
	var failures []string
	for _, k := range cs {
		s := history.Session{
			Adapter: "doctor-selftest",
			Origin:  history.Interactive,
			Turns:   []history.Turn{{Kind: history.User, Line: 1, Text: k.sentence}},
		}
		cands, _ := mining.Extract(s, ecfg)
		extracted := false
		for _, cand := range cands {
			if !strings.Contains(cand.Text, k.secret) {
				continue
			}
			extracted = true
			cleaned, _ := secrets.Clean(cand.Text)
			if strings.Contains(cleaned, k.secret) {
				failures = append(failures, "canary "+k.name+": not dropped")
			}
		}
		if !extracted {
			failures = append(failures, "canary "+k.name+": not extracted")
		}
	}
	return failures
}

// dataFolder checks the data folder (part 3, design §8): the home is
// 0700 and every file in it is 0600, the home is not inside a
// tracked repo or a configured root, it carries no .git, and it is
// not under a cloud-sync folder.
func dataFolder(d *db.DB, home string, cfg store.Config, rep *Report) error {
	fi, err := os.Stat(home)
	if err != nil {
		rep.Problems = append(rep.Problems, fmt.Sprintf("data home %s: %v", home, err))
		return nil
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		rep.Problems = append(rep.Problems, fmt.Sprintf("data home %s is mode %o, want 700", home, perm))
	}
	// Every file in the home is 0600 — the restore's replaced-*
	// folders included.
	filepath.WalkDir(home, func(path string, de os.DirEntry, err error) error {
		if err != nil {
			rep.Problems = append(rep.Problems, fmt.Sprintf("%s: %v", path, err))
			return nil
		}
		if de.IsDir() {
			return nil
		}
		info, ierr := de.Info()
		if ierr != nil {
			rep.Problems = append(rep.Problems, fmt.Sprintf("%s: %v", path, ierr))
			return nil
		}
		if perm := info.Mode().Perm(); perm&^0o600 != 0 {
			rep.Problems = append(rep.Problems, fmt.Sprintf("file %s is mode %o, want 0600", path, perm))
		}
		return nil
	})
	// No .git in the home: the data home is private state, never a
	// repo (design §2).
	if _, err := os.Stat(filepath.Join(home, ".git")); err == nil {
		rep.Problems = append(rep.Problems, "the data home contains a .git folder")
	}
	// The home is not inside a tracked repo or a configured root.
	homeAbs, err := realPath(home)
	if err != nil {
		return fmt.Errorf("memorai: resolve the data home %s: %w", home, err)
	}
	var inside []string
	tracked, err := repos.Load(d)
	if err != nil {
		return err
	}
	for _, r := range tracked {
		if p, err := realPath(r.Path); err == nil && isInside(homeAbs, p) {
			inside = append(inside, "tracked repo "+r.Path)
		}
	}
	for _, root := range cfg.Roots {
		if p, err := realPath(root); err == nil && isInside(homeAbs, p) {
			inside = append(inside, "configured root "+root)
		}
	}
	sort.Strings(inside)
	for _, s := range inside {
		rep.Problems = append(rep.Problems, fmt.Sprintf("the data home %s is inside %s", home, s))
	}
	// Not under a cloud-sync folder: a synced home duplicates
	// private memory to a service (design §2).
	if uh, err := os.UserHomeDir(); err == nil {
		for _, rel := range []string{
			filepath.Join("Library", "Mobile Documents"),
			filepath.Join("Library", "CloudStorage"),
			"Dropbox", "OneDrive", "Google Drive",
		} {
			under := filepath.Join(uh, rel)
			if homeAbs == under || strings.HasPrefix(homeAbs, under+string(filepath.Separator)) {
				rep.Problems = append(rep.Problems, fmt.Sprintf("the data home %s is under the cloud-sync folder %s", home, under))
			}
		}
	}
	return nil
}

// realPath is p, cleaned and absolute, with its symlinks resolved
// when it exists (a not-yet-created path keeps its cleaned form).
func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if rp, err := filepath.EvalSymlinks(abs); err == nil {
		return rp, nil
	}
	return filepath.Clean(abs), nil
}

// isInside reports whether inner is the same as, or below, outer
// (both absolute, cleaned, symlinks resolved when they exist).
func isInside(inner, outer string) bool {
	if inner == outer {
		return true
	}
	return strings.HasPrefix(inner, outer+string(filepath.Separator))
}

// storeRunSettings stores the last run's time and scrub count in
// settings (migration 3), one audited write for the two keys
// together.
func storeRunSettings(d *db.DB, total int, now time.Time) error {
	values := [][2]string{
		{lastRunKey, now.UTC().Format(time.RFC3339)},
		{scrubCountKey, strconv.Itoa(total)},
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		evs := make([]db.Event, 0, len(values))
		for _, kv := range values {
			var old string
			if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, kv[0]).Scan(&old); err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return nil, fmt.Errorf("memorai: doctor read setting %s: %w", kv[0], err)
				}
			}
			if _, err := tx.Exec(
				`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
				kv[0], kv[1]); err != nil {
				return nil, fmt.Errorf("memorai: doctor store setting %s: %w", kv[0], err)
			}
			evs = append(evs, db.Event{
				Actor: auditActor, Op: "doctor", Table: "settings",
				RecordID: kv[0], Before: old, After: kv[1],
			})
		}
		return evs, nil
	})
}

// SummaryLine renders the doctor line for memorai summary:
// "doctor: last run <date>, <n> secret spans removed", or
// "doctor: never run" when no run is stored yet.
func SummaryLine(d *db.DB) (string, error) {
	var at string
	err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key=?`, lastRunKey).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return "doctor: never run", nil
	}
	if err != nil {
		return "", fmt.Errorf("memorai: read the doctor settings: %w", err)
	}
	n := 0
	var nstr string
	if err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key=?`, scrubCountKey).Scan(&nstr); err == nil {
		n, _ = strconv.Atoi(nstr)
	}
	day := at
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		day = t.Format("2006-01-02")
	}
	return fmt.Sprintf("doctor: last run %s, %d secret spans removed", day, n), nil
}

// tableNames lists the user tables: everything sqlite_master holds
// as a table that is not SQLite's own (sqlite_%) and not the FTS
// index or its shadow tables (records_fts%) — the same generic walk
// as the restore scan.
func tableNames(q *sql.DB) ([]string, error) {
	rows, err := q.Query(
		`SELECT name FROM sqlite_master WHERE type='table' ` +
			`AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'records_fts%' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("memorai: doctor list tables: %w", err)
	}
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("memorai: doctor list tables: %w", err)
		}
		out = append(out, name)
	}
	terr := rows.Err()
	rows.Close()
	if terr != nil {
		return nil, fmt.Errorf("memorai: doctor list tables: %w", terr)
	}
	return out, nil
}

// textColumns lists a table's TEXT columns via PRAGMA table_info:
// the scrub judges text, and an INTEGER column's %v form (a number)
// can carry no secret span.
func textColumns(q *sql.DB, table string) ([]string, error) {
	rows, err := q.Query(`PRAGMA table_info(` + quoteIdent(table) + `)`)
	if err != nil {
		return nil, fmt.Errorf("memorai: doctor columns of %s: %w", table, err)
	}
	var out []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return nil, fmt.Errorf("memorai: doctor columns of %s: %w", table, err)
		}
		if strings.Contains(strings.ToUpper(ctype), "TEXT") {
			out = append(out, name)
		}
	}
	terr := rows.Err()
	rows.Close()
	if terr != nil {
		return nil, fmt.Errorf("memorai: doctor columns of %s: %w", table, terr)
	}
	return out, nil
}

// asText renders a stored value as text for the secret scan: strings
// and blobs directly, anything else with its %v form.
func asText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// quoteIdent double-quotes a SQL identifier and escapes the quotes
// it contains.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}
