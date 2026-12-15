// Package cli_test drives the memorai CLI end to end: a temp data
// home (MEMORAI_HOME) plus a temp target repo, synthetic data only,
// git identity pinned through the environment.
package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// openDB opens the data home's database for test assertions.
func openDB(t *testing.T, home string) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open memorai.db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// handEditProposal simulates a hand edit of the store: it replaces the
// stored proposal of the open item for key with one whose evidence
// summary is summary, outside review.Propose's secret checks, so the
// tests can verify the redaction guard on agent-facing surfaces.
func handEditProposal(t *testing.T, d *db.DB, key, summary string) {
	t.Helper()
	f := facts.Fact{
		Key:         key,
		Kind:        "service",
		Value:       "9090",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: summary}},
	}
	proposal, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal proposal: %v", err)
	}
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		res, err := tx.Exec(`UPDATE review_items SET proposal=? WHERE fact_key=? AND state='open'`, proposal, key)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fmt.Errorf("no open item for %s", key)
		}
		return []db.Event{{
			Actor: "test", Op: "hand-edit", Table: "review_items", RecordID: key,
			After: string(proposal),
		}}, nil
	})
	if err != nil {
		t.Fatalf("handEditProposal: %v", err)
	}
}

// setTestIdentity pins the git identity and disables commit signing
// for the whole test, all through the environment, so the tests never
// depend on the machine's git config.
func setTestIdentity(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
}

// runGit runs git in dir with the system config disabled.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
}

// newRepo creates a git repo at dir on branch main with the given
// files and a single initial commit.
func newRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	runGit(t, dir, "init", "-b", "main")
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "initial")
}

// mustWrite writes content to path or fails the test, creating parent
// directories as needed.
func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// writeConfigFile replaces the data home's config.json with cfg, the
// way a user would by hand editing the file: the stored config keeps
// paths exactly as written (a ~/ prefix is expanded at read time).
func writeConfigFile(t *testing.T, home string, cfg store.Config) {
	t.Helper()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(home, "config.json"), data, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
}

// mainEnv creates the full CLI environment: a data home initialized
// through the CLI, a root containing one repo (base name "app") whose
// notes.txt holds "the port is 8080", and the repo tracked with role
// "site".
func mainEnv(t *testing.T) (home, repoPath string, now time.Time) {
	t.Helper()
	setTestIdentity(t)
	now = time.Now()
	home = t.TempDir()
	t.Setenv("MEMORAI_HOME", home)

	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	repoPath = filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{"notes.txt": "the port is 8080\n"})

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"repos", "role", repoPath, "site"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos role exited %d: %s", rc, errOut.String())
	}
	return home, repoPath, now
}

// TestApproveFactProposal is the human side of an MCP inferred
// proposal: the server queues it as an open review item, and
// `memorai approve fact-<n>` stores the fact with source class S3 and
// closes the item — it never writes the target repo.
func TestApproveFactProposal(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "the port is 8080"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>\d+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}

	// The queued proposal, as the MCP server writes it: source class
	// S3, with the fact's value at proposal time frozen as the item's
	// base value (8080, set above).
	d := openDB(t, home)
	it, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key:         "app.port",
		Kind:        "service",
		Value:       "9090",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("review.Propose: %v", err)
	}
	if it.BaseValue != "8080" {
		t.Fatalf("item base value = %q, want 8080 (the value at proposal time)", it.BaseValue)
	}
	id := "fact-" + strconv.FormatInt(it.ID, 10)

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"approve", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve %s exited %d: %s", id, rc, errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, "approved: "+id) {
		t.Fatalf("approve output %q does not confirm the approval", s)
	}
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "9090" || f.SourceClass != "S3" {
		t.Fatalf("fact = value %q source class %q, want 9090 and S3", f.Value, f.SourceClass)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged (approval stores the fact, it never writes the repo)", string(data))
	}
	// The item closes with the decision, kept forever (design §4).
	got, err := review.Get(d, it.ID)
	if err != nil {
		t.Fatalf("review.Get: %v", err)
	}
	if got.State != "approved" {
		t.Fatalf("item state = %q, want approved (decided items are kept, not removed)", got.State)
	}

	// Approving again must fail: the item is no longer open.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"approve", id}, &out, &errOut, now); rc == 0 {
		t.Fatal("second approve succeeded; the item was already decided")
	}
}

// TestFactSetSameValueReportsUnchanged: setting a fact to the value it
// already has changes nothing, so the CLI must say "unchanged" — not
// "changed: port 8080 -> 8080", which is what a re-run of the same set
// printed.
func TestFactSetSameValueReportsUnchanged(t *testing.T) {
	_, _, now := mainEnv(t)
	var out, errOut bytes.Buffer

	args := []string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "the port is 8080"}
	if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set (first) exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "set: app.port = 8080") {
		t.Fatalf("first set output %q does not confirm the set", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set (second) exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, "unchanged: app.port = 8080") {
		t.Errorf("second set output %q lacks unchanged: app.port = 8080", s)
	}
	// Line-prefix check: "unchanged:" contains the substring
	// "changed:", so a plain Contains would be wrong.
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "changed:") {
			t.Errorf("second set output reports a change for the same value: %q", line)
		}
	}
}

// TestPendingListsAndRejectsFactProposal: an open review item from
// the MCP server shows up in `memorai pending`, `memorai show` and
// `memorai session-start`, and `memorai reject fact-<n>` closes it as
// rejected. A user who missed the proposal's initial reply can still
// review and reject it in the queue.
func TestPendingListsAndRejectsFactProposal(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "the port is 8080"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>\d+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}

	// The queued proposal, as the MCP server writes it.
	d := openDB(t, home)
	it, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key:         "app.port",
		Kind:        "service",
		Value:       "9090",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("review.Propose: %v", err)
	}
	id := "fact-" + strconv.FormatInt(it.ID, 10)
	want := fmt.Sprintf("fact-%d app.port = 9090 (proposed by an agent, guessed in session)", it.ID)

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"pending"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("pending exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), want) {
		t.Fatalf("pending did not list the fact proposal:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"show", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("show %s exited %d: %s", id, rc, errOut.String())
	}
	if !strings.Contains(out.String(), want) {
		t.Fatalf("show did not print the fact proposal:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d: %s", rc, errOut.String())
	}
	// The per-item line is memorai pending's job; session-start
	// reports the pending count once, in the brief.
	if !strings.Contains(out.String(), "Pending review: 1") {
		t.Fatalf("session-start did not report the pending count:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"reject", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("reject %s exited %d: %s", id, rc, errOut.String())
	}
	// The item closes as rejected, kept forever (design §4).
	got, err := review.Get(d, it.ID)
	if err != nil {
		t.Fatalf("review.Get: %v", err)
	}
	if got.State != "rejected" {
		t.Fatalf("item state = %q, want rejected (decided items are kept, not removed)", got.State)
	}
	// Rejecting again must fail: the item is no longer open.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"reject", id}, &out, &errOut, now); rc == 0 {
		t.Fatal("second reject succeeded; the item was already decided")
	}
}

// TestCheckExitCode: 1 with drift, 0 without.
func TestCheckExitCode(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	// The fact says 8081 while the file holds 8080: drift.
	if rc := cli.Run([]string{"fact", "set", "app.port", "8081",
		"--kind", "service", "--origin", "stated", "--evidence", "the port is 8081"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>\d+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"check"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("check (drift) exited %d, want 1: %s", rc, out.String())
	}
	if !strings.Contains(out.String(), "drift") {
		t.Fatalf("check printed no drift: %q", out.String())
	}

	// Align the fact with the file: no drift, quiet, exit 0.
	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "the port is 8080"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set (align) exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"check"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("check (in sync) exited %d, want 0: %s", rc, out.String()+errOut.String())
	}
	if strings.TrimSpace(out.String()) != "" {
		t.Fatalf("check (in sync) printed %q, want nothing", out.String())
	}
}

// TestCheckRedactsSecretDrift: the drift line of check is agent-
// facing: a copy whose value matches a secret pattern is reported as
// [hidden], never as raw secret text.
func TestCheckRedactsSecretDrift(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "the port is 8080"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`(?P<v>.+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}
	// The file now carries a secret line; the copy's value is the
	// whole line, so the drift value itself matches a secret rule.
	secret := "-----BEGIN " + "RSA PRIVATE KEY-----"
	if err := os.WriteFile(filepath.Join(repoPath, "notes.txt"), []byte(secret+"\n"), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"check"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("check (drift) exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), secret) {
		t.Errorf("check output carries the secret drift value:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "[hidden]") {
		t.Errorf("check output = %q, want the secret drift value redacted to [hidden]", out.String())
	}
}

// TestPendingShowsRedactedProposalEvidence: an open review item whose
// stored evidence matches a secret pattern (the store is editable by
// hand) is listed with [hidden] evidence in both pending and show.
func TestPendingShowsRedactedProposalEvidence(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)
	it, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key:         "app.port",
		Kind:        "service",
		Value:       "9090",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "clean guess"}},
	}, now)
	if err != nil {
		t.Fatalf("review.Propose: %v", err)
	}
	id := "fact-" + strconv.FormatInt(it.ID, 10)
	// A hand edit puts a secret into the stored evidence.
	secret := "-----BEGIN " + "RSA PRIVATE KEY-----"
	handEditProposal(t, d, "app.port", "saw "+secret+" in session")
	if rc := cli.Run([]string{"pending"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("pending exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), secret) {
		t.Errorf("pending output carries the secret evidence:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "[hidden]") {
		t.Errorf("pending output = %q, want the secret evidence redacted to [hidden]", out.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"show", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("show %s exited %d: %s", id, rc, errOut.String())
	}
	if strings.Contains(out.String(), secret) {
		t.Errorf("show output carries the secret evidence:\n%s", out.String())
	}
}

// TestShowPrintsTheDetail: `memorai show` prints the item's full
// detail — every field of the proposal, its evidence, and the current
// version the approval would replace — not just its one-line summary:
// the reviewer must see everything they approve (design §6).
func TestShowPrintsTheDetail(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)
	base := records.Record{
		Kind: "decision", Key: "cache.ttl", Scope: "global", Text: "300",
		Question: "how long to cache", Reason: "the default",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
	}
	if _, _, err := records.Add(d, "cli", base, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
		Kind: "decision", Key: "cache.ttl", Scope: "global", Text: "600",
		Question: "how long to cache, revisited", Reason: "origin latency",
		WhyChanged: "re-measured", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("review.ProposeRecord: %v", err)
	}
	id := "decision-" + strconv.FormatInt(it.ID, 10)

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"show", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("show %s exited %d: %s", id, rc, errOut.String())
	}
	s := out.String()
	for _, want := range []string{
		"how long to cache, revisited", // the proposed question
		"origin latency",               // the proposed reason
		"re-measured",                  // the proposed why_changed
		"guessed in session",           // the proposal's evidence
		"300",                          // the current version's choice
	} {
		if !strings.Contains(s, want) {
			t.Errorf("show output lacks %q:\n%s", want, s)
		}
	}
}

// TestRestoreReportRedactsSecrets: a store edited by hand can carry a
// secret in a report field (a repos path); every line the restore
// report prints goes through the redaction — the secret never
// reaches the output, and clean lines stay visible.
func TestRestoreReportRedactsSecrets(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)
	secret := "https://" + "user" + ":" + "pass" + "@host.example/"
	// A tracked repo whose path carries the secret: a hand edit
	// past the write checks.
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		_, err := tx.Exec(
			`INSERT INTO repos(id, name, path) VALUES (?, ?, ?)`,
			strings.Repeat("c", 40), "ghost", secret+"code")
		if err != nil {
			return nil, err
		}
		return []db.Event{{Actor: "test", Op: "hand-edit", Table: "repos", RecordID: "ghost"}}, nil
	})
	if err != nil {
		t.Fatalf("hand-edit repos: %v", err)
	}

	// restore --check re-runs the reconcile on the current store:
	// the ghost repo is not under the roots, so it is listed missing.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"restore", "--check"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("restore --check exited %d, want 1 (a repo is missing): %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	if strings.Contains(s, secret) {
		t.Fatalf("the report carries the secret path:\n%s", s)
	}
	if !strings.Contains(s, "repo missing: [hidden]") {
		t.Fatalf("the report does not redact the missing repo:\n%s", s)
	}
	if !strings.Contains(s, repoPath) {
		t.Fatalf("the report redacts the clean repo line too:\n%s", s)
	}
}

// TestRestoreExitsOneOnDoctorProblem (Codex fix C.3): restore keeps
// the store installed when the post-install doctor reports a
// problem — the report is printed as today — but the command exits
// 1, the same way memorai doctor does for the same findings. Scrubs
// alone keep exit 0.
func TestRestoreExitsOneOnDoctorProblem(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	base := t.TempDir()
	const pass = "restore-exit-test-pass"
	t.Setenv("MEMORAI_PASSPHRASE", pass)

	run0 := func(home string, args ...string) string {
		t.Helper()
		t.Setenv("MEMORAI_HOME", home)
		var out, errOut bytes.Buffer
		if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
			t.Fatalf("memorai %v exited %d: %s%s", args, rc, out.String(), errOut.String())
		}
		return out.String()
	}

	// A doctor problem the restore itself does not fix: a .git
	// folder in the destination home (the restore tightens the mode
	// to 0700 and keeps the home's config, but it never touches
	// .git).
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	backupPath := filepath.Join(base, "backup.age")
	run0(src, "init")
	run0(src, "backup", backupPath)
	run0(dst, "init")
	if err := os.MkdirAll(filepath.Join(dst, ".git"), 0o700); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}

	var out, errOut bytes.Buffer
	t.Setenv("MEMORAI_HOME", dst)
	rc := cli.Run([]string{"restore", backupPath, "--force"}, &out, &errOut, now)
	if rc != 1 {
		t.Fatalf("restore exited %d, want 1 (the doctor reported a problem): %s%s",
			rc, out.String(), errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, "doctor: the data home contains a .git folder") {
		t.Fatalf("the report lacks the doctor problem:\n%s", s)
	}
	// The store stays installed: that is the design.
	if _, err := os.Stat(filepath.Join(dst, "memorai.db")); err != nil {
		t.Fatalf("the restored store is not installed: %v", err)
	}

	// Scrubs alone keep exit 0: a backup carrying an uncertain
	// secret — the kind the staged scan's certain-pattern check does
	// not refuse — is scrubbed with today's rules and the command
	// succeeds.
	src2 := filepath.Join(base, "src2")
	dst2 := filepath.Join(base, "dst2")
	backup2 := filepath.Join(base, "backup2.age")
	run0(src2, "init")
	d2 := openDB(t, src2)
	token := "ABCDEFGH" + "abcdefghijkl" + "mnop" + "23456789"
	// A hand edit past the write checks, the way the doctor's own
	// tests plant their canaries: one audited write, no value in
	// the event.
	err := d2.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		_, err := tx.Exec(
			`INSERT INTO records(kind, key, scope, text, source_class, status, valid_from, decided_by)
			 VALUES ('note', 'old-note', 'global', ?, 'S1', 'stated-unverified', ?, 'user')`,
			"the checksum was "+token, now.UTC().Format(time.RFC3339))
		if err != nil {
			return nil, err
		}
		return []db.Event{{Actor: "test", Op: "hand-edit", Table: "records", RecordID: "old-note"}}, nil
	})
	if err != nil {
		t.Fatalf("plant record: %v", err)
	}
	run0(src2, "backup", backup2)
	run0(dst2, "init")
	out.Reset()
	errOut.Reset()
	rc = cli.Run([]string{"restore", backup2, "--force"}, &out, &errOut, now)
	if rc != 0 {
		t.Fatalf("restore with a scrub alone exited %d, want 0: %s%s",
			rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "doctor: scrubbed 1 span(s) in records") {
		t.Fatalf("the report lacks the scrub line:\n%s", out.String())
	}
}

// TestSessionStartQuietWhenNothing: an initialized home with no
// proposals and no drift prints nothing and exits 0. It runs outside
// every repo: inside one the report always carries the picture line.
func TestSessionStartQuietWhenNothing(t *testing.T) {
	setTestIdentity(t)
	t.Chdir(t.TempDir())
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d, want 0: %s", rc, out.String())
	}
	if out.String() != "" {
		t.Fatalf("session-start printed %q, want nothing", out.String())
	}
	// A second run is quiet as well.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("second session-start exited %d: %s", rc, out.String())
	}
	if out.String() != "" {
		t.Fatalf("second session-start printed %q, want nothing", out.String())
	}
}

// TestSessionStartNeverFails: an unreadable home is one error line on
// stdout and exit code 0 — the session must not break.
func TestSessionStartNeverFails(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	t.Setenv("MEMORAI_HOME", filepath.Join(t.TempDir(), "no-such-home"))
	var out, errOut bytes.Buffer
	rc := cli.Run([]string{"session-start"}, &out, &errOut, now)
	if rc != 0 {
		t.Fatalf("session-start exited %d, want 0 (it never fails the session)", rc)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("session-start printed %d lines, want exactly one: %q", len(lines), out.String())
	}
	if !strings.HasPrefix(lines[0], "memorai: ") {
		t.Fatalf("error line %q does not start with \"memorai: \"", lines[0])
	}
}

// TestSessionStartReportsThePendingOnce: the session-start report
// carries the pending count exactly once — the brief's "Pending
// review: <n>" line. The old tail's "pending: <n>" line and its
// per-item lines duplicated the brief and memorai pending, and are
// gone: 45 queued proposals now print the brief's line and nothing
// else (they used to cap the report at 40 lines with a "… more"
// line).
func TestSessionStartReportsThePendingOnce(t *testing.T) {
	home, _, now := mainEnv(t)
	// Outside every repo: inside one the report also carries the
	// picture line, which this test is not about.
	t.Chdir(t.TempDir())
	var out, errOut bytes.Buffer

	// Queue 45 review items: the pending count is 45.
	d := openDB(t, home)
	for i := 0; i < 45; i++ {
		id := fmt.Sprintf("f%02d", i)
		if _, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
			Key:         id,
			Kind:        "service",
			Value:       "1",
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed"}},
		}, now); err != nil {
			t.Fatalf("review.Propose %s: %v", id, err)
		}
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d: %s", rc, out.String())
	}
	if got := out.String(); got != "Pending review: 45\n" {
		t.Fatalf("session-start output = %q, want exactly the brief's pending line %q", got, "Pending review: 45\n")
	}
}

// TestReposScanEmptyRootsSaysSo: a fresh home has no roots (init
// writes roots: null); repos scan must say so on stderr and fail,
// not print nothing.
func TestReposScanEmptyRootsSaysSo(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now)
	if rc != 1 {
		t.Fatalf("repos scan (no roots) exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	want := fmt.Sprintf("memorai: no roots configured; add the folders that hold your repos to \"roots\" in %s/config.json\n", home)
	if errOut.String() != want {
		t.Errorf("stderr = %q, want %q", errOut.String(), want)
	}
	if out.String() != "" {
		t.Errorf("stdout = %q, want nothing", out.String())
	}
}

// TestUninitializedHomeRefuses: every command except init requires an
// initialized home — a home without config.json has never been init'd,
// so the command refuses and creates no memorai.db. Only init runs the
// inside-a-repo and phase-1 checks; refusing the uninitialized home at
// the open makes those checks unavoidable.
func TestUninitializedHomeRefuses(t *testing.T) {
	now := time.Now()
	home := t.TempDir() // an existing, empty, never-initialized dir
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "test"},
		&out, &errOut, now)
	if rc == 0 {
		t.Fatalf("fact set in an uninitialized home exited 0, want non-zero: %s", out.String())
	}
	if !strings.Contains(errOut.String(), home+" is not initialized; run memorai init") {
		t.Fatalf("stderr %q does not carry the not-initialized error", errOut.String())
	}
	if _, err := os.Stat(filepath.Join(home, "memorai.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("memorai.db was created in an uninitialized home (stat err = %v)", err)
	}
}

// TestInitWithRootsScans: the guided first run — init --roots sets
// the config's roots, runs the same scan as repos scan, and prints
// "found N repos:" followed by one line per repo.
func TestInitWithRootsScans(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	root := t.TempDir()
	newRepo(t, filepath.Join(root, "one"), map[string]string{"a.txt": "a\n"})
	newRepo(t, filepath.Join(root, "two"), map[string]string{"b.txt": "b\n"})

	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init", "--roots", root}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init --roots exited %d: %s%s", rc, out.String(), errOut.String())
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Roots) != 1 || cfg.Roots[0] != root {
		t.Errorf("config roots = %v, want [%s]", cfg.Roots, root)
	}
	if !strings.Contains(out.String(), "found 2 repos:") {
		t.Errorf("stdout does not carry \"found 2 repos:\":\n%s", out.String())
	}
	d := openDB(t, home)
	loaded, err := repos.Load(d)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	if len(loaded) != 2 {
		t.Errorf("repos.Load has %d entries, want 2", len(loaded))
	}
}

// TestInitNoTTYUnchanged: without --roots and without a TTY, init
// behaves exactly as before the guided first run: it creates the
// default home and prints nothing, and an already initialized home
// is left byte-identical.
func TestInitNoTTYUnchanged(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)

	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if out.String() != "" || errOut.String() != "" {
		t.Errorf("init (no TTY, no --roots) printed output:\nstdout: %q\nstderr: %q",
			out.String(), errOut.String())
	}
	cfgData, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	// The written config equals what plain store.Init (today's
	// init) writes into a reference home.
	ref := t.TempDir()
	if err := store.Init(ref); err != nil {
		t.Fatalf("reference store.Init: %v", err)
	}
	refData, err := os.ReadFile(filepath.Join(ref, "config.json"))
	if err != nil {
		t.Fatalf("read the reference config.json: %v", err)
	}
	if !bytes.Equal(cfgData, refData) {
		t.Errorf("config differs from today's init:\n--- new ---\n%s\n--- reference ---\n%s",
			cfgData, refData)
	}

	// An already initialized home is unchanged: silent, exit 0, the
	// config byte-identical.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("second init exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if out.String() != "" || errOut.String() != "" {
		t.Errorf("second init printed output:\nstdout: %q\nstderr: %q",
			out.String(), errOut.String())
	}
	after, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatalf("read config.json after the second init: %v", err)
	}
	if !bytes.Equal(after, cfgData) {
		t.Errorf("the second init changed config.json")
	}
}

// TestInitRootsMissingFolder: init --roots over a folder that does
// not exist refuses with an error naming the folder and writes no
// config — a refused init leaves the disk exactly as it was.
func TestInitRootsMissingFolder(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)

	var out, errOut bytes.Buffer
	rc := cli.Run([]string{"init", "--roots", "/nonexistent"}, &out, &errOut, now)
	if rc == 0 {
		t.Fatalf("init --roots /nonexistent exited 0: %s", out.String())
	}
	if !strings.Contains(errOut.String(), "/nonexistent") {
		t.Errorf("stderr does not name the missing folder: %q", errOut.String())
	}
	if _, err := os.Stat(filepath.Join(home, "config.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("config.json was written for a missing root (stat err = %v)", err)
	}
}

// TestInitRootsRelativeStoredAbsolute: a relative root ("--roots .")
// is stored as the absolute folder it named, so a later scan from
// another working directory still walks the same folder.
func TestInitRootsRelativeStoredAbsolute(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	dir := t.TempDir()
	t.Chdir(dir)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init", "--roots", "."}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init --roots . exited %d: %s", rc, errOut.String())
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Roots) != 1 || cfg.Roots[0] != dir {
		t.Fatalf("roots = %q, want [%q]", cfg.Roots, dir)
	}
}

// TestInitRootsRefusesSymlink: the scan never follows a symlink, a
// root included, so a symlinked root would scan nothing. init refuses
// it before anything is written and names the folder it points to.
func TestInitRootsRefusesSymlink(t *testing.T) {
	now := time.Now()
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("MEMORAI_HOME", home)
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "code")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	rc := cli.Run([]string{"init", "--roots", link}, &out, &errOut, now)
	if rc == 0 {
		t.Fatalf("init --roots <symlink> exited 0: %s", out.String())
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "symlink") || !strings.Contains(errOut.String(), resolved) {
		t.Errorf("stderr = %q, want it to say symlink and name %s", errOut.String(), resolved)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the home was created for a refused root (stat err = %v)", err)
	}
}

// TestInitRootsRefusesSymlinkSpellings (v1, re-review): a trailing
// slash or dot makes Lstat follow the link, yet the scan cleans the
// path and skips the symlink: every spelling of a symlinked root is
// refused.
func TestInitRootsRefusesSymlinkSpellings(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "code")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, spelling := range []string{link + "/", link + "/."} {
		t.Run(spelling, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			t.Setenv("MEMORAI_HOME", home)
			var out, errOut bytes.Buffer
			if rc := cli.Run([]string{"init", "--roots", spelling}, &out, &errOut, time.Now()); rc == 0 {
				t.Fatalf("init --roots %s exited 0: %s", spelling, out.String())
			}
			if !strings.Contains(errOut.String(), "symlink") {
				t.Errorf("stderr = %q, want it to say symlink", errOut.String())
			}
		})
	}
}

// TestInitRootsTildeNameStoredAbsolute (v1, re-review): only "~" and
// "~/..." are the home; a relative folder whose name starts with ~ is
// a relative root like any other and is stored absolute.
func TestInitRootsTildeNameStoredAbsolute(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "~archive"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init", "--roots", "~archive"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("init --roots ~archive exited %d: %s", rc, errOut.String())
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "~archive"); len(cfg.Roots) != 1 || cfg.Roots[0] != want {
		t.Fatalf("roots = %q, want [%q]", cfg.Roots, want)
	}
}

// TestInitRootsKeepsInitializedHome: the guided first run is for a
// fresh home only. On an initialized home, init --roots is refused and
// the roots the user already has stay exactly as they were (spec: an
// already initialized home is unchanged).
func TestInitRootsKeepsInitializedHome(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	first, second := t.TempDir(), t.TempDir()
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init", "--roots", first}, &out, &errOut, now); rc != 0 {
		t.Fatalf("first init --roots exited %d: %s", rc, errOut.String())
	}
	before, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	rc := cli.Run([]string{"init", "--roots", second}, &out, &errOut, now)
	if rc == 0 {
		t.Fatalf("init --roots on an initialized home exited 0: %s", out.String())
	}
	if !strings.Contains(errOut.String(), "already initialized") {
		t.Errorf("stderr does not say the home is already initialized: %q", errOut.String())
	}
	after, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("config.json changed on a refused init --roots:\nbefore %s\nafter  %s", before, after)
	}
}

// TestFactGetMissingPrintsErrorOnce: the error the store packages
// return already carries the "memorai: " prefix, and the CLI prints
// its own — the text must appear exactly once, never doubled.
func TestFactGetMissingPrintsErrorOnce(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"fact", "get", "nope"}, &out, &errOut, now); rc == 0 {
		t.Fatalf("fact get (missing) exited 0, want non-zero")
	}
	if strings.Contains(errOut.String(), "memorai: memorai:") {
		t.Fatalf("stderr doubles the memorai prefix: %q", errOut.String())
	}
	lines := strings.Split(strings.TrimRight(errOut.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("stderr has %d lines, want exactly one: %q", len(lines), errOut.String())
	}
	if !strings.HasPrefix(lines[0], "memorai: no fact nope") {
		t.Fatalf("stderr line = %q, want it to start with \"memorai: no fact nope\"", lines[0])
	}
}

// TestUsageExitCodes: unknown commands and wrong argument counts are
// usage errors (exit 2) with usage on stderr.
func TestUsageExitCodes(t *testing.T) {
	now := time.Now()
	cases := [][]string{
		{},                        // no command
		{"bogus"},                 // unknown command
		{"fact", "set", "onlyid"}, // missing value
		{"fact", "set"},           // missing id and value
		{"fact", "nope"},          // unknown fact subcommand
		{"repos", "nope"},         // unknown repos subcommand
		{"approve"},               // missing id
	}
	for _, args := range cases {
		var out, errOut bytes.Buffer
		rc := cli.Run(args, &out, &errOut, now)
		if rc != 2 {
			t.Errorf("Run(%q) exited %d, want 2 (stderr: %s)", args, rc, errOut.String())
		}
	}
}

// withStdin points os.Stdin at content for the duration of the test,
// so a command that reads the pre-push stdin can be driven.
func withStdin(t *testing.T, content string) {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "stdin")
	mustWrite(t, tmp, content)
	f, err := os.Open(tmp)
	if err != nil {
		t.Fatalf("open stdin file: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old })
}

// TestGuardPushScansPushedCommits: guard --push reads git's pre-push
// lines, skips ref deletions, and scans the commits being pushed —
// so a secret removed only in the worktree still blocks the push, and
// the finding names the commit, not the worktree file.
func TestGuardPushScansPushedCommits(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	secret := "token: abcdef" + "123456"
	newRepo(t, repo, map[string]string{"notes.txt": "the port is " + secret + "\n"})
	// The destination remote (empty: the push would create its ref):
	// push mode reads its real state with git ls-remote.
	tmp := t.TempDir()
	runGit(t, tmp, "init", "--bare", "origin.git")
	runGit(t, repo, "remote", "add", "origin", filepath.Join(tmp, "origin.git"))
	// Remove the secret in the worktree only: HEAD still carries it,
	// which is exactly what a push would transfer.
	mustWrite(t, filepath.Join(repo, "notes.txt"), "the port is 8080\n")
	sha := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	zero := strings.Repeat("0", 40)
	withStdin(t,
		"refs/heads/main "+sha+" refs/heads/main "+zero+"\n"+
			"refs/heads/old "+zero+" refs/heads/old "+sha+"\n") // deletion: skipped

	out.Reset()
	errOut.Reset()
	rc := cli.Run([]string{"guard", "--push", "origin", repo}, &out, &errOut, now)
	if rc != 1 {
		t.Fatalf("guard --push exited %d, want 1 (findings): %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	if strings.Contains(s, secret) {
		t.Fatalf("guard --push printed the secret text: %s", s)
	}
	if !strings.Contains(s, sha[:7]+":notes.txt") {
		t.Fatalf("guard --push did not name the pushed commit's file: %s", s)
	}
	if !strings.Contains(s, "pem_private_key") && !strings.Contains(s, "assignment") {
		t.Fatalf("guard --push named no secret rule: %s", s)
	}

	// A repo whose pushed history is clean gets no findings.
	clean := filepath.Join(t.TempDir(), "clean")
	newRepo(t, clean, map[string]string{"notes.txt": "the port is 8080\n"})
	runGit(t, clean, "remote", "add", "origin", filepath.Join(tmp, "origin.git"))
	cleanSHA := strings.Fields(runGitOut(t, clean, "rev-parse", "HEAD"))[0]
	withStdin(t, "refs/heads/main "+cleanSHA+" refs/heads/main "+zero+"\n")
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", "--push", "origin", clean}, &out, &errOut, now); rc != 0 {
		t.Fatalf("guard --push on a clean range exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "no findings") {
		t.Fatalf("clean guard --push = %q, want no findings", out.String())
	}
}

// TestPushRangeUsesRemoteSHA: a non-zero remote sha means the ref
// exists on the destination, and the guard scans exactly
// <remote sha>..<local sha> — a secret in an older commit the
// destination already has is not reported, while a secret in a commit
// that is only on another remote is: the push sends it to the
// destination.
func TestPushRangeUsesRemoteSHA(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"notes.txt": "clean\n"})
	pem := "-----BEGIN " + "RSA PRIVATE KEY-----"
	tok := "token: abcdef" + "123456"

	// C1: a secret, pushed to origin (the destination).
	mustWrite(t, filepath.Join(repo, "sec1.txt"), tok+"\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "c1")
	c1 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	tmp := t.TempDir()
	runGit(t, tmp, "init", "--bare", "origin.git")
	runGit(t, repo, "remote", "add", "origin", filepath.Join(tmp, "origin.git"))
	runGit(t, repo, "push", "origin", "main")

	// P: a second secret, pushed only to priv.
	mustWrite(t, filepath.Join(repo, "sec2.txt"), pem+"\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "p")
	p := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	runGit(t, tmp, "init", "--bare", "priv.git")
	runGit(t, repo, "remote", "add", "priv", filepath.Join(tmp, "priv.git"))
	runGit(t, repo, "push", "priv", "main")

	// C2: a clean change on top, still local only.
	mustWrite(t, filepath.Join(repo, "notes.txt"), "cleaner\n")
	runGit(t, repo, "commit", "-am", "c2")
	c2 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]

	// Pushing to origin (whose main is c1): the range c1..c2 is
	// {p, c2} — p's secret is reported, c1's is not.
	withStdin(t, "refs/heads/main "+c2+" refs/heads/main "+c1+"\n")
	out.Reset()
	errOut.Reset()
	rc := cli.Run([]string{"guard", "--push", "origin", repo}, &out, &errOut, now)
	if rc != 1 {
		t.Fatalf("guard --push exited %d, want 1 (p's secret): %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	if strings.Contains(s, tok) || strings.Contains(s, pem) {
		t.Fatalf("guard --push printed the secret text: %s", s)
	}
	if !strings.Contains(s, p[:7]+":sec2.txt") {
		t.Fatalf("guard --push did not report the commit the destination lacks: %s", s)
	}
	if strings.Contains(s, c1[:7]+":") {
		t.Fatalf("guard --push reported a commit the destination already has: %s", s)
	}
	if strings.Contains(s, c2[:7]+":") {
		t.Fatalf("guard --push reported a clean commit in the range: %s", s)
	}
}

// TestPushNewBranchScansWhatRemoteLacks: an all-zero remote sha (a
// new ref on the destination) scans <local sha> minus what that
// destination already has — not minus every remote's refs: a commit
// that is only on another remote is scanned, because the push sends
// it to the destination.
func TestPushNewBranchScansWhatRemoteLacks(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"notes.txt": "clean\n"})
	pem := "-----BEGIN " + "RSA PRIVATE KEY-----"

	// P1: a secret, pushed only to priv.
	mustWrite(t, filepath.Join(repo, "sec.txt"), pem+"\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "p1")
	p1 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	tmp := t.TempDir()
	runGit(t, tmp, "init", "--bare", "priv.git")
	runGit(t, tmp, "init", "--bare", "pub.git")
	runGit(t, repo, "remote", "add", "priv", filepath.Join(tmp, "priv.git"))
	runGit(t, repo, "remote", "add", "pub", filepath.Join(tmp, "pub.git"))
	runGit(t, repo, "push", "priv", "main")
	// pub stays empty: the feature ref is new there.

	// F1: a clean change on top of p1, on branch feature.
	runGit(t, repo, "checkout", "-b", "feature")
	mustWrite(t, filepath.Join(repo, "notes.txt"), "cleaner\n")
	runGit(t, repo, "commit", "-am", "f1")
	f1 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]

	zero := strings.Repeat("0", 40)
	withStdin(t, "refs/heads/feature "+f1+" refs/heads/feature "+zero+"\n")
	out.Reset()
	errOut.Reset()
	rc := cli.Run([]string{"guard", "--push", "pub", repo}, &out, &errOut, now)
	if rc != 1 {
		t.Fatalf("guard --push exited %d, want 1 (p1's secret): %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	if strings.Contains(s, pem) {
		t.Fatalf("guard --push printed the secret text: %s", s)
	}
	if !strings.Contains(s, p1[:7]+":sec.txt") {
		t.Fatalf("guard --push skipped a commit the destination lacks (it is only on another remote): %s", s)
	}
}

// runGitOut runs git in dir and returns its trimmed output, failing
// the test on a non-zero exit.
func runGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// TestGuardSkipsOwnRepoName: guarding a repo must not flag every
// mention of the repo's own base name when the name enters the term
// list only as a derived term (the repo's tracked base name, a fact
// value); an explicit private term of the same name is kept (see
// TestGuardOwnNameKeepsExplicitTerm). The same derived term still
// flags a different repo.
func TestGuardSkipsOwnRepoName(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	own := filepath.Join(root, "blueorchid")
	newRepo(t, own, map[string]string{"notes.txt": "blueorchid ships tomorrow\n"})
	other := filepath.Join(root, "other")
	newRepo(t, other, map[string]string{"notes.txt": "about blueorchid\n"})

	// "blueorchid" also enters the term list as a fact value: a
	// second derived route into the same name.
	if rc := cli.Run([]string{"fact", "set", "site.city", "blueorchid",
		"--kind", "service", "--origin", "stated", "--evidence", "stated by the user"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}

	// Guarding blueorchid: the name "blueorchid" (repo base name AND
	// fact value, both derived) matches the repo's own name, so it is
	// skipped.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", own}, &out, &errOut, now); rc != 0 {
		t.Fatalf("guard on its own repo exited %d, want 0: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "no findings") {
		t.Fatalf("guard on its own repo = %q, want no findings", out.String())
	}

	// Guarding the other repo: the same term is a foreign name there
	// and is reported.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", other}, &out, &errOut, now); rc != 1 {
		t.Fatalf("guard on the other repo exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "blueorchid") {
		t.Fatalf("guard on the other repo did not flag the term: %s", out.String())
	}
}

// TestGuardDotEqualsAbsPath: "guard ." run from inside a repo and
// "guard <abs path>" give identical findings: the repo argument is
// resolved to an absolute, symlink-free path before the own-name
// check, so the repo's own name is skipped either way.
func TestGuardDotEqualsAbsPath(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	// The repo's directory is named like its registered name: the
	// name is a DERIVED term (the tracked repo's base name) and the
	// repo must not flag its own mentions; an explicit private term
	// of the same name would be kept (see
	// TestGuardOwnNameKeepsExplicitTerm). "carmine" is a foreign
	// term that both runs must report, so the findings are not
	// empty.
	repo := filepath.Join(root, "blueorchid")
	newRepo(t, repo, map[string]string{"notes.txt": "blueorchid and carmine ship tomorrow\n"})

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	cfg.PrivateTerms = []string{"carmine"}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}

	out.Reset()
	errOut.Reset()
	rcAbs := cli.Run([]string{"guard", abs}, &out, &errOut, now)
	absOut := out.String()

	// "guard ." from inside the repo: the same findings.
	t.Chdir(repo)
	out.Reset()
	errOut.Reset()
	rcDot := cli.Run([]string{"guard", "."}, &out, &errOut, now)
	dotOut := out.String()

	if rcAbs != rcDot {
		t.Fatalf("guard %s exited %d, guard . exited %d:\n%s\n%s", abs, rcAbs, rcDot, absOut, dotOut)
	}
	if absOut != dotOut {
		t.Fatalf("guard %s and guard . disagree:\nabs: %s\ndot: %s", abs, absOut, dotOut)
	}
	if rcAbs != 1 {
		t.Fatalf("guard exited %d, want 1 (the foreign term carmine): %s%s", rcAbs, absOut, errOut.String())
	}
	if !strings.Contains(absOut, "carmine") {
		t.Fatalf("guard did not flag the foreign term: %s", absOut)
	}
	for _, s := range []string{absOut, dotOut} {
		if strings.Contains(s, "blueorchid") {
			t.Fatalf("guard reported the repo's own name: %s", s)
		}
	}
}

// TestGuardIgnoreTerms: a word in guard_ignore_terms is not reported
// even when it is a fact value or a repo name (a public word the
// store happens to hold); the same word in private_terms is always
// reported — an explicit private term wins.
func TestGuardIgnoreTerms(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	newRepo(t, repo, map[string]string{"notes.txt": "home for the weekend\n"})
	// A second registered repo: its name is a derived term, ignored
	// like the fact value below.
	other := filepath.Join(root, "carmine")
	newRepo(t, other, map[string]string{"notes.txt": "carmine only\n"})

	// A fact whose value is the ignored word.
	if rc := cli.Run([]string{"fact", "set", "site.city", "home",
		"--kind", "service", "--origin", "stated", "--evidence", "stated by the user"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	cfg.GuardIgnoreTerms = []string{"home", "carmine"}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}

	// The fact value and the repo name are both ignored: no findings.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("guard with the ignore terms exited %d, want 0: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "no findings") {
		t.Fatalf("guard with the ignore terms = %q, want no findings", out.String())
	}

	// The same word in private_terms: an explicit private term wins.
	cfg.PrivateTerms = []string{"home"}
	writeConfigFile(t, home, cfg)
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", repo}, &out, &errOut, now); rc != 1 {
		t.Fatalf("guard with the private term exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "home") {
		t.Fatalf("guard did not flag the private term: %s", out.String())
	}
	if strings.Contains(out.String(), "carmine") {
		t.Fatalf("guard still reported the ignored repo name: %s", out.String())
	}
}

// TestGuardOwnNameKeepsExplicitTerm: the own-name filter (and the
// ignore filter) apply to derived terms only — a private_terms entry
// equal to the checkout folder name is still scanned and reported.
func TestGuardOwnNameKeepsExplicitTerm(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "blueorchid")
	newRepo(t, repo, map[string]string{"notes.txt": "blueorchid ships tomorrow\n"})

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	// The explicit private term equals the checkout folder name.
	cfg.PrivateTerms = []string{"blueorchid"}
	writeConfigFile(t, home, cfg)

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", repo}, &out, &errOut, now); rc != 1 {
		t.Fatalf("guard exited %d, want 1 (the explicit term equals the repo name): %s%s",
			rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "blueorchid") {
		t.Fatalf("guard did not report the explicit private term: %s", out.String())
	}
}

// TestGuardShortTermWarns: an explicit private term under the
// scanner's minimum is not silently dropped — exactly one stderr line
// reports it as ignored, and the scan result is unaffected.
func TestGuardShortTermWarns(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"notes.txt": "clean notes\n"})

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.PrivateTerms = []string{"abc"} // 3 chars: under the scanner's minimum
	writeConfigFile(t, home, cfg)

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("guard exited %d, want 0 (the short term is a warning, not a finding): %s%s",
			rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "no findings") {
		t.Fatalf("guard stdout = %q, want no findings", out.String())
	}
	warn := strings.TrimSpace(errOut.String())
	lines := strings.Split(warn, "\n")
	if len(lines) != 1 {
		t.Fatalf("guard stderr has %d lines, want exactly one warning line: %q", len(lines), warn)
	}
	if !strings.Contains(warn, "abc") || !strings.Contains(warn, "ignored") {
		t.Fatalf("guard stderr = %q, want the short term reported as ignored", warn)
	}
}

// TestGuardNestedPathUsesRoot: a nested path (<repo>/internal, or "."
// run from inside it) resolves to the git root, so it scans the same
// files — and gives the same findings — as the root itself.
func TestGuardNestedPathUsesRoot(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	// The term is in a ROOT file: a scan that stayed inside
	// internal/ would miss it.
	newRepo(t, repo, map[string]string{
		"notes.txt":          "the carmine plan\n",
		"internal/notes.txt": "clean\n",
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.PrivateTerms = []string{"carmine"}
	writeConfigFile(t, home, cfg)

	out.Reset()
	errOut.Reset()
	rcRoot := cli.Run([]string{"guard", repo}, &out, &errOut, now)
	rootOut := out.String()
	if rcRoot != 1 {
		t.Fatalf("guard on the root exited %d, want 1 (carmine): %s%s", rcRoot, rootOut, errOut.String())
	}
	if !strings.Contains(rootOut, "carmine") {
		t.Fatalf("guard on the root did not report the term: %s", rootOut)
	}

	// The nested path: identical findings.
	out.Reset()
	errOut.Reset()
	rcNested := cli.Run([]string{"guard", filepath.Join(repo, "internal")}, &out, &errOut, now)
	nestedOut := out.String()
	if rcNested != rcRoot || nestedOut != rootOut {
		t.Fatalf("guard <repo>/internal (rc %d) differs from guard <repo> (rc %d):\nnested: %s\nroot: %s",
			rcNested, rcRoot, nestedOut, rootOut)
	}

	// And "." run from inside the subdirectory: identical again.
	t.Chdir(filepath.Join(repo, "internal"))
	out.Reset()
	errOut.Reset()
	rcDot := cli.Run([]string{"guard", "."}, &out, &errOut, now)
	dotOut := out.String()
	if rcDot != rcRoot || dotOut != rootOut {
		t.Fatalf("guard . from inside internal/ (rc %d) differs from guard <repo> (rc %d):\ndot: %s\nroot: %s",
			rcDot, rcRoot, dotOut, rootOut)
	}
}

// TestPushUsesDestinationState: push mode verifies the range against
// the destination's REAL state (git ls-remote on its push URL), not
// the local tracking refs. A stale tracking ref and a remote whose
// pushurl differs from its fetch URL no longer hide commits the
// destination lacks; a destination ref absent from the local object
// store neither bounds the range nor fails the scan.
func TestPushUsesDestinationState(t *testing.T) {
	// The local history, in two stages so each subtest can push C1
	// to a fresh destination before C2 and C3 exist: C1 (a secret),
	// C2 (a secret), C3 (clean).
	startHistory := func(t *testing.T) (repo, c1 string) {
		t.Helper()
		repo = filepath.Join(t.TempDir(), "app")
		tok := "token: abcdef" + "123456"
		newRepo(t, repo, map[string]string{"notes.txt": "the port is " + tok + "\n"})
		return repo, strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	}
	finishHistory := func(t *testing.T, repo string) (c2, c3 string) {
		t.Helper()
		pem := "-----BEGIN " + "RSA PRIVATE KEY-----"
		mustWrite(t, filepath.Join(repo, "sec.txt"), pem+"\n")
		runGit(t, repo, "add", "-A")
		runGit(t, repo, "commit", "-m", "c2")
		c2 = strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
		mustWrite(t, filepath.Join(repo, "notes.txt"), "cleaner\n")
		runGit(t, repo, "commit", "-am", "c3")
		return c2, strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	}
	newHome := func(t *testing.T) (home string, now time.Time, out, errOut *bytes.Buffer) {
		t.Helper()
		setTestIdentity(t)
		now = time.Now()
		home = t.TempDir()
		t.Setenv("MEMORAI_HOME", home)
		out, errOut = &bytes.Buffer{}, &bytes.Buffer{}
		if rc := cli.Run([]string{"init"}, out, errOut, now); rc != 0 {
			t.Fatalf("init exited %d: %s", rc, errOut.String())
		}
		return home, now, out, errOut
	}

	t.Run("stale tracking ref", func(t *testing.T) {
		_, now, out, errOut := newHome(t)
		repo, c1 := startHistory(t)
		tmp := t.TempDir()
		dest := filepath.Join(tmp, "dest.git")
		runGit(t, tmp, "init", "--bare", "dest.git")
		runGit(t, repo, "remote", "add", "dest", dest)
		// The destination really has only C1 (the secret commit).
		runGit(t, repo, "push", dest, "main:refs/heads/main")
		c2, c3 := finishHistory(t, repo)
		// A destination ref the local object store does not have:
		// another repository's history, pushed to the destination as
		// its own branch.
		foreign := filepath.Join(t.TempDir(), "foreign")
		newRepo(t, foreign, map[string]string{"f.txt": "foreign clean\n"})
		runGit(t, foreign, "push", dest, "main:refs/heads/extra")
		// Stale the tracking ref: locally claim the destination has
		// C3 when it really has only C1.
		runGit(t, repo, "update-ref", "refs/remotes/dest/main", c3)
		// Push a new ref (feature = C3) at the destination.
		zero := strings.Repeat("0", 40)
		withStdin(t, "refs/heads/feature "+c3+" refs/heads/feature "+zero+"\n")
		out.Reset()
		errOut.Reset()
		rc := cli.Run([]string{"guard", "--push", "dest", repo}, out, errOut, now)
		if rc != 1 {
			t.Fatalf("guard --push exited %d, want 1 (C2's secret, which the destination lacks): %s%s",
				rc, out.String(), errOut.String())
		}
		s := out.String()
		if !strings.Contains(s, c2[:7]+":sec.txt") {
			t.Fatalf("guard --push did not report the commit the destination lacks: %s", s)
		}
		if strings.Contains(s, c1[:7]+":") {
			t.Fatalf("guard --push reported a commit the destination really has: %s", s)
		}
	})

	t.Run("pushurl differs from fetch url", func(t *testing.T) {
		_, now, out, errOut := newHome(t)
		repo, _ := startHistory(t)
		tmp := t.TempDir()
		priv := filepath.Join(tmp, "priv.git")
		pub := filepath.Join(tmp, "pub.git")
		runGit(t, tmp, "init", "--bare", "priv.git")
		runGit(t, tmp, "init", "--bare", "pub.git")
		// The fetch URL (priv) will carry the full history and the
		// tracking refs; the push URL (pub) is the real destination
		// and will have only C1.
		runGit(t, repo, "remote", "add", "origin", priv)
		runGit(t, repo, "remote", "set-url", "--push", "origin", pub)
		runGit(t, repo, "push", priv, "main:refs/heads/main")
		runGit(t, repo, "push", pub, "main:refs/heads/main")
		c2, c3 := finishHistory(t, repo)
		// The fetch URL now has the full history...
		runGit(t, repo, "push", priv, "main")
		runGit(t, repo, "fetch", "origin") // tracking ref: origin/main = C3
		// ...while the push URL really has only C1. Push a new ref
		// (feature = C3) to origin: it goes to pub, which lacks C2.
		zero := strings.Repeat("0", 40)
		withStdin(t, "refs/heads/feature "+c3+" refs/heads/feature "+zero+"\n")
		out.Reset()
		errOut.Reset()
		rc := cli.Run([]string{"guard", "--push", "origin", repo}, out, errOut, now)
		if rc != 1 {
			t.Fatalf("guard --push exited %d, want 1 (C2's secret, absent from the pushurl remote): %s%s",
				rc, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), c2[:7]+":sec.txt") {
			t.Fatalf("guard --push did not report the commit the pushurl destination lacks: %s", out.String())
		}
	})

	t.Run("several destination refs bound the range", func(t *testing.T) {
		// The destination has two branches, each with a secret
		// commit the push does not send. Every destination sha must
		// exclude its history: none may turn into a positive rev.
		_, now, out, errOut := newHome(t)
		repo := filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"notes.txt": "clean base\n"})
		tok := "token: abcdef" + "123456"
		for _, b := range []string{"a", "b"} {
			runGit(t, repo, "checkout", "-q", "-b", b, "main")
			mustWrite(t, filepath.Join(repo, b+".txt"), "the port is "+tok+"\n")
			runGit(t, repo, "add", "-A")
			runGit(t, repo, "commit", "-m", "secret on "+b)
		}
		tmp := t.TempDir()
		dest := filepath.Join(tmp, "dest.git")
		runGit(t, tmp, "init", "--bare", "dest.git")
		runGit(t, repo, "remote", "add", "dest", dest)
		runGit(t, repo, "push", dest, "a:refs/heads/a", "b:refs/heads/b")
		runGit(t, repo, "checkout", "-q", "-b", "feature", "main")
		mustWrite(t, filepath.Join(repo, "notes.txt"), "still clean\n")
		runGit(t, repo, "commit", "-am", "clean feature")
		feature := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
		zero := strings.Repeat("0", 40)
		withStdin(t, "refs/heads/feature "+feature+" refs/heads/feature "+zero+"\n")
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"guard", "--push", "dest", repo}, out, errOut, now); rc != 0 {
			t.Fatalf("guard --push exited %d, want 0 (the secrets are already at the destination): %s%s",
				rc, out.String(), errOut.String())
		}
	})

	t.Run("destination reachable only through system config", func(t *testing.T) {
		// The push reads the system git config (on macOS the
		// credential helper lives there); the guard's view of the
		// destination must too. Here a system-level insteadOf is the
		// only way to reach the destination.
		_, now, out, errOut := newHome(t)
		repo, _ := startHistory(t)
		tmp := t.TempDir()
		dest := filepath.Join(tmp, "dest.git")
		runGit(t, tmp, "init", "--bare", "dest.git")
		runGit(t, repo, "push", dest, "main:refs/heads/main")
		c2, c3 := finishHistory(t, repo)
		sys := filepath.Join(tmp, "gitconfig-system")
		mustWrite(t, sys, "[url \""+dest+"\"]\n\tinsteadOf = example-dest:\n")
		t.Setenv("GIT_CONFIG_SYSTEM", sys)
		runGit(t, repo, "remote", "add", "dest", "example-dest:")
		withStdin(t, "refs/heads/main "+c3+" refs/heads/main "+strings.Repeat("0", 40)+"\n")
		out.Reset()
		errOut.Reset()
		rc := cli.Run([]string{"guard", "--push", "dest", repo}, out, errOut, now)
		if rc != 1 || !strings.Contains(out.String(), c2[:7]+":sec.txt") {
			t.Fatalf("guard --push exited %d, want 1 with C2's secret (destination read via system config): %s%s",
				rc, out.String(), errOut.String())
		}
	})
}

// TestPushForceWithAbsentOldCommit: a force-push whose advertised old
// sha is not in the local object store does not fail the scan; the
// outgoing commits are still scanned (conservatively, from the
// roots the destination is known to have — here, none).
func TestPushForceWithAbsentOldCommit(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"notes.txt": "clean\n"})
	c1 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	tok := "token: abcdef" + "123456"
	mustWrite(t, filepath.Join(repo, "sec.txt"), tok+"\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "c2")
	c2 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]

	// The destination really holds a commit this repository has
	// never seen: a force-push advertises it as the old sha.
	foreign := filepath.Join(t.TempDir(), "foreign")
	newRepo(t, foreign, map[string]string{"f.txt": "foreign clean\n"})
	d1 := strings.Fields(runGitOut(t, foreign, "rev-parse", "HEAD"))[0]
	tmp := t.TempDir()
	dest := filepath.Join(tmp, "dest.git")
	runGit(t, tmp, "init", "--bare", "dest.git")
	runGit(t, repo, "remote", "add", "dest", dest)
	runGit(t, foreign, "push", dest, "main:refs/heads/main")

	// The force-push of main (C2) over the destination's foreign
	// head (D1): no error, C2's secret is found.
	withStdin(t, "refs/heads/main "+c2+" refs/heads/main "+d1+"\n")
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", "--push", "dest", repo}, &out, &errOut, now); rc != 1 {
		t.Fatalf("guard --push on the force-push exited %d, want 1 (C2's secret): %s%s",
			rc, out.String(), errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, c2[:7]+":sec.txt") {
		t.Fatalf("guard --push did not scan the outgoing commit: %s", s)
	}
	if strings.Contains(s, c1[:7]+":") && !strings.Contains(s, c2[:7]+":") {
		t.Fatalf("guard --push reported only the clean commit: %s", s)
	}

	// The same destination state with a clean history: no findings.
	runGit(t, repo, "branch", "clean", c1)
	withStdin(t, "refs/heads/clean "+c1+" refs/heads/clean "+d1+"\n")
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", "--push", "dest", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("guard --push on the clean history exited %d, want 0: %s%s",
			rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "no findings") {
		t.Fatalf("clean force-push = %q, want no findings", out.String())
	}
}

// TestPushTagAnnotation: pushing an annotated tag on a commit the
// destination already has transfers no commits — but the tag object
// (its annotation) still goes up, and a private term in it blocks
// the push.
func TestPushTagAnnotation(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"notes.txt": "clean\n"})
	c1 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	tmp := t.TempDir()
	dest := filepath.Join(tmp, "dest.git")
	runGit(t, tmp, "init", "--bare", "dest.git")
	runGit(t, repo, "remote", "add", "dest", dest)
	runGit(t, repo, "push", "dest", "main") // the destination has C1

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.PrivateTerms = []string{"blueorchid"}
	writeConfigFile(t, home, cfg)

	// v1: the annotation carries the private term.
	runGit(t, repo, "tag", "-a", "v1", "-m", "the blueorchid release", c1)
	tag1 := strings.Fields(runGitOut(t, repo, "rev-parse", "refs/tags/v1^{tag}"))[0]
	zero := strings.Repeat("0", 40)
	withStdin(t, "refs/tags/v1 "+tag1+" refs/tags/v1 "+zero+"\n")
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", "--push", "dest", repo}, &out, &errOut, now); rc != 1 {
		t.Fatalf("guard --push on the annotated tag exited %d, want 1 (the term in the annotation): %s%s",
			rc, out.String(), errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, ":tag") {
		t.Fatalf("guard --push did not report the tag object: %s", s)
	}
	if !strings.Contains(s, "blueorchid") {
		t.Fatalf("guard --push did not report the term in the tag annotation: %s", s)
	}

	// v2: a clean annotation does not block.
	runGit(t, repo, "tag", "-a", "v2", "-m", "release two", c1)
	tag2 := strings.Fields(runGitOut(t, repo, "rev-parse", "refs/tags/v2^{tag}"))[0]
	withStdin(t, "refs/tags/v2 "+tag2+" refs/tags/v2 "+zero+"\n")
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", "--push", "dest", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("guard --push on the clean tag exited %d, want 0: %s%s",
			rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "no findings") {
		t.Fatalf("clean tag = %q, want no findings", out.String())
	}
}

// TestPushPathAndRefNames: a private term in a pushed file path (a
// directory or file name) or in the pushed ref name is reported —
// names are published with the push, and they were never scanned.
func TestPushPathAndRefNames(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	repo := filepath.Join(t.TempDir(), "app")
	newRepo(t, repo, map[string]string{"notes.txt": "clean\n"})
	c1 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	// C2: the term is in the PATH only — the content is clean.
	mustWrite(t, filepath.Join(repo, "blueorchid", "notes.txt"), "clean content\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "c2")
	c2 := strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	// The term is also in the pushed branch name.
	runGit(t, repo, "branch", "blueorchid", c2)

	tmp := t.TempDir()
	dest := filepath.Join(tmp, "dest.git")
	runGit(t, tmp, "init", "--bare", "dest.git")
	runGit(t, repo, "remote", "add", "dest", dest)
	runGit(t, repo, "push", "dest", c1+":refs/heads/main") // the destination has C1 only

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.PrivateTerms = []string{"blueorchid"}
	writeConfigFile(t, home, cfg)

	withStdin(t, "refs/heads/blueorchid "+c2+" refs/heads/blueorchid "+c1+"\n")
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"guard", "--push", "dest", repo}, &out, &errOut, now); rc != 1 {
		t.Fatalf("guard --push exited %d, want 1 (the term in the path and the ref name): %s%s",
			rc, out.String(), errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, "blueorchid/notes.txt") {
		t.Fatalf("guard --push did not report the term in the pushed file path: %s", s)
	}
	if !strings.Contains(s, "refs/heads/blueorchid") {
		t.Fatalf("guard --push did not report the term in the pushed ref name: %s", s)
	}
}

// copyTree copies the file tree at src to dst (test setup only).
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
}

// historySurveyHome sets HOME to a fake user home holding copies of
// the three history fixture trees and MEMORAI_HOME to a fresh,
// initialized data home.
func historySurveyHome(t *testing.T) (home string, now time.Time) {
	t.Helper()
	now = time.Now()
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	for _, name := range []string{"claude", "codex", "qwen"} {
		copyTree(t, filepath.Join("..", "history", "testdata", name), filepath.Join(userHome, name))
	}
	home = t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	return home, now
}

// TestHistorySurveyCounts (design §7, pass 1): history survey reports
// per configured root the sessions found, parsed, incomplete, failed
// and skipped, the parsed turns per kind, the parsed sessions per
// origin, and one line per failed session — the file base name and
// the reason. Roots are printed as written in the config (their ~/
// form); a missing root is a line, not an error.
func TestHistorySurveyCounts(t *testing.T) {
	home, now := historySurveyHome(t)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{
		{Adapter: "claude-code", Root: "~/claude"},
		{Adapter: "codex", Root: "~/codex"},
		{Adapter: "qwen-code", Root: "~/qwen"},
		{Adapter: "qwen-code", Root: "~/missing"},
	}
	writeConfigFile(t, home, cfg)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"history", "survey"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("history survey exited %d: %s", rc, errOut.String())
	}
	want := `claude-code ~/claude: 6 sessions, 4 parsed, 1 incomplete, 2 failed, 0 skipped (symlink)
  turns: user 5, meta 4, assistant 4, tool_call 1, tool_result 1, summary 1
  origins: interactive 2, delegated 1, subagent 1
  failed badblock.jsonl: unknown block type "hologram" at line 1
  failed unknown.jsonl: unknown entry type "brand-new-type" at line 2
codex ~/codex: 5 sessions, 3 parsed, 0 incomplete, 2 failed, 0 skipped (symlink)
  turns: user 2, meta 9, assistant 1, tool_call 4, tool_result 3, summary 1
  origins: interactive 3, delegated 0, subagent 0
  failed rollout-badrole.jsonl: unknown role "oracle" at line 2
  failed rollout-unknown.jsonl: unknown entry type "response_item/brand-new-item" at line 3
qwen-code ~/qwen: 3 sessions, 1 parsed, 0 incomplete, 2 failed, 0 skipped (symlink)
  turns: user 1, meta 1, assistant 1, tool_call 1, tool_result 1, summary 0
  origins: interactive 1, delegated 0, subagent 0
  failed qpart.jsonl: unknown part at line 2
  failed qx.jsonl: unknown entry type "brand-new-type" at line 2
qwen-code ~/missing: not found
`
	if out.String() != want {
		t.Errorf("history survey output =\n%s\nwant:\n%s", out.String(), want)
	}
	if errOut.String() != "" {
		t.Errorf("history survey printed to stderr: %s", errOut.String())
	}
}

// TestHistorySurveyPrintsNoContent: the survey prints counts, adapter
// names, reasons and file base names only — no turn text from the
// fixtures may reach stdout or stderr.
func TestHistorySurveyPrintsNoContent(t *testing.T) {
	home, now := historySurveyHome(t)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{
		{Adapter: "claude-code", Root: "~/claude"},
		{Adapter: "codex", Root: "~/codex"},
		{Adapter: "qwen-code", Root: "~/qwen"},
	}
	writeConfigFile(t, home, cfg)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"history", "survey"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("history survey exited %d: %s", rc, errOut.String())
	}
	s := out.String() + errOut.String()
	for _, text := range []string{
		"hello qwen",
		"use port 8080",
		"let me run the tests",
		"build the project",
		"can you summarize the build log?",
		"the build log says the tests are green",
		"check the flaky test before rerunning",
		"summarize the repo",
		"check whether port 8080 is free",
		"port 8080 is free",
		"background task finished",
	} {
		if strings.Contains(s, text) {
			t.Errorf("survey output carries turn text %q:\n%s", text, s)
		}
	}
}

// TestDecisionCLIStoresAndSupersedes: a decision is stored directly by
// the user (S1); a changed decision that replaces an earlier one must
// say why it changed; the record history prints the chain, newest
// first.
func TestDecisionCLIStoresAndSupersedes(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"decision", "db.driver",
		"--question", "which sqlite driver?", "--choice", "modernc"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("decision (first) exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "stored: decision db.driver") {
		t.Fatalf("first decision output %q does not confirm the store", out.String())
	}

	// A changed decision without --why-changed is refused.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"decision", "db.driver",
		"--question", "which sqlite driver?", "--choice", "mattn"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("decision (changed, no why) exited %d, want 1: %s", rc, out.String())
	}
	if !strings.Contains(errOut.String(), "replaces an earlier one; say why it changed") {
		t.Fatalf("refusal %q does not name the missing reason", errOut.String())
	}

	// With the reason, the decision supersedes the earlier one.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"decision", "db.driver",
		"--question", "which sqlite driver?", "--choice", "mattn",
		"--why-changed", "cgo-free beats cgo"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("decision (changed) exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "stored: decision db.driver") {
		t.Fatalf("changed decision output %q does not confirm the store", out.String())
	}

	d := openDB(t, home)
	rows, err := records.History(d, "decision", "db.driver", "global")
	if err != nil {
		t.Fatalf("records.History: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("history has %d rows, want 2", len(rows))
	}
	if rows[0].Text != "mattn" || rows[0].Status != "stated-unverified" {
		t.Fatalf("newest row = %q %q, want mattn stated-unverified", rows[0].Text, rows[0].Status)
	}
	if rows[1].Text != "modernc" || rows[1].Status != "superseded" || rows[1].ValidTo == "" {
		t.Fatalf("older row = %q %q valid_to %q, want modernc superseded with valid_to",
			rows[1].Text, rows[1].Status, rows[1].ValidTo)
	}

	// The CLI history prints one line per row, newest first.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"record", "history", "decision", "db.driver"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("record history exited %d: %s", rc, errOut.String())
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("record history printed %d lines, want 2:\n%s", len(lines), out.String())
	}
	if !strings.HasSuffix(lines[0], "stated-unverified mattn") {
		t.Fatalf("newest line %q does not end with the current choice", lines[0])
	}
	if !strings.HasSuffix(lines[1], "superseded modernc") {
		t.Fatalf("older line %q does not end with the superseded choice", lines[1])
	}
}

// TestRetractCLI (phase 2, fixes D1): the user takes back an
// approved record — memorai retract <kind> <key> --reason <text> —
// the current row is retracted supersede-style, the reason in its
// why_changed, in one write with its audit event: the record leaves
// brief and query, record history still shows it, as retracted with
// the reason, and a second retract is refused.
func TestRetractCLI(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"rule", "style.tabs", "always use tabs in this project"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("rule exited %d: %s", rc, errOut.String())
	}

	// The rule is in brief and in query while it is current.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"brief"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("brief exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "always use tabs in this project") {
		t.Fatalf("brief does not carry the current rule:\n%s", out.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"query", "tabs"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("query exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "style.tabs") {
		t.Fatalf("query did not find the current rule:\n%s", out.String())
	}

	// --reason is required and non-empty.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"retract", "rule", "style.tabs"}, &out, &errOut, now); rc != 2 {
		t.Fatalf("retract without --reason exited %d, want 2 (usage): %s", rc, errOut.String())
	}

	// The retraction: the record leaves brief and query.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"retract", "rule", "style.tabs", "--reason", "wrong for this project"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("retract exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "retracted: rule style.tabs") {
		t.Fatalf("retract output %q does not confirm the retraction", out.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"brief"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("brief (after) exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), "always use tabs in this project") {
		t.Fatalf("brief still carries the retracted rule:\n%s", out.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"query", "tabs"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("query (after) exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), "style.tabs") {
		t.Fatalf("query still finds the retracted rule:\n%s", out.String())
	}

	// record history still shows it, as retracted with the reason.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"record", "history", "rule", "style.tabs"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("record history exited %d: %s", rc, errOut.String())
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("record history printed %d lines, want 1:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], "retracted always use tabs in this project") ||
		!strings.Contains(lines[0], "wrong for this project") {
		t.Fatalf("history line %q does not show the retraction with its reason", lines[0])
	}

	// The audit row is there, and a second retract is refused.
	d := openDB(t, home)
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM audit WHERE tbl='records' AND op='retract'`).Scan(&n); err != nil {
		t.Fatalf("audit count: %v", err)
	}
	if n != 1 {
		t.Fatalf("audit retract rows = %d, want 1", n)
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"retract", "rule", "style.tabs", "--reason", "again"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("second retract exited %d, want 1: %s", rc, out.String())
	}
	if !strings.Contains(errOut.String(), "no current rule style.tabs in global") {
		t.Fatalf("second retract error %q does not name the missing current row", errOut.String())
	}
}

// TestRuleWithRepoScope: --repo scopes a record to the repo's root
// commit id, so the same key can hold a global rule and a repo rule;
// the record is stored as the user's (S1) with the default CLI
// evidence summary.
func TestRuleWithRepoScope(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"rule", "style", "always use tabs", "--repo", repoPath},
		&out, &errOut, now); rc != 0 {
		t.Fatalf("rule --repo exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "stored: rule style") {
		t.Fatalf("rule output %q does not confirm the store", out.String())
	}
	id, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	d := openDB(t, home)
	r, err := records.Get(d, "rule", "style", "repo:"+id)
	if err != nil {
		t.Fatalf("records.Get (repo scope): %v", err)
	}
	if r.SourceClass != "S1" {
		t.Fatalf("rule source class = %q, want S1 (the user speaks at the CLI)", r.SourceClass)
	}
	if len(r.Evidence) != 1 || r.Evidence[0].Summary != "stated by the user at the CLI" {
		t.Fatalf("rule evidence = %+v, want one statement with the default CLI summary", r.Evidence)
	}
	if _, err := records.Get(d, "rule", "style", "global"); err == nil {
		t.Fatal("a global rule exists, want only the repo-scoped one")
	}
}

// TestRuleNamedRepoIsSeparateFromSiblingClone (design 2026-11-02,
// round 3): two repos that share a root commit (one started as a
// copy of the other, no remote) keep separate memory once the
// config's repo_names gives one of them a name: a rule stored with
// --repo on the named clone is in that clone's brief and not in the
// other clone's.
func TestRuleNamedRepoIsSeparateFromSiblingClone(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	root := filepath.Dir(repoPath)
	clone := filepath.Join(root, "app2")
	runGit(t, root, "clone", repoPath, clone)

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.RepoNames = map[string]string{clone: "app2"}
	writeConfigFile(t, home, cfg)

	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"rule", "style", "tabs in app2", "--repo", clone},
		&out, &errOut, now); rc != 0 {
		t.Fatalf("rule --repo (named clone) exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "stored: rule style") {
		t.Fatalf("rule output %q does not confirm the store", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"brief", "--repo", clone}, &out, &errOut, now); rc != 0 {
		t.Fatalf("brief --repo (named clone) exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "tabs in app2") {
		t.Fatalf("brief of the named clone does not carry its own rule:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"brief", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("brief --repo (other clone) exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), "tabs in app2") {
		t.Fatalf("brief of the other clone carries the named clone's rule (shared root commit leaked):\n%s", out.String())
	}
}

// TestApproveRecordItemFromCLI: a record proposal queued by an agent
// is decided by the user through memorai approve <target>-<n>, and an
// id whose target prefix is not the item's target is refused naming
// the item's target.
func TestApproveRecordItemFromCLI(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)

	it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
		Kind: "note", Key: "greeting", Scope: "global", Text: "say hi",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("review.ProposeRecord: %v", err)
	}
	id := "note-" + strconv.FormatInt(it.ID, 10)

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"pending"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("pending exited %d: %s", rc, errOut.String())
	}
	wantLine := fmt.Sprintf("note-%d greeting: say hi (proposed by mcp in global, guessed in session)", it.ID)
	if !strings.Contains(out.String(), wantLine) {
		t.Fatalf("pending did not list the record proposal:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"approve", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve %s exited %d: %s", id, rc, errOut.String())
	}
	if !strings.Contains(out.String(), "approved: "+id) {
		t.Fatalf("approve output %q does not confirm the approval", out.String())
	}
	r, err := records.Get(d, "note", "greeting", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if r.Text != "say hi" || r.SourceClass != "S3" {
		t.Fatalf("record = %q %q, want say hi S3 (the source class of the proposal is kept)", r.Text, r.SourceClass)
	}
	got, err := review.Get(d, it.ID)
	if err != nil {
		t.Fatalf("review.Get: %v", err)
	}
	if got.State != "approved" {
		t.Fatalf("item state = %q, want approved", got.State)
	}

	// An id whose target prefix is not the item's target is refused.
	out.Reset()
	errOut.Reset()
	wrong := "fact-" + strconv.FormatInt(it.ID, 10)
	if rc := cli.Run([]string{"show", wrong}, &out, &errOut, now); rc != 1 {
		t.Fatalf("show %s exited %d, want 1: %s", wrong, rc, out.String())
	}
	if want := fmt.Sprintf("memorai: %s is a note item", wrong); !strings.Contains(errOut.String(), want) {
		t.Fatalf("stderr %q does not name the item's target", errOut.String())
	}
}

// TestQueryAndBriefCLI: query and brief read global plus the repo of
// --repo — without it, the repo of the current directory if any,
// else global only — so a record stored for one repo stays out of a
// query for another, and the brief carries the rules, decisions and
// lessons with their citation.
func TestQueryAndBriefCLI(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer
	// A rule and a decision for the tracked repo, a global note, and
	// a note for a different repo: the last one is out of scope for
	// every read below.
	if rc := cli.Run([]string{"rule", "deploy.order", "deploy the API first", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("rule exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"decision", "db.driver", "--question", "which driver?",
		"--choice", "modernc", "--reason", "pure Go", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("decision exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"note", "handbook", "the shared handbook"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("note exited %d: %s", rc, errOut.String())
	}
	other := filepath.Join(t.TempDir(), "other")
	newRepo(t, other, map[string]string{"a.txt": "a\n"})
	if rc := cli.Run([]string{"note", "foreign", "only in the other repo", "--repo", other}, &out, &errOut, now); rc != 0 {
		t.Fatalf("note (foreign) exited %d: %s", rc, errOut.String())
	}

	// Query with --repo: the repo's decision comes back (the word
	// appears only in its choice), the foreign note does not.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"query", "modernc", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("query exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, "decision db.driver [repo:") {
		t.Fatalf("query did not return the repo's decision:\n%s", s)
	}
	if strings.Contains(s, "foreign") {
		t.Fatalf("query returned the other repo's note:\n%s", s)
	}
	// The exact key finds the global note; the repo's decision stays
	// out — without --repo the scopes are global plus the repo of
	// the current directory, not repoPath.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"query", "handbook"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("query (key) exited %d: %s", rc, errOut.String())
	}
	s = out.String()
	if !strings.Contains(s, "note handbook [global]") {
		t.Fatalf("query by exact key did not return the global note:\n%s", s)
	}
	if strings.Contains(s, "db.driver") {
		t.Fatalf("query without --repo found another repo's record:\n%s", s)
	}

	// The brief with --repo carries the rules and the decision, each
	// with its first evidence summary as the citation.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"brief", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("brief exited %d: %s", rc, errOut.String())
	}
	s = out.String()
	for _, want := range []string{
		"Rules",
		"deploy.order: deploy the API first [stated by the user at the CLI]",
		"Decisions",
		"db.driver: modernc [stated by the user at the CLI]",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("brief lacks %q:\n%s", want, s)
		}
	}
	// Usage errors.
	for _, args := range [][]string{{"query"}, {"brief", "x"}} {
		out.Reset()
		errOut.Reset()
		if rc := cli.Run(args, &out, &errOut, now); rc != 2 {
			t.Errorf("Run(%q) exited %d, want 2 (usage)", args, rc)
		}
	}
}

// TestQueryNoHits: a query that matches nothing says "no hits" on
// stdout and keeps exit code 0 — the same words as the MCP tool — so
// a person typing it can't tell "no match" from "broken".
func TestQueryNoHits(t *testing.T) {
	_, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"query", "zzqq-undefined-xyzzy"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("query (no match) exited %d, want 0: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "no hits") {
		t.Fatalf("query (no match) output %q, want it to say no hits", out.String())
	}
}

// TestSummaryNeedsYourEye: the summary lists the records and facts
// created or superseded in the window, one line each (from the audit
// table), and under "Needs your eye:" the open review items older
// than review_max_age_days — a queue that rots silently is a design
// §6 violation.
func TestSummaryNeedsYourEye(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	// A stored record and a fact: both land in the audit's window.
	if rc := cli.Run([]string{"note", "launch.plan", "launch on friday"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("note exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "the port is 8080"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}

	// An open review item from 30 days ago (the default age is 7)
	// and one from now: only the old one needs the eye.
	d := openDB(t, home)
	oldNow := now.Add(-30 * 24 * time.Hour)
	if _, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "old.key", Kind: "service", Value: "1", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed long ago"}},
	}, oldNow); err != nil {
		t.Fatalf("review.Propose (old): %v", err)
	}
	if _, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "new.key", Kind: "service", Value: "2", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed today"}},
	}, now); err != nil {
		t.Fatalf("review.Propose (new): %v", err)
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"summary"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("summary exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	// The window's changes, one line each.
	if !strings.Contains(s, "set note launch.plan: launch on friday") {
		t.Fatalf("summary lacks the stored note:\n%s", s)
	}
	if !strings.Contains(s, "set fact app.port: 8080") {
		t.Fatalf("summary lacks the set fact:\n%s", s)
	}
	// The old item is listed under "Needs your eye:", the new one is
	// not.
	if !strings.Contains(s, "Needs your eye:") {
		t.Fatalf("summary lacks the Needs your eye section:\n%s", s)
	}
	eye := s[strings.Index(s, "Needs your eye:"):]
	if !strings.Contains(eye, "old.key") {
		t.Fatalf("the old item is not listed under Needs your eye:\n%s", s)
	}
	if strings.Contains(eye, "new.key") {
		t.Fatalf("the young item is listed under Needs your eye:\n%s", s)
	}
}

// TestSummaryDecidedForYou: after the change lines and before
// "Needs your eye:", the summary reports every item decided in the
// window by someone other than the user — the reviewer agent — one
// line each: the id, the verb, the decider, the decision time, the
// item's line and the checked note, with the way to reverse. Items
// the user decided are the user's own and are not reported; with
// nothing decided for the user, the section is absent.
func TestSummaryDecidedForYou(t *testing.T) {
	home, _, now := mainEnv(t)
	d := openDB(t, home)

	codex, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "cache.ttl", Kind: "service", Value: "5m", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("review.Propose (codex): %v", err)
	}
	user, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "db.host", Kind: "service", Value: "db1", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("review.Propose (user): %v", err)
	}
	codex2, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "app.timeout", Kind: "service", Value: "30s", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now.Add(-3*time.Hour))
	if err != nil {
		t.Fatalf("review.Propose (codex reject): %v", err)
	}

	// Nothing decided yet: no section.
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"summary"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("summary (all open) exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), "Decided for you by the reviewer agent:") {
		t.Fatalf("summary with no one-decided items carries the decided section:\n%s", out.String())
	}

	decidedAt := now.Add(-30 * time.Minute)
	if err := review.Approve(d, "codex", "checked the notes", codex.ID, decidedAt); err != nil {
		t.Fatalf("review.Approve (codex): %v", err)
	}
	if err := review.Approve(d, "user", "verified at the terminal", user.ID, now.Add(-20*time.Minute)); err != nil {
		t.Fatalf("review.Approve (user): %v", err)
	}
	if err := review.Reject(d, "codex", "no evidence for the value", codex2.ID, now.Add(-10*time.Minute)); err != nil {
		t.Fatalf("review.Reject (codex): %v", err)
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"summary"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("summary exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	header := "Decided for you by the reviewer agent:"
	if !strings.Contains(s, header) {
		t.Fatalf("summary lacks the decided section:\n%s", s)
	}
	// The section sits after the change lines; "Needs your eye:"
	// now precedes it, so nothing follows to cut — the doctor line
	// is the last line and carries no item id.
	dec := s[strings.Index(s, header):]
	// The approved item: the id, the verb, the decider, the decision
	// time (UTC RFC3339, as stored), the item's line, the checked
	// note.
	wantID := "fact-" + strconv.FormatInt(codex.ID, 10)
	if !strings.Contains(dec, wantID+" approved by codex") {
		t.Fatalf("decided section lacks the approved line:\n%s", dec)
	}
	if !strings.Contains(dec, "at "+decidedAt.UTC().Format(time.RFC3339)+":") {
		t.Fatalf("decided section lacks the stored decision time:\n%s", dec)
	}
	if !strings.Contains(dec, "cache.ttl = 5m (proposed by an agent, guessed in session)") {
		t.Fatalf("decided section lacks the item's line:\n%s", dec)
	}
	if !strings.Contains(dec, "— checked: checked the notes") {
		t.Fatalf("decided section lacks the checked note:\n%s", dec)
	}
	// The rejected item: the verb switches, the note is the reason.
	if !strings.Contains(dec, "fact-"+strconv.FormatInt(codex2.ID, 10)+" rejected by codex") {
		t.Fatalf("decided section lacks the rejected line:\n%s", dec)
	}
	if !strings.Contains(dec, "— checked: no evidence for the value") {
		t.Fatalf("decided section lacks the rejection note:\n%s", dec)
	}
	// The user's own decision is not reported as decided for the user.
	if strings.Contains(dec, "db.host") {
		t.Fatalf("the user-decided item is listed under the decided section:\n%s", dec)
	}
	// The way to reverse: the undo (phase 4, task 4). The section
	// lists an approval (the codex one), so the closing line is
	// there (phase 4, review round 2, D9).
	wantReverse := `To reverse an approval: memorai undo <id> --reason "<why>"`
	if !strings.Contains(s, wantReverse) {
		t.Fatalf("summary lacks the reversal line:\n%s", s)
	}

	// A section of rejections alone has nothing to reverse: no
	// closing line (phase 4, review round 2, D9).
	t.Run("rejections only", func(t *testing.T) {
		home2 := t.TempDir()
		t.Setenv("MEMORAI_HOME", home2)
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("init exited %d: %s", rc, errOut.String())
		}
		d2 := openDB(t, home2)
		it, err := review.Propose(d2, store.Config{}, "mcp", facts.Fact{
			Key: "only.rejected", Kind: "service", Value: "1", SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
		}, now.Add(-time.Hour))
		if err != nil {
			t.Fatalf("review.Propose: %v", err)
		}
		if err := review.Reject(d2, "codex", "no evidence for the value", it.ID, now.Add(-30*time.Minute)); err != nil {
			t.Fatalf("review.Reject: %v", err)
		}
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"summary"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("summary exited %d: %s", rc, errOut.String())
		}
		s := out.String()
		if !strings.Contains(s, "Decided for you by the reviewer agent:") {
			t.Fatalf("summary lacks the decided section:\n%s", s)
		}
		if strings.Contains(s, wantReverse) {
			t.Fatalf("a section of rejections alone carries the approval closing line:\n%s", s)
		}
	})
}

// resolvedBinary is the absolute path of the running test binary,
// symlinks resolved — the same resolution memorai setup applies to
// the running memorai binary, so the expected registration is built
// from it.
func resolvedBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return resolved
}

// setupOutput runs memorai setup <agent> and returns its stdout,
// failing the test unless the command exits 0.
func setupOutput(t *testing.T, agent string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"setup", agent}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup %s exited %d, want 0: %s", agent, rc, errOut.String())
	}
	return out.String()
}

// TestSetupClaudeCode: setup prints the claude-code registration with
// the absolute path of the running binary (symlinks resolved) and the
// startup snippet for its global instruction file — it prints, never
// writes (design §3).
func TestSetupClaudeCode(t *testing.T) {
	bin := resolvedBinary(t)
	s := setupOutput(t, "claude-code")
	for _, want := range []string{
		"claude mcp add -s user memorai -- " + bin + " mcp",
		"~/.claude/CLAUDE.md",
		recall.Preamble,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("setup claude-code output lacks %q:\n%s", want, s)
		}
	}
}

// TestSetupCodex: same for codex — its registration, the
// instruction file it adds the snippet to, and the config entries
// that let codex exec decide the review items unattended: one
// approval section per memorAI tool the reviewer may call (without
// them codex exec refuses every MCP tool call) and the reviewer
// agent's client name for the data home's config.
func TestSetupCodex(t *testing.T) {
	bin := resolvedBinary(t)
	s := setupOutput(t, "codex")
	for _, want := range []string{
		"codex mcp add memorai -- " + bin + " mcp",
		"~/.codex/AGENTS.md",
		recall.Preamble,
		"To let Codex review unattended (codex exec), add this to ~/.codex/config.toml:",
		`and set "reviewer_agent": "codex-mcp-client" in <MEMORAI_HOME>/config.json`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("setup codex output lacks %q:\n%s", want, s)
		}
	}
	// Every tool the reviewer agent may call gets its own approval
	// section — codex exec approves nothing by itself.
	for _, tool := range []string{
		"memorai_brief", "memorai_query", "memorai_review_next",
		"memorai_review_show", "memorai_review_approve", "memorai_review_reject",
	} {
		section := "[mcp_servers.memorai.tools." + tool + "]\napproval_mode = \"approve\""
		if !strings.Contains(s, section) {
			t.Errorf("setup codex output lacks the approval section for %s:\n%s", tool, s)
		}
	}
}

// TestSetupQwenCode: same for qwen-code.
func TestSetupQwenCode(t *testing.T) {
	bin := resolvedBinary(t)
	s := setupOutput(t, "qwen-code")
	for _, want := range []string{
		"qwen mcp add -s user memorai " + bin + " mcp",
		"~/.qwen/QWEN.md",
		recall.Preamble,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("setup qwen-code output lacks %q:\n%s", want, s)
		}
	}
}

// TestSetupUnknownAgent: an agent outside the three is a usage error
// (exit 2) that lists the three, and setup without an agent is a
// usage error too.
func TestSetupUnknownAgent(t *testing.T) {
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"setup", "aider"}, &out, &errOut, time.Now()); rc != 2 {
		t.Fatalf("setup aider exited %d, want 2 (usage): %s%s", rc, out.String(), errOut.String())
	}
	for _, want := range []string{"claude-code", "codex", "qwen-code"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("usage error %q does not list %s", errOut.String(), want)
		}
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"setup"}, &out, &errOut, time.Now()); rc != 2 {
		t.Fatalf("setup (no agent) exited %d, want 2 (usage): %s", rc, errOut.String())
	}
}

// TestUnattendedCLI: memorai unattended until <HH:MM> switches the
// mode on at the next occurrence of the wall-clock time — today when
// it is later, tomorrow when it already passed today — and prints it;
// memorai unattended off switches it off; memorai unattended prints
// the state (off when absent or expired); a malformed time is a usage
// error, exit 2. Only the CLI exposes the mode (design §6).
func TestUnattendedCLI(t *testing.T) {
	loc := time.FixedZone("TestTZ", 0)
	now := time.Date(2026, 11, 16, 10, 0, 0, 0, loc)
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	d := openDB(t, home)
	const onLine = "unattended until %s (local); the reviewer agent may decide review items until then"

	// A later wall-clock time: today.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"unattended", "until", "23:00"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("unattended until exited %d: %s", rc, errOut.String())
	}
	if want := fmt.Sprintf(onLine, "2026-11-16 23:00") + "\n"; out.String() != want {
		t.Fatalf("unattended until output = %q, want %q", out.String(), want)
	}
	until, on, err := review.Unattended(d, now)
	if err != nil || !on || !until.Equal(time.Date(2026, 11, 16, 23, 0, 0, 0, loc)) {
		t.Fatalf("Unattended = %v %v, want 2026-11-16 23:00 on (err %v)", until, on, err)
	}
	// No argument prints the state.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"unattended"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("unattended exited %d: %s", rc, errOut.String())
	}
	if want := fmt.Sprintf(onLine, "2026-11-16 23:00") + "\n"; out.String() != want {
		t.Fatalf("unattended state output = %q, want %q", out.String(), want)
	}
	// An already-passed wall-clock time: tomorrow.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"unattended", "until", "08:00"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("unattended until 08:00 exited %d: %s", rc, errOut.String())
	}
	if want := fmt.Sprintf(onLine, "2026-11-17 08:00") + "\n"; out.String() != want {
		t.Fatalf("unattended until 08:00 output = %q, want %q (tomorrow)", out.String(), want)
	}
	// off switches the mode off.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"unattended", "off"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("unattended off exited %d: %s", rc, errOut.String())
	}
	if out.String() != "unattended: off\n" {
		t.Fatalf("unattended off output = %q, want \"unattended: off\"", out.String())
	}
	if _, on, err := review.Unattended(d, now); err != nil || on {
		t.Fatalf("Unattended = %v %v after off, want off", on, err)
	}
	// The state prints off when the key is absent.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"unattended"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("unattended (absent) exited %d: %s", rc, errOut.String())
	}
	if out.String() != "unattended: off\n" {
		t.Fatalf("unattended (absent) output = %q, want \"unattended: off\"", out.String())
	}
	// A malformed time is a usage error, exit 2, and changes nothing.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"unattended", "until", "25:00"}, &out, &errOut, now); rc != 2 {
		t.Fatalf("unattended until 25:00 exited %d, want 2 (usage): %s%s", rc, out.String(), errOut.String())
	}
	if _, on, err := review.Unattended(d, now); err != nil || on {
		t.Fatalf("a malformed time changed the mode: %v %v", on, err)
	}
	// Unknown subcommands are usage errors too.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"unattended", "maybe"}, &out, &errOut, now); rc != 2 {
		t.Fatalf("unattended maybe exited %d, want 2 (usage): %s%s", rc, out.String(), errOut.String())
	}
}

// TestBackfillAndCoverageCLI (design §7, phase 2 task 2): before a
// backfill has run, coverage says so; backfill prints one line per
// counter over the configured roots (a missing root is not an
// error); coverage then summarises the table and ends with the
// verdict — "cannot prove complete" while a session failed to read.
func TestBackfillAndCoverageCLI(t *testing.T) {
	home, now := historySurveyHome(t)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{
		{Adapter: "claude-code", Root: "~/claude"},
		{Adapter: "codex", Root: "~/codex"},
		{Adapter: "qwen-code", Root: "~/qwen"},
		{Adapter: "qwen-code", Root: "~/missing"},
	}
	writeConfigFile(t, home, cfg)

	var out, errOut bytes.Buffer

	// No backfill has run: an empty table and the verdict that says
	// so.
	if rc := cli.Run([]string{"coverage"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("coverage exited %d: %s", rc, errOut.String())
	}
	want := `coverage: 0 sources
  dropped: certain 0, uncertain 0
coverage: cannot prove complete: no backfill has run yet
`
	if out.String() != want {
		t.Errorf("coverage before a run =\n%s\nwant:\n%s", out.String(), want)
	}
	if errOut.String() != "" {
		t.Errorf("coverage printed to stderr: %s", errOut.String())
	}

	// The run: one line per counter; the missing root is
	// conclusively empty, so it is not a root error. The nine
	// default file patterns (three instruction, six memory) match
	// nothing under the test home: nine no-match rows — a visible
	// hole, never silently absent (task 4).
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("backfill exited %d: %s", rc, errOut.String())
	}
	// The claude fixture's s1.jsonl and tail.jsonl share one session
	// id: the longer file (s1.jsonl) is the winner, the shorter
	// (tail.jsonl) is a duplicate — counted, not written — so parsed
	// drops by one versus distinct files and duplicates is 1.
	want = `backfill: sources 23
backfill: parsed 5
backfill: skipped 11
backfill: failed 6
backfill: pending 0
backfill: duplicates 1
backfill: candidates 0
backfill: dropped certain 0
backfill: dropped uncertain 0
`
	if out.String() != want {
		t.Errorf("backfill output =\n%s\nwant:\n%s", out.String(), want)
	}
	if errOut.String() != "" {
		t.Errorf("backfill printed to stderr: %s", errOut.String())
	}

	// The summary ends with the verdict: the sessions that failed to
	// read keep the coverage from being complete. It carries the
	// nine no-match file rows of the default patterns (task 4).
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"coverage"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("coverage exited %d: %s", rc, errOut.String())
	}
	// The summary is unchanged in its per-state counts (the winner's
	// row is still one parsed row) but gains the duplicates line: the
	// shorter file that shares a session id with the longer one.
	want = `coverage: 22 sources
  by kind: file 9, session 13
  by adapter: claude-code 5, codex 5, qwen-code 3
  by state: failed 6, parsed 5, skipped 11
  reasons: delegated 1, no match 9, subagent 1, unknown block type "hologram" at line 1 1, unknown entry type "brand-new-type" at line 2 2, unknown entry type "response_item/brand-new-item" at line 3 1, unknown part at line 2 1, unknown role "oracle" at line 2 1
  duplicates: 1 file(s) share a session id with a longer file (the longest is used)
  dropped: certain 0, uncertain 0
  pass 2: summarized 0, failed 0, skipped 0
    pass 2: eligible, not yet done: 5
coverage: cannot prove complete: 6 source(s) failed to read
`
	if out.String() != want {
		t.Errorf("coverage output =\n%s\nwant:\n%s", out.String(), want)
	}
	if errOut.String() != "" {
		t.Errorf("coverage printed to stderr: %s", errOut.String())
	}

	// Usage errors, exit 2, for both commands.
	for _, args := range [][]string{
		{"backfill", "--max", "-1"},
		{"backfill", "extra"},
		{"coverage", "extra"},
	} {
		out.Reset()
		errOut.Reset()
		if rc := cli.Run(args, &out, &errOut, now); rc != 2 {
			t.Errorf("Run(%q) exited %d, want 2 (usage): %s%s", args, rc, out.String(), errOut.String())
		}
	}
}

// TestMineCLI (design §7 pass 2, phase 3 task 3): with the model
// block disabled (the default) `mine` prints the exact hint on stdout
// and exits 1, sending nothing; `mine pause` / `mine resume` set and
// clear the pause, each printing one line with the new state; usage
// errors exit 2.
func TestMineCLI(t *testing.T) {
	home, _ := historySurveyHome(t)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
	writeConfigFile(t, home, cfg)
	var out, errOut bytes.Buffer

	// Off by default: the exact hint, on stdout, exit 1, nothing sent.
	if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 1 {
		t.Fatalf("mine exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	want := "mining is off: run memorai setup model, or set model.enabled with model.base_url and model.model, or with model.agent, in config.json\n"
	if out.String() != want {
		t.Errorf("mine off output = %q, want %q", out.String(), want)
	}
	if errOut.String() != "" {
		t.Errorf("mine printed to stderr: %s", errOut.String())
	}

	// Pause and resume: one line each with the new state.
	for _, tc := range []struct{ sub, want string }{
		{"pause", "mine: paused\n"},
		{"resume", "mine: resumed\n"},
	} {
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"mine", tc.sub}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine %s exited %d: %s", tc.sub, rc, errOut.String())
		}
		if out.String() != tc.want {
			t.Errorf("mine %s output = %q, want %q", tc.sub, out.String(), tc.want)
		}
		if errOut.String() != "" {
			t.Errorf("mine %s printed to stderr: %s", tc.sub, errOut.String())
		}
	}

	// Usage errors exit 2.
	for _, args := range [][]string{
		{"mine", "extra"},
		{"mine", "--max", "-1"},
		{"mine", "--until", "25:00"},
		{"mine", "pause", "extra"},
	} {
		out.Reset()
		errOut.Reset()
		if rc := cli.Run(args, &out, &errOut, time.Now()); rc != 2 {
			t.Errorf("Run(%q) exited %d, want 2 (usage): %s%s", args, rc, out.String(), errOut.String())
		}
	}
}

// TestMineCLIRun (design §7 pass 2, phase 3 task 3): with an enabled
// model block pointing at a fake local server, `mine` over the
// backfilled fixture sends every interactive session's windows,
// prints one line per counter — never chat text — and the server's
// own count matches the report.
func TestMineCLIRun(t *testing.T) {
	home, now := historySurveyHome(t)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	// The fake local model: one valid answer to every request, a
	// window summary citing line 1 (present in every window) and no
	// items. The same body parses as a merge answer.
	const body = `{"choices":[{"message":{"content":"{\"summary\":\"They wanted a fix and chose sqlite\",\"summary_lines\":[1],\"items\":[]}"}}]}`
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
	cfg.Model = store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "test",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	writeConfigFile(t, home, cfg)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("backfill exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
	}
	// Every line is a counter line or a stop reason: never chat text.
	for _, l := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		if !strings.HasPrefix(l, "mine: ") && !strings.HasPrefix(l, "stopped: ") {
			t.Errorf("mine output line is not a counter line: %q", l)
		}
	}
	counter := func(name string) int {
		for _, l := range strings.Split(out.String(), "\n") {
			if v, ok := strings.CutPrefix(l, "mine: "+name+" "); ok {
				n, err := strconv.Atoi(v)
				if err != nil {
					t.Fatalf("mine %q line does not carry a number: %q", name, l)
				}
				return n
			}
		}
		t.Fatalf("mine output lacks the %q counter:\n%s", name, out.String())
		return 0
	}
	if b := counter("batch"); b != 1 {
		t.Errorf("batch = %d, want 1 (the first run that sent requests)", b)
	}
	reqs := counter("requests")
	if reqs == 0 {
		t.Errorf("mine sent no requests:\n%s", out.String())
	}
	if got := atomic.LoadInt32(&requests); int(got) != reqs {
		t.Errorf("server saw %d requests, the report says %d", got, reqs)
	}
	if s := counter("summarized"); s == 0 {
		t.Errorf("nothing was summarized:\n%s", out.String())
	}
	if errOut.String() != "" {
		t.Errorf("mine printed to stderr: %s", errOut.String())
	}
}

// TestMineExitStatus (finding 7): mine's exit status. A run exits 1
// when a session failed — the other sessions' summaries are stored,
// the counters print, one line `mine: <n> sessions failed` goes to
// stderr — and a model stop exits 1 the same way. A run that
// finished, or stopped on a planned reason (the --max cap, the
// pause), exits 0 with stderr clean.
func TestMineExitStatus(t *testing.T) {
	// Two synthetic interactive sessions in the fixture's claude
	// root, one user turn each, distinct markers; when refuseMarker
	// is set, the server answers 503 the requests carrying it.
	// Returns the data home and the server's request count.
	setup := func(t *testing.T, refuseMarker string) (string, *int32) {
		t.Helper()
		home, now := historySurveyHome(t)
		root := filepath.Join(os.Getenv("HOME"), "claude")
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("read the claude root: %v", err)
		}
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				t.Fatalf("clear the claude root: %v", err)
			}
		}
		line := func(sid, uuid, ts, text string) string {
			return fmt.Sprintf(
				`{"type":"user","sessionId":%q,"uuid":%q,"parentUuid":"","timestamp":%q,`+
					`"cwd":"/tmp/proj","gitBranch":"main","version":"2.1.325",`+
					`"message":{"role":"user","content":%q}}`, sid, uuid, ts, text)
		}
		for name, body := range map[string]string{
			"m1.jsonl": line(strings.Repeat("a", 32), "11111111-0000-4000-8000-000000000001",
				"2026-01-02T09:00:00.000Z", "marker-one fix the parser please"),
			"m2.jsonl": line(strings.Repeat("b", 32), "11111111-0000-4000-8000-000000000002",
				"2026-01-02T09:00:00.000Z", "marker-two fix the parser please"),
		} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(body+"\n"), 0o644); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
		cfg, err := store.LoadConfig(home)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&requests, 1)
			if refuseMarker != "" {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read the model request: %v", err)
				} else if strings.Contains(string(data), refuseMarker) {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"summary\":\"They wanted a parser fix and chose sqlite\",\"summary_lines\":[1],\"items\":[]}"}}]}`)
		}))
		t.Cleanup(srv.Close)
		cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
		cfg.Model = store.ModelConfig{
			Enabled: true, BaseURL: srv.URL, Model: "test",
			TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
		}
		writeConfigFile(t, home, cfg)
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("backfill exited %d: %s", rc, errOut.String())
		}
		return home, &requests
	}
	counter := func(t *testing.T, out *bytes.Buffer, name string) int {
		t.Helper()
		for _, l := range strings.Split(out.String(), "\n") {
			if v, ok := strings.CutPrefix(l, "mine: "+name+" "); ok {
				n, err := strconv.Atoi(v)
				if err != nil {
					t.Fatalf("mine %q line does not carry a number: %q", name, l)
				}
				return n
			}
		}
		t.Fatalf("mine output lacks the %q counter:\n%s", name, out.String())
		return 0
	}

	t.Run("a failed session exits 1", func(t *testing.T) {
		_, requests := setup(t, "marker-two")
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 1 {
			t.Fatalf("mine exited %d, want 1 (one session failed):\n%s%s", rc, out.String(), errOut.String())
		}
		// The good session's summary is stored and the counters
		// print as today: failed 1, summarized 1.
		if f := counter(t, &out, "failed"); f != 1 {
			t.Errorf("failed = %d, want 1:\n%s", f, out.String())
		}
		if s := counter(t, &out, "summarized"); s != 1 {
			t.Errorf("summarized = %d, want 1 (the good session is still stored):\n%s", s, out.String())
		}
		if got := atomic.LoadInt32(requests); got != 2 {
			t.Errorf("server saw %d requests, want 2 (both sessions were sent)", got)
		}
		if errOut.String() != "mine: 1 sessions failed\n" {
			t.Errorf("stderr = %q, want mine: 1 sessions failed", errOut.String())
		}
	})

	t.Run("all answered exits 0", func(t *testing.T) {
		_, _ = setup(t, "")
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine exited %d, want 0:\n%s%s", rc, out.String(), errOut.String())
		}
		if s := counter(t, &out, "summarized"); s != 2 {
			t.Errorf("summarized = %d, want 2:\n%s", s, out.String())
		}
		if f := counter(t, &out, "failed"); f != 0 {
			t.Errorf("failed = %d, want 0:\n%s", f, out.String())
		}
		if errOut.String() != "" {
			t.Errorf("mine printed to stderr: %s", errOut.String())
		}
	})

	t.Run("the max cap is a planned stop, exit 0", func(t *testing.T) {
		_, _ = setup(t, "")
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"mine", "--max", "1"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine exited %d, want 0 (the --max stop is planned):\n%s%s", rc, out.String(), errOut.String())
		}
		if s := counter(t, &out, "sessions"); s != 1 {
			t.Errorf("sessions = %d, want 1:\n%s", s, out.String())
		}
		if !strings.Contains(out.String(), "stopped: max sessions reached") {
			t.Errorf("the planned stop is not printed:\n%s", out.String())
		}
		if errOut.String() != "" {
			t.Errorf("mine printed to stderr: %s", errOut.String())
		}
	})

	t.Run("paused is a planned stop, exit 0", func(t *testing.T) {
		_, requests := setup(t, "")
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"mine", "pause"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine pause exited %d: %s", rc, errOut.String())
		}
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine exited %d, want 0 (the pause is a planned stop):\n%s%s", rc, out.String(), errOut.String())
		}
		if r := counter(t, &out, "requests"); r != 0 {
			t.Errorf("requests = %d, want 0 (paused before the first request):\n%s", r, out.String())
		}
		if got := atomic.LoadInt32(requests); got != 0 {
			t.Errorf("server saw %d requests, want 0", got)
		}
		if !strings.Contains(out.String(), "stopped: paused") {
			t.Errorf("the pause stop is not printed:\n%s", out.String())
		}
		if errOut.String() != "" {
			t.Errorf("mine printed to stderr: %s", errOut.String())
		}
	})

	t.Run("an unreadable pause flag exits 1", func(t *testing.T) {
		home, requests := setup(t, "")
		// Make the settings read fail the way the existing
		// pause-unreadable test makes it fail: the store cannot be
		// read for the pause flag. A dropped settings table fails
		// every read, across handles.
		d := openDB(t, home)
		if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
			if _, err := tx.Exec(`DROP TABLE settings`); err != nil {
				return nil, err
			}
			return nil, nil
		}); err != nil {
			t.Fatalf("drop the settings table: %v", err)
		}
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 1 {
			t.Fatalf("mine exited %d, want 1 (the pause flag could not be read):\n%s%s",
				rc, out.String(), errOut.String())
		}
		// The counters still print: the report describes the run as
		// it was, and nothing was sent.
		if s := counter(t, &out, "sessions"); s != 0 {
			t.Errorf("sessions = %d, want 0:\n%s", s, out.String())
		}
		if r := counter(t, &out, "requests"); r != 0 {
			t.Errorf("requests = %d, want 0 (stopped before the first request):\n%s", r, out.String())
		}
		if got := atomic.LoadInt32(requests); got != 0 {
			t.Errorf("server saw %d requests, want 0", got)
		}
		if !strings.Contains(out.String(), "stopped: pause unreadable") {
			t.Errorf("the stop reason is not printed:\n%s", out.String())
		}
		if errOut.String() != "mine: the pause flag could not be read\n" {
			t.Errorf("stderr = %q, want the fixed pause-unreadable line", errOut.String())
		}
	})
}

// TestMineQualityCLI (phase 3, task 5, design §7): over the two
// parsed interactive sessions of the fixture, a batch whose decisions
// fall below the confirmation threshold is flagged — `mine report`
// prints its line with the FLAGGED mark, `mine` refuses to start with
// the exact stop message (zero new requests), `summary` lists the
// batch at the top of Needs your eye — and `mine clear <id>` lifts
// the hold in one audited write, refusing an id that is not a stored
// batch.
func TestMineQualityCLI(t *testing.T) {
	home, now := historySurveyHome(t)
	// The shared fixture's sessions share fingerprints, so the mined
	// batch would carry one summary: replace the root with two
	// synthetic interactive sessions, one user turn each, distinct
	// ids, and the batch carries two.
	entries, err := os.ReadDir(filepath.Join(os.Getenv("HOME"), "claude"))
	if err != nil {
		t.Fatalf("read the claude root: %v", err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(os.Getenv("HOME"), "claude", e.Name())); err != nil {
			t.Fatalf("clear the claude root: %v", err)
		}
	}
	qualityLine := func(sid, uuid, ts, text string) string {
		return fmt.Sprintf(
			`{"type":"user","sessionId":%q,"uuid":%q,"parentUuid":"","timestamp":%q,`+
				`"cwd":"/tmp/proj","gitBranch":"main","version":"2.1.325",`+
				`"message":{"role":"user","content":%q}}`, sid, uuid, ts, text)
	}
	for name, sid := range map[string]string{"qa.jsonl": strings.Repeat("a", 32), "qb.jsonl": strings.Repeat("b", 32)} {
		body := qualityLine(sid, "11111111-0000-4000-8000-000000000001", "2026-01-02T09:00:00.000Z",
			"fix the parser please") + "\n"
		if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "claude", name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	const modelBody = `{"choices":[{"message":{"content":"{\"summary\":\"They wanted a parser fix and chose sqlite\",\"summary_lines\":[1],\"items\":[]}"}}]}`
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, modelBody)
	}))
	t.Cleanup(srv.Close)
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
	cfg.Model = store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "test",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	// The fixture parses two interactive sessions, so two decided
	// items reach the threshold: one of them rejected is 50%, above
	// the 0.3 default.
	cfg.Pass2MinDecided = 2
	writeConfigFile(t, home, cfg)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("backfill exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
	}
	sent := atomic.LoadInt32(&requests)
	if sent == 0 {
		t.Fatalf("mine sent no requests:\n%s", out.String())
	}

	// The two summary items of batch 1: one approved, one rejected.
	d := openDB(t, home)
	rows, err := d.SQL().Query(`SELECT id FROM review_items WHERE batch > 0 AND state='open' ORDER BY id`)
	if err != nil {
		t.Fatalf("query open model items: %v", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan item id: %v", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate item ids: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("open model items = %d, want 2 (one summary per session)", len(ids))
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"approve", fmt.Sprintf("note-%d", ids[0])}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"reject", fmt.Sprintf("note-%d", ids[1])}, &out, &errOut, now); rc != 0 {
		t.Fatalf("reject exited %d: %s", rc, errOut.String())
	}

	// mine report: the exact batch line, FLAGGED.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine", "report"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine report exited %d: %s", rc, errOut.String())
	}
	// The batch's model segment (finding 8) is the run's configured
	// model name.
	wantReport := "batch 1: 2 proposed, 1 approved, 1 rejected, 0 open, confirmed 50%, model test, FLAGGED\n"
	if out.String() != wantReport {
		t.Errorf("mine report output = %q, want %q", out.String(), wantReport)
	}
	if errOut.String() != "" {
		t.Errorf("mine report printed to stderr: %s", errOut.String())
	}

	// mine refuses to start while the batch is flagged: the exact
	// stop message, zero new requests.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(),
		"stopped: batch 1 flagged (50% rejected); review it, then memorai mine clear 1") {
		t.Errorf("flagged mine output lacks the stop reason:\n%s", out.String())
	}
	if got := atomic.LoadInt32(&requests); got != sent {
		t.Errorf("requests = %d, want %d (the flagged run sent nothing)", got, sent)
	}

	// summary lists the flagged batch at the top of Needs your eye.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"summary"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("summary exited %d: %s", rc, errOut.String())
	}
	i := strings.Index(out.String(), "Needs your eye:")
	if i < 0 {
		t.Fatalf("summary lacks the Needs your eye section:\n%s", out.String())
	}
	eye := out.String()[i:]
	if !strings.Contains(eye, "batch 1 flagged (50% rejected): review it, then memorai mine clear 1") {
		t.Errorf("Needs your eye lacks the flagged batch line:\n%s", eye)
	}

	// mine clear lifts the hold; an id that is not a stored batch is
	// refused, a non-number is a usage error.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine", "clear", "1"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine clear 1 exited %d: %s", rc, errOut.String())
	}
	if out.String() != "mine: batch 1 cleared\n" {
		t.Errorf("mine clear output = %q, want the cleared line", out.String())
	}
	for _, tc := range []struct {
		args []string
		want int
	}{
		// An id the store does not hold is an error (exit 1); a
		// non-number or a non-positive one is a usage error (exit 2).
		{args: []string{"mine", "clear", "99"}, want: 1},
		{args: []string{"mine", "clear", "0"}, want: 2},
		{args: []string{"mine", "clear", "x"}, want: 2},
		{args: []string{"mine", "clear"}, want: 2},
	} {
		out.Reset()
		errOut.Reset()
		if rc := cli.Run(tc.args, &out, &errOut, time.Now()); rc != tc.want {
			t.Errorf("Run(%q) exited %d, want %d: %s%s", tc.args, rc, tc.want, out.String(), errOut.String())
		}
	}

	// A session that starts after the clear: pass-1 must backfill it
	// before mine can see it; its summary opens the next batch (2).
	body := qualityLine(strings.Repeat("c", 32), "33333333-0000-4000-8000-000000000003",
		"2026-01-03T09:00:00.000Z", "fix the parser please") + "\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "claude", "qc.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatalf("write qc.jsonl: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("backfill of the third session exited %d: %s", rc, errOut.String())
	}

	// The cleared batch is not re-mined: one new request for the new
	// session, no stop.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine after clear exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), "flagged") {
		t.Errorf("cleared batch still stops mine:\n%s", out.String())
	}
	if got := atomic.LoadInt32(&requests); got != sent+1 {
		t.Errorf("requests = %d, want %d (one new session, the old ones unchanged)", got, sent+1)
	}

	// The final report: the cleared flagged batch keeps its mark with
	// "cleared" appended; the new batch has no decided items, so its
	// confirmed column is "-".
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine", "report"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine report after clear exited %d: %s", rc, errOut.String())
	}
	wantFinal := "batch 1: 2 proposed, 1 approved, 1 rejected, 0 open, confirmed 50%, model test, FLAGGED, cleared\n" +
		"batch 2: 1 proposed, 0 approved, 0 rejected, 1 open, confirmed -, model test\n"
	if out.String() != wantFinal {
		t.Errorf("final mine report output = %q, want %q", out.String(), wantFinal)
	}
}

// TestMineWaitingPrintsLine: a session that grows while its summary is
// still open spends no new request; the run reports the waiting
// counter on stdout instead (Codex review E.10).
func TestMineWaitingPrintsLine(t *testing.T) {
	home, now := historySurveyHome(t)
	entries, err := os.ReadDir(filepath.Join(os.Getenv("HOME"), "claude"))
	if err != nil {
		t.Fatalf("read the claude root: %v", err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(os.Getenv("HOME"), "claude", e.Name())); err != nil {
			t.Fatalf("clear the claude root: %v", err)
		}
	}
	sid := strings.Repeat("a", 32)
	qualityLine := func(uuid, ts, text string) string {
		return fmt.Sprintf(
			`{"type":"user","sessionId":%q,"uuid":%q,"parentUuid":"","timestamp":%q,`+
				`"cwd":"/tmp/proj","gitBranch":"main","version":"2.1.325",`+
				`"message":{"role":"user","content":%q}}`, sid, uuid, ts, text)
	}
	body := qualityLine("11111111-0000-4000-8000-000000000001", "2026-01-02T09:00:00.000Z",
		"fix the parser please") + "\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "claude", "qa.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatalf("write qa.jsonl: %v", err)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	const modelBody = `{"choices":[{"message":{"content":"{\"summary\":\"They wanted a parser fix and chose sqlite\",\"summary_lines\":[1],\"items\":[]}"}}]}`
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, modelBody)
	}))
	t.Cleanup(srv.Close)
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
	cfg.Model = store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "test",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	writeConfigFile(t, home, cfg)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("backfill exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Fatalf("requests = %d, want 1 (the first mine): %s", got, out.String())
	}
	// Grow the session while its summary stays open: the re-mine must
	// not send a request and must report the waiting counter.
	body += qualityLine("22222222-0000-4000-8000-000000000002", "2026-01-02T10:00:00.000Z",
		"and now the tests pass") + "\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "claude", "qa.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatalf("grow qa.jsonl: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine after grow exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Errorf("requests = %d, want 1 (the grown session waits for the review)", got)
	}
	if !strings.Contains(out.String(), "mine: waiting for review 1") {
		t.Errorf("mine after grow lacks the waiting line:\n%s", out.String())
	}
}

// TestPictureCLI: the picture command at the CLI. `picture update`
// reads the same JSON as the MCP update from stdin (writer "cli"),
// and `picture <path>` prints the map and the section; `picture` with
// a --repo outside a git repo exits 1 with the per-repo error.
func TestPictureCLI(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	// Write one section bound to the repo's tracked notes.txt.
	withStdin(t, `{
		"sections": [{
			"title": "the app",
			"text": "the app serves notes",
			"files": ["notes.txt"],
			"read": ["notes.txt"]
		}]
	}`)
	if rc := cli.Run([]string{"picture", "update", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture update exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "written: 1") {
		t.Fatalf("picture update output %q does not report the written section", out.String())
	}

	// The read prints the map line and the section, fresh, by cli.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"picture", "--repo", repoPath, "notes.txt"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture exited %d: %s", rc, errOut.String())
	}
	got := out.String()
	if !strings.Contains(got, "notes.txt") {
		t.Fatalf("picture output has no map line for notes.txt:\n%s", got)
	}
	if !strings.Contains(got, "## the app") {
		t.Fatalf("picture output has no section:\n%s", got)
	}
	if !strings.Contains(got, "fresh") {
		t.Fatalf("picture output has no fresh state:\n%s", got)
	}
	if !strings.Contains(got, "written by cli") {
		t.Fatalf("picture output has no writer (cli):\n%s", got)
	}

	// Outside a repo the read exits 1 with the per-repo error.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"picture", "--repo", t.TempDir()}, &out, &errOut, now); rc != 1 {
		t.Fatalf("picture outside a repo exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "not in a repo") {
		t.Fatalf("picture outside a repo error = %q, want the not-in-a-repo error", errOut.String())
	}
}

// TestPictureUpdateOneObjectOnly: one JSON object per invocation — a
// script that pipes two update objects into one invocation is
// refused, and neither object is stored.
func TestPictureUpdateOneObjectOnly(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	obj := `{"sections":[{"title":"the app","text":"the app serves notes","files":["notes.txt"],"read":["notes.txt"]}]}`
	withStdin(t, obj+obj)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"picture", "update", "--repo", repoPath}, &out, &errOut, now); rc != 1 {
		t.Fatalf("picture update with two objects on stdin exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	// Nothing was stored: the first object was not committed either.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"picture", "--repo", repoPath}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), "## the app") {
		t.Fatalf("a section was stored from a two-object stdin:\n%s", out.String())
	}
}

// TestEdgeCLI: the user's stated edges through the CLI: edge add
// stores the edge with memorAI's evidence on both ends, edge list
// prints one line per verified edge, edge retract takes one back with
// a reason.
func TestEdgeCLI(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	newRepo(t, filepath.Join(root, "a"), map[string]string{"Dockerfile": "# a\nARG BASE=1.2\n"})
	newRepo(t, filepath.Join(root, "b"), map[string]string{"Dockerfile": "FROM reg.example/a:1.2\n"})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}

	runEdge := func(args ...string) (so, eo string, rc int) {
		out.Reset()
		errOut.Reset()
		rc = cli.Run(append([]string{"edge"}, args...), &out, &errOut, now)
		return out.String(), errOut.String(), rc
	}

	if so, eo, rc := runEdge("add", "a:Dockerfile:2", "b:Dockerfile:1", "--relation", "image", "--note", "b runs a's base"); rc != 0 {
		t.Fatalf("edge add exited %d: %s%s", rc, so, eo)
	}
	so, eo, rc := runEdge("list")
	if rc != 0 {
		t.Fatalf("edge list exited %d: %s%s", rc, so, eo)
	}
	want := "#1 a:Dockerfile:2 -> b:Dockerfile:1 (image) [S1]"
	if !strings.Contains(so, want) {
		t.Fatalf("edge list output missing %q:\n%s", want, so)
	}
	so, eo, rc = runEdge("retract", "1", "--reason", "no longer built")
	if rc != 0 {
		t.Fatalf("edge retract exited %d: %s%s", rc, so, eo)
	}
	if !strings.Contains(so, "retracted: edge #1") {
		t.Fatalf("edge retract printed %q, want the retracted line", so)
	}
	so, _, rc = runEdge("list")
	if rc != 0 {
		t.Fatalf("edge list after retract exited %d: %s", rc, so)
	}
	if strings.Contains(so, "#1") {
		t.Fatalf("edge list still shows the retracted edge:\n%s", so)
	}
}

// TestEdgeSuggestCLI: the image parser's suggest queues its
// candidates as open edge items proposed by the parser (S2 on
// approval, nothing verified yet) and prints the report counts; a
// second run proposes nothing new (the keys are open).
func TestEdgeSuggestCLI(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	newRepo(t, filepath.Join(root, "base"), map[string]string{
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
		"Dockerfile":   "FROM scratch\n",
	})
	newRepo(t, filepath.Join(root, "svc"), map[string]string{
		"Dockerfile":   "ARG REG=reg.example\nFROM ${REG}/base:1.2\n",
		"compose.yaml": "services:\n  svc:\n    build: .\n    image: reg.example/svc\n",
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}

	run := func(args ...string) (string, string, int) {
		out.Reset()
		errOut.Reset()
		rc := cli.Run(args, &out, &errOut, now)
		return out.String(), errOut.String(), rc
	}

	so, eo, rc := run("edge", "suggest")
	if rc != 0 {
		t.Fatalf("edge suggest exited %d: %s%s", rc, so, eo)
	}
	// base produces reg.example/base, svc consumes it: one candidate.
	if !strings.Contains(so, "proposed 1, already open 0, previously rejected 0, already verified 0") {
		t.Fatalf("edge suggest printed %q, want the report counts", so)
	}
	// The parser's items are in the mined queue (it is a machine
	// proposer), named edge-<n>; nothing is verified yet.
	so, eo, rc = run("pending", "--mined")
	if rc != 0 {
		t.Fatalf("pending --mined exited %d: %s%s", rc, so, eo)
	}
	if !strings.Contains(so, "proposed by memorai-parser") || !strings.Contains(so, "->") {
		t.Fatalf("pending --mined = %q, want the parser's edge items", so)
	}
	so, _, rc = run("edge", "list")
	if rc != 0 {
		t.Fatalf("edge list exited %d: %s", rc, so)
	}
	if strings.TrimSpace(so) != "" {
		t.Fatalf("edge list = %q, want nothing (proposals are not verified)", so)
	}
	so, eo, rc = run("edge", "suggest")
	if rc != 0 {
		t.Fatalf("second edge suggest exited %d: %s%s", rc, so, eo)
	}
	if !strings.Contains(so, "proposed 0, already open 1, previously rejected 0, already verified 0") {
		t.Fatalf("second edge suggest printed %q, want no new proposals", so)
	}
}

// TestImpactCLI: memorai impact resolves its target in the three
// forms — an end in the <repo>: form, a path with a setting in the
// current checkout, a repo name — and prints the rendered impact:
// the hops with their files and lines, the inherited settings
// upstream, and the unknown line for a target nothing is connected
// to. The path form renders the same text as the end form (the
// same walk, the same render).
func TestImpactCLI(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	hostDir := filepath.Join(root, "host")
	newRepo(t, hostDir, map[string]string{"hosts/web.env": "BASE_TAG=2026.11\n"})
	newRepo(t, filepath.Join(root, "img"), map[string]string{
		"Dockerfile":   "ARG BASE=1.2\nARG BASE_TAG=2026.11\nFROM ${BASE}:${BASE_TAG}\n",
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
	})
	newRepo(t, filepath.Join(root, "svc"), map[string]string{
		"Dockerfile":   "FROM reg.example/base:1.2\n",
		"compose.yaml": "services:\n  svc:\n    build: .\n    image: reg.example/svc\n",
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}
	run := func(args ...string) (string, string, int) {
		out.Reset()
		errOut.Reset()
		rc := cli.Run(args, &out, &errOut, now)
		return out.String(), errOut.String(), rc
	}
	// The user's stated setting edge, then the parser's image edge
	// (proposed, approved — the CLI's decider is the user, the
	// proposer the parser).
	if so, eo, rc := run("edge", "add", "host:hosts/web.env#BASE_TAG", "img:Dockerfile#BASE_TAG",
		"--relation", "setting", "--note", "the image's tag comes from the host config"); rc != 0 {
		t.Fatalf("edge add exited %d: %s%s", rc, so, eo)
	}
	soSug, eoSug, rcSug := run("edge", "suggest")
	if rcSug != 0 {
		t.Fatalf("edge suggest exited %d: %s%s", rcSug, soSug, eoSug)
	}
	if !strings.Contains(soSug, "proposed 1") {
		t.Fatalf("edge suggest printed %q, want one candidate", soSug)
	}
	if so, eo, rc := run("approve", "edge-1"); rc != 0 {
		t.Fatalf("approve exited %d: %s%s", rc, so, eo)
	}

	so, eo, rc := run("impact", "host:hosts/web.env#BASE_TAG")
	if rc != 0 {
		t.Fatalf("impact (end form) exited %d: %s%s", rc, so, eo)
	}
	for _, want := range []string{
		"impact of host:hosts/web.env#BASE_TAG:",
		"img:Dockerfile:2#BASE_TAG", // the setting hop, with its line
		"svc:Dockerfile:1",          // the image hop, with its line
		"inherits: Dockerfile:1: ARG BASE=1.2",
	} {
		if !strings.Contains(so, want) {
			t.Errorf("impact output lacks %q:\n%s", want, so)
		}
	}

	// The plain path form, from inside the host checkout: the same
	// target, the same render.
	t.Chdir(hostDir)
	so2, eo2, rc := run("impact", "hosts/web.env#BASE_TAG")
	if rc != 0 {
		t.Fatalf("impact (path form) exited %d: %s%s", rc, so2, eo2)
	}
	if so2 != so {
		t.Fatalf("the path form rendered differently:\n--- end form ---\n%s\n--- path form ---\n%s", so, so2)
	}
	// A target nothing is connected to: the unknown line.
	so3, eo3, rc := run("impact", "hosts/other.txt")
	if rc != 0 {
		t.Fatalf("impact (unlisted file) exited %d: %s%s", rc, so3, eo3)
	}
	if !strings.Contains(so3, "no known edges: unknown, not 'no impact'") {
		t.Fatalf("impact of the unlisted file lacks the unknown line:\n%s", so3)
	}
	// The repo-name form: the whole repo (the name is resolved
	// before the path, so it works from inside a checkout too).
	so4, eo4, rc := run("impact", "host")
	if rc != 0 {
		t.Fatalf("impact (repo form) exited %d: %s%s", rc, so4, eo4)
	}
	for _, want := range []string{"img:Dockerfile:2#BASE_TAG", "svc:Dockerfile:1"} {
		if !strings.Contains(so4, want) {
			t.Errorf("impact of the repo lacks %q:\n%s", want, so4)
		}
	}
	// A target that is neither a tracked repo nor a path: an error
	// naming it.
	so5, eo5, rc := run("impact", "nowhere:nothing.txt:1")
	if rc != 1 || !strings.Contains(eo5, "nowhere") {
		t.Fatalf("impact of an unknown repo = %d, stderr %q%s, want an error naming it", rc, eo5, so5)
	}
}

// TestPendingShowsRepoNames: memorai pending and memorai show edge-N
// print an edge proposal's ends with the repos' logical names
// (name:path:line), not the 40-hex repo identity: the human
// reviewing the queue reads names; the identity is how the store
// keeps repos apart, not how it shows them. Ends that do not resolve
// keep the identity.
func TestPendingShowsRepoNames(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	newRepo(t, filepath.Join(root, "base"), map[string]string{"Dockerfile": "# base\nARG BASE=1.2\n"})
	newRepo(t, filepath.Join(root, "app"), map[string]string{"Dockerfile": "FROM reg.example/base:1.2\n"})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}
	// An agent's edge proposal between the two named repos: the
	// proposer is not a machine proposer, so the item waits in the
	// user's pending queue.
	d := openDB(t, home)
	rs, err := repos.Load(d)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	up, err := edges.ParseEnd("base:Dockerfile:2", rs)
	if err != nil {
		t.Fatalf("ParseEnd up: %v", err)
	}
	down, err := edges.ParseEnd("app:Dockerfile:1", rs)
	if err != nil {
		t.Fatalf("ParseEnd down: %v", err)
	}
	if _, err := review.ProposeEdge(d, rs, store.Config{}, "executor", edges.Edge{
		Up: up, Down: down, Relation: "image", Note: "app builds from the base image",
	}, now); err != nil {
		t.Fatalf("ProposeEdge: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"pending"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("pending exited %d: %s%s", rc, out.String(), errOut.String())
	}
	so := out.String()
	if !strings.Contains(so, "base:Dockerfile:2 -> app:Dockerfile:1 (image)") {
		t.Fatalf("pending = %q, want the ends by repo name (name:path:line)", so)
	}
	for _, r := range rs {
		if strings.Contains(so, r.ID) {
			t.Fatalf("pending prints the 40-hex identity %s instead of the repo name:\n%s", r.ID, so)
		}
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"show", "edge-1"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("show edge-1 exited %d: %s%s", rc, out.String(), errOut.String())
	}
	so2 := out.String()
	for _, want := range []string{"up: base:Dockerfile:2", "down: app:Dockerfile:1"} {
		if !strings.Contains(so2, want) {
			t.Fatalf("show edge-1 lacks %q:\n%s", want, so2)
		}
	}
}

// TestLessonSubjectsStored: the lesson command's --subject
// (repeatable) names a file or setting the lesson is about, in the
// ParseEnd form: it is stored canonical — the repo resolved to its
// full identity, the line dropped, the setting kept, a whole-repo
// subject as <id>: — and a subject the store cannot resolve (an
// unknown repo, a file the repo does not track) is an error naming
// it, with nothing stored.
func TestLessonSubjectsStored(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	root := t.TempDir()
	svcaDir := filepath.Join(root, "svc-a")
	newRepo(t, svcaDir, map[string]string{
		"Dockerfile": "ARG BUN_VERSION=1.2\nFROM reg.example/base\n",
	})
	newRepo(t, filepath.Join(root, "svc-q"), map[string]string{"Dockerfile": "FROM reg.example/base\n"})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}
	id, err := repos.Identity(svcaDir, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	run := func(args ...string) (string, string, int) {
		out.Reset()
		errOut.Reset()
		rc := cli.Run(args, &out, &errOut, now)
		return out.String(), errOut.String(), rc
	}

	// A good subject: stored canonical — the full identity, not the
	// name, the setting kept.
	so, eo, rc := run("lesson", "bun-tag", "--tried", "bump BUN_VERSION",
		"--outcome", "the services broke", "--subject", "svc-a:Dockerfile#BUN_VERSION")
	if rc != 0 {
		t.Fatalf("lesson --subject exited %d: %s%s", rc, so, eo)
	}
	if !strings.Contains(so, "stored: lesson bun-tag") {
		t.Fatalf("lesson output = %q, want the stored line", so)
	}
	d := openDB(t, home)
	r, err := records.Get(d, "lesson", "bun-tag", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if len(r.Subjects) != 1 || r.Subjects[0] != id+":Dockerfile#BUN_VERSION" {
		t.Fatalf("stored subjects = %v, want the canonical %q", r.Subjects, id+":Dockerfile#BUN_VERSION")
	}

	// A subject that names the line: the canonical form has no line,
	// so the re-add is the same content — a no-op, not a change.
	so, eo, rc = run("lesson", "bun-tag", "--tried", "bump BUN_VERSION",
		"--outcome", "the services broke", "--subject", "svc-a:Dockerfile:1#BUN_VERSION")
	if rc != 0 {
		t.Fatalf("lesson (line subject) exited %d: %s%s", rc, so, eo)
	}
	if !strings.Contains(so, "unchanged: lesson bun-tag") {
		t.Fatalf("lesson output = %q, want unchanged (the line is dropped from the subject)", so)
	}

	// A whole-repo subject: stored as <id>:.
	so, eo, rc = run("lesson", "base-repo", "--tried", "touched the base repo",
		"--outcome", "many broke", "--subject", "svc-a:")
	if rc != 0 {
		t.Fatalf("lesson (whole-repo subject) exited %d: %s%s", rc, so, eo)
	}
	r, err = records.Get(d, "lesson", "base-repo", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if len(r.Subjects) != 1 || r.Subjects[0] != id+":" {
		t.Fatalf("stored subjects = %v, want the canonical %q", r.Subjects, id+":")
	}

	// A bad subject, an unknown repo: an error naming it, nothing
	// stored.
	so, eo, rc = run("lesson", "bad-repo", "--tried", "x", "--outcome", "y",
		"--subject", "nowhere:Dockerfile")
	if rc != 1 || !strings.Contains(eo, "nowhere") {
		t.Fatalf("lesson (unknown repo) = %d, stderr %q%s, want an error naming the repo", rc, eo, so)
	}
	// A bad subject, a file the repo does not track: an error naming
	// the file, nothing stored.
	if err := os.WriteFile(filepath.Join(svcaDir, "untracked.txt"), []byte("nope\n"), 0o644); err != nil {
		t.Fatalf("write untracked: %v", err)
	}
	so, eo, rc = run("lesson", "bad-file", "--tried", "x", "--outcome", "y",
		"--subject", "svc-a:untracked.txt")
	if rc != 1 || !strings.Contains(eo, "untracked.txt") {
		t.Fatalf("lesson (untracked file) = %d, stderr %q%s, want an error naming the file", rc, eo, so)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM records WHERE kind='lesson'`).Scan(&n); err != nil {
		t.Fatalf("count lessons: %v", err)
	}
	if n != 2 {
		t.Fatalf("records has %d lesson rows, want 2 (the refusals store nothing)", n)
	}
}

// TestCLILedger (phase 4, task 2): memorai ledger prints one line
// per bucket with a decided item — the level and the clean count
// over the threshold the bucket still needs, sorted by bucket key —
// with the floor when one holds the bucket at ask, and nothing at
// all for a store with no buckets: there is nothing to decide yet.
func TestCLILedger(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)
	repoID, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	// The ledger counts from ledger_since (the spec's Q2): a fresh
	// database stamps the setting with the migration time, not the
	// test's clock, so the test moves it before its own weeks-old
	// approvals. SQL() is the query-only handle; the write goes
	// through d.Write like every other.
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE settings SET value='2026-01-01T00:00:00Z' WHERE key='ledger_since'`); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "set", Table: "settings", RecordID: "ledger_since",
			After: `{"value":"2026-01-01T00:00:00Z"}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("move ledger_since: %v", err)
	}
	old := now.AddDate(0, 0, -8)
	// One clean user approval in the repo's (role site) note bucket,
	// one decided rule — the default floor holds rules at ask.
	for kind, key := range map[string]string{"note": "ledger.note", "rule": "ledger.rule"} {
		it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
			Kind: kind, Key: key, Scope: "repo:" + repoID, Text: "a ledger test record",
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}, old)
		if err != nil {
			t.Fatalf("ProposeRecord (%s): %v", kind, err)
		}
		if rc := cli.Run([]string{"approve", kind + "-" + strconv.FormatInt(it.ID, 10)},
			&out, &errOut, old); rc != 0 {
			t.Fatalf("approve %s exited %d: %s", kind, rc, errOut.String())
		}
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"ledger"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("ledger exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	if want := "add|note|S3|repo|site|normal|agent  ask  1/10"; !strings.Contains(s, want) {
		t.Fatalf("ledger output does not carry the note bucket line:\n%s", s)
	}
	if want := "add|rule|S3|repo|site|normal|agent  ask  0/10"; !strings.Contains(s, want) {
		t.Fatalf("ledger output does not carry the rule bucket line:\n%s", s)
	}
	if want := "  floor: autonomy_floors kind=rule"; !strings.Contains(s, want) {
		t.Fatalf("ledger output does not name the rule floor:\n%s", s)
	}
	// The buckets are sorted by key: note before rule.
	if strings.Index(s, "add|note") > strings.Index(s, "add|rule") {
		t.Fatalf("ledger did not sort by bucket key:\n%s", s)
	}

	// A store with no buckets prints nothing and exits 0.
	home2 := t.TempDir()
	t.Setenv("MEMORAI_HOME", home2)
	var out2, errOut2 bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out2, &errOut2, now); rc != 0 {
		t.Fatalf("init (empty home) exited %d: %s", rc, errOut2.String())
	}
	out2.Reset()
	errOut2.Reset()
	if rc := cli.Run([]string{"ledger"}, &out2, &errOut2, now); rc != 0 {
		t.Fatalf("ledger (empty home) exited %d: %s", rc, errOut2.String())
	}
	if got := out2.String(); got != "" {
		t.Fatalf("ledger of a store with no buckets printed %q, want nothing", got)
	}
}

// TestCLIUndo (phase 4, task 4): memorai undo <id> --reason reverses
// the approved change at the CLI: the line says what is current now,
// the restored version's evidence is resolved and printed with its
// status, and the queued lesson is named. A refusal goes to stderr
// with exit 1, and a missing reason is a usage error.
func TestCLIUndo(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)

	// A user note the agent's proposal changes, approved at the CLI:
	// the undo rolls the key back to the user's version.
	if rc := cli.Run([]string{"note", "undo.cli", "version one"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("note exited %d: %s", rc, errOut.String())
	}
	it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
		Kind: "note", Key: "undo.cli", Scope: "global", Text: "version two",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	id := "note-" + strconv.FormatInt(it.ID, 10)
	if rc := cli.Run([]string{"approve", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"undo", id, "--reason", "back to version one"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("undo exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	if want := "undone " + id + ": note undo.cli: version one"; !strings.Contains(s, want) {
		t.Fatalf("undo output does not carry %q:\n%s", want, s)
	}
	// The restored version's evidence (the user's statement) resolves
	// ok; a statement has no locator.
	if want := "evidence: ok"; !strings.Contains(s, want) {
		t.Fatalf("undo output does not resolve the restored evidence:\n%s", s)
	}
	if want := "lesson queued: lesson-"; !strings.Contains(s, want) {
		t.Fatalf("undo output does not name the queued lesson:\n%s", s)
	}
	// The store is back at version one.
	var text string
	if err := d.SQL().QueryRow(`SELECT text FROM records WHERE kind='note' AND key='undo.cli' AND status NOT IN ('superseded','retracted')`).Scan(&text); err != nil {
		t.Fatalf("read the current note: %v", err)
	}
	if text != "version one" {
		t.Fatalf("current note = %q, want version one", text)
	}
	// The second undo is a refusal: exit 1, the text on stderr,
	// nothing on stdout.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"undo", id, "--reason", "again"}, &out, &errOut, now); rc != 1 {
		t.Fatalf("second undo exited %d, want 1", rc)
	}
	if want := "is already undone"; !strings.Contains(errOut.String(), want) {
		t.Fatalf("second undo stderr = %q, want it to carry %q", errOut.String(), want)
	}
	if got := out.String(); got != "" {
		t.Fatalf("the refusal printed to stdout: %q", got)
	}
	// A missing reason is a usage error.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"undo", id}, &out, &errOut, now); rc != 2 {
		t.Fatalf("undo without --reason exited %d, want 2", rc)
	}
}

// TestShowMarksUndone (phase 4, review round 2, D2): show — the CLI
// and the MCP tool, both through review.GetByID — loads the undo
// flag the same way the decided-item lists do, so an undone
// item's header line ends with the (undone) mark.
func TestShowMarksUndone(t *testing.T) {
	home, _, now := mainEnv(t)
	d := openDB(t, home)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"note", "show.undone", "version one"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("note exited %d: %s", rc, errOut.String())
	}
	it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
		Kind: "note", Key: "show.undone", Scope: "global", Text: "version two",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	id := "note-" + strconv.FormatInt(it.ID, 10)
	if rc := cli.Run([]string{"approve", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"undo", id, "--reason", "back to version one"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("undo exited %d: %s", rc, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"show", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("show exited %d: %s", rc, errOut.String())
	}
	first := strings.SplitN(out.String(), "\n", 2)[0]
	if !strings.HasSuffix(first, "(undone)") {
		t.Fatalf("show's header line lacks the (undone) mark:\n%s", out.String())
	}
}

// TestSummaryDoneAloneRedactsTarget (phase 4, review round 2, D1):
// a hand edit can put a secret in a review item's target; the Done
// alone line redacts it like every other field, so a credential
// never reaches the summary.
func TestSummaryDoneAloneRedactsTarget(t *testing.T) {
	home, repoPath, _ := mainEnv(t)
	d := openDB(t, home)
	setLedgerSince(t, d, "2026-01-01T00:00:00Z")

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.GraduationThreshold = 2
	cfg.CleanWindowDays = 0
	cfg.ReviewerAgent = "codex"
	writeConfigFile(t, home, cfg)

	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	repoID, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	scope := "repo:" + repoID
	seed := now.AddDate(0, 0, -8)
	autoNoteBucket(t, d, cfg, "sum.red.", scope, seed, false)
	it, err := review.ProposeRecord(d, cfg, "mcp", records.Record{
		Kind: "note", Key: "sum.red.alone", Scope: scope, Text: "the redacted target note",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord (alone): %v", err)
	}
	if it.State != "approved" || it.DecidedBy != "policy" {
		t.Fatalf("alone note = %s/%s, want approved by policy", it.State, it.DecidedBy)
	}
	// A hand edit past the write checks: the target carries a
	// url credential.
	secret := "https://" + "user" + ":" + "pass" + "@example.invalid/"
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE review_items SET target=? WHERE id=?`, secret, it.ID); err != nil {
			return nil, err
		}
		return []db.Event{{Actor: "test", Op: "hand-edit", Table: "review_items", RecordID: strconv.FormatInt(it.ID, 10)}}, nil
	})
	if err != nil {
		t.Fatalf("hand-edit the target: %v", err)
	}

	s := cliRunOut(t, []string{"summary"}, now)
	if strings.Contains(s, secret) {
		t.Fatalf("the summary carries the credential:\n%s", s)
	}
	if want := "[hidden]-" + strconv.FormatInt(it.ID, 10) + " (new) -> the redacted target note"; !strings.Contains(s, want) {
		t.Fatalf("the Done alone line does not redact the target:\n%s", s)
	}
}

// TestPushCodexRereview pins the push-mode fixes of the phase-6
// re-review: the hook's URL is the destination, every destination
// ref bounds the range, the local ref name and deleted paths are not
// published.
func TestPushCodexRereview(t *testing.T) {
	zero := strings.Repeat("0", 40)
	tok := "token: abcdef" + "123456"
	setup := func(t *testing.T) (repo string, now time.Time, out, errOut *bytes.Buffer) {
		t.Helper()
		setTestIdentity(t)
		now = time.Now()
		home := t.TempDir()
		t.Setenv("MEMORAI_HOME", home)
		out, errOut = &bytes.Buffer{}, &bytes.Buffer{}
		if rc := cli.Run([]string{"init"}, out, errOut, now); rc != 0 {
			t.Fatalf("init exited %d: %s", rc, errOut.String())
		}
		cfg, err := store.LoadConfig(home)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		cfg.PrivateTerms = []string{"blueorchid"}
		writeConfigFile(t, home, cfg)
		repo = filepath.Join(t.TempDir(), "app")
		newRepo(t, repo, map[string]string{"notes.txt": "clean base\n"})
		return repo, now, out, errOut
	}
	head := func(t *testing.T, repo string) string {
		t.Helper()
		return strings.Fields(runGitOut(t, repo, "rev-parse", "HEAD"))[0]
	}
	bare := func(t *testing.T, name string) string {
		t.Helper()
		tmp := t.TempDir()
		runGit(t, tmp, "init", "--bare", name)
		return filepath.Join(tmp, name)
	}
	guardPush := func(t *testing.T, args []string, stdin string, now time.Time, out, errOut *bytes.Buffer) int {
		t.Helper()
		withStdin(t, stdin)
		out.Reset()
		errOut.Reset()
		return cli.Run(append([]string{"guard", "--push"}, args...), out, errOut, now)
	}

	t.Run("url from the hook is the destination", func(t *testing.T) {
		repo, now, out, errOut := setup(t)
		c1 := head(t, repo)
		mustWrite(t, filepath.Join(repo, "sec.txt"), "the port is "+tok+"\n")
		runGit(t, repo, "add", "-A")
		runGit(t, repo, "commit", "-m", "c2")
		c2 := head(t, repo)
		// Mirror A (the remote's URL) has everything; mirror B, the
		// URL git is pushing to in this hook run, has only C1.
		a, b := bare(t, "a.git"), bare(t, "b.git")
		runGit(t, repo, "push", a, c2+":refs/heads/main")
		runGit(t, repo, "push", b, c1+":refs/heads/main")
		runGit(t, repo, "remote", "add", "dest", a)
		rc := guardPush(t, []string{"--url", b, "dest", repo},
			"refs/heads/main "+c2+" refs/heads/main "+c1+"\n", now, out, errOut)
		if rc != 1 || !strings.Contains(out.String(), c2[:7]+":sec.txt") {
			t.Fatalf("guard --push --url exited %d, want 1 with C2's secret (mirror B lacks it): %s%s",
				rc, out.String(), errOut.String())
		}
	})

	t.Run("existing ref bounded by every destination ref", func(t *testing.T) {
		repo, now, out, errOut := setup(t)
		c1 := head(t, repo)
		// The destination's topic branch already carries a secret
		// commit; main is fast-forwarded onto it plus a clean one.
		runGit(t, repo, "checkout", "-q", "-b", "topic")
		mustWrite(t, filepath.Join(repo, "sec.txt"), "the port is "+tok+"\n")
		runGit(t, repo, "add", "-A")
		runGit(t, repo, "commit", "-m", "secret on topic")
		topic := head(t, repo)
		dest := bare(t, "dest.git")
		runGit(t, repo, "remote", "add", "dest", dest)
		runGit(t, repo, "push", dest, c1+":refs/heads/main", topic+":refs/heads/topic")
		mustWrite(t, filepath.Join(repo, "notes.txt"), "clean again\n")
		runGit(t, repo, "commit", "-am", "clean")
		tip := head(t, repo)
		rc := guardPush(t, []string{"dest", repo},
			"refs/heads/main "+tip+" refs/heads/main "+c1+"\n", now, out, errOut)
		if rc != 0 {
			t.Fatalf("guard --push exited %d, want 0 (the secret commit is already on the destination's topic): %s%s",
				rc, out.String(), errOut.String())
		}
	})

	t.Run("local ref name is not published", func(t *testing.T) {
		repo, now, out, errOut := setup(t)
		dest := bare(t, "dest.git")
		runGit(t, repo, "remote", "add", "dest", dest)
		runGit(t, repo, "branch", "blueorchid-wip")
		rc := guardPush(t, []string{"dest", repo},
			"refs/heads/blueorchid-wip "+head(t, repo)+" refs/heads/public "+zero+"\n", now, out, errOut)
		if rc != 0 {
			t.Fatalf("guard --push exited %d, want 0 (only the destination ref name is published): %s%s",
				rc, out.String(), errOut.String())
		}
	})

	t.Run("deleting a private-named path is allowed", func(t *testing.T) {
		repo, now, out, errOut := setup(t)
		mustWrite(t, filepath.Join(repo, "blueorchid.txt"), "clean\n")
		runGit(t, repo, "add", "-A")
		runGit(t, repo, "commit", "-m", "add")
		before := head(t, repo)
		dest := bare(t, "dest.git")
		runGit(t, repo, "remote", "add", "dest", dest)
		runGit(t, repo, "push", dest, before+":refs/heads/main")
		runGit(t, repo, "rm", "-q", "blueorchid.txt")
		runGit(t, repo, "commit", "-m", "remove")
		rc := guardPush(t, []string{"dest", repo},
			"refs/heads/main "+head(t, repo)+" refs/heads/main "+before+"\n", now, out, errOut)
		if rc != 0 {
			t.Fatalf("guard --push exited %d, want 0 (a deletion publishes nothing): %s%s",
				rc, out.String(), errOut.String())
		}
	})
}

// TestCLIApproveEditFrom (v1, task 3) is the scripted form of
// approve --edit: --from reads the edited JSON without an editor, the
// edit is stored as the user's own note, and the proposal closes as
// replaced by the edit.
func TestCLIApproveEditFrom(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)
	it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
		Kind: "note", Key: "test.run", Scope: "global", Text: "Run tests",
		SourceClass: "S3",
		Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("ProposeRecord: %v", err)
	}
	id := "note-" + strconv.FormatInt(it.ID, 10)

	body, err := review.EditableJSON(it)
	if err != nil {
		t.Fatalf("EditableJSON: %v", err)
	}
	var rec records.Record
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("unmarshal the editable JSON: %v", err)
	}
	rec.Text = "Run the race tests"
	edited, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal the edited JSON: %v", err)
	}
	editFile := filepath.Join(t.TempDir(), "edit.json")
	if err := os.WriteFile(editFile, edited, 0o600); err != nil {
		t.Fatalf("write the edit file: %v", err)
	}

	if rc := cli.Run([]string{"approve", id, "--edit", "--from", editFile}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve --edit --from exited %d: %s", rc, errOut.String())
	}
	r, err := records.Get(d, "note", "test.run", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if r.Text != "Run the race tests" {
		t.Fatalf("stored note = %q, want the edited text", r.Text)
	}
	want := fmt.Sprintf("approved with your edit: note-%d (%s replaced)\nundo with: memorai undo %s --reason \"<why>\"\n", r.Row, id, id)
	if out.String() != want {
		t.Fatalf("approve output = %q, want %q", out.String(), want)
	}
	got, err := review.Get(d, it.ID)
	if err != nil {
		t.Fatalf("review.Get: %v", err)
	}
	if got.State != "rejected" {
		t.Fatalf("item state = %q, want rejected (the edit replaced the proposal)", got.State)
	}
}

// TestCLIApproveEditEditor (v1, task 3): without --from, approve
// --edit opens the proposal's JSON at $MEMORAI_HOME/edit-<id>.json in
// $EDITOR, takes the editor's save as the edit, and removes the file
// afterwards — an editor that fails refuses the approval and leaves
// the item open.
func TestCLIApproveEditEditor(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)

	propose := func(key, text string) (review.Item, string) {
		t.Helper()
		it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
			Kind: "note", Key: key, Scope: "global", Text: text,
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
		}, now)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		return it, "note-" + strconv.FormatInt(it.ID, 10)
	}
	writeEditor := func(t *testing.T, body string) string {
		t.Helper()
		ed := filepath.Join(t.TempDir(), "editor.sh")
		if err := os.WriteFile(ed, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatalf("write the editor script: %v", err)
		}
		return ed
	}

	t.Run("the editor's save is the edit", func(t *testing.T) {
		it, id := propose("test.run", "Run tests")
		body, err := review.EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var rec records.Record
		if err := json.Unmarshal(body, &rec); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		rec.Text = "Run the race tests"
		edited, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		src := filepath.Join(t.TempDir(), "save.json")
		if err := os.WriteFile(src, edited, 0o600); err != nil {
			t.Fatalf("write the save: %v", err)
		}
		t.Setenv("EDITOR", writeEditor(t, "cp '"+src+"' \"$1\""))

		if rc := cli.Run([]string{"approve", id, "--edit"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("approve --edit exited %d: %s", rc, errOut.String())
		}
		r, err := records.Get(d, "note", "test.run", "global")
		if err != nil {
			t.Fatalf("records.Get: %v", err)
		}
		if r.Text != "Run the race tests" {
			t.Fatalf("stored note = %q, want the editor's save", r.Text)
		}
		want := fmt.Sprintf("approved with your edit: note-%d (%s replaced)\nundo with: memorai undo %s --reason \"<why>\"\n", r.Row, id, id)
		if out.String() != want {
			t.Fatalf("output = %q, want %q", out.String(), want)
		}
		// The edit file is removed afterwards.
		editFile := filepath.Join(home, "edit-"+strconv.FormatInt(it.ID, 10)+".json")
		if _, err := os.Stat(editFile); !os.IsNotExist(err) {
			t.Fatalf("the edit file %s still exists (err %v), want it removed", editFile, err)
		}
	})

	t.Run("a failed editor refuses the approval", func(t *testing.T) {
		it, id := propose("test.run2", "Run tests")
		t.Setenv("EDITOR", writeEditor(t, "exit 1"))
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"approve", id, "--edit"}, &out, &errOut, now); rc == 0 {
			t.Fatal("approve --edit succeeded although the editor failed")
		}
		got, err := review.Get(d, it.ID)
		if err != nil {
			t.Fatalf("review.Get: %v", err)
		}
		if got.State != "open" {
			t.Fatalf("item state = %q, want open (the editor's failure commits nothing)", got.State)
		}
		editFile := filepath.Join(home, "edit-"+strconv.FormatInt(it.ID, 10)+".json")
		if _, err := os.Stat(editFile); !os.IsNotExist(err) {
			t.Fatalf("the edit file %s still exists (err %v), want it removed", editFile, err)
		}
	})
}

// TestCLIApproveEditScratchIsPrivate (v1, task 3b, M): the editor file
// is a private scratch in the data home — an unpredictable name, mode
// 0600, removed afterwards — the success output names the undo with
// the proposal's id, and a pre-existing symlink at the old
// predictable name is never followed.
func TestCLIApproveEditScratchIsPrivate(t *testing.T) {
	home, _, now := mainEnv(t)
	var out, errOut bytes.Buffer
	d := openDB(t, home)

	propose := func(key, text string) (review.Item, string) {
		t.Helper()
		it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
			Kind: "note", Key: key, Scope: "global", Text: text,
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
		}, now)
		if err != nil {
			t.Fatalf("ProposeRecord: %v", err)
		}
		return it, "note-" + strconv.FormatInt(it.ID, 10)
	}
	editOf := func(it review.Item) []byte {
		t.Helper()
		body, err := review.EditableJSON(it)
		if err != nil {
			t.Fatalf("EditableJSON: %v", err)
		}
		var rec records.Record
		if err := json.Unmarshal(body, &rec); err != nil {
			t.Fatalf("unmarshal the editable JSON: %v", err)
		}
		rec.Text = "Run the race tests"
		edited, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal the edited JSON: %v", err)
		}
		return edited
	}
	// The fake editor records the path it was given and the file's
	// mode, then saves the edit.
	scratchRec := filepath.Join(t.TempDir(), "scratch.txt")
	modeRec := filepath.Join(t.TempDir(), "mode.txt")
	editor := filepath.Join(t.TempDir(), "editor.sh")
	t.Setenv("EDITOR", editor)
	writeEditor := func(body string) {
		t.Helper()
		if err := os.WriteFile(editor, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatalf("write the editor script: %v", err)
		}
	}

	t.Run("the scratch is private and gone afterwards", func(t *testing.T) {
		it, id := propose("scratch.run", "Run tests")
		src := filepath.Join(t.TempDir(), "save.json")
		if err := os.WriteFile(src, editOf(it), 0o600); err != nil {
			t.Fatalf("write the save: %v", err)
		}
		// The editor records the scratch it was given, then copies
		// the save over it.
		writeEditor("echo \"$1\" > '" + scratchRec + "'\nls -ln \"$1\" | cut -c1-10 > '" + modeRec + "'\ncp '" + src + "' \"$1\"")
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"approve", id, "--edit"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("approve --edit exited %d: %s", rc, errOut.String())
		}
		pathB, err := os.ReadFile(scratchRec)
		if err != nil {
			t.Fatalf("read the recorded path: %v", err)
		}
		path := strings.TrimSpace(string(pathB))
		oldName := filepath.Join(home, "edit-"+strconv.FormatInt(it.ID, 10)+".json")
		if path == oldName {
			t.Fatalf("scratch path = %q, want an unpredictable name", path)
		}
		if filepath.Dir(path) != home {
			t.Fatalf("scratch dir = %q, want the data home %q", filepath.Dir(path), home)
		}
		if !strings.HasPrefix(filepath.Base(path), "edit-"+strconv.FormatInt(it.ID, 10)+"-") || !strings.HasSuffix(filepath.Base(path), ".json") {
			t.Fatalf("scratch name = %q, want edit-<id>-*.json", filepath.Base(path))
		}
		modeB, err := os.ReadFile(modeRec)
		if err != nil {
			t.Fatalf("read the recorded mode: %v", err)
		}
		if m := strings.TrimSpace(string(modeB)); m != "-rw-------" {
			t.Fatalf("scratch mode = %q, want 600", m)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("the scratch %s still exists (err %v), want it removed", path, err)
		}
		if _, err := os.Stat(oldName); !os.IsNotExist(err) {
			t.Fatalf("the predictable name %s exists (err %v), want it never used", oldName, err)
		}
		r, err := records.Get(d, "note", "scratch.run", "global")
		if err != nil {
			t.Fatalf("records.Get: %v", err)
		}
		if r.Text != "Run the race tests" {
			t.Fatalf("stored note = %q, want the editor's save", r.Text)
		}
		want := fmt.Sprintf("approved with your edit: note-%d (%s replaced)\nundo with: memorai undo %s --reason \"<why>\"\n", r.Row, id, id)
		if out.String() != want {
			t.Fatalf("approve output = %q, want %q", out.String(), want)
		}
	})

	t.Run("a symlink at the old name is never followed", func(t *testing.T) {
		it, id := propose("scratch.run2", "Run tests")
		target := filepath.Join(t.TempDir(), "target.json")
		if err := os.WriteFile(target, []byte("the user's file\n"), 0o600); err != nil {
			t.Fatalf("write the target: %v", err)
		}
		oldName := filepath.Join(home, "edit-"+strconv.FormatInt(it.ID, 10)+".json")
		if err := os.Symlink(target, oldName); err != nil {
			t.Fatalf("symlink the old name: %v", err)
		}
		// The editor copies the save over the scratch it was given:
		// a writer that followed the old symlink would reach the
		// target instead.
		src := filepath.Join(t.TempDir(), "save.json")
		if err := os.WriteFile(src, editOf(it), 0o600); err != nil {
			t.Fatalf("write the save: %v", err)
		}
		writeEditor("cp '" + src + "' \"$1\"")
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"approve", id, "--edit"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("approve --edit exited %d: %s", rc, errOut.String())
		}
		b, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read the target: %v", err)
		}
		if string(b) != "the user's file\n" {
			t.Fatalf("the symlink's target was written through (%q), want it untouched", string(b))
		}
	})
}
