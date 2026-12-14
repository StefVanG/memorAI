// Package cli_test session-start hook tests: the --client flag
// records a receiving sighting for the client and the working
// directory's repo, and a sighting failure stays invisible to the
// session (same stdout, exit code 0).
package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/sightings"
)

// TestSessionStartHookRecordsReceiving: session-start --client
// records a receiving sighting for the client and the working
// directory's repo, and still reports the session-start text.
func TestSessionStartHookRecordsReceiving(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	t.Chdir(repoPath)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--client", "claude-code"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d, want 0: %s%s", rc, out.String(), errOut.String())
	}
	d := openDB(t, home)
	all, err := sightings.List(d)
	if err != nil {
		t.Fatalf("sightings.List: %v", err)
	}
	want, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("sightings = %d rows, want 1: %#v", len(all), all)
	}
	if all[0].Client != "claude-code" || all[0].Kind != sightings.Receiving || all[0].Repo != want {
		t.Fatalf("sighting = (%s, %s, %s), want (claude-code, receiving, %s)", all[0].Client, all[0].Kind, all[0].Repo, want)
	}
}

// TestSessionStartSightingFailureInvisible: with the sightings table
// gone (the write fails), session-start --client prints exactly what
// the same run without --client prints, and exits 0 — a sighting
// failure is invisible to the session.
func TestSessionStartSightingFailureInvisible(t *testing.T) {
	home, repoPath, now := mainEnv(t)

	// A fact with a registered copy whose value changed, so the
	// report is not empty and the byte comparison is meaningful.
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"fact", "set", "app.port", "8080", "--kind", "service",
		"--origin", "stated", "--evidence", "the port is 8080"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>[0-9]+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}
	if err := os.WriteFile(filepath.Join(repoPath, "notes.txt"), []byte("the port is 9090\n"), 0o644); err != nil {
		t.Fatalf("edit notes.txt: %v", err)
	}
	t.Chdir(repoPath)

	// The baseline: the same run without --client, the sighting
	// write never attempted.
	var baseline bytes.Buffer
	if rc := cli.Run([]string{"session-start"}, &baseline, &errOut, now); rc != 0 {
		t.Fatalf("session-start (without --client) exited %d: %s", rc, baseline.String())
	}
	if baseline.String() == "" {
		t.Fatal("the baseline report is empty; the comparison below is meaningless")
	}

	// The sighting write fails: the table is gone.
	d := openDB(t, home)
	if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		_, err := tx.Exec(`DROP TABLE sightings`)
		return nil, err
	}); err != nil {
		t.Fatalf("drop the sightings table: %v", err)
	}

	var out2, errOut2 bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--client", "claude-code"}, &out2, &errOut2, now); rc != 0 {
		t.Fatalf("session-start --client exited %d, want 0 (a sighting failure must not fail the session): %s%s",
			rc, out2.String(), errOut2.String())
	}
	if out2.String() != baseline.String() {
		t.Fatalf("stdout with a failing sighting = %q, want byte-identical to the run without --client: %q",
			out2.String(), baseline.String())
	}
}

// TestSessionStartFailureRecordsNoReceiving: when the session-start
// report fails (here an unreadable config), the session received no
// rules, so no receiving sighting is recorded; the hook still exits 0
// and prints the error line.
func TestSessionStartFailureRecordsNoReceiving(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatalf("corrupt config.json: %v", err)
	}
	t.Chdir(repoPath)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--client", "claude-code"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d, want 0: %s%s", rc, out.String(), errOut.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("memorai: ")) {
		t.Fatalf("session-start printed %q, want the error line", out.String())
	}
	d := openDB(t, home)
	all, err := sightings.List(d)
	if err != nil {
		t.Fatalf("sightings.List: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("sightings = %#v, want none: a failed report delivered no rules", all)
	}
}

// TestSessionStartBriefFailureRecordsNoReceiving (v1, re-review): a
// brief that cannot be read is a failed report, not an empty one: the
// error line is printed and no receiving sighting is recorded.
func TestSessionStartBriefFailureRecordsNoReceiving(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	d := openDB(t, home)
	if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		_, err := tx.Exec(`DROP TABLE records`)
		return nil, err
	}); err != nil {
		t.Fatalf("drop records: %v", err)
	}
	t.Chdir(repoPath)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--client", "claude-code"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d, want 0: %s%s", rc, out.String(), errOut.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("memorai: ")) {
		t.Fatalf("session-start printed %q, want the error line", out.String())
	}
	all, err := sightings.List(d)
	if err != nil {
		t.Fatalf("sightings.List: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("sightings = %#v, want none: the brief was not delivered", all)
	}
}

// failingWriter refuses every write, like a closed hook pipe.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestSessionStartWriteFailureIsError (v1, re-review): a report that
// could not be written was not delivered, so SessionStart returns the
// error and its callers record no receiving sighting.
func TestSessionStartWriteFailureIsError(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"rule", "write.fail.rule", "Run the race tests"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("rule exited %d: %s%s", rc, out.String(), errOut.String())
	}
	d := openDB(t, home)
	t.Chdir(repoPath)
	var report bytes.Buffer
	if err := cli.SessionStart(d, home, &report, now); err != nil || report.Len() == 0 {
		t.Fatalf("SessionStart = %v with %q, want a report to write", err, report.String())
	}
	if err := cli.SessionStart(d, home, failingWriter{}, now); err == nil {
		t.Fatal("SessionStart into a failing writer returned nil, want the write error")
	}
}
