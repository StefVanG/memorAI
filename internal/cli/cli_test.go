// Package cli_test drives the memorai CLI end to end: a temp data
// home (MEMORAI_HOME) plus a temp target repo, synthetic data only,
// git identity pinned through the environment.
package cli_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/propagate"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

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

// ageFile sets the mtime of path to now-1h, past the 10-minute quiet
// window, so the target repo accepts a write.
func ageFile(t *testing.T, path string, now time.Time) {
	t.Helper()
	ts := now.Add(-time.Hour)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// mainEnv creates the full CLI environment: a data home initialized
// through the CLI, a root containing one repo (base name "app") whose
// notes.txt holds "the port is 8080", the repo tracked with role
// "site", and the file aged past the quiet window.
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
	ageFile(t, filepath.Join(repoPath, "notes.txt"), now)

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	if err := store.WriteJSON(filepath.Join(home, "config.json"), cfg); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if rc := cli.Run([]string{"repos", "scan"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos scan exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"repos", "role", repoPath, "site"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("repos role exited %d: %s", rc, errOut.String())
	}
	return home, repoPath, now
}

// queuedID extracts the change ID from the first "queued: <id> ..."
// line of s.
func queuedID(t *testing.T, s string) string {
	t.Helper()
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "queued: ") {
			return strings.Fields(line)[1]
		}
	}
	t.Fatalf("no queued line in %q", s)
	return ""
}

// TestFactSetQueuesAndApprove is the end-to-end flow: init, repos
// scan, repos role, use add, fact set (queues the change), pending,
// approve — and the target file must hold the new value. The fact set
// calls put their flags AFTER the positionals, as the interface
// documents.
func TestFactSetQueuesAndApprove(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	// The fact exists with the current value: no copies registered
	// yet, so nothing is planned.
	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated", "--evidence", "notes.txt"},
		&out, &errOut, now); rc != 0 {
		t.Fatalf("fact set (initial) exited %d: %s", rc, errOut.String())
	}
	// Register the copy where the value is written.
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>\d+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}
	// In sync: check passes quietly.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"check"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("check (in sync) exited %d: %s", rc, out.String()+errOut.String())
	}
	// The value changes: with no approval streak the change must be
	// queued, not applied.
	if rc := cli.Run([]string{"fact", "set", "app.port", "9090",
		"--kind", "service", "--origin", "stated", "--evidence", "notes.txt"},
		&out, &errOut, now); rc != 0 {
		t.Fatalf("fact set (change) exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "queued:") {
		t.Fatalf("fact set printed no queued line: %q", out.String())
	}
	id := queuedID(t, out.String())

	// The queue holds exactly this change.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"pending"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("pending exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), id) {
		t.Fatalf("pending output missing the change id: %q", out.String())
	}

	// Approve: the target file must change.
	if rc := cli.Run([]string{"approve", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve exited %d: %s", rc, errOut.String())
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 9090\n" {
		t.Fatalf("notes.txt = %q, want the approved value 9090", string(data))
	}
	// Nothing is queued anymore: approving again must fail.
	errOut.Reset()
	if rc := cli.Run([]string{"approve", id}, &out, &errOut, now); rc == 0 {
		t.Fatal("second approve succeeded; the change was already applied")
	}
}

// TestApproveFactProposal is the human side of an MCP inferred
// proposal: the server queues it in pending-facts/<id>.json, and
// `memorai approve fact-<id>` stores the fact with origin inferred
// and queues every copy (inferred never auto-applies).
func TestApproveFactProposal(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>\d+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}

	// The queued proposal, as the MCP server writes it.
	if err := os.MkdirAll(filepath.Join(home, "pending-facts"), 0o755); err != nil {
		t.Fatalf("mkdir pending-facts: %v", err)
	}
	proposal := facts.Fact{ID: "app.port", Kind: "service", Value: "9090", Origin: "inferred", Evidence: "guessed in session"}
	if err := store.WriteJSON(filepath.Join(home, "pending-facts", "app.port.json"), proposal); err != nil {
		t.Fatalf("WriteJSON proposal: %v", err)
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"approve", "fact-app.port"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("approve fact-app.port exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, "approved: fact-app.port") {
		t.Fatalf("approve output %q does not confirm the approval", s)
	}
	if !strings.Contains(s, "queued:") {
		t.Fatalf("approve output %q: the inferred copy must be queued, not auto-applied", s)
	}
	f, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "9090" || f.Origin != "inferred" {
		t.Fatalf("fact = value %q origin %q, want 9090 and inferred", f.Value, f.Origin)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged until the copy is approved", string(data))
	}
	if _, err := os.Stat(filepath.Join(home, "pending-facts", "app.port.json")); !os.IsNotExist(err) {
		t.Fatalf("the approved proposal was not removed (stat err = %v)", err)
	}

	// Approving again must fail: the proposal is consumed.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"approve", "fact-app.port"}, &out, &errOut, now); rc == 0 {
		t.Fatal("second approve fact-app.port succeeded; the proposal was already consumed")
	}
}

// TestPendingListsAndRejectsFactProposal: a queued fact proposal from
// the MCP server shows up in `memorai pending`, `memorai show` and
// `memorai session-start`, and `memorai reject fact-<id>` removes it.
// A user who missed the proposal's initial reply can still review and
// reject it in the queue.
func TestPendingListsAndRejectsFactProposal(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>\d+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}

	// The queued proposal, as the MCP server writes it.
	proposal := facts.Fact{ID: "app.port", Kind: "service", Value: "9090", Origin: "inferred", Evidence: "guessed in session"}
	if err := os.MkdirAll(filepath.Join(home, "pending-facts"), 0o755); err != nil {
		t.Fatalf("mkdir pending-facts: %v", err)
	}
	if err := store.WriteJSON(filepath.Join(home, "pending-facts", "app.port.json"), proposal); err != nil {
		t.Fatalf("WriteJSON proposal: %v", err)
	}
	const want = "fact-app.port app.port = 9090 (proposed by an agent, guessed in session)"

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
	if rc := cli.Run([]string{"show", "fact-app.port"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("show fact-app.port exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), want) {
		t.Fatalf("show did not print the fact proposal:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), want) {
		t.Fatalf("session-start did not list the fact proposal:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"reject", "fact-app.port"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("reject fact-app.port exited %d: %s", rc, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(home, "pending-facts", "app.port.json")); !os.IsNotExist(err) {
		t.Fatalf("the rejected proposal was not removed (stat err = %v)", err)
	}
	// Rejecting again must fail: the proposal is gone.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"reject", "fact-app.port"}, &out, &errOut, now); rc == 0 {
		t.Fatal("second reject fact-app.port succeeded; the proposal was already removed")
	}
}

// TestCheckExitCode: 1 with drift, 0 without.
func TestCheckExitCode(t *testing.T) {
	_, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	// The fact says 8081 while the file holds 8080: drift.
	if rc := cli.Run([]string{"fact", "set", "app.port", "8081",
		"--kind", "service", "--origin", "stated"}, &out, &errOut, now); rc != 0 {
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
		"--kind", "service", "--origin", "stated"}, &out, &errOut, now); rc != 0 {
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

// TestSessionStartQuietWhenNothing: an initialized home with no repos
// activity prints nothing and exits 0, and stamps its run.
func TestSessionStartQuietWhenNothing(t *testing.T) {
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
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d, want 0: %s", rc, out.String())
	}
	if out.String() != "" {
		t.Fatalf("session-start printed %q, want nothing", out.String())
	}
	if _, err := os.Stat(filepath.Join(home, "ledger", "last-session-start")); err != nil {
		t.Fatalf("the run was not stamped: %v", err)
	}
	// A second run is quiet as well: the baseline is now this run.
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

// TestSessionStartReportsAndCaps: a real auto-apply (seeded with ten
// approvals so the ledger lets it run) is reported as an auto commit;
// a queue of 45 changes caps the report at 40 lines ending with the
// "… more" line.
func TestSessionStartReportsAndCaps(t *testing.T) {
	home, repoPath, now := mainEnv(t)
	var out, errOut bytes.Buffer

	// The fact exists with the current value and the copy is
	// registered, so the next value change has something to drift.
	if rc := cli.Run([]string{"fact", "set", "app.port", "8080",
		"--kind", "service", "--origin", "stated"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("fact set (initial) exited %d: %s", rc, errOut.String())
	}
	if rc := cli.Run([]string{"use", "add", "app.port", repoPath, "notes.txt",
		`port is (?P<v>\d+)`}, &out, &errOut, now); rc != 0 {
		t.Fatalf("use add exited %d: %s", rc, errOut.String())
	}

	// Seed ten clean approvals for the label key the next change
	// will carry, so the ledger applies it automatically.
	rs, err := repos.Load(home)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	var repoID string
	for id, r := range rs {
		if filepath.Base(r.Path) == "app" {
			repoID = id
		}
	}
	if repoID == "" {
		t.Fatalf("no tracked repo with base name app")
	}
	labels := ledger.Labels{Kind: "service", Origin: "stated", Target: "doc", Shape: "exact", RepoRole: "site"}
	for i := 0; i < 10; i++ {
		if err := ledger.Append(home, ledger.Outcome{
			ChangeID: fmt.Sprintf("seed-%02d", i),
			Labels:   labels,
			Decision: "approved",
			By:       "human",
			At:       now.Add(-time.Duration(i+1) * time.Hour),
			Repo:     repoID,
		}); err != nil {
			t.Fatalf("ledger.Append: %v", err)
		}
	}

	// fact set 8081, one minute before the session runs: the copy
	// drifts and the streak applies it, so the auto commit lands
	// strictly before the session-start baseline.
	nowAuto := now.Add(-time.Minute)
	if rc := cli.Run([]string{"fact", "set", "app.port", "8081",
		"--kind", "service", "--origin", "stated"}, &out, &errOut, nowAuto); rc != 0 {
		t.Fatalf("fact set exited %d: %s", rc, errOut.String())
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8081\n" {
		t.Fatalf("notes.txt = %q, want the auto-applied value 8081", string(data))
	}

	// First session-start (no timestamp yet): it reports the auto
	// commit from the last 24 h.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start exited %d: %s", rc, out.String())
	}
	if !strings.Contains(out.String(), "auto:") {
		t.Fatalf("session-start reported no auto commit: %q", out.String())
	}
	if strings.Contains(out.String(), "pending:") {
		t.Fatalf("session-start reported a pending change, want none: %q", out.String())
	}

	// Queue 45 changes by hand: the report caps at 40 lines.
	for i := 0; i < 45; i++ {
		id := fmt.Sprintf("%012x", i)
		c := propagate.Change{
			ID: id, FactID: fmt.Sprintf("f%d", i), Repo: repoID,
			RepoPath: repoPath, File: "f.txt",
			Edits:   []propagate.Edit{{Line: 1, Start: 0, End: 1, Old: "a", New: "b"}},
			Created: now, Why: "queued by test",
		}
		if err := store.WriteJSON(filepath.Join(home, "pending", id+".json"), c); err != nil {
			t.Fatalf("WriteJSON pending: %v", err)
		}
	}
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"session-start"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("session-start (capped) exited %d: %s", rc, out.String())
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 40 {
		t.Fatalf("session-start printed %d lines, want 40:\n%s", len(lines), out.String())
	}
	// 46 report lines (the pending header plus 45 changes) collapse
	// to 39 content lines and the cap line: 46-39 = 7 more.
	if want := "… 7 more: run memorai pending"; lines[39] != want {
		t.Fatalf("line 40 = %q, want %q", lines[39], want)
	}
	if !strings.Contains(lines[0], "pending: 45") {
		t.Fatalf("first line %q does not carry the pending count", lines[0])
	}
}

// TestShowHidesSecrets: a queued rule change whose rendered section
// contains a secret-matching line is shown with that line replaced by
// the hidden placeholder.
func TestShowHidesSecrets(t *testing.T) {
	setTestIdentity(t)
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	// Built at runtime so the source line itself matches no rule.
	mustWrite(t, filepath.Join(home, "rules", "a.md"), "token = abcdef"+"123456\nplain rule\n")
	target := filepath.Join(t.TempDir(), "CLAUDE.md")
	mustWrite(t, target, "# Agent\n")
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.GlobalRuleFiles = []string{target}
	if err := store.WriteJSON(filepath.Join(home, "config.json"), cfg); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}

	// The global file is live_config: the hard floor queues it.
	if rc := cli.Run([]string{"rules", "render"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("rules render exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "queued:") {
		t.Fatalf("rules render printed no queued line: %q", out.String())
	}
	id := queuedID(t, out.String())

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"show", id}, &out, &errOut, now); rc != 0 {
		t.Fatalf("show exited %d: %s", rc, errOut.String())
	}
	s := out.String()
	if strings.Contains(s, "abcdef123456") {
		t.Fatalf("show printed a secret-matching line: %s", s)
	}
	if !strings.Contains(s, "[line hidden: matches a secret pattern]") {
		t.Fatalf("show did not hide the secret line: %s", s)
	}
	if !strings.Contains(s, target) {
		t.Fatalf("show did not print the file: %s", s)
	}
	if !strings.Contains(s, "plain rule") {
		t.Fatalf("show dropped the non-secret line: %s", s)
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
