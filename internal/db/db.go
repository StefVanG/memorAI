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
	"net/url"
	"os"
	"path/filepath"
	"syscall"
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

// readOnlySuffix extends dsnQuery for the handle that SQL() exposes.
// query_only makes every statement that would modify the database fail with
// SQLITE_READONLY, so a package that only holds the read handle cannot
// commit a change that bypasses Write and its audit event (design §3).
const readOnlySuffix = "&_pragma=query_only(1)"

// dsnFor builds the DSN that opens the file at path.
//
// The path goes into a file: URI percent-escaped (url.URL.String does that)
// so that a ? or # in a file name stays part of the file name instead of
// starting the DSN query or fragment: the driver splits the DSN at the first
// raw ? to find its parameters, and a raw ? in the path would make it open
// a different, shorter-named database. With the file: form the whole string
// is passed to SQLite as a URI (SQLITE_OPEN_URI), which decodes the escape
// sequences back to the real file name.
func dsnFor(path, extra string) string {
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = dsnQuery + extra
	return u.String()
}

// StoreLockName is the lock file that sits next to the database.
// Every open handle holds it shared (flock LOCK_SH) from Open until
// Close, and a force restore holds it exclusively while it swaps the
// store's files (finding 6). The file is never moved or deleted: it
// is not one of the files a restore moves, and the OS releases the
// lock when a process dies, so no stale lock outlives its holder.
const StoreLockName = "store.lock"

// ErrRestoring is returned by Open when the store lock is held
// exclusively by a force restore that is moving the store's files:
// the open would land in the way of the swap, so it is refused
// rather than open a half-moved store.
var ErrRestoring = errors.New("memorai: the store is being restored; try again in a moment")

// OpenLockWait is how long Open (and a backup's shared store lock)
// waits for the store lock before failing with ErrRestoring. A
// package variable so a test can shrink the wait.
var OpenLockWait = 10 * time.Second

// errStoreOpenElsewhere is the exclusive store lock's refusal: a
// live handle holds the store — an agent's MCP server or a running
// memorai command — and the caller must close those sessions before
// retrying.
var errStoreOpenElsewhere = errors.New("memorai: the store is open in another process (an agent's MCP server or a running memorai command); close those sessions and retry")

// AcquireStoreLock opens the lock file StoreLockName in dir, creating
// it with mode 0600 when missing, and takes the flock on it: shared
// when exclusive is false — what every open handle (Open) and a
// backup hold — and exclusive when it is true — what a restore holds
// while it swaps the store's files (finding 6). A shared lock retries
// its non-blocking attempt every 50 ms until OpenLockWait and then
// fails with ErrRestoring: a restore is in flight, and waiting longer
// would sit out an unbounded swap. An exclusive lock makes a single
// attempt: a busy lock is a live handle, and the caller refuses
// rather than waits.
//
// The caller closes the returned file to release the lock. A restore
// must do so before it opens the restored store itself: flock locks
// of two descriptors of one process conflict, so the restore's own
// open would meet its own lock.
func AcquireStoreLock(dir string, exclusive bool) (*os.File, error) {
	lockPath := filepath.Join(dir, StoreLockName)
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("memorai: %s: %w", lockPath, err)
	}
	flags := syscall.LOCK_SH | syscall.LOCK_NB
	if exclusive {
		flags = syscall.LOCK_EX | syscall.LOCK_NB
	}
	const lockRetryPause = 50 * time.Millisecond
	deadline := time.Now().Add(OpenLockWait)
	for {
		if err := syscall.Flock(int(lf.Fd()), flags); err == nil {
			return lf, nil
		}
		if exclusive || time.Now().Add(lockRetryPause).After(deadline) {
			lf.Close()
			if exclusive {
				return nil, errStoreOpenElsewhere
			}
			return nil, ErrRestoring
		}
		time.Sleep(lockRetryPause)
	}
}

// DB wraps an open SQLite database.
type DB struct {
	path string
	sql  *sql.DB  // writable handle; only Write may use it
	ro   *sql.DB  // query-only handle, exposed through SQL()
	lock *os.File // the shared store lock, held until Close
}

// Open opens the SQLite file at path, creating it with mode 0600 when
// missing, and applies any pending migrations. Errors name the file.
func Open(path string) (*DB, error) {
	// The shared store lock, taken before the database file is
	// touched: a restore holds StoreLockName exclusively while it
	// swaps the store's files out of the folder, and an open in the
	// middle of the swap would create or read a file the swap no
	// longer sees. Handles coexist (shared locks); a busy lock is a
	// restore in flight, and after the budget the open fails with
	// ErrRestoring rather than sit out an unbounded swap.
	lf, err := AcquireStoreLock(filepath.Dir(path), false)
	if err != nil {
		if errors.Is(err, ErrRestoring) {
			return nil, fmt.Errorf("memorai: %s: %w", path, ErrRestoring)
		}
		return nil, err
	}
	// The lock file is claimed by the returned DB on success; every
	// failure path closes it (and with it drops the lock).
	claimed := false
	defer func() {
		if !claimed {
			lf.Close()
		}
	}()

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

	// A database that already exists (restored, copied, or opened by an
	// earlier run) may carry broader permissions than the 0600 we create
	// with; tighten the file and its WAL sidecars on every open so private
	// memory stays private after such a round trip.
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		st, err := os.Stat(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("memorai: %s: %w", p, err)
			}
			continue
		}
		if perm := st.Mode().Perm(); perm&^0o600 != 0 {
			if err := os.Chmod(p, 0o600); err != nil {
				return nil, fmt.Errorf("memorai: %s: %w", p, err)
			}
		}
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
		sqlDB, err := sql.Open("sqlite", dsnFor(path, ""))
		if err != nil {
			return nil, fmt.Errorf("memorai: %s: %w", path, err)
		}
		d := &DB{path: path, sql: sqlDB, lock: lf}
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
		// The read-only handle gets its own DSN so the pool's connections
		// carry query_only; Ping forces one connection to open now, so a
		// broken DSN fails here rather than on the caller's first query.
		roDB, err := sql.Open("sqlite", dsnFor(path, readOnlySuffix))
		if err != nil {
			sqlDB.Close()
			return nil, fmt.Errorf("memorai: %s: %w", path, err)
		}
		if err := roDB.Ping(); err != nil {
			roDB.Close()
			sqlDB.Close()
			return nil, fmt.Errorf("memorai: %s: %w", path, err)
		}
		d.ro = roDB
		claimed = true // the returned DB owns the store lock now
		return d, nil
	}
}

// migrate applies every pending migration, each in its own transaction, and
// records the applied count in PRAGMA user_version.
//
// The version is first read outside any transaction: an already current
// database then needs no write lock at all, so opening it never waits on a
// writer that holds the transaction lock beyond busy_timeout (WAL permits a
// read alongside a writer). The read is repeated inside the IMMEDIATE
// transaction below for the migration path: two processes opening the same
// fresh database would otherwise both see version 0 and both run the same
// migration, and the second would fail on CREATE TABLE. Holding the write
// lock makes the read-then-apply atomic, and a migration another process
// already applied is skipped.
func (d *DB) migrate() error {
	var version int
	if err := d.sql.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		// A newer memorai may have added tables this binary does not know;
		// writing to such a database half-understood risks corrupting it,
		// so refuse the handle rather than guess.
		return fmt.Errorf("schema version %d is newer than this memorai (%d); upgrade memorai",
			version, len(migrations))
	}
	if version == len(migrations) {
		return nil
	}
	for i := 0; i < len(migrations); i++ {
		tx, err := d.sql.Begin()
		if err != nil {
			return err
		}
		var v int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			tx.Rollback()
			return err
		}
		if v > i {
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
//
// A callback that changes rows but returns no event is refused and rolled
// back: that would commit a change with no audit row and break the
// one-transaction guarantee of design §3. Zero changes and zero events is
// a legal no-op.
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

	// total_changes() counts the rows this connection has inserted,
	// updated or deleted; a transaction pins its connection, so both reads
	// and fn run on the same connection and the difference is exactly the
	// rows fn changed.
	var before int64
	if err := tx.QueryRow("SELECT total_changes()").Scan(&before); err != nil {
		return err
	}

	events, err := fn(tx)
	if err != nil {
		return err
	}

	var after int64
	if err := tx.QueryRow("SELECT total_changes()").Scan(&after); err != nil {
		return err
	}
	if after > before && len(events) == 0 {
		return errors.New("memorai: write changed rows without an audit event")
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

// WriteSighting upserts the sighting row (client, kind, repo) with
// its at timestamp, overwriting the previous at in place only when
// the new one is later: two sessions racing to the store must not
// move the row back in time. at is compared as text, so callers pass
// a fixed-width UTC stamp (sightings.Record does). It is one of the
// two writes outside Write's audit rule, with WriteToolCall (the
// tool call counts): a sighting is an observation log, not memory,
// and auditing every session start would grow the audit by one row
// per session. It may touch only the sightings table.
func (d *DB) WriteSighting(ctx context.Context, client, kind, repo, at string) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("memorai: begin sighting: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()
	if _, err := tx.Exec(
		`INSERT INTO sightings(client, kind, repo, at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(client, kind, repo) DO UPDATE SET at=excluded.at
		 WHERE excluded.at > sightings.at`,
		client, kind, repo, at); err != nil {
		return fmt.Errorf("memorai: sighting: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("memorai: commit sighting: %w", err)
	}
	committed = true
	return nil
}

// WriteToolCall increments the tool call count for (client, repo,
// tool, day), creating the row with n=1 when it is absent, and drops
// every row whose day is strictly before pruneBefore — the retention
// pruning — in the same transaction. day and pruneBefore are fixed-
// width UTC days (YYYY-MM-DD), compared as text. It is one of the
// two writes outside Write's audit rule, with WriteSighting: a tool
// call count is an observation count, not memory, and auditing every
// call would grow the audit by one row per call. It may touch only
// the tool_calls table.
func (d *DB) WriteToolCall(ctx context.Context, client, repo, tool, day, pruneBefore string) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("memorai: begin tool call: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()
	if _, err := tx.Exec(
		`INSERT INTO tool_calls(client, repo, tool, day, n) VALUES (?, ?, ?, ?, 1)
		 ON CONFLICT(client, repo, tool, day) DO UPDATE SET n = n + 1`,
		client, repo, tool, day); err != nil {
		return fmt.Errorf("memorai: tool call: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM tool_calls WHERE day < ?`, pruneBefore); err != nil {
		return fmt.Errorf("memorai: tool call prune: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("memorai: commit tool call: %w", err)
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

// SQL exposes a query-only handle for reads by other packages: any
// statement that would modify the database fails with SQLITE_READONLY.
// Writes must go through Write.
func (d *DB) SQL() *sql.DB { return d.ro }

// Close closes both the writable and the read-only handle, then drops
// the shared store lock: closing the file releases the flock, so the
// database is unreachable to a restore's swap only while it was open.
func (d *DB) Close() error {
	if err := d.sql.Close(); err != nil {
		return err
	}
	if err := d.ro.Close(); err != nil {
		return err
	}
	return d.lock.Close()
}
