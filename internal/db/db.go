// Package db owns memorAI's single SQLite file: its creation, schema
// migrations, and the one write path. Every change to memory and its audit
// event commit in one transaction (design §3); no write bypasses
// (*DB).Write.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// dsnQuery is appended to the database path so that every pooled connection
// gets the same pragmas (design §3) and every transaction begins IMMEDIATE,
// so concurrent writers queue on busy_timeout instead of failing.
//
// busy_timeout is listed first on purpose: the driver applies the _pragma
// list with busy_timeout ahead of the rest, and any pragma that touches the
// database file (journal_mode above all) needs it in effect first.
const dsnQuery = "_pragma=busy_timeout(5000)" +
	"&_pragma=journal_mode(WAL)" +
	"&_pragma=foreign_keys(1)" +
	"&_pragma=synchronous(NORMAL)" +
	"&_txlock=immediate"

// DB wraps an open SQLite database.
type DB struct {
	sql *sql.DB
}

// Open opens the SQLite file at path, creating it with mode 0600 when
// missing, and applies any pending migrations. Errors name the file.
func Open(path string) (*DB, error) {
	// O_CREATE|O_EXCL makes the creation atomic: exactly one process wins
	// the race to create a fresh database, and the losers get ErrExist and
	// just open the file. A plain "stat, then write" could let a second
	// process truncate a database another process had already initialised.
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
		f.Close()
		// os.OpenFile's mode is masked by the umask; chmod enforces 0600.
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("memorai: %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("memorai: %s: %w", path, err)
	}

	// Several processes can reach this point with a fresh, uninitialised
	// file: creating the connection initialises the empty database and
	// switches it to WAL, which needs an exclusive lock that SQLite never
	// waits for when it must be upgraded from a shared lock (waiting could
	// deadlock), so busy_timeout cannot resolve the race — the losers get
	// SQLITE_BUSY back immediately. Retry with a short backoff until the
	// process that created the file has finished initialising it (a few
	// milliseconds in practice). Once the file is a normal WAL database,
	// busy_timeout alone covers the remaining concurrency.
	const (
		initRetryBudget = 5 * time.Second
		initRetryPause  = 50 * time.Millisecond
	)
	deadline := time.Now().Add(initRetryBudget)
	for {
		sqlDB, err := sql.Open("sqlite", path+"?"+dsnQuery)
		if err != nil {
			return nil, fmt.Errorf("memorai: %s: %w", path, err)
		}
		d := &DB{sql: sqlDB}
		if err := d.migrate(); err != nil {
			sqlDB.Close()
			var busy *sqlite.Error
			if !errors.As(err, &busy) || busy.Code() != sqlite3.SQLITE_BUSY ||
				time.Now().Add(initRetryPause).After(deadline) {
				return nil, fmt.Errorf("memorai: %s: %w", path, err)
			}
			time.Sleep(initRetryPause)
			continue
		}
		return d, nil
	}
}

// migrate applies every pending migration, each in its own transaction, and
// records the applied count in PRAGMA user_version.
//
// The version is read inside the IMMEDIATE transaction, not before: two
// processes opening the same fresh database would otherwise both see
// version 0 and both run the same migration, and the second would fail on
// CREATE TABLE. Holding the write lock makes the read-then-apply atomic,
// and a migration another process already applied is skipped.
func (d *DB) migrate() error {
	for i := 0; i < len(migrations); i++ {
		tx, err := d.sql.Begin()
		if err != nil {
			return err
		}
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			tx.Rollback()
			return err
		}
		if version > i {
			// Already applied by another process while we waited for the
			// lock (or this database predates migration i).
			if err := tx.Rollback(); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Event is one audit row, inserted in the same transaction as the change it
// describes. Before and After are JSON and may be empty.
type Event struct {
	Actor, Op, Table, RecordID, Before, After string
}

// AuditRow is one row of the audit table.
type AuditRow struct {
	ID       int64
	At       string
	Actor    string
	Op       string
	Table    string
	RecordID string
	Before   string
	After    string
}

// Write runs fn inside an IMMEDIATE transaction, inserts every event fn
// returns into the audit table with at set to now (UTC, RFC3339Nano), and
// commits the change and its audit rows together. Any error rolls the whole
// transaction back; errors returned from fn are passed through unwrapped.
func (d *DB) Write(ctx context.Context, fn func(tx *sql.Tx) ([]Event, error)) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("memorai: begin write: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()

	events, err := fn(tx)
	if err != nil {
		return err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, ev := range events {
		if _, err := tx.Exec(
			`INSERT INTO audit(at, actor, op, tbl, record_id, before, after) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			now, ev.Actor, ev.Op, ev.Table, ev.RecordID, ev.Before, ev.After,
		); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("memorai: commit write: %w", err)
	}
	committed = true
	return nil
}

// Audit returns up to limit recent audit rows, newest first.
func (d *DB) Audit(ctx context.Context, limit int) ([]AuditRow, error) {
	rows, err := d.sql.QueryContext(ctx,
		`SELECT id, at, actor, op, tbl, record_id, before, after FROM audit ORDER BY id DESC LIMIT ?`,
		limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		if err := rows.Scan(&r.ID, &r.At, &r.Actor, &r.Op, &r.Table, &r.RecordID, &r.Before, &r.After); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SQL exposes the underlying handle for read-only queries by other packages.
// Writes must go through Write.
func (d *DB) SQL() *sql.DB { return d.sql }

// Close closes the database.
func (d *DB) Close() error { return d.sql.Close() }
