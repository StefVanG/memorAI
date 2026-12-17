package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestOpenCreatesFileWithMode0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("file mode = %o, want 0600", perm)
	}

	var mode string
	if err := d.SQL().QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want %q", mode, "wal")
	}

	var version int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if version != len(migrations) {
		t.Errorf("user_version = %d, want %d (len(migrations))", version, len(migrations))
	}
}

func TestOpenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var v1 int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&v1); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("Open again: %v", err)
	}
	defer d2.Close()
	var v2 int
	if err := d2.SQL().QueryRow("PRAGMA user_version").Scan(&v2); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if v2 != v1 {
		t.Errorf("user_version changed after reopen: %d -> %d", v1, v2)
	}
}

func TestWriteCommitsChangeAndAuditTogether(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	const recordID = "repo-1"
	err = d.Write(ctx, func(tx *sql.Tx) ([]Event, error) {
		if _, err := tx.Exec(`INSERT INTO repos(id, name) VALUES (?, ?)`, recordID, "notes"); err != nil {
			return nil, err
		}
		return []Event{{Actor: "cli", Op: "insert", Table: "repos", RecordID: recordID, After: `{"name":"notes"}`}}, nil
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&n); err != nil {
		t.Fatalf("count repos: %v", err)
	}
	if n != 1 {
		t.Errorf("repos rows = %d, want 1", n)
	}

	rows, err := d.Audit(ctx, 10)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
	if rows[0].Table != "repos" || rows[0].RecordID != recordID {
		t.Errorf("audit row = %+v, want Table=%q RecordID=%q", rows[0], "repos", recordID)
	}
	if rows[0].Actor != "cli" || rows[0].Op != "insert" || rows[0].After == "" {
		t.Errorf("audit row = %+v, want Actor=cli Op=insert non-empty After", rows[0])
	}
}

func TestWriteRollsBackOnError(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	boom := errors.New("boom")
	err = d.Write(ctx, func(tx *sql.Tx) ([]Event, error) {
		if _, err := tx.Exec(`INSERT INTO repos(id, name) VALUES (?, ?)`, "repo-x", "x"); err != nil {
			return nil, err
		}
		return []Event{{Actor: "cli", Op: "insert", Table: "repos", RecordID: "repo-x"}}, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Write error = %v, want it to wrap %v", err, boom)
	}

	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&n); err != nil {
		t.Fatalf("count repos: %v", err)
	}
	if n != 0 {
		t.Errorf("repos rows = %d, want 0 after rollback", n)
	}
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if n != 0 {
		t.Errorf("audit rows = %d, want 0 after rollback", n)
	}
}

func TestConcurrentFirstOpenAllSucceed(t *testing.T) {
	const rounds = 20
	const ops = 4
	for r := 0; r < rounds; r++ {
		path := filepath.Join(t.TempDir(), "m.db")

		// All goroutines call Open on the same fresh file at the same
		// moment (a closed start channel releases them together).
		start := make(chan struct{})
		errs := make(chan error, ops)
		var wg sync.WaitGroup
		for i := 0; i < ops; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				d, err := Open(path)
				if err != nil {
					errs <- err
					return
				}
				if err := d.Close(); err != nil {
					errs <- err
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: concurrent Open: %v", r, err)
		}

		// Whatever the race did, the database must be fully migrated and
		// in WAL mode.
		d, err := Open(path)
		if err != nil {
			t.Fatalf("round %d: reopen: %v", r, err)
		}
		var version int
		if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			t.Fatalf("round %d: PRAGMA user_version: %v", r, err)
		}
		if version != len(migrations) {
			t.Errorf("round %d: user_version = %d, want %d", r, version, len(migrations))
		}
		var mode string
		if err := d.SQL().QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
			t.Fatalf("round %d: PRAGMA journal_mode: %v", r, err)
		}
		if mode != "wal" {
			t.Errorf("round %d: journal_mode = %q, want %q", r, mode, "wal")
		}
		if err := d.Close(); err != nil {
			t.Fatalf("round %d: Close: %v", r, err)
		}
	}
}

func TestConcurrentWritersAllSucceed(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "m.db")

	const writers = 3
	const perWriter = 20

	dbs := make([]*DB, writers)
	for i := range dbs {
		d, err := Open(path)
		if err != nil {
			t.Fatalf("Open %d: %v", i, err)
		}
		t.Cleanup(func() { d.Close() })
		dbs[i] = d
	}

	var wg sync.WaitGroup
	errs := make(chan error, writers*perWriter)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				id := fmt.Sprintf("w%d-%d", w, i)
				err := dbs[w].Write(ctx, func(tx *sql.Tx) ([]Event, error) {
					if _, err := tx.Exec(`INSERT INTO repos(id, name) VALUES (?, ?)`, id, "synthetic"); err != nil {
						return nil, err
					}
					return []Event{{Actor: fmt.Sprintf("writer-%d", w), Op: "insert", Table: "repos", RecordID: id}}, nil
				})
				if err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Write: %v", err)
	}

	var n int
	if err := dbs[0].SQL().QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if n != writers*perWriter {
		t.Errorf("audit rows = %d, want %d", n, writers*perWriter)
	}
}

func TestSQLHandleIsReadOnly(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	if _, err := d.SQL().Exec(`INSERT INTO repos(id, name) VALUES('a', 'a')`); err == nil {
		t.Fatal("SQL().Exec(INSERT) succeeded; the exposed handle must be query-only")
	}

	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&n); err != nil {
		t.Fatalf("count repos: %v", err)
	}
	if n != 0 {
		t.Errorf("repos rows = %d, want 0", n)
	}
}

func TestWriteWithoutEventIsRefused(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	err = d.Write(ctx, func(tx *sql.Tx) ([]Event, error) {
		if _, err := tx.Exec(`INSERT INTO repos(id, name) VALUES (?, ?)`, "repo-x", "x"); err != nil {
			return nil, err
		}
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "write changed rows without an audit event") {
		t.Fatalf("Write error = %v, want refusal of changed rows without an audit event", err)
	}

	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM repos`).Scan(&n); err != nil {
		t.Fatalf("count repos: %v", err)
	}
	if n != 0 {
		t.Errorf("repos rows = %d, want 0 after refusal", n)
	}
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if n != 0 {
		t.Errorf("audit rows = %d, want 0 after refusal", n)
	}
}

func TestOpenPathWithQuestionMark(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a?b.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no file named %q: %v", "a?b.db", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a")); err == nil {
		t.Errorf("file %q exists: a ? in the path must not start a DSN query", "a")
	}

	// The migrated schema must be in the file whose name carries the ?,
	// proving the open targeted it and not some other database.
	var version int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if version != len(migrations) {
		t.Errorf("user_version = %d, want %d (len(migrations))", version, len(migrations))
	}
}

func TestOpenTightensExistingMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("Open again: %v", err)
	}
	defer d2.Close()

	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("file mode = %o, want 0600 after reopen", perm)
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// A plain connection, as a newer memorai binary would leave behind.
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := sqlDB.Exec("PRAGMA user_version=99"); err != nil {
		sqlDB.Close()
		t.Fatalf("set user_version: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, err = Open(path)
	if err == nil {
		t.Fatal("Open succeeded on a newer schema; it must be refused")
	}
	want := fmt.Sprintf("memorai: %s: schema version 99 is newer than this memorai (%d); upgrade memorai", path, len(migrations))
	if err.Error() != want {
		t.Fatalf("Open error = %q, want %q", err.Error(), want)
	}
}

func TestOpenDoesNotWaitForWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- d.Write(ctx, func(tx *sql.Tx) ([]Event, error) {
			close(started)
			<-release
			if _, err := tx.Exec(`INSERT INTO repos(id, name) VALUES (?, ?)`, "w", "synthetic"); err != nil {
				return nil, err
			}
			return []Event{{Actor: "cli", Op: "insert", Table: "repos", RecordID: "w"}}, nil
		})
	}()
	<-started

	// An up-to-date database must not need the writer lock, so the second
	// Open must not wait for the open Write (busy_timeout is 5s; anything
	// under 1s proves no waiting happened).
	begin := time.Now()
	d2, err := Open(path)
	if err != nil {
		t.Fatalf("Open with a writer active: %v", err)
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Errorf("Open took %v with a writer active, want < 1s", elapsed)
	}
	if err := d2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Write: %v", err)
	}
}

func TestMigration6KeepsEvidence(t *testing.T) {
	// A version-5 database with evidence rows, opened by the current
	// code: the rebuild of the evidence table (the new repo_commit
	// kind) must keep every row with its id, and the rebuilt CHECK
	// must admit the new kind.
	path := filepath.Join(t.TempDir(), "m5.db")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := sqlDB.Exec(migrations[i]); err != nil {
			sqlDB.Close()
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := sqlDB.Exec("PRAGMA user_version=5"); err != nil {
		sqlDB.Close()
		t.Fatalf("set user_version: %v", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO records(row, kind, key, scope, text, source_class, status, valid_from)
		 VALUES (1, 'note', 'keep-me', 'global', 'a note', 'S1', 'verified', '2026-01-01T00:00:00Z')`,
	); err != nil {
		sqlDB.Close()
		t.Fatalf("insert record: %v", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO evidence(record_tbl, record_row, source_class, kind, fingerprint, observed_at, summary)
		 VALUES
		 ('records', 1, 'S1', 'session', 'claude-code:1', '2026-01-01T00:00:00Z', 'from a session'),
		 ('records', 1, 'S2', 'home_file', 'abcdef', '2026-01-01T00:00:00Z', 'from a file')`,
	); err != nil {
		sqlDB.Close()
		t.Fatalf("insert evidence: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	var version int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if version != len(migrations) {
		t.Fatalf("user_version = %d, want %d", version, len(migrations))
	}

	rows, err := d.SQL().Query(
		`SELECT id, record_tbl, record_row, source_class, kind, fingerprint, summary FROM evidence ORDER BY id`)
	if err != nil {
		t.Fatalf("query evidence: %v", err)
	}
	var got []string
	for rows.Next() {
		var id int
		var tbl, row, sc, kind, fp, summary string
		if err := rows.Scan(&id, &tbl, &row, &sc, &kind, &fp, &summary); err != nil {
			rows.Close()
			t.Fatalf("scan evidence: %v", err)
		}
		got = append(got, fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s", id, tbl, row, sc, kind, fp, summary))
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close evidence rows: %v", err)
	}
	want := []string{
		"1|records|1|S1|session|claude-code:1|from a session",
		"2|records|1|S2|home_file|abcdef|from a file",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("evidence rows = %v, want %v (rows and ids intact)", got, want)
	}

	// The rebuilt table admits the new kind.
	ctx := context.Background()
	err = d.Write(ctx, func(tx *sql.Tx) ([]Event, error) {
		if _, err := tx.Exec(
			`INSERT INTO evidence(record_tbl, record_row, source_class, kind, fingerprint, observed_at, summary)
			 VALUES ('records', 1, 'S2', 'repo_commit', '0123456789abcdef0123456789abcdef01234567', '2026-01-02T00:00:00Z', 'a commit')`,
		); err != nil {
			return nil, err
		}
		return []Event{{Actor: "test", Op: "insert", Table: "evidence", RecordID: "1"}}, nil
	})
	if err != nil {
		t.Fatalf("Write a repo_commit evidence: %v", err)
	}
}

func TestMigration12(t *testing.T) {
	// A version-11 database with an old review item, opened by the
	// current code: the three new columns carry their defaults on
	// the old row, the undos table exists, and ledger_since is
	// written once — as RFC3339 — and survives a reopen unchanged.
	path := filepath.Join(t.TempDir(), "m11.db")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for i := 0; i < 11; i++ {
		if _, err := sqlDB.Exec(migrations[i]); err != nil {
			sqlDB.Close()
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := sqlDB.Exec("PRAGMA user_version=11"); err != nil {
		sqlDB.Close()
		t.Fatalf("set user_version: %v", err)
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO review_items(kind, fact_key, proposal, base_value, proposer, created_at, state, target, scope, base_row, batch)
		 VALUES ('note', 'old.key', '{"kind":"note"}', '', 'memorai-mining', '2026-11-01T00:00:00Z', 'approved', 'note', 'global', 1, 0)`,
	); err != nil {
		sqlDB.Close()
		t.Fatalf("insert review item: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	var version int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if version != len(migrations) {
		t.Fatalf("user_version = %d, want %d (the v11 database opens fully current)", version, len(migrations))
	}

	// The old row carries the new columns' defaults: no bucket was
	// stored for it, and no approval row was recorded.
	var bucket, resultTbl string
	var resultRow int
	if err := d.SQL().QueryRow(
		`SELECT bucket, result_tbl, result_row FROM review_items WHERE fact_key='old.key'`).
		Scan(&bucket, &resultTbl, &resultRow); err != nil {
		t.Fatalf("read the old item's new columns: %v", err)
	}
	if bucket != "" || resultTbl != "" || resultRow != 0 {
		t.Errorf("old item = %q/%q/%d, want the defaults ''/''/0", bucket, resultTbl, resultRow)
	}

	// The undos table exists (and is empty: nothing is undone).
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM undos`).Scan(&n); err != nil {
		t.Fatalf("count undos: %v", err)
	}
	if n != 0 {
		t.Errorf("undos rows = %d, want 0", n)
	}

	// ledger_since parses as RFC3339 and a reopen does not change
	// it: the count of clean approvals starts once, at the migration.
	var since string
	if err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key='ledger_since'`).Scan(&since); err != nil {
		t.Fatalf("read ledger_since: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, since); err != nil {
		t.Fatalf("ledger_since %q is not RFC3339: %v", since, err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer d2.Close()
	var since2 string
	if err := d2.SQL().QueryRow(`SELECT value FROM settings WHERE key='ledger_since'`).Scan(&since2); err != nil {
		t.Fatalf("read ledger_since after reopen: %v", err)
	}
	if since2 != since {
		t.Errorf("ledger_since changed on reopen: %q -> %q", since, since2)
	}
}

func TestMigration13PassModel(t *testing.T) {
	// A version-12 database with a pass2 row, opened by the current
	// code: the new model column exists with its '' default on the
	// old row (the model is unknown, never recorded) and accepts a
	// value.
	path := filepath.Join(t.TempDir(), "m12.db")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for i := 0; i < 12; i++ {
		if _, err := sqlDB.Exec(migrations[i]); err != nil {
			sqlDB.Close()
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := sqlDB.Exec("PRAGMA user_version=12"); err != nil {
		sqlDB.Close()
		t.Fatalf("set user_version: %v", err)
	}
	src := "claude-code:" + strings.Repeat("1", 32)
	if _, err := sqlDB.Exec(
		`INSERT INTO pass2(source, digest, state, reason, windows, requests, candidates,
			invalid, dropped_certain, dropped_uncertain, batch, scanned_at)
		 VALUES (?, 'd1', 'summarized', '', 1, 1, 1, 0, 0, 0, 1, '2026-11-19T22:00:00Z')`,
		src); err != nil {
		sqlDB.Close()
		t.Fatalf("insert pass2 row: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	var version int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if version != len(migrations) {
		t.Fatalf("user_version = %d, want %d (the v12 database opens fully current)", version, len(migrations))
	}

	// The old row carries the new column's default.
	var model string
	if err := d.SQL().QueryRow(`SELECT model FROM pass2 WHERE source=?`, src).Scan(&model); err != nil {
		t.Fatalf("read the old row's model: %v", err)
	}
	if model != "" {
		t.Errorf("old row model = %q, want '' (unknown before migration 13)", model)
	}

	// The column accepts a recorded value.
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]Event, error) {
		if _, err := tx.Exec(`UPDATE pass2 SET model='test' WHERE source=?`, src); err != nil {
			return nil, err
		}
		return []Event{{Actor: "test", Op: "mine", Table: "pass2", RecordID: src}}, nil
	})
	if err != nil {
		t.Fatalf("Write a model value: %v", err)
	}
	if err := d.SQL().QueryRow(`SELECT model FROM pass2 WHERE source=?`, src).Scan(&model); err != nil {
		t.Fatalf("read the model after the write: %v", err)
	}
	if model != "test" {
		t.Errorf("model after write = %q, want test", model)
	}
}

// TestMigration15ToolCalls (agent adoption, task 3): a version-14
// database opened by the current code runs migration 15 — the
// tool_calls table — and lands fully current.
func TestMigration15ToolCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m14.db")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for i := 0; i < 14; i++ {
		if _, err := sqlDB.Exec(migrations[i]); err != nil {
			sqlDB.Close()
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	if _, err := sqlDB.Exec("PRAGMA user_version=14"); err != nil {
		sqlDB.Close()
		t.Fatalf("set user_version: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	var version int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if version != len(migrations) {
		t.Fatalf("user_version = %d, want %d (the v14 database opens fully current)", version, len(migrations))
	}

	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM tool_calls`).Scan(&n); err != nil {
		t.Fatalf("read tool_calls: %v", err)
	}
}

func TestOpenWhileRestoreHoldsLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Hold the store lock exclusively, as a force restore does while
	// it swaps the store's files (finding 6).
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(path), "store.lock"),
		os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open store.lock: %v", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("hold the exclusive store lock: %v", err)
	}

	// The wait is a package variable: shrink it so the test does not
	// sit out the full budget.
	oldWait := OpenLockWait
	OpenLockWait = 500 * time.Millisecond
	defer func() { OpenLockWait = oldWait }()

	begin := time.Now()
	_, err = Open(path)
	if !errors.Is(err, ErrRestoring) {
		t.Fatalf("Open with the restore lock held: %v, want ErrRestoring", err)
	}
	// A prompt refusal: the short budget was honoured, not the 10 s
	// default.
	if elapsed := time.Since(begin); elapsed > 3*time.Second {
		t.Errorf("Open waited %v for the store lock, want to give up near the %v budget",
			elapsed, OpenLockWait)
	}
}
