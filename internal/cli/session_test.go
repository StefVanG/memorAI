// Package cli_test session-start hook tests: the --client flag
// records a receiving sighting for the client and the working
// directory's repo, and a sighting failure stays invisible to the
// session (same stdout, exit code 0).
package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/picture"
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

// TestSessionStartPictureLine: inside a repo the report says what the
// shared picture holds for it — none yet, or the current sections and
// how many are stale — so every agent learns the picture exists from
// the one text it surely receives. Outside a repo there is no line:
// the picture is per repo.
func TestSessionStartPictureLine(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	t.Chdir(repoPath)
	report := func() string {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("session-start exited %d: %s%s", rc, out.String(), errOut.String())
		}
		return out.String()
	}
	if got := report(); !strings.Contains(got, "picture: none yet for this repo") {
		t.Fatalf("report without sections = %q, want the none-yet picture line", got)
	}

	if err := os.WriteFile(filepath.Join(repoPath, "layout.txt"), []byte("one file at the top\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoPath, "add", "layout.txt")
	runGit(t, repoPath, "commit", "-q", "-m", "layout")
	d := openDB(t, home)
	id, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	if _, err := picture.Update(d, repoPath, id, "claude", []picture.SectionInput{
		{Title: "notes", Text: "notes.txt holds the port.", Files: []string{"notes.txt"}, Read: []string{"notes.txt"}},
		{Title: "layout", Text: "One file at the top.", Files: []string{"layout.txt"}, Read: []string{"layout.txt"}},
	}, now); err != nil {
		t.Fatalf("picture.Update: %v", err)
	}
	d.Close()
	if got := report(); !strings.Contains(got, "picture: 2 sections, 0 stale") {
		t.Fatalf("report with fresh sections = %q, want \"picture: 2 sections, 0 stale\"", got)
	}
	if err := os.WriteFile(filepath.Join(repoPath, "notes.txt"), []byte("the port is 9090\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := report(); !strings.Contains(got, "picture: 2 sections, 1 stale") {
		t.Fatalf("report after notes.txt changed = %q, want \"picture: 2 sections, 1 stale\"", got)
	}

	// One section reads in the singular.
	d = openDB(t, home)
	if _, err := picture.Update(d, repoPath, id, "claude", []picture.SectionInput{
		{Title: "layout", Retire: true, Reason: "test: one section left"},
	}, now); err != nil {
		t.Fatalf("picture.Update retire: %v", err)
	}
	d.Close()
	if got := report(); !strings.Contains(got, "picture: 1 section, 1 stale;") {
		t.Fatalf("report with one section = %q, want \"picture: 1 section, 1 stale;\"", got)
	}

	t.Chdir(t.TempDir())
	if got := report(); strings.Contains(got, "picture:") {
		t.Fatalf("report outside a repo = %q, want no picture line", got)
	}
}

// TestSessionStartPictureLineSurvivesCap: a brief long enough to hit
// the line cap is cut, not the picture line: the cap keeps the report
// short, the pointer sends the agent to the full brief, and the
// picture line (like the drift line) still arrives.
func TestSessionStartPictureLineSurvivesCap(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	for i := 0; i < 60; i++ {
		var out, errOut bytes.Buffer
		key := fmt.Sprintf("rule-%02d", i)
		if rc := cli.Run([]string{"rule", key, "Always do thing " + key + "."}, &out, &errOut, now); rc != 0 {
			t.Fatalf("rule exited %d: %s", rc, errOut.String())
		}
	}
	t.Chdir(repoPath)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d: %s%s", rc, out.String(), errOut.String())
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) > 40 {
		t.Fatalf("report has %d lines, want at most 40", len(lines))
	}
	if !strings.Contains(out.String(), "more: run memorai brief") {
		t.Fatalf("report = %q, want the brief cut with its pointer", out.String())
	}
	if !strings.Contains(out.String(), "picture: none yet for this repo") {
		t.Fatalf("report = %q, want the picture line kept under the cap", out.String())
	}
}

// TestSessionStartAtMatchesCwd (v1 plan C, task 1): SessionStartAt
// with a wd is byte-identical to SessionStart with the process cwd
// at the same wd — the page's session-start text is the hook's text,
// whatever directory the page's process happens to sit in; and
// wd == "" is outside every repo: the global rule shows, the repo's
// rule and the picture line do not.
func TestSessionStartAtMatchesCwd(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"rule", "ss.global.rule", "the global rule holds"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("global rule exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if rc := cli.Run([]string{"rule", "ss.repo.rule", "the repo rule holds", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repo rule exited %d: %s%s", rc, out.String(), errOut.String())
	}
	d := openDB(t, home)
	t.Chdir(repoPath)
	var cwdOut bytes.Buffer
	if err := cli.SessionStart(d, home, &cwdOut, now); err != nil {
		t.Fatalf("SessionStart: %v", err)
	}
	var atOut bytes.Buffer
	if err := cli.SessionStartAt(d, home, repoPath, &atOut, now); err != nil {
		t.Fatalf("SessionStartAt: %v", err)
	}
	if atOut.String() != cwdOut.String() {
		t.Fatalf("SessionStartAt(wd) =\n%s\nwant the SessionStart output with the cwd at the same wd:\n%s", atOut.String(), cwdOut.String())
	}
	// Outside every repo: the global rule stays, the repo's rule and
	// the picture line do not — whatever the process cwd is.
	t.Chdir(t.TempDir())
	var outside bytes.Buffer
	if err := cli.SessionStartAt(d, home, "", &outside, now); err != nil {
		t.Fatalf("SessionStartAt(\"\"): %v", err)
	}
	if !strings.Contains(outside.String(), "the global rule holds") {
		t.Fatalf("report outside every repo = %q, want the global rule", outside.String())
	}
	if strings.Contains(outside.String(), "the repo rule holds") {
		t.Fatalf("report outside every repo = %q, want no repo rule", outside.String())
	}
	if strings.Contains(outside.String(), "picture:") {
		t.Fatalf("report outside every repo = %q, want no picture line", outside.String())
	}
}

// TestSessionStartFormatVibe (v1 plan D1, task 1): --format vibe is
// the whole report as one line of JSON — the shape a tool's
// session_start hook reads from stdout: the context is the text
// report byte-identical; with an uninitialized home the output is
// still valid JSON, the error line as the context, and the exit code
// stays 0 (a hook must never break the session); an unknown format
// falls back to the text report; the receiving sighting rule is
// unchanged (only a delivered report).
func TestSessionStartFormatVibe(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"rule", "vibe.format.rule", "the vibe rule holds"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("rule exited %d: %s%s", rc, out.String(), errOut.String())
	}
	t.Chdir(repoPath)

	var textOut, defOut bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--format", "text"}, &textOut, &errOut, now); rc != 0 {
		t.Fatalf("session-start --format text exited %d: %s", rc, textOut.String())
	}
	// The default is today's output, byte-identical.
	if rc := cli.Run([]string{"session-start"}, &defOut, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d: %s", rc, defOut.String())
	}
	if defOut.String() != textOut.String() {
		t.Fatalf("default session-start =\n%s\nwant the --format text output:\n%s", defOut.String(), textOut.String())
	}

	var vibeOut bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--format", "vibe", "--client", "vibe-client"}, &vibeOut, &errOut, now); rc != 0 {
		t.Fatalf("session-start --format vibe exited %d, want 0: %s", rc, vibeOut.String())
	}
	if n := strings.Count(vibeOut.String(), "\n"); n != 1 || !strings.HasSuffix(vibeOut.String(), "\n") {
		t.Fatalf("vibe output = %q, want one line of JSON plus the trailing newline", vibeOut.String())
	}
	type vibe struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additional_context"`
		} `json:"hook_specific_output"`
	}
	var decoded vibe
	if err := json.Unmarshal(vibeOut.Bytes(), &decoded); err != nil {
		t.Fatalf("vibe output is not valid JSON: %v: %s", err, vibeOut.String())
	}
	if decoded.HookSpecificOutput.AdditionalContext != textOut.String() {
		t.Fatalf("additional_context =\n%q\nwant the --format text output:\n%q",
			decoded.HookSpecificOutput.AdditionalContext, textOut.String())
	}

	// A delivered vibe report records the receiving sighting, the
	// same rule as the text report.
	d := openDB(t, home)
	all, err := sightings.List(d)
	if err != nil {
		t.Fatalf("sightings.List: %v", err)
	}
	if len(all) != 1 || all[0].Client != "vibe-client" || all[0].Kind != sightings.Receiving {
		t.Fatalf("sightings = %#v, want one receiving row for vibe-client", all)
	}

	// An unknown format is ignored: the hook path never fails.
	var unknownOut bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--format", "bogus"}, &unknownOut, &errOut, now); rc != 0 {
		t.Fatalf("session-start --format bogus exited %d, want 0: %s", rc, unknownOut.String())
	}
	if unknownOut.String() != textOut.String() {
		t.Fatalf("unknown format output =\n%s\nwant the text report:\n%s", unknownOut.String(), textOut.String())
	}

	// An uninitialized home: still valid JSON, the error line as the
	// context, exit 0.
	t.Setenv("MEMORAI_HOME", t.TempDir())
	var initOut bytes.Buffer
	if rc := cli.Run([]string{"session-start", "--format", "vibe"}, &initOut, &errOut, now); rc != 0 {
		t.Fatalf("session-start --format vibe (uninitialized home) exited %d, want 0: %s", rc, initOut.String())
	}
	var initDecoded vibe
	if err := json.Unmarshal(initOut.Bytes(), &initDecoded); err != nil {
		t.Fatalf("uninitialized vibe output is not valid JSON: %v: %s", err, initOut.String())
	}
	if !strings.Contains(initDecoded.HookSpecificOutput.AdditionalContext, "memorai:") {
		t.Fatalf("uninitialized additional_context = %q, want the error line",
			initDecoded.HookSpecificOutput.AdditionalContext)
	}
}
