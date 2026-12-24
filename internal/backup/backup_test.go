// Package backup_test drives the encrypted backup and restore end to
// end: temp data homes, synthetic data only, the passphrase never
// printed. Review focus 5: a wrong passphrase, or a restore over an
// existing store, changes nothing on disk.
package backup_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	_ "modernc.org/sqlite"

	"github.com/StefVanG/memorai/internal/backup"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/store"
)

const (
	testPass = "correct-horse-battery-staple"
	marker   = "zyzzyva-round-trip-marker"
)

// The backup format line and the caps the tests build oversized
// fixtures against (they must equal the implementation's).
const (
	formatLine = "memorai-backup 1\n"
	dbCap      = 4 << 30
	smallCap   = 16 << 20
)

var dummyDB = []byte("dummy database bytes")

// TestMain re-executes the test binary as the child process of
// TestForceRestoreWALFromExitedWriter: when the env var is set, the
// binary plays the writer that dies without checkpointing its WAL.
func TestMain(m *testing.M) {
	if home := os.Getenv(walWriterHomeEnv); home != "" {
		os.Exit(walWriterChild(home))
	}
	// The package encrypts and decrypts with a low scrypt work
	// factor: age's default costs seconds per archive and pushed this
	// package's -race run past several minutes on CI. The shipped
	// default (age's 18) is guarded by
	// TestBackupUsesAgeDefaultScryptFactor.
	backup.SetScryptWorkFactor(backup.TestScryptWorkFactor)
	os.Exit(m.Run())
}

// walWriterHomeEnv marks the re-executed test binary as the child
// writer of TestForceRestoreWALFromExitedWriter: the value is the
// home of the store the child writes.
const walWriterHomeEnv = "MEMORAI_BACKUP_WAL_WRITER_HOME"

// walWriterChild is the child process: it opens the store with
// wal_autocheckpoint off, writes one row, and exits without closing
// the connection — the row stays in the WAL, as a writer that died
// mid-session would leave it. Returns the exit code.
func walWriterChild(home string) int {
	u := url.URL{Scheme: "file", Path: filepath.Join(home, "memorai.db")}
	u.RawQuery = "_pragma=busy_timeout(5000)&_pragma=wal_autocheckpoint(0)"
	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		fmt.Fprintln(os.Stderr, "wal writer: open:", err)
		return 1
	}
	if _, err := sqlDB.Exec(
		`INSERT INTO records(kind, key, scope, text, question, reason, outcome, conditions, ` +
			`why_changed, source_class, status, decided_by, valid_from) ` +
			`VALUES ('note', 'wal.writer', 'global', 'wal writer row', '', '', '', '', '', 'S1', 'stated-unverified', 'user', '2026-11-16T00:00:00Z')`,
	); err != nil {
		fmt.Fprintln(os.Stderr, "wal writer: insert:", err)
		return 1
	}
	// No Close: the connection dies with the process and the row
	// stays in the WAL.
	return 0
}

// tarEntry is one entry the ageTar fixture writes.
type tarEntry struct {
	name     string
	size     int64
	body     []byte
	typeflag byte
	linkname string
}

// ageTar encrypts a tar of entries to path with an age passphrase:
// the test's way of building backups the implementation must judge.
func ageTar(t *testing.T, path, pass string, entries []tarEntry) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	r, err := age.NewScryptRecipient(pass)
	if err != nil {
		t.Fatalf("scrypt recipient: %v", err)
	}
	// The fixture pays the same cost as backup.Write: the low test
	// work factor, not age's default.
	r.SetWorkFactor(backup.TestScryptWorkFactor)
	enc, err := age.Encrypt(f, r)
	if err != nil {
		t.Fatalf("age encrypt: %v", err)
	}
	tw := tar.NewWriter(enc)
	for _, e := range entries {
		hdr := &tar.Header{
			Name: e.name, Size: e.size, Mode: 0o600,
			Typeflag: tar.TypeReg, Format: tar.FormatPAX,
		}
		if e.typeflag != 0 {
			hdr.Typeflag = e.typeflag
		}
		hdr.Linkname = e.linkname
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %s: %v", e.name, err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatalf("write %s: %v", e.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("close age: %v", err)
	}
}

// newHome initialises a fresh data home under tmp and returns its
// path.
func newHome(t *testing.T, tmp string) string {
	t.Helper()
	home := filepath.Join(tmp, "home")
	if err := store.Init(home); err != nil {
		t.Fatalf("init %s: %v", home, err)
	}
	return home
}

// populate stores the round-trip data: a note, a second note with the
// marker, a decision superseded once (a chain), and a fact.
func populate(t *testing.T, home string, now time.Time) {
	t.Helper()
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// The handle is closed here, not at test end: a test that force-
	// restores this home must find no open handle (finding 6).
	defer d.Close()
	mk := func(kind, key, text string) records.Record {
		return records.Record{
			Kind: kind, Key: key, Scope: "global", Text: text,
			SourceClass: "S1",
			Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user"}},
		}
	}
	if _, _, err := records.Add(d, "test", mk("note", "deploy.tz", "Europe/Amsterdam"), now); err != nil {
		t.Fatalf("add note: %v", err)
	}
	if _, _, err := records.Add(d, "test", mk("note", "marker", marker), now); err != nil {
		t.Fatalf("add marker: %v", err)
	}
	dec := mk("decision", "db.driver", "modernc")
	dec.Question = "which sqlite driver"
	if _, _, err := records.Add(d, "test", dec, now); err != nil {
		t.Fatalf("add decision: %v", err)
	}
	dec2 := dec
	dec2.Text = "libsql"
	dec2.WhyChanged = "vendor maintained"
	if _, _, err := records.Add(d, "test", dec2, now); err != nil {
		t.Fatalf("supersede decision: %v", err)
	}
	if _, err := facts.Set(d, "test", facts.Fact{
		Key: "build.tool", Kind: "tool", Value: "go", SourceClass: "S1",
		Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user"}},
	}, now); err != nil {
		t.Fatalf("set fact: %v", err)
	}
}

// snapshot is the home's on-disk state: every regular file, by
// relative path, with its sha-256, for the focus-5 assertions
// (identical before and after). A home that does not exist is the
// empty snapshot.
func snapshot(t *testing.T, home string) map[string]string {
	t.Helper()
	if _, err := os.Stat(home); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}
		}
		t.Fatalf("stat %s: %v", home, err)
	}
	sums := map[string]string{}
	err := filepath.WalkDir(home, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !de.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(home, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		sums[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", home, err)
	}
	return sums
}

// same asserts two snapshots are identical and says what differed.
func same(t *testing.T, label string, before, after map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s: the home changed: before %v, after %v", label, before, after)
	}
}

// rawExec runs a statement against the store file directly — the
// hand edit: no memorai code in the path, no audit event.
func rawExec(t *testing.T, home, query string, args ...any) {
	t.Helper()
	path := filepath.Join(home, "memorai.db")
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = "_pragma=busy_timeout(5000)"
	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(query, args...); err != nil {
		t.Fatalf("raw exec: %v", err)
	}
}

// rawQuery runs one scalar query against the store file directly,
// immutable: the main database file alone, no -wal sidecar.
func rawQuery(t *testing.T, home, query string) any {
	t.Helper()
	path := filepath.Join(home, "memorai.db")
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = "immutable=1"
	sqlDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer sqlDB.Close()
	rows, err := sqlDB.Query(query)
	if err != nil {
		t.Fatalf("raw query: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("raw query: no row: %v", rows.Err())
	}
	var v any
	if err := rows.Scan(&v); err != nil {
		t.Fatalf("raw query scan: %v", err)
	}
	return v
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	homeA := newHome(t, filepath.Join(tmp, "a"))
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	populate(t, homeA, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeA, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	fi, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat out: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup file mode = %v, want 0600", fi.Mode().Perm())
	}
	// The backup refuses to overwrite an existing file.
	if err := backup.Write(homeA, out, testPass); err == nil {
		t.Fatal("second backup.Write: want a refusal, got nil")
	} else if !strings.Contains(err.Error(), "exists") {
		t.Fatalf("second backup.Write error = %v, want a mention of the existing file", err)
	}
	// An empty passphrase is refused.
	if err := backup.Write(homeA, filepath.Join(tmp, "empty.age"), ""); err == nil {
		t.Fatal("backup.Write with empty passphrase: want a refusal")
	}
	// Restore into a home that does not exist yet: the store and the
	// config are both installed.
	homeB := filepath.Join(tmp, "b")
	rep, err := backup.Restore(out, homeB, testPass, false)
	if err != nil {
		t.Fatalf("backup.Restore: %v", err)
	}
	if rep.SecretHits != 0 {
		t.Fatalf("SecretHits = %d, want 0", rep.SecretHits)
	}
	for _, name := range []string{"memorai.db", "config.json"} {
		if _, err := os.Stat(filepath.Join(homeB, name)); err != nil {
			t.Fatalf("home B missing %s: %v", name, err)
		}
	}
	dbB, err := db.Open(filepath.Join(homeB, "memorai.db"))
	if err != nil {
		t.Fatalf("open home B: %v", err)
	}
	defer dbB.Close()
	dec, err := records.Get(dbB, "decision", "db.driver", "global")
	if err != nil {
		t.Fatalf("decision in B: %v", err)
	}
	if dec.Text != "libsql" {
		t.Fatalf("decision text = %q, want libsql", dec.Text)
	}
	hist, err := records.History(dbB, "decision", "db.driver", "global")
	if err != nil || len(hist) != 2 {
		t.Fatalf("decision history in B = %d rows (%v), want 2", len(hist), err)
	}
	f, err := facts.Get(dbB, "build.tool")
	if err != nil || f.Value != "go" {
		t.Fatalf("fact in B = %+v (%v), want build.tool = go", f, err)
	}
	// The config is the backup's, byte for byte (no config in B).
	a, err := os.ReadFile(filepath.Join(homeA, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(homeB, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("home B config differs from the backup's config")
	}
}

func TestWrongPassphraseTouchesNothing(t *testing.T) {
	tmp := t.TempDir()
	home := newHome(t, filepath.Join(tmp, "a"))
	populate(t, home, time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(home, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	before := snapshot(t, home)
	if _, err := backup.Restore(out, home, "wrong-passphrase", false); err == nil {
		t.Fatal("restore with a wrong passphrase: want an error, got nil")
	} else if !strings.Contains(err.Error(), "wrong passphrase") {
		t.Fatalf("wrong passphrase error = %v, want the user-facing text", err)
	}
	// A file that is not an age backup fails the same way.
	garbage := filepath.Join(tmp, "garbage.age")
	if err := os.WriteFile(garbage, []byte("definitely not age"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.Restore(garbage, home, testPass, false); err == nil {
		t.Fatal("restore of a garbage file: want an error, got nil")
	} else if !strings.Contains(err.Error(), "wrong passphrase or not a memorai backup") {
		t.Fatalf("garbage file error = %v", err)
	}
	same(t, "wrong passphrase", before, snapshot(t, home))
}

func TestRestoreRefusesExistingStore(t *testing.T) {
	tmp := t.TempDir()
	homeA := newHome(t, filepath.Join(tmp, "a"))
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	populate(t, homeA, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeA, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	homeB := newHome(t, filepath.Join(tmp, "b"))
	bNote := records.Record{
		Kind: "note", Key: "only-in-b", Scope: "global", Text: "home B data",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user"}},
	}
	dbB, err := db.Open(filepath.Join(homeB, "memorai.db"))
	if err != nil {
		t.Fatalf("open B: %v", err)
	}
	if _, _, err := records.Add(dbB, "test", bNote, now); err != nil {
		t.Fatalf("add B note: %v", err)
	}
	// The handle is closed before the restore: the refusal this
	// test checks is the existing-store check, and Codex #1 takes
	// the store lock before the existence check — an open handle
	// would meet the lock refusal first.
	if err := dbB.Close(); err != nil {
		t.Fatalf("close B: %v", err)
	}
	before := snapshot(t, homeB)
	_, err = backup.Restore(out, homeB, testPass, false)
	if err == nil {
		t.Fatal("restore over an existing store: want a refusal, got nil")
	}
	if !strings.Contains(err.Error(), "already has a store") || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("refusal error = %v, want the existing-store text with --force", err)
	}
	same(t, "existing store refusal", before, snapshot(t, homeB))
	// Home B still holds its own data and no replaced- directory.
	dbB2, err := db.Open(filepath.Join(homeB, "memorai.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dbB2.Close()
	if r, err := records.Get(dbB2, "note", "only-in-b", "global"); err != nil || r.Text != "home B data" {
		t.Fatalf("home B data changed: %+v (%v)", r, err)
	}
	entries, err := os.ReadDir(homeB)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "replaced-") {
			t.Fatalf("a replaced- directory appeared in home B: %s", e.Name())
		}
	}
}

func TestBackupFileHasNoPlaintext(t *testing.T) {
	tmp := t.TempDir()
	home := newHome(t, filepath.Join(tmp, "a"))
	populate(t, home, time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(home, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(marker)) {
		t.Fatal("the backup file contains the stored marker in plaintext")
	}
}

// TestBackupUsesAgeDefaultScryptFactor: with the test work factor
// reset to 0, a backup must carry age's default scrypt work factor
// (18) in its age header — the low-factor test speed-up must never
// leak into the factor the shipped binary writes. The age header is
// text: the scrypt stanza is the line starting "-> scrypt " and its
// last field is the log2 work factor.
func TestBackupUsesAgeDefaultScryptFactor(t *testing.T) {
	backup.SetScryptWorkFactor(0)
	defer backup.SetScryptWorkFactor(backup.TestScryptWorkFactor)
	tmp := t.TempDir()
	home := newHome(t, tmp)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(home, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	factor := ""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "-> scrypt ") {
			fields := strings.Fields(line)
			factor = fields[len(fields)-1]
			break
		}
	}
	if factor == "" {
		t.Fatal("no scrypt stanza in the backup's age header")
	}
	if factor != "18" {
		t.Fatalf("scrypt work factor = %s, want 18 (age's default)", factor)
	}
}

func TestRestoreRefusesSecretInBackup(t *testing.T) {
	tmp := t.TempDir()
	home := newHome(t, filepath.Join(tmp, "a"))
	populate(t, home, time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	// A hand edit past the write checks: a record row whose text
	// matches a secret pattern. The backup carries it; the restore
	// must not.
	secret := "AKIA" + strings.Repeat("A", 16)
	rawExec(t, home,
		`INSERT INTO records(kind, key, scope, text, question, reason, outcome, conditions, `+
			`why_changed, source_class, status, decided_by, valid_from) `+
			`VALUES ('note', 'hand.secret', 'global', ?, '', '', '', '', '', 'S1', 'stated-unverified', 'user', ?)`,
		secret, "2026-11-16T00:00:00Z")
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(home, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	homeB := filepath.Join(tmp, "b")
	if err := os.MkdirAll(homeB, 0o700); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, homeB)
	rep, err := backup.Restore(out, homeB, testPass, false)
	if err == nil {
		t.Fatal("restore of a secret-bearing backup: want a refusal, got nil")
	}
	if !strings.Contains(err.Error(), "values matching secret patterns") {
		t.Fatalf("refusal error = %v, want the secret-scan text", err)
	}
	if rep.SecretHits != 1 {
		t.Fatalf("SecretHits = %d, want 1", rep.SecretHits)
	}
	same(t, "secret refusal", before, snapshot(t, homeB))
}

// TestRestoreRefusesSecretInReposTable: the staged secret scan covers
// every table and column, not a fixed list — a hand-edited repos row
// whose path matches a secret pattern is refused, and the home is
// untouched.
func TestRestoreRefusesSecretInReposTable(t *testing.T) {
	tmp := t.TempDir()
	home := newHome(t, filepath.Join(tmp, "a"))
	populate(t, home, time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	// A hand edit past the write checks: a repos row whose path
	// carries URL credentials.
	secret := "https://" + "user" + ":" + "pass" + "@host.example/"
	rawExec(t, home,
		`INSERT INTO repos(id, name, path) VALUES (?, ?, ?)`,
		strings.Repeat("b", 40), "ghost", secret+"code")
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(home, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	homeB := filepath.Join(tmp, "b")
	if err := os.MkdirAll(homeB, 0o700); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, homeB)
	_, err := backup.Restore(out, homeB, testPass, false)
	if err == nil {
		t.Fatal("restore of a secret-bearing backup: want a refusal, got nil")
	}
	if !strings.Contains(err.Error(), "values matching secret patterns") {
		t.Fatalf("refusal error = %v, want the secret-scan text", err)
	}
	same(t, "repos secret refusal", before, snapshot(t, homeB))
}

// TestRestoreRefusesSecretInConfig: the staged config.json is part of
// the scan too — a config whose roots carry a secret pattern is
// refused, and the home is untouched.
func TestRestoreRefusesSecretInConfig(t *testing.T) {
	tmp := t.TempDir()
	home := newHome(t, filepath.Join(tmp, "a"))
	populate(t, home, time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	// A hand edit of the config: a root with URL credentials.
	secret := "https://" + "user" + ":" + "pass" + "@host.example/"
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{secret + "code"}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(home, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(home, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	homeB := filepath.Join(tmp, "b")
	if err := os.MkdirAll(homeB, 0o700); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, homeB)
	_, err = backup.Restore(out, homeB, testPass, false)
	if err == nil {
		t.Fatal("restore of a secret-bearing backup: want a refusal, got nil")
	}
	if !strings.Contains(err.Error(), "values matching secret patterns") {
		t.Fatalf("refusal error = %v, want the secret-scan text", err)
	}
	same(t, "config secret refusal", before, snapshot(t, homeB))
}

// TestRestoreRefusesDeclaredSizeLargerThanData: an entry whose
// header declares more bytes than its data carries is not a memorai
// backup. The fixture is hand-built: a tar.Writer would pad a short
// body to the declared size and hide the mismatch. The refusal is a
// regression guard for the size check; the memory side of the fix
// (streaming the entry to disk instead of buffering it) is only
// reachable at the 4 GiB cap.
func TestRestoreRefusesDeclaredSizeLargerThanData(t *testing.T) {
	tmp := t.TempDir()
	home := newHome(t, filepath.Join(tmp, "a"))
	populate(t, home, time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	configBytes, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, home)
	var data []byte
	data = append(data, rawTarEntry("format", int64(len(formatLine)), tar.TypeReg, []byte(formatLine))...)
	data = append(data, rawTarEntry("config.json", int64(len(configBytes)), tar.TypeReg, configBytes)...)
	// The database declares 4096 bytes; its data is 11.
	data = append(data, rawTarEntry("memorai.db", 4096, tar.TypeReg, []byte("not sqlite!"))...)
	data = append(data, make([]byte, 1024)...) // the end-of-archive marker
	out := filepath.Join(tmp, "truncated.age")
	ageBytes(t, out, testPass, data)
	if _, err := backup.Restore(out, home, testPass, false); err == nil {
		t.Fatal("restore of a truncated entry: want a refusal, got nil")
	} else if !strings.Contains(err.Error(), "not a memorai backup") {
		t.Fatalf("restore of a truncated entry: error = %v, want not a memorai backup", err)
	}
	same(t, "truncated entry", before, snapshot(t, home))
}

func TestForceRestoreOverWALStore(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	// The backup's source store.
	homeC := newHome(t, filepath.Join(tmp, "c"))
	populate(t, homeC, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeC, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	// The store being replaced: populated, and left with an
	// un-checkpointed WAL. Finding 6: an open handle is now the
	// refused case, so the handle is checkpointed and closed before
	// the restore; the checks below still prove the WAL's rows
	// reached the moved store.
	homeA := newHome(t, filepath.Join(tmp, "a"))
	dbPath := filepath.Join(homeA, "memorai.db")
	populate(t, homeA, now)
	old, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open A: %v", err)
	}
	oldNote := records.Record{
		Kind: "note", Key: "old.store", Scope: "global", Text: "old store data",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user"}},
	}
	if _, _, err := records.Add(old, "test", oldNote, now); err != nil {
		t.Fatalf("add old note: %v", err)
	}
	if _, err := os.Stat(dbPath + "-wal"); err != nil {
		t.Fatalf("the test needs an un-checkpointed WAL: %v", err)
	}
	// Checkpoint the WAL into the main file (a raw connection, as
	// restore's own checkpointStore uses) and close the handle, so
	// no process holds the store when the restore swaps it.
	rawExec(t, homeA, `PRAGMA wal_checkpoint(TRUNCATE)`)
	if err := old.Close(); err != nil {
		t.Fatalf("close A: %v", err)
	}
	_, err = backup.Restore(out, homeA, testPass, true)
	if err != nil {
		t.Fatalf("force restore: %v", err)
	}
	// The new store is installed.
	inst, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open installed store: %v", err)
	}
	defer inst.Close()
	if r, err := records.Get(inst, "note", "marker", "global"); err != nil || r.Text != marker {
		t.Fatalf("installed store is not the backup's: %+v (%v)", r, err)
	}
	if _, err := records.Get(inst, "note", "old.store", "global"); err == nil {
		t.Fatal("the installed store still holds the old store's data")
	}
	// The old store is kept, complete, in replaced-<utc timestamp>/.
	entries, err := os.ReadDir(homeA)
	if err != nil {
		t.Fatal(err)
	}
	var replaced string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "replaced-") {
			if replaced != "" {
				t.Fatalf("several replaced- directories: %s and %s", replaced, e.Name())
			}
			replaced = e.Name()
		}
	}
	if replaced == "" {
		t.Fatal("no replaced-<timestamp> directory in home A")
	}
	// Opening it shows all of the old store's rows: the un-
	// checkpointed WAL frames are in the moved main file. immutable
	// reads the main file alone — no -wal sidecar may be needed.
	got := rawQuery(t, filepath.Join(homeA, replaced), `SELECT count(*) FROM records`)
	if n, ok := got.(int64); !ok || n != 5 {
		t.Fatalf("replaced store records = %v, want 5 rows", got)
	}
	if fi, err := os.Stat(filepath.Join(homeA, replaced, "memorai.db-wal")); err == nil {
		if fi.Size() != 0 {
			t.Fatalf("the moved WAL is not truncated: %d bytes", fi.Size())
		}
	}
}

// TestForceRestoreRefusedWhileOpen: a force restore while another
// process holds the store open (an agent's MCP server, a running
// memorai command) is refused before anything is moved (finding 6):
// the store is unchanged, no replaced- directory appears, and the
// open handle still reads its data.
func TestForceRestoreRefusedWhileOpen(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	// The backup's source store.
	homeC := newHome(t, filepath.Join(tmp, "c"))
	populate(t, homeC, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeC, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	// The store being replaced: populated, with a handle left open,
	// as an agent's MCP server would leave it.
	homeA := newHome(t, filepath.Join(tmp, "a"))
	dbPath := filepath.Join(homeA, "memorai.db")
	populate(t, homeA, now)
	old, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open A: %v", err)
	}
	defer old.Close()
	oldNote := records.Record{
		Kind: "note", Key: "old.store", Scope: "global", Text: "old store data",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user"}},
	}
	if _, _, err := records.Add(old, "test", oldNote, now); err != nil {
		t.Fatalf("add old note: %v", err)
	}

	before := snapshot(t, homeA)
	_, err = backup.Restore(out, homeA, testPass, true)
	if err == nil {
		t.Fatal("force restore with an open handle: want a refusal, got nil")
	}
	if !strings.Contains(err.Error(), "the store is open in another process") {
		t.Fatalf("refusal error = %v, want the open-process text", err)
	}
	same(t, "open store refusal", before, snapshot(t, homeA))
	// The open handle still reads the old store's data.
	if r, err := records.Get(old, "note", "old.store", "global"); err != nil || r.Text != "old store data" {
		t.Fatalf("open handle lost the old data: %+v (%v)", r, err)
	}
	// No replaced- directory was created.
	entries, err := os.ReadDir(homeA)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "replaced-") {
			t.Fatalf("a replaced- directory appeared: %s", e.Name())
		}
	}
}

// TestForceRestoreAfterClose: the same setup with the handle closed
// before the restore: no process holds the store, and the force
// restore succeeds as before (finding 6).
func TestForceRestoreAfterClose(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	// The backup's source store.
	homeC := newHome(t, filepath.Join(tmp, "c"))
	populate(t, homeC, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeC, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	homeA := newHome(t, filepath.Join(tmp, "a"))
	dbPath := filepath.Join(homeA, "memorai.db")
	populate(t, homeA, now)
	old, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open A: %v", err)
	}
	oldNote := records.Record{
		Kind: "note", Key: "old.store", Scope: "global", Text: "old store data",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user"}},
	}
	if _, _, err := records.Add(old, "test", oldNote, now); err != nil {
		t.Fatalf("add old note: %v", err)
	}
	// The handle is closed before the restore: with no other process
	// holding the store, the force restore succeeds.
	if err := old.Close(); err != nil {
		t.Fatalf("close A: %v", err)
	}
	if _, err := backup.Restore(out, homeA, testPass, true); err != nil {
		t.Fatalf("force restore: %v", err)
	}
	// The new store is installed.
	inst, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open installed store: %v", err)
	}
	defer inst.Close()
	if r, err := records.Get(inst, "note", "marker", "global"); err != nil || r.Text != marker {
		t.Fatalf("installed store is not the backup's: %+v (%v)", r, err)
	}
	if _, err := records.Get(inst, "note", "old.store", "global"); err == nil {
		t.Fatal("the installed store still holds the old store's data")
	}
	// The old store is kept, complete, in replaced-<utc timestamp>/.
	entries, err := os.ReadDir(homeA)
	if err != nil {
		t.Fatal(err)
	}
	var replaced string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "replaced-") {
			if replaced != "" {
				t.Fatalf("several replaced- directories: %s and %s", replaced, e.Name())
			}
			replaced = e.Name()
		}
	}
	if replaced == "" {
		t.Fatal("no replaced-<timestamp> directory in home A")
	}
	got := rawQuery(t, filepath.Join(homeA, replaced), `SELECT count(*) FROM records`)
	if n, ok := got.(int64); !ok || n != 5 {
		t.Fatalf("replaced store records = %v, want 5 rows", got)
	}
}

// TestBackupHoldsSharedLock: a backup holds the shared store lock
// for its whole run (Codex #1) — a force restore of the same home
// that is running in the middle is refused before anything is moved,
// and after the backup returns the lock is released and the restore
// succeeds.
func TestBackupHoldsSharedLock(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	// The source store of the backup the restore installs.
	homeC := newHome(t, filepath.Join(tmp, "c"))
	populate(t, homeC, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeC, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	// The store the backup takes and the restore wants to swap.
	homeA := newHome(t, filepath.Join(tmp, "a"))
	populate(t, homeA, now)

	// Hold the backup between its store open and its finished
	// archive.
	held := make(chan struct{})
	release := make(chan struct{})
	backup.SetStoreOpenHook(func() {
		close(held)
		<-release
	})
	t.Cleanup(func() { backup.SetStoreOpenHook(nil) })

	done := make(chan error, 1)
	go func() {
		done <- backup.Write(homeA, filepath.Join(tmp, "backup-a.age"), testPass)
	}()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("backup.Write did not reach the store-open hook")
	}

	before := snapshot(t, homeA)
	_, err := backup.Restore(out, homeA, testPass, true)
	if err == nil {
		t.Fatal("force restore while the backup holds the store: want a refusal, got nil")
	}
	if !strings.Contains(err.Error(), "the store is open in another process") {
		t.Fatalf("refusal error = %v, want the open-process text", err)
	}
	same(t, "backup holds the store lock", before, snapshot(t, homeA))

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("backup.Write after the release: %v", err)
	}
	// The backup released the lock when it returned: the same
	// restore now succeeds.
	if _, err := backup.Restore(out, homeA, testPass, true); err != nil {
		t.Fatalf("force restore after the backup finished: %v", err)
	}
}

// TestRestoreLockBeforeExistenceCheck: a restore takes the
// exclusive store lock before it looks at whether memorai.db even
// exists — for every restore, with or without --force (Codex #1) —
// so a db.Open racing the restore is refused with ErrRestoring both
// for a fresh restore installing into a home without a store and for
// a restore meeting an existing one.
func TestRestoreLockBeforeExistenceCheck(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	homeC := newHome(t, filepath.Join(tmp, "c"))
	populate(t, homeC, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeC, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}

	// Shrink the open's store-lock budget so the racing db.Open
	// gives up promptly.
	oldWait := db.OpenLockWait
	db.OpenLockWait = 500 * time.Millisecond
	t.Cleanup(func() { db.OpenLockWait = oldWait })

	homeA := newHome(t, filepath.Join(tmp, "a"))
	populate(t, homeA, now)
	cases := []struct {
		name    string
		home    string
		refused bool
	}{
		// A home that does not exist yet: a fresh restore installs
		// files into it.
		{"fresh home without a store", filepath.Join(tmp, "fresh"), false},
		// An existing store, without --force: the lock is taken
		// before the existence check and before the force check.
		{"existing store", homeA, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			held := make(chan struct{})
			release := make(chan struct{})
			backup.SetExLockHook(func() {
				close(held)
				<-release
			})
			t.Cleanup(func() { backup.SetExLockHook(nil) })
			before := snapshot(t, tc.home)
			restored := make(chan error, 1)
			go func() {
				_, rerr := backup.Restore(out, tc.home, testPass, false)
				restored <- rerr
			}()
			select {
			case <-held:
			case <-time.After(30 * time.Second):
				t.Fatal("restore did not reach the store lock")
			}
			// While the restore holds the exclusive lock, a
			// db.Open of the destination home is refused with
			// ErrRestoring.
			if _, err := db.Open(filepath.Join(tc.home, "memorai.db")); !errors.Is(err, db.ErrRestoring) {
				t.Fatalf("db.Open while the restore holds the lock: %v, want ErrRestoring", err)
			}
			close(release)
			err := <-restored
			if tc.refused {
				if err == nil {
					t.Fatal("restore over the existing store without --force: want the refusal, got nil")
				}
				if !strings.Contains(err.Error(), "already has a store") {
					t.Fatalf("refusal error = %v, want the existing-store text", err)
				}
				same(t, tc.name, before, snapshot(t, tc.home))
				// The store kept its data and opens again.
				d, err := db.Open(filepath.Join(tc.home, "memorai.db"))
				if err != nil {
					t.Fatalf("reopen the store: %v", err)
				}
				defer d.Close()
				if r, err := records.Get(d, "note", "marker", "global"); err != nil || r.Text != marker {
					t.Fatalf("the store's data changed: %+v (%v)", r, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("fresh restore: %v", err)
			}
			// The store is installed and openable.
			d, err := db.Open(filepath.Join(tc.home, "memorai.db"))
			if err != nil {
				t.Fatalf("open the installed store: %v", err)
			}
			defer d.Close()
			if r, err := records.Get(d, "note", "marker", "global"); err != nil || r.Text != marker {
				t.Fatalf("installed store is not the backup's: %+v (%v)", r, err)
			}
		})
	}
}

// TestForceRestoreWALFromExitedWriter: a writer that died without
// checkpointing leaves its row in the WAL — the parent's force
// restore must checkpoint that WAL into the main file before it
// moves the store, so the moved copy carries the row (Codex #1).
func TestForceRestoreWALFromExitedWriter(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	homeC := newHome(t, filepath.Join(tmp, "c"))
	populate(t, homeC, now)
	out := filepath.Join(tmp, "backup.age")
	if err := backup.Write(homeC, out, testPass); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	homeA := newHome(t, filepath.Join(tmp, "a"))
	populate(t, homeA, now)
	dbPath := filepath.Join(homeA, "memorai.db")

	// The writer: a child process re-executes this test binary. It
	// opens the store with wal_autocheckpoint off, writes one row,
	// and exits without closing its connection.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), walWriterHomeEnv+"="+homeA)
	if err := cmd.Run(); err != nil {
		t.Fatalf("the wal writer child: %v", err)
	}
	// The row is in the WAL and not in the main file: the situation
	// the restore's checkpoint must recover.
	if fi, err := os.Stat(dbPath + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("the writer left no un-checkpointed WAL: %v", err)
	}
	if n := rawQuery(t, homeA, `SELECT count(*) FROM records WHERE key='wal.writer'`); n != int64(0) {
		t.Fatalf("the writer's row reached the main file: count = %v", n)
	}

	// The writer is gone — its lock was released with the process —
	// so the force restore runs.
	if _, err := backup.Restore(out, homeA, testPass, true); err != nil {
		t.Fatalf("force restore: %v", err)
	}
	// The moved store carries the writer's row: the un-checkpointed
	// WAL frame reached the moved main file.
	entries, err := os.ReadDir(homeA)
	if err != nil {
		t.Fatal(err)
	}
	var replaced string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "replaced-") {
			if replaced != "" {
				t.Fatalf("several replaced- directories: %s and %s", replaced, e.Name())
			}
			replaced = e.Name()
		}
	}
	if replaced == "" {
		t.Fatal("no replaced-<timestamp> directory in home A")
	}
	got := rawQuery(t, filepath.Join(homeA, replaced), `SELECT text FROM records WHERE key='wal.writer'`)
	if got != "wal writer row" {
		t.Fatalf("moved store's wal row = %v, want the writer's row", got)
	}
	// The installed store is the backup's.
	inst, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open the installed store: %v", err)
	}
	defer inst.Close()
	if r, err := records.Get(inst, "note", "marker", "global"); err != nil || r.Text != marker {
		t.Fatalf("installed store is not the backup's: %+v (%v)", r, err)
	}
	if _, err := records.Get(inst, "note", "wal.writer", "global"); err == nil {
		t.Fatal("the installed store holds the writer's row")
	}
}

// rawTarEntry is one minimal tar entry, hand-built: a 512-byte
// header (size in base-256, which Go's tar reader accepts) plus the
// body, padded to the 512 boundary. The oversized cases need it:
// tar.Writer pads a declared size with zeros, so it would write a
// multi-gigabyte fixture for a size above the cap.
func rawTarEntry(name string, size int64, typeflag byte, body []byte) []byte {
	hdr := make([]byte, 512)
	copy(hdr, name)
	hdr[124] |= 0x80 // base-256 size encoding
	binary.BigEndian.PutUint64(hdr[124:132], uint64(size))
	if typeflag != 0 {
		hdr[148] = typeflag
	}
	for i := 140; i < 148; i++ {
		hdr[i] = ' '
	}
	sum := 0
	for _, c := range hdr {
		sum += int(c)
	}
	csum := strconv.FormatInt(int64(sum), 8)
	copy(hdr[140+8-len(csum):148], csum)
	out := append([]byte{}, hdr...)
	out = append(out, body...)
	if pad := (512 - len(body)%512) % 512; pad > 0 {
		out = append(out, make([]byte, pad)...)
	}
	return out
}

// ageBytes encrypts data with an age passphrase to path: the raw-
// header fixtures go through it.
func ageBytes(t *testing.T, path, pass string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	r, err := age.NewScryptRecipient(pass)
	if err != nil {
		t.Fatalf("scrypt recipient: %v", err)
	}
	// The fixture pays the same cost as backup.Write: the low test
	// work factor, not age's default.
	r.SetWorkFactor(backup.TestScryptWorkFactor)
	enc, err := age.Encrypt(f, r)
	if err != nil {
		t.Fatalf("age encrypt: %v", err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatalf("age write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("age close: %v", err)
	}
}

// TestRestoreRejectsBadTar checks the untrusted-tar rules: the tar
// inside a backup is untrusted input, and only the three regular
// entries format, config.json and memorai.db are accepted — one
// each, plain base names, no links, each within its size cap, and
// the format line exactly "memorai-backup 1". Anything else is
// refused with the home untouched.
func TestRestoreRejectsBadTar(t *testing.T) {
	tmp := t.TempDir()
	home := newHome(t, filepath.Join(tmp, "a"))
	populate(t, home, time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC))
	configBytes, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, home)

	// valid is the three entries a backup carries, with dummy
	// contents: the structure tests fail on shape, not on content.
	valid := func() []tarEntry {
		return []tarEntry{
			{name: "format", size: int64(len(formatLine)), body: []byte(formatLine)},
			{name: "config.json", size: int64(len(configBytes)), body: configBytes},
			{name: "memorai.db", size: int64(len(dummyDB)), body: dummyDB},
		}
	}
	cases := map[string]tarEntry{
		"extra entry":   {name: "evil.sh", size: 3, body: []byte("rm ")},
		"missing db":    {},
		"path entry":    {name: "format/evil", size: 3, body: []byte("rm ")},
		"dotdot entry":  {name: "../evil", size: 3, body: []byte("rm ")},
		"duplicate":     {name: "format", size: int64(len(formatLine)), body: []byte(formatLine)},
		"symlink":       {name: "format", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
		"directory":     {name: "format", typeflag: tar.TypeDir},
		"wrong format":  {name: "format", size: int64(len("memorai-backup 2\n")), body: []byte("memorai-backup 2\n")},
		"garbage db":    {name: "memorai.db", size: 11, body: []byte("not sqlite!")},
		"oversized db":  {name: "memorai.db", size: dbCap + 1},
		"oversized fmt": {name: "format", size: smallCap + 1},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(tmp, name+".age")
			// The oversized cases declare a size above the cap in a
			// hand-built header: no body is written, and the restore
			// must refuse on the header before reading anything.
			if name == "oversized db" || name == "oversized fmt" {
				var data []byte
				if name == "oversized db" {
					data = append(data, rawTarEntry("format", int64(len(formatLine)), tar.TypeReg, []byte(formatLine))...)
					data = append(data, rawTarEntry("config.json", int64(len(configBytes)), tar.TypeReg, configBytes)...)
					data = append(data, rawTarEntry("memorai.db", dbCap+1, tar.TypeReg, nil)...)
				} else {
					data = rawTarEntry("format", smallCap+1, tar.TypeReg, nil)
				}
				ageBytes(t, out, testPass, data)
			} else {
				var entries []tarEntry
				switch name {
				case "missing db":
					entries = valid()[:2]
				case "symlink", "directory":
					// One entry, the type is what is refused.
					entries = []tarEntry{extra}
				case "garbage db":
					// Exactly the three entries, the database a
					// file that is not a SQLite database: refused
					// when the staged store will not open.
					entries = []tarEntry{
						{name: "format", size: int64(len(formatLine)), body: []byte(formatLine)},
						{name: "config.json", size: int64(len(configBytes)), body: configBytes},
						extra,
					}
				case "wrong format":
					// Exactly the three entries, the format line a
					// different version: refused on the line.
					entries = []tarEntry{
						extra,
						{name: "config.json", size: int64(len(configBytes)), body: configBytes},
						{name: "memorai.db", size: int64(len(dummyDB)), body: dummyDB},
					}
				default:
					entries = append(valid(), extra)
				}
				ageTar(t, out, testPass, entries)
			}
			if _, err := backup.Restore(out, home, testPass, false); err == nil {
				t.Fatalf("restore of %s: want a refusal, got nil", name)
			} else if !strings.Contains(err.Error(), "not a memorai backup") {
				t.Fatalf("restore of %s: error = %v, want not a memorai backup", name, err)
			}
			same(t, name, before, snapshot(t, home))
		})
	}
}
