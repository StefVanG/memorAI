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

	_ "modernc.org/sqlite"
)

// dsnQuery is appended to the database path so that every pooled connection
// gets the same pragmas (design §3) and every transaction begins IMMEDIATE,
// so concurrent writers queue on busy_timeout instead of failing.
const dsnQuery = "_pragma=journal_mode(WAL)" +
	"&_pragma=foreign_keys(1)" +
	"&_pragma=busy_timeout(5000)" +
	"&_pragma=synchronous(NORMAL)" +
	"&_txlock=immediate"

// DB wraps an open SQLite database.
type DB struct {
	sql *sql.DB
}

// Open opens the SQLite file at path, creating it with mode 0600 when
// missing, and applies any pending migrations. Errors name the file.
func Open(path string) (*DB, error) {
	switch _, err := os.Stat(path); {
	case err == nil:
		// existing database: open it
	case errors.Is(err, os.ErrNotExist):
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return nil, fmt.Errorf("memorai: %s: %w", path, err)
		}
		// os.WriteFile's mode is masked by the umask; chmod enforces 0600.
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("memorai: %s: %w", path, err)
		}
	default:
		return nil, fmt.Errorf("memorai: %s: %w", path, err)
	}

	sqlDB, err := sql.Open("sqlite", path+"?"+dsnQuery)
	if err != nil {
		return nil, fmt.Errorf("memorai: %s: %w", path, err)
	}
	d := &DB{sql: sqlDB}
	if err := d.migrate(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("memorai: %s: %w", path, err)
	}
	return d, nil
}

// migrate applies every pending migration, each in its own transaction, and
// records the applied count in PRAGMA user_version.
func (d *DB) migrate() error {
	var version int
	if err := d.sql.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := d.sql.Begin()
		if err != nil {
			return err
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
