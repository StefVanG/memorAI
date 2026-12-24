// Package backup writes and restores the data home encrypted with a
// passphrase (design §8). A backup is an age file (scrypt recipient)
// over a tar holding exactly three entries: the format line
// "memorai-backup 1", config.json and memorai.db — the database made
// with VACUUM INTO, so the backup holds a consistent standalone file
// with every committed row, un-checkpointed WAL frames included.
//
// Restore decrypts into a staging directory next to the home — same
// filesystem, so the install is a rename — and runs its checks
// before the home is touched: the tar shape, the format line, then a
// secret scan of every stored text column in the staged database
// (the store can be edited by hand; a backup is a long-lived copy of
// it). A wrong passphrase, a bad file, or a secret in the backup
// changes nothing in the home. An existing store is replaced only
// with force: its files are checkpointed and moved into
// home/replaced-<utc timestamp>/, kept, never deleted — a restore
// needs every agent session closed first (README).
package backup

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/doctor"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// format is the first line of every backup: the version this restore
// understands.
const format = "memorai-backup 1"

// Entry caps: the database may be large; the format line and the
// config are small, and an entry that does not fit is not a memorai
// backup.
const (
	maxDBBytes    = 4 << 30  // 4 GiB
	maxSmallBytes = 16 << 20 // 16 MiB
)

// Report is what a restore — or a restore --check on the current
// store — found: the repos the scan found (their new paths), the
// tracked repos the scan did not find, the evidence that still
// cannot be resolved, the config keys that differ between the
// backup's config and the home's (when the home kept its own), the
// machine facts a restore demoted to stated-unverified (re-check: …
// — restore --check lists none), the probe executables missing on
// the machine, and the secret values the staged scan counted (0 on
// success).
type Report struct {
	ReposFound    []string
	ReposMissing  []string
	Unresolved    []string
	ConfigDiffs   []string
	Recheck       []string
	ProbeProblems []string
	SecretHits    int
	// The doctor runs its store scan and data folder checks (parts
	// 1 and 3) right after the install (phase 2, task 7, design §8):
	// an uncertain secret in an older backup — one the staged scan's
	// certain-pattern check did not refuse — is scrubbed with today's
	// rules, and the data folder is checked where the home landed.
	Scrubbed       map[string]int
	DoctorProblems []string
}

// afterStoreOpen is a test hook (Codex #1): Write calls it right
// after it opens the store, while the shared store lock is held — a
// test holds the backup between the store open and the finished
// archive to prove the lock is the backup's concurrency guard.
var afterStoreOpen func()

// scryptWorkFactor is the log2 work factor the backup's scrypt
// recipient uses: 0 keeps age's default (18). Only tests set it low:
// age's default work factor makes every test backup cost seconds
// (the write and every decrypt), and the shipped binary never sets it.
var scryptWorkFactor int

// Write writes the encrypted backup of the data home home to out
// (mode 0600). It refuses an empty passphrase and an existing out
// before anything is written, and it leaves no half-written file
// behind: any failure removes out again. The backup holds the shared
// store lock for its whole run (Codex #1): a restore takes the same
// lock exclusively while it swaps the store's files, so the two
// cannot run at once.
func Write(home, out, passphrase string) error {
	if passphrase == "" {
		return errors.New("memorai: the passphrase must not be empty")
	}
	if _, err := os.Stat(out); err == nil {
		return fmt.Errorf("memorai: %s exists; not overwritten", out)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("memorai: %s: %w", out, err)
	}
	if err := store.RequireInitialized(home); err != nil {
		return err
	}
	// The shared store lock, taken before the store is opened and
	// held until the archive is written (Codex #1): a restore in
	// flight takes the same lock exclusively while it swaps the
	// store's files, and a backup mid-swap would archive a store
	// that is being moved.
	lock, err := db.AcquireStoreLock(home, false)
	if err != nil {
		return err
	}
	defer lock.Close()
	sqlDB, err := openStore(home)
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	if afterStoreOpen != nil {
		afterStoreOpen()
	}
	// A consistent standalone copy of the store: VACUUM INTO reads
	// every committed row — the un-checkpointed WAL frames included —
	// and writes them into a fresh file in the home. The temp file is
	// removed before the backup is handed over.
	vacuumFile, err := os.CreateTemp(home, "memorai-vacuum-*.db")
	if err != nil {
		return fmt.Errorf("memorai: create the vacuum temp in %s: %w", home, err)
	}
	vacuumPath := vacuumFile.Name()
	vacuumFile.Close()
	defer os.Remove(vacuumPath) // no-op once the backup is written
	if _, err := sqlDB.Exec("VACUUM INTO ?", vacuumPath); err != nil {
		return fmt.Errorf("memorai: vacuum %s: %w", home, err)
	}
	// O_EXCL makes the create atomic against a concurrent writer of
	// the same path; the stat above is the readable refusal.
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("memorai: %s exists; not overwritten", out)
		}
		return fmt.Errorf("memorai: %s: %w", out, err)
	}
	written := false
	defer func() {
		if !written {
			f.Close()
			os.Remove(out) // never leave a half-written backup
		}
	}()
	if err := os.Chmod(out, 0o600); err != nil {
		return fmt.Errorf("memorai: chmod %s: %w", out, err)
	}
	r, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return fmt.Errorf("memorai: scrypt recipient: %w", err)
	}
	if scryptWorkFactor != 0 {
		r.SetWorkFactor(scryptWorkFactor)
	}
	enc, err := age.Encrypt(f, r)
	if err != nil {
		return fmt.Errorf("memorai: age: %w", err)
	}
	tw := tar.NewWriter(enc)
	if err := putTarString(tw, "format", format+"\n"); err != nil {
		return fmt.Errorf("memorai: backup tar: %w", err)
	}
	cfg, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		return fmt.Errorf("memorai: read config.json: %w", err)
	}
	if err := putTarString(tw, "config.json", string(cfg)); err != nil {
		return fmt.Errorf("memorai: backup tar: %w", err)
	}
	if err := putTarFile(tw, "memorai.db", vacuumPath); err != nil {
		return fmt.Errorf("memorai: backup tar: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("memorai: backup tar: %w", err)
	}
	// Close finalises the age encoding (footer and MAC); an error
	// here leaves a file no age can decrypt.
	if err := enc.Close(); err != nil {
		return fmt.Errorf("memorai: age: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("memorai: %s: %w", out, err)
	}
	written = true
	return nil
}

// rename is the filesystem rename the restore's swap and rollback
// use, as a variable the tests can replace to fail a step.
var rename = os.Rename

// afterExLock is a test hook (Codex #1): Restore calls it right
// after it takes the exclusive store lock, before the store's
// existence is checked — a test holds the restore there to prove
// the lock guards the home before any of its files are looked at.
var afterExLock func()

// Restore installs the encrypted backup in into the data home home.
//
// The checks run before the home is touched: the age file decrypts
// with the passphrase (a wrong one, or a file that is not age at
// all, fails here), the tar holds exactly the three expected
// entries, the format line matches, and the staged database carries
// no value matching a secret pattern. Only then is the home created
// when missing, and the exclusive store lock is taken before the
// store's existence is even checked, for every restore — with or
// without force (Codex #1) — and held through the install or the
// rollback. An existing store is replaced only with force —
// checkpointed, moved into home/replaced-<utc timestamp>/ (kept,
// never deleted) and swapped out for the staged one, with the old
// files moved back when the swap fails. The home's config.json wins
// over the backup's: when it exists, it is kept and the differing
// keys are listed. After the install the reconcile runs: the repos
// of the config roots are scanned and saved (a repo found by
// identity gets its new path), and every stored evidence is
// resolved; the report lists what it found.
func Restore(in, home, passphrase string, force bool) (Report, error) {
	var rep Report
	if passphrase == "" {
		return rep, errors.New("memorai: the passphrase must not be empty")
	}
	inFile, err := os.Open(in)
	if err != nil {
		return rep, fmt.Errorf("memorai: %s: %w", in, err)
	}
	defer inFile.Close()
	id, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return rep, fmt.Errorf("memorai: scrypt identity: %w", err)
	}
	dec, err := age.Decrypt(inFile, id)
	if err != nil {
		// The library's error names the recipient and the scrypt
		// parameters; the user's problem is coarser, and the
		// library's words would leak file internals.
		return rep, errors.New("memorai: wrong passphrase or not a memorai backup")
	}
	// The staging directory sits next to the home: the install is a
	// rename on the same filesystem. It is removed on every path,
	// success or failure.
	staging, err := os.MkdirTemp(filepath.Dir(home), ".memorai-restore-*")
	if err != nil {
		return rep, fmt.Errorf("memorai: stage next to %s: %w", home, err)
	}
	defer os.RemoveAll(staging)
	if err := os.Chmod(staging, 0o700); err != nil {
		return rep, fmt.Errorf("memorai: %s: %w", staging, err)
	}
	if err := stage(dec, staging); err != nil {
		return rep, err
	}
	formatBytes, err := os.ReadFile(filepath.Join(staging, "format"))
	if err != nil || strings.TrimRight(string(formatBytes), "\r\n") != format {
		return rep, errors.New("memorai: not a memorai backup")
	}
	// The secret scan runs on the staged copy, before the home is
	// touched (design §8).
	if err := scanStagedDB(staging, &rep); err != nil {
		return rep, err
	}
	// The home: created when it is not there (a fresh machine),
	// tightened to 0700 like init does.
	if err := os.MkdirAll(home, 0o700); err != nil {
		return rep, fmt.Errorf("memorai: %s: %w", home, err)
	}
	if fi, err := os.Stat(home); err != nil {
		return rep, fmt.Errorf("memorai: %s: %w", home, err)
	} else if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(home, 0o700); err != nil {
			return rep, fmt.Errorf("memorai: chmod %s: %w", home, err)
		}
	}
	dbPath := filepath.Join(home, "memorai.db")
	// Codex #1: the exclusive store lock is taken before the
	// store's existence is even checked, for every restore — a
	// fresh restore installs files into the home's folder, and a
	// db.Open racing the install would create or read a file the
	// install replaces. It is held through the swap or the rollback
	// and released before the db.Open below opens the restored store
	// in this process (flocks of two descriptors of one process
	// conflict). A busy lock is a process that has the store open,
	// and the restore is refused with nothing moved (finding 6).
	storeLock, err := db.AcquireStoreLock(home, true)
	if err != nil {
		return rep, err
	}
	if afterExLock != nil {
		afterExLock()
	}
	var replaced string
	var moved []string
	if _, err := os.Stat(dbPath); err == nil {
		if !force {
			storeLock.Close()
			return rep, fmt.Errorf("memorai: %s already has a store; use --force to replace it", home)
		}
		// Checkpoint the store's WAL into its main file first: the
		// moved files must be a complete, openable store.
		if err := checkpointStore(dbPath); err != nil {
			storeLock.Close()
			return rep, err
		}
		replaced = replacedDir(home)
		if err := os.Mkdir(replaced, 0o700); err != nil {
			storeLock.Close()
			return rep, fmt.Errorf("memorai: %s: %w", replaced, err)
		}
		for _, name := range []string{"memorai.db", "memorai.db-wal", "memorai.db-shm"} {
			src := filepath.Join(home, name)
			if _, err := os.Stat(src); err != nil {
				continue
			}
			if err := rename(src, filepath.Join(replaced, name)); err != nil {
				if back := moveBack(replaced, home, moved); back != nil {
					storeLock.Close()
					return rep, rollbackKeptError(replaced, home)
				}
				storeLock.Close()
				os.Remove(replaced)
				return rep, fmt.Errorf("memorai: keep %s: %w", name, err)
			}
			moved = append(moved, name)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		storeLock.Close()
		return rep, fmt.Errorf("memorai: %s: %w", dbPath, err)
	}
	if err := rename(filepath.Join(staging, "memorai.db"), dbPath); err != nil {
		// The install failed: the old files go back where they were,
		// and a rollback that fails is reported, never swallowed.
		if replaced != "" {
			if back := moveBack(replaced, home, moved); back != nil {
				storeLock.Close()
				return rep, rollbackKeptError(replaced, home)
			}
			storeLock.Close()
			os.Remove(replaced)
		}
		return rep, fmt.Errorf("memorai: install %s: %w", dbPath, err)
	}
	// The install is done: release the exclusive store lock before
	// the db.Open below — the open takes the same lock (shared)
	// through a second descriptor, and two descriptors of one
	// process conflict, so the restore's own open would meet its own
	// lock.
	storeLock.Close()
	// config.json: installed only when the home has none; otherwise
	// the home's config is kept and the differing keys are listed.
	cfgPath := filepath.Join(home, "config.json")
	if _, err := os.Stat(cfgPath); err == nil {
		kept, kerr := os.ReadFile(cfgPath)
		backupCfg, berr := os.ReadFile(filepath.Join(staging, "config.json"))
		if kerr == nil && berr == nil {
			if diff, derr := configDiffs(backupCfg, kept); derr == nil {
				rep.ConfigDiffs = diff
			}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := copyIntoPlace(filepath.Join(staging, "config.json"), cfgPath); err != nil {
			return rep, err
		}
	} else {
		return rep, fmt.Errorf("memorai: %s: %w", cfgPath, err)
	}
	// The install is in place: the reconcile — the repos of the
	// config roots get their new paths, every evidence is resolved.
	d, err := db.Open(dbPath)
	if err != nil {
		return rep, fmt.Errorf("memorai: open %s: %w", dbPath, err)
	}
	defer d.Close()
	// The demotion runs on the installed store, before the reconcile
	// (phase 2, task 6, design §8): the restore lands on a new
	// machine, so every current fact whose kind is in machine_kinds
	// and whose status is verified goes back to stated-unverified,
	// keeping last_checked — an old-machine value must never mark a
	// copy stale. A probe re-verifies it on this machine; the report
	// lists the demoted facts (re-check: …) and the probe
	// executables missing here. Reconcile itself never demotes: a
	// fact verified on the new machine stays verified through every
	// later restore --check.
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return rep, err
	}
	// The doctor runs its store scan and data folder checks (parts
	// 1 and 3) right after the install (phase 2, task 7, design §8):
	// an uncertain secret in an older backup — one the staged
	// scan's certain-pattern check did not refuse — is scrubbed with
	// today's rules, and the data folder is checked where the home
	// landed. The canary self-test stays with the doctor command.
	drep, err := doctor.RunScan(d, home, cfg, time.Now())
	if err != nil {
		return rep, fmt.Errorf("memorai: doctor after restore: %w", err)
	}
	rep.Scrubbed = drep.Scrubbed
	rep.DoctorProblems = drep.Problems
	demoted, err := facts.DemoteMachineFacts(d, "restore", cfg.MachineKinds)
	if err != nil {
		return rep, err
	}
	for _, f := range demoted {
		rep.Recheck = append(rep.Recheck, recheckLine(f))
	}
	for _, p := range cfg.Probes {
		// os.Stat follows symlinks: a linked executable is present.
		if fi, err := os.Stat(p.Exec); err != nil || !fi.Mode().IsRegular() {
			rep.ProbeProblems = append(rep.ProbeProblems,
				"probe "+p.Fact+": "+p.Exec+" not found on this machine")
		}
	}
	out, err := Reconcile(d, home)
	if err != nil {
		return rep, err
	}
	out.SecretHits = rep.SecretHits
	out.ConfigDiffs = rep.ConfigDiffs
	out.Recheck = rep.Recheck
	out.ProbeProblems = rep.ProbeProblems
	out.Scrubbed = rep.Scrubbed
	out.DoctorProblems = rep.DoctorProblems
	return out, nil
}

// recheckLine is the report line of a demoted machine fact: its key
// and the day its value was last verified on the previous machine.
func recheckLine(f facts.Fact) string {
	day := "an unknown time"
	if f.LastChecked != "" {
		if t, err := time.Parse(time.RFC3339, f.LastChecked); err == nil {
			day = t.Format("2006-01-02")
		} else {
			day = f.LastChecked
		}
	}
	return "re-check: " + f.Key + " (last verified " + day + " on the previous machine)"
}

// Reconcile re-runs the post-restore reconcile on the current store
// at home: the repos of the config roots are scanned and saved — a
// repo found by identity gets its new path, a repo the scan did not
// find is kept and listed as missing — and every stored evidence is
// resolved; the ones that cannot be are listed. It writes only the
// repos rows that changed (a repo that is new to the store, or whose
// path or remote moved): a scan that finds the store as it is writes
// nothing, so restore --check stays a read except for that (design
// §3, §8).
func Reconcile(d *db.DB, home string) (Report, error) {
	var rep Report
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return rep, err
	}
	scanned, _ := repos.Scan(cfg.Roots, cfg.Skip, cfg.RepoNames)
	// Scan errors are roots this machine does not have (a folder or
	// an agent that is missing): they show up as the repos going
	// missing, not as a failure — a fresh machine has no code yet.
	tracked, err := repos.Load(d)
	if err != nil {
		return rep, err
	}
	found := map[string]repos.Repo{}
	var toSave []repos.Repo
	for _, r := range scanned {
		found[r.ID] = r
		old, ok := tracked[r.ID]
		if !ok || old.Path != r.Path || old.Remote != r.Remote {
			toSave = append(toSave, r)
		}
	}
	if len(toSave) > 0 {
		if err := repos.Save(d, "restore", toSave); err != nil {
			return rep, err
		}
	}
	for id, r := range tracked {
		if nr, ok := found[id]; ok {
			rep.ReposFound = append(rep.ReposFound, fmt.Sprintf("%s (%s)", nr.Path, id))
		} else {
			name := r.Name
			if name == "" {
				name = id
			}
			rep.ReposMissing = append(rep.ReposMissing, fmt.Sprintf("%s (id %s, last path %s)", name, id, r.Path))
		}
	}
	sort.Strings(rep.ReposFound)
	sort.Strings(rep.ReposMissing)
	res, err := resolve.NewResolver(d, home)
	if err != nil {
		return rep, err
	}
	rows, err := d.SQL().Query(
		`SELECT record_tbl, record_row, kind, COALESCE(repo_id, ''), ` +
			`COALESCE(rel_path, ''), COALESCE(session_fp, ''), COALESCE(adapter, '') FROM evidence ORDER BY id`)
	if err != nil {
		return rep, fmt.Errorf("memorai: resolve evidence: %w", err)
	}
	for rows.Next() {
		var tbl, kind, repoID, rel, fp, adapter string
		var row int64
		if err := rows.Scan(&tbl, &row, &kind, &repoID, &rel, &fp, &adapter); err != nil {
			rows.Close()
			return rep, fmt.Errorf("memorai: resolve evidence: %w", err)
		}
		if res.Resolve(facts.Evidence{Kind: kind, RepoID: repoID, RelPath: rel, SessionFP: fp, Adapter: adapter}) != resolve.Unresolved {
			continue
		}
		owner, err := ownerName(d, tbl, row)
		if err != nil {
			rows.Close()
			return rep, err
		}
		loc := rel
		if loc == "" && fp != "" {
			loc = adapter + ":" + fp
		}
		if loc != "" {
			owner += " " + loc
		}
		rep.Unresolved = append(rep.Unresolved, owner)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rep, fmt.Errorf("memorai: resolve evidence: %w", err)
	}
	rows.Close()
	sort.Strings(rep.Unresolved)
	return rep, nil
}

// stage extracts the decrypted tar into staging: exactly the three
// entries format, config.json and memorai.db, each a regular file
// with a plain base name, each exactly once, each within its cap.
// The tar is untrusted input — a backup is a long-lived file a
// stranger could tamper with — and anything else is not a memorai
// backup.
func stage(dec io.Reader, staging string) error {
	caps := map[string]int64{
		"format":      maxSmallBytes,
		"config.json": maxSmallBytes,
		"memorai.db":  maxDBBytes,
	}
	seen := map[string]bool{}
	tr := tar.NewReader(dec)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("memorai: not a memorai backup")
		}
		// A plain base name: no path separator, no "." or "..".
		// (The Go tar reader already applied any PAX path override
		// to hdr.Name, so this check covers both.)
		name := hdr.Name
		if name == "" || name == "." || name == ".." ||
			strings.ContainsAny(name, "/\\") {
			return errors.New("memorai: not a memorai backup")
		}
		max, ok := caps[name]
		if !ok || seen[name] || hdr.Typeflag != tar.TypeReg {
			return errors.New("memorai: not a memorai backup")
		}
		if hdr.Size < 0 || hdr.Size > max {
			return errors.New("memorai: not a memorai backup")
		}
		// The entry streams to the staged file: a database entry
		// may be up to 4 GiB and must not be buffered. The staged
		// file is created 0600, freshly, and a copied size that
		// does not match the declared one (a truncated or padded
		// entry) is not a memorai backup; the partial file is
		// removed.
		dst := filepath.Join(staging, name)
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("memorai: stage %s: %w", name, err)
		}
		n, err := io.Copy(f, io.LimitReader(tr, max+1))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil || n != hdr.Size {
			os.Remove(dst)
			return errors.New("memorai: not a memorai backup")
		}
		seen[name] = true
	}
	if len(seen) != len(caps) {
		return errors.New("memorai: not a memorai backup")
	}
	return nil
}

// scanStagedDB opens the staged database and runs secrets.Contains
// over every stored value: every table the schema has (from
// sqlite_master, excluding SQLite's own and the FTS index and its
// shadow tables) and every column of every table, plus the staged
// config.json bytes. A hit is a refusal: a backup is a long-lived
// copy of a store that can be edited by hand, and a secret in it
// must not be restored (design §8). The count of matching values is
// kept in rep; the error names the count, never a value.
func scanStagedDB(staging string, rep *Report) error {
	d, err := db.Open(filepath.Join(staging, "memorai.db"))
	if err != nil {
		return errors.New("memorai: not a memorai backup (the database will not open)")
	}
	defer d.Close()
	q := d.SQL()
	tables, err := tableNames(q)
	if err != nil {
		return err
	}
	for _, table := range tables {
		cols, err := tableColumns(q, table)
		if err != nil {
			return err
		}
		for _, col := range cols {
			if err := scanColumn(q, table, col, rep); err != nil {
				return err
			}
		}
	}
	// The staged config is store data too: a hand edit can carry a
	// secret into a root, and a restore would install it.
	cfg, err := os.ReadFile(filepath.Join(staging, "config.json"))
	if err != nil {
		return fmt.Errorf("memorai: not a memorai backup (read config.json: %v)", err)
	}
	if secrets.Contains(string(cfg)) {
		rep.SecretHits++
	}
	// The scan opened the staged database in WAL mode; drop the
	// sidecars so the rename installs the main file alone.
	for _, name := range []string{"memorai.db-wal", "memorai.db-shm"} {
		os.Remove(filepath.Join(staging, name))
	}
	if rep.SecretHits > 0 {
		return fmt.Errorf("memorai: the backup contains %d values matching secret patterns; not restored", rep.SecretHits)
	}
	return nil
}

// tableNames lists the user tables: everything sqlite_master holds
// as a table that is not SQLite's own (sqlite_%) and not the FTS
// index or its shadow tables (records_fts%).
func tableNames(q *sql.DB) ([]string, error) {
	rows, err := q.Query(
		`SELECT name FROM sqlite_master WHERE type='table' ` +
			`AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'records_fts%' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("memorai: not a memorai backup (list tables: %v)", err)
	}
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("memorai: not a memorai backup (list tables: %v)", err)
		}
		out = append(out, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("memorai: not a memorai backup (list tables: %v)", err)
	}
	return out, nil
}

// tableColumns lists a table's column names via PRAGMA table_info.
func tableColumns(q *sql.DB, table string) ([]string, error) {
	rows, err := q.Query(`PRAGMA table_info(` + quoteIdent(table) + `)`)
	if err != nil {
		return nil, fmt.Errorf("memorai: not a memorai backup (columns of %s: %v)", table, err)
	}
	var out []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return nil, fmt.Errorf("memorai: not a memorai backup (columns of %s: %v)", table, err)
		}
		out = append(out, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("memorai: not a memorai backup (columns of %s: %v)", table, err)
	}
	return out, nil
}

// scanColumn checks every stored value of one column with
// secrets.Contains; NULLs are skipped.
func scanColumn(q *sql.DB, table, col string, rep *Report) error {
	rows, err := q.Query(`SELECT ` + quoteIdent(col) + ` FROM ` + quoteIdent(table))
	if err != nil {
		return fmt.Errorf("memorai: not a memorai backup (scan %s.%s: %v)", table, col, err)
	}
	defer rows.Close()
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return fmt.Errorf("memorai: not a memorai backup (scan %s.%s: %v)", table, col, err)
		}
		if v != nil && secrets.Contains(asText(v)) {
			rep.SecretHits++
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("memorai: not a memorai backup (scan %s.%s: %v)", table, col, err)
	}
	return nil
}

// asText renders a stored value as text for the secret scan:
// strings and blobs directly, anything else with its %v form.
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

// openStore opens the home's database for the VACUUM INTO: a plain
// connection (no query_only, which would refuse the pragma). The
// VACUUM writes only the new file in the home; the store itself is
// not modified.
func openStore(home string) (*sql.DB, error) {
	path := filepath.Join(home, "memorai.db")
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("memorai: %s: %w", path, err)
	}
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = "_pragma=busy_timeout(5000)"
	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("memorai: open %s: %w", path, err)
	}
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("memorai: open %s: %w", path, err)
	}
	return sqlDB, nil
}

// checkpointStore forces the store's un-checkpointed WAL frames into
// its main file and truncates the WAL, so the moved files are a
// complete, openable store. The pragma needs a write connection, and
// the db package exposes only its read handle (a pragma inside
// Write's transaction would be a no-op): this is the one place
// memorAI opens the store file outside db.DB — for the force
// restore, which is about to move the file.
func checkpointStore(dbPath string) error {
	u := url.URL{Scheme: "file", Path: dbPath}
	u.RawQuery = "_pragma=busy_timeout(5000)"
	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return fmt.Errorf("memorai: checkpoint %s: %w", dbPath, err)
	}
	defer sqlDB.Close()
	var busy, logFrames, checkpointed int
	if err := sqlDB.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("memorai: checkpoint %s: %w", dbPath, err)
	}
	if busy != 0 {
		return fmt.Errorf("memorai: checkpoint of %s was not exclusive: close every agent session that has the store open, then retry", dbPath)
	}
	return nil
}

// replacedDir names the home/replaced-<utc timestamp>/ directory the
// force restore moves the old store into. The old store is kept,
// never deleted, and a directory is never overwritten: a colliding
// timestamp gets a numeric suffix.
func replacedDir(home string) string {
	base := "replaced-" + time.Now().UTC().Format("20060102T150405Z")
	dir := filepath.Join(home, base)
	for n := 2; ; n++ {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return dir
		}
		dir = filepath.Join(home, fmt.Sprintf("%s-%d", base, n))
	}
}

// moveBack undoes a partial move into replaced: every name moved is
// moved back to the home. An error here means the old store could
// not be put back: it is kept in replaced, and the caller must
// report it, never swallow it.
func moveBack(replaced, home string, moved []string) error {
	for _, name := range moved {
		if err := rename(filepath.Join(replaced, name), filepath.Join(home, name)); err != nil {
			return fmt.Errorf("memorai: move back %s: %w", name, err)
		}
	}
	return nil
}

// rollbackKeptError names both directories of a failed rollback: the
// old store is kept in replaced, and the home must be repaired by
// hand. The replaced directory is never deleted on this path.
func rollbackKeptError(replaced, home string) error {
	return fmt.Errorf("memorai: restore failed and the old store could not be put back; it is kept in %s: move its files back into %s by hand", replaced, home)
}

// configDiffs lists the keys that differ between the two config
// files: a key present in only one, or with a different value. The
// values are compared as raw JSON, so the report names the key
// without copying either machine's paths into the other.
func configDiffs(backupCfg, homeCfg []byte) ([]string, error) {
	b := map[string]json.RawMessage{}
	if err := json.Unmarshal(backupCfg, &b); err != nil {
		return nil, fmt.Errorf("memorai: parse the backup config: %w", err)
	}
	h := map[string]json.RawMessage{}
	if err := json.Unmarshal(homeCfg, &h); err != nil {
		return nil, fmt.Errorf("memorai: parse the home config: %w", err)
	}
	seen := map[string]bool{}
	keys := make([]string, 0, len(b)+len(h))
	for k := range b {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range h {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var diffs []string
	for _, k := range keys {
		bv, bok := b[k]
		hv, hok := h[k]
		if !bok || !hok || !bytes.Equal(bv, hv) {
			diffs = append(diffs, k)
		}
	}
	return diffs, nil
}

// copyIntoPlace installs the staged config.json into the home with
// mode 0600.
func copyIntoPlace(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("memorai: %s: %w", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return fmt.Errorf("memorai: install %s: %w", dst, err)
	}
	return nil
}

// putTarString writes one small text entry into the backup tar.
func putTarString(tw *tar.Writer, name, body string) error {
	return putTarBytes(tw, name, []byte(body))
}

// putTarFile writes one file as a tar entry, streaming it.
func putTarFile(tw *tar.Writer, name, path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := putTarHeader(tw, name, fi.Size()); err != nil {
		return err
	}
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	_, err = io.Copy(tw, src)
	return err
}

// putTarBytes writes one in-memory entry into the backup tar.
func putTarBytes(tw *tar.Writer, name string, data []byte) error {
	if err := putTarHeader(tw, name, int64(len(data))); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// putTarHeader writes the common entry header: a regular file, mode
// 0600, PAX format.
func putTarHeader(tw *tar.Writer, name string, size int64) error {
	return tw.WriteHeader(&tar.Header{
		Name: name, Mode: 0o600, Size: size,
		ModTime: time.Now().UTC(), Format: tar.FormatPAX,
	})
}

// ownerName names the record, fact or edge an evidence row belongs
// to: "<kind> <key>" for a record, "fact <key>" for a fact,
// "edge <seven-part key>" for an edge.
func ownerName(d *db.DB, tbl string, row int64) (string, error) {
	if tbl == "facts" {
		var key string
		err := d.SQL().QueryRow(`SELECT key FROM facts WHERE row=?`, row).Scan(&key)
		if err == sql.ErrNoRows {
			return "", errors.New("memorai: evidence points at a missing fact row")
		}
		if err != nil {
			return "", fmt.Errorf("memorai: resolve evidence: %w", err)
		}
		return "fact " + key, nil
	}
	if tbl == "edges" {
		var upRepo, upPath, upSetting, downRepo, downPath, downSetting, relation string
		err := d.SQL().QueryRow(
			`SELECT up_repo, up_path, up_setting, down_repo, down_path, down_setting, relation FROM edges WHERE row=?`, row).
			Scan(&upRepo, &upPath, &upSetting, &downRepo, &downPath, &downSetting, &relation)
		if err == sql.ErrNoRows {
			return "", errors.New("memorai: evidence points at a missing edge row")
		}
		if err != nil {
			return "", fmt.Errorf("memorai: resolve evidence: %w", err)
		}
		return "edge " + strings.Join([]string{upRepo, upPath, upSetting, downRepo, downPath, downSetting, relation}, "|"), nil
	}
	var kind, key string
	err := d.SQL().QueryRow(`SELECT kind, key FROM records WHERE row=?`, row).Scan(&kind, &key)
	if err == sql.ErrNoRows {
		return "", errors.New("memorai: evidence points at a missing record row")
	}
	if err != nil {
		return "", fmt.Errorf("memorai: resolve evidence: %w", err)
	}
	return kind + " " + key, nil
}
