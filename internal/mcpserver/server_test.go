// Package mcpserver_test drives the memorAI MCP server end to end over
// an in-memory MCP connection: a temp data home, a temp target repo,
// synthetic data only, git identity pinned through the environment.
package mcpserver_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/mcpserver"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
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

// newEnv creates a data home with one tracked repo (role site) whose
// notes.txt holds "the port is 8080", the fact app.port = 8080 (S1
// stated) and the registered copy. It returns the home, the repo path
// and the data home's open database.
func newEnv(t *testing.T) (home, repoPath string, d *db.DB) {
	t.Helper()
	setTestIdentity(t)
	home = t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	var err error
	d, err = db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	root := t.TempDir()
	repoPath = filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{"notes.txt": "the port is 8080\n"})
	id, err := repos.RootID(repoPath)
	if err != nil {
		t.Fatalf("repos.RootID: %v", err)
	}
	if err := repos.Save(d, "cli", []repos.Repo{{ID: id, Path: repoPath, Role: "site"}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	now := time.Now()
	if _, err := facts.Set(d, "cli", facts.Fact{
		Key:         "app.port",
		Kind:        "service",
		Value:       "8080",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the port is 8080"}},
	}, now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	if err := facts.AddUse(d, "cli", "app.port", facts.Use{
		Repo: id, Path: "notes.txt", Pattern: `port is (?P<v>\d+)`,
	}); err != nil {
		t.Fatalf("facts.AddUse: %v", err)
	}
	return home, repoPath, d
}

// handEditFact simulates a hand edit of the store: it changes the
// current value of key outside facts.Set's secret checks, so the
// tests can verify the redaction guard on agent-facing surfaces.
func handEditFact(t *testing.T, d *db.DB, key, value string) {
	t.Helper()
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		res, err := tx.Exec(
			`UPDATE facts SET value=? WHERE key=? AND status NOT IN ('superseded','retracted')`,
			value, key)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fmt.Errorf("no current row for %s", key)
		}
		return []db.Event{{
			Actor: "test", Op: "hand-edit", Table: "facts", RecordID: key,
			After: `{"value":` + strconv.Quote(value) + `}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("handEditFact: %v", err)
	}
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

// connect wires a client to a server built for home over an in-memory
// MCP connection. The context and the client session are closed when
// the test ends.
func connect(t *testing.T, home string, d *db.DB) (*mcp.ClientSession, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(d, home).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, ctx
}

// callTool calls name with args and returns the joined text content
// and whether the result is a tool error.
func callTool(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return text, res.IsError
}

func TestListsExactlySixTools(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		for _, banned := range []string{"approve", "reject", "edited"} {
			// Approvals are human-only, through the CLI: no tool
			// may carry one of those operations in its name.
			if strings.Contains(strings.ToLower(tool.Name), banned) {
				t.Fatalf("tool %q names a human-only operation %q", tool.Name, banned)
			}
		}
	}
	want := []string{
		"memorai_session_start",
		"memorai_fact_get",
		"memorai_fact_search",
		"memorai_fact_propose",
		"memorai_find",
		"memorai_pending",
	}
	if len(res.Tools) != len(want) {
		t.Fatalf("ListTools returned %d tools, want %d: %v", len(res.Tools), len(want), names)
	}
	seen := map[string]bool{}
	for _, n := range names {
		seen[n] = true
	}
	for _, n := range want {
		if !seen[n] {
			t.Errorf("missing tool %q (have %v)", n, names)
		}
	}
}

// TestProposeStatedReportsStaleCopies: an origin stated proposal
// stores the fact immediately and reports the registered copy: the
// stored value is stated-unverified (phase 0 cannot verify), so the
// report carries the copy as a possible conflict with both sources,
// not a stale fix — memorAI never edits the repo, so the file keeps
// the old value and the report points at it.
func TestProposeStatedReportsStaleCopies(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
		"evidence": "the user says the port is 9090",
	})
	if isErr {
		t.Fatalf("propose (stated) failed: %s", text)
	}
	// Stated: the fact itself changed.
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "9090" {
		t.Fatalf("fact value = %q, want 9090", f.Value)
	}
	// The registered copy is reported as a possible conflict with
	// both sources (the stored value is unverified, design §5).
	want := "conflict: app:notes.txt:1: the file has 8080, memorAI has 9090 " +
		"(unverified; evidence: the user says the port is 9090)"
	if !strings.Contains(text, want) {
		t.Fatalf("propose output has no conflict line for the registered copy: %q", text)
	}
	if strings.Contains(text, "queued:") || strings.Contains(text, "applied:") {
		t.Fatalf("propose output mentions a queued or applied change: %q", text)
	}
}

// TestStatedProposalNeverAutoApplies: an agent can label its own
// guess "stated". Storing it never writes the target repo: the copy
// is only reported as stale, the file keeps the old value.
func TestStatedProposalNeverAutoApplies(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
		"evidence": "the user says the port is 9090",
	})
	if isErr {
		t.Fatalf("propose (stated) failed: %s", text)
	}
	if strings.Contains(text, "applied:") {
		t.Fatalf("propose output auto-applied a copy: %q", text)
	}
	// The stored value is unverified, so the drifted copy is the
	// possible-conflict form, not a stale fix (design §5).
	if !strings.Contains(text, "conflict:") {
		t.Fatalf("propose output does not report the conflict: %q", text)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged (storing a fact never writes the repo)", string(data))
	}
}

// TestProposeInferredDoesNotChangeFact: an origin inferred proposal
// only queues the proposed fact as an open review item; the fact and
// the target file are untouched, and the reply points the user at the
// CLI approval command.
func TestProposeInferredDoesNotChangeFact(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred",
		"evidence": "guessed in session",
	})
	if isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want 1", len(items))
	}
	wantID := "memorai approve fact-" + strconv.FormatInt(items[0].ID, 10)
	if !strings.Contains(text, "queued for approval") {
		t.Fatalf("propose output %q does not say it was queued", text)
	}
	if !strings.Contains(text, wantID) {
		t.Fatalf("propose output %q does not name the approval command", text)
	}
	// fact get still returns the old value.
	got, isErr := callTool(t, ctx, cs, "memorai_fact_get", map[string]any{"id": "app.port"})
	if isErr {
		t.Fatalf("fact get failed: %s", got)
	}
	if !strings.Contains(got, `"8080"`) {
		t.Fatalf("fact get %q does not hold the old value 8080", got)
	}
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "8080" {
		t.Fatalf("fact value = %q, want the unchanged 8080", f.Value)
	}
	// The target file is untouched.
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged", string(data))
	}
}

// TestInferredProposalCannotBeReplaced: a second inferred proposal for
// the same id is refused, and the first proposal stays unchanged: a
// human's pending decision must not be swapped under them. The first
// proposal's reply carries the value, so the user sees exactly what
// the approval will store.
func TestInferredProposalCannotBeReplaced(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	first, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "first guess",
	})
	if isErr {
		t.Fatalf("first propose failed: %s", first)
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want 1", len(items))
	}
	wantFirst := "queued for approval: app.port = 9090; ask the user to run: memorai approve fact-" +
		strconv.FormatInt(items[0].ID, 10)
	if !strings.Contains(first, wantFirst) {
		t.Fatalf("first propose reply %q does not carry the value and the approval command", first)
	}

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "7070", "kind": "service", "origin": "inferred", "evidence": "second guess",
	})
	if !isErr {
		t.Fatalf("second propose succeeded: %s", text)
	}
	if !strings.Contains(text, "already pending") {
		t.Fatalf("second propose error %q does not name the pending proposal", text)
	}
	items, err = review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want the first proposal only", len(items))
	}
	if items[0].Proposal.Value != "9090" || items[0].Proposal.Evidence[0].Summary != "first guess" {
		t.Fatalf("proposal = %q / %q, want the first proposal (9090 / first guess)",
			items[0].Proposal.Value, items[0].Proposal.Evidence[0].Summary)
	}
}

// TestPendingListsFactProposals: the MCP pending tool lists queued
// fact proposals, so a proposal that is waiting on the user is visible
// in the queue, not only in the reply of the call that made it.
func TestPendingListsFactProposals(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "guessed in session",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want 1", len(items))
	}
	want := "fact-" + strconv.FormatInt(items[0].ID, 10) + " app.port = 9090 (proposed by an agent, guessed in session)"
	text, isErr := callTool(t, ctx, cs, "memorai_pending", nil)
	if isErr {
		t.Fatalf("pending failed: %s", text)
	}
	if !strings.Contains(text, want) {
		t.Fatalf("pending did not list the fact proposal: %q", text)
	}
	if !strings.Contains(text, "memorai approve") {
		t.Fatalf("pending did not carry the human-approval reminder: %q", text)
	}
}

// TestProposeRefusesSecretFields: a secret in any field of the
// proposal (not just the value) is refused for both origins, and
// nothing is queued or stored.
func TestProposeRefusesSecretFields(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)
	secret := "sk-" + strings.Repeat("a", 24)

	cases := []struct {
		name string
		args map[string]any
	}{
		{"secret value", map[string]any{"id": "app.port", "value": secret, "kind": "service", "origin": "inferred", "evidence": "clean"}},
		{"secret evidence", map[string]any{"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": secret}},
		{"secret kind", map[string]any{"id": "app.port", "value": "9090", "kind": secret, "origin": "inferred", "evidence": "clean"}},
		{"secret kind (stated)", map[string]any{"id": "app.port", "value": "9090", "kind": secret, "origin": "stated", "evidence": "clean"}},
		{"secret evidence (stated)", map[string]any{"id": "app.port", "value": "9090", "kind": "service", "origin": "stated", "evidence": secret}},
	}
	for _, tc := range cases {
		if _, isErr := callTool(t, ctx, cs, "memorai_fact_propose", tc.args); !isErr {
			t.Errorf("propose accepted a proposal with a secret %s, want an error", tc.name)
		}
	}
	if f, err := facts.Get(d, "app.port"); err != nil || f.Value != "8080" {
		t.Errorf("the stored fact changed (value %q, err %v), want it untouched at 8080", f.Value, err)
	}
	if open, err := review.Open(d); err != nil {
		t.Fatalf("review.Open: %v", err)
	} else if len(open) != 0 {
		t.Errorf("a proposal was queued despite the refusals: %d open items", len(open))
	}
}

// TestPendingRedactsSecretEvidence: an open review item whose stored
// evidence matches a secret pattern (the store is editable by hand)
// is listed with [hidden] evidence, never with the raw text.
func TestPendingRedactsSecretEvidence(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "clean guess",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	// A hand edit puts a secret into the stored evidence.
	secret := "sk-" + strings.Repeat("a", 24)
	handEditProposal(t, d, "app.port", "saw "+secret+" in session")
	text, isErr := callTool(t, ctx, cs, "memorai_pending", nil)
	if isErr {
		t.Fatalf("pending failed: %s", text)
	}
	if strings.Contains(text, secret) {
		t.Errorf("pending output carries the secret evidence:\n%s", text)
	}
	if !strings.Contains(text, "[hidden]") {
		t.Errorf("pending output = %q, want the secret evidence redacted to [hidden]", text)
	}
}

// TestApproveFactRefusesStaleProposal: a review item records the
// fact's value at proposal time; when the fact changed since, the
// human approval is refused with the stale message, and both the
// current fact and the open item are left for a fresh decision.
func TestApproveFactRefusesStaleProposal(t *testing.T) {
	home, _, d := newEnv(t) // fact app.port = 8080
	cs, ctx := connect(t, home, d)
	now := time.Now()

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "first guess",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want 1", len(items))
	}
	// The fact changes after the proposal.
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	f.Value = "8081"
	if _, err := facts.Set(d, "cli", f, now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	// Approving the stale proposal must be refused.
	err = review.Approve(d, "user", "checked notes.txt", items[0].ID, now)
	if err == nil {
		t.Fatal("Approve accepted a proposal whose base value is stale, want a refusal")
	} else if want := "the fact changed since this proposal; reject it and propose again"; !strings.Contains(err.Error(), want) {
		t.Fatalf("Approve error = %q, want it to carry %q", err, want)
	}
	// The current fact is untouched...
	f, err = facts.Get(d, "app.port")
	if err != nil || f.Value != "8081" {
		t.Fatalf("fact = %q, err %v; want it still 8081", f.Value, err)
	}
	// ...and the stale proposal still waits for a human decision.
	got, err := review.Get(d, items[0].ID)
	if err != nil {
		t.Fatalf("the stale proposal is gone: %v", err)
	}
	if got.State != "open" {
		t.Fatalf("item state = %q, want open (a refused approval changes nothing)", got.State)
	}
}

// TestSessionStartRedactsSecret: a hand-edited fact whose value
// matches a secret pattern must not reach the session-start or pending
// output: those surfaces feed agent context, so the secret would be
// leaked into it.
func TestSessionStartRedactsSecret(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	secret := "token: abcdef" + "123456"
	handEditFact(t, d, "app.port", secret)
	for _, name := range []string{"memorai_session_start", "memorai_pending"} {
		got, isErr := callTool(t, ctx, cs, name, nil)
		if isErr {
			t.Fatalf("%s failed: %s", name, got)
		}
		if strings.Contains(got, secret) {
			t.Fatalf("%s leaked the secret value: %s", name, got)
		}
	}
}

// TestProposeRedactsOldValue: the propose reply shows the old value on
// a changed line; a hand-edited secret value must be hidden there too —
// the reply goes straight into agent context.
func TestProposeRedactsOldValue(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	secret := "token: abcdef" + "123456"
	handEditFact(t, d, "app.port", secret)
	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
		"evidence": "the user says the port is 9090",
	})
	if isErr {
		t.Fatalf("propose (stated) failed: %s", text)
	}
	if strings.Contains(text, secret) {
		t.Fatalf("propose reply leaked the secret old value: %s", text)
	}
	if !strings.Contains(text, "[hidden]") {
		t.Fatalf("propose reply did not hide the secret old value: %s", text)
	}
}

// TestApproveFactAppliesProposal is the human side of an inferred
// proposal: memorai approve fact-<n> stores the proposed fact with
// source class S3 (mined, a candidate a human confirmed) and closes
// the item. It never writes the target repo.
func TestApproveFactAppliesProposal(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred",
		"evidence": "guessed in session",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want 1", len(items))
	}
	now := time.Now()
	if err := review.Approve(d, "user", "checked notes.txt", items[0].ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "9090" {
		t.Fatalf("fact value = %q, want the approved 9090", f.Value)
	}
	if f.SourceClass != "S3" {
		t.Fatalf("fact source class = %q, want S3", f.SourceClass)
	}
	// The item closes with the decision, kept forever (design §4).
	got, err := review.Get(d, items[0].ID)
	if err != nil {
		t.Fatalf("review.Get: %v", err)
	}
	if got.State != "approved" {
		t.Fatalf("item state = %q, want approved (decided items are kept, not removed)", got.State)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged (approval never writes the repo)", string(data))
	}
	// Approving again must fail: the item is no longer open.
	if err := review.Approve(d, "user", "checked notes.txt", items[0].ID, now); err == nil {
		t.Fatal("second Approve succeeded, want an error")
	}
}

// TestProposeRefusesSecret: a value that matches a secret pattern is
// refused; the fact and the target file stay untouched and nothing is
// queued.
func TestProposeRefusesSecret(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	secret := "sk-" + strings.Repeat("a", 24)
	for _, origin := range []string{"stated", "inferred"} {
		text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
			"id": "app.port", "value": secret, "kind": "service", "origin": origin,
			"evidence": "clean",
		})
		if !isErr {
			t.Fatalf("propose (origin %s) with a secret value succeeded: %s", origin, text)
		}
		if !strings.Contains(text, "secret") {
			t.Fatalf("refusal %q does not name the secret pattern", text)
		}
	}
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "8080" {
		t.Fatalf("fact value = %q, want the unchanged 8080", f.Value)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged", string(data))
	}
	if open, err := review.Open(d); err != nil {
		t.Fatalf("review.Open: %v", err)
	} else if len(open) != 0 {
		t.Fatalf("a secret proposal was queued: %d open items", len(open))
	}
}

// TestFactGetAndSearchHideSecrets: a hand-edited fact whose value
// matches a secret pattern is returned with that field hidden, and the
// search skips it entirely — the search is a filter, not an oracle.
func TestFactGetAndSearchHideSecrets(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	// facts.Set refuses secret values, so the fact is hand-edited —
	// the guard this test checks.
	secret := "token: abcdef" + "1234567890"
	handEditFact(t, d, "app.port", secret)
	got, isErr := callTool(t, ctx, cs, "memorai_fact_get", map[string]any{"id": "app.port"})
	if isErr {
		t.Fatalf("fact get failed: %s", got)
	}
	if strings.Contains(got, secret) {
		t.Fatalf("fact get returned a secret value: %s", got)
	}
	if !strings.Contains(got, "[hidden]") {
		t.Fatalf("fact get did not hide the secret value: %s", got)
	}
	got, isErr = callTool(t, ctx, cs, "memorai_fact_search", map[string]any{"query": "APP.PORT"})
	if isErr {
		t.Fatalf("fact search failed: %s", got)
	}
	if got != "[]" {
		t.Fatalf("fact search found a secret-bearing fact: %s", got)
	}
}

// TestToolResultsHaveSingleContent: every tool result carries exactly
// one content item (the text report). A second item — the SDK's
// JSON-encoded copy of the string output — would double-print the
// report into agent context.
func TestToolResultsHaveSingleContent(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	// A stated propose first, so pending has a line to carry.
	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
		"evidence": "the user says the port is 9090",
	}); isErr {
		t.Fatalf("propose (stated) failed: %s", text)
	}
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"memorai_session_start", nil},
		{"memorai_fact_get", map[string]any{"id": "app.port"}},
		{"memorai_fact_search", map[string]any{"query": "port"}},
		{"memorai_fact_propose", map[string]any{"id": "app.port", "value": "9191", "kind": "service", "origin": "inferred", "evidence": "guessed again"}},
		{"memorai_find", map[string]any{"literal": "port"}},
		{"memorai_pending", nil},
	} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: call.name, Arguments: call.args})
		if err != nil {
			t.Fatalf("CallTool %s: %v", call.name, err)
		}
		if len(res.Content) != 1 {
			t.Errorf("%s returned %d content items, want 1", call.name, len(res.Content))
		}
	}
}

// TestSearchSkipsSecretFacts: the search matches on the stored values,
// so a query built from part of a secret value would find its fact —
// the search is a filter, not an oracle, so a fact with any secret
// field is skipped entirely.
func TestSearchSkipsSecretFacts(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	secret := "token: abcdef" + "123456"
	handEditFact(t, d, "app.port", secret)
	got, isErr := callTool(t, ctx, cs, "memorai_fact_search", map[string]any{"query": "abcdef"})
	if isErr {
		t.Fatalf("fact search failed: %s", got)
	}
	if got != "[]" {
		t.Fatalf("search by a prefix of the hidden value found the fact: %s", got)
	}
}
