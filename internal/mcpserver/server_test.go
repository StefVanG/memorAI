// Package mcpserver_test drives the memorAI MCP server end to end over
// an in-memory MCP connection: a temp data home, a temp target repo,
// synthetic data only, git identity pinned through the environment.
package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/mcpserver"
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

// newEnv creates a data home with one tracked repo (role site) whose
// notes.txt holds "the port is 8080", the fact app.port = 8080 (stated)
// and the registered copy. It returns the home and the repo path.
func newEnv(t *testing.T) (home, repoPath string) {
	t.Helper()
	setTestIdentity(t)
	home = t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	root := t.TempDir()
	repoPath = filepath.Join(root, "app")
	newRepo(t, repoPath, map[string]string{"notes.txt": "the port is 8080\n"})
	id, err := repos.RootID(repoPath)
	if err != nil {
		t.Fatalf("repos.RootID: %v", err)
	}
	if err := repos.Save(home, []repos.Repo{{ID: id, Path: repoPath, Role: "site"}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	now := time.Now()
	if _, err := facts.Set(home, facts.Fact{
		ID: "app.port", Kind: "service", Value: "8080", Origin: "stated",
	}, now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	if err := facts.AddUse(home, "app.port", facts.Use{
		Repo: id, Path: "notes.txt", Pattern: `port is (?P<v>\d+)`,
	}); err != nil {
		t.Fatalf("facts.AddUse: %v", err)
	}
	return home, repoPath
}

// connect wires a client to a server built for home over an in-memory
// MCP connection. The context and the client session are closed when
// the test ends.
func connect(t *testing.T, home string) (*mcp.ClientSession, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(home).Connect(ctx, st, nil)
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
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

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

// TestProposeStatedPropagates: an origin stated proposal stores the
// fact immediately and runs the plan; with no approval streak the
// ledger keeps the copy for a human, so a pending change appears for
// the registered copy.
func TestProposeStatedPropagates(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
	})
	if isErr {
		t.Fatalf("propose (stated) failed: %s", text)
	}
	// Stated: the fact itself changed.
	f, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "9090" {
		t.Fatalf("fact value = %q, want 9090", f.Value)
	}
	// No approval streak: the ledger queues the copy for a human.
	if !strings.Contains(text, "queued:") {
		t.Fatalf("propose output has no queued line: %q", text)
	}
	ps, err := propagate.Pending(home)
	if err != nil {
		t.Fatalf("propagate.Pending: %v", err)
	}
	if len(ps) != 1 {
		t.Fatalf("pending changes = %d, want 1", len(ps))
	}
	if ps[0].FactID != "app.port" || ps[0].File != "notes.txt" {
		t.Fatalf("pending change = %+v, want the registered copy", ps[0])
	}
}

// TestStatedProposalNeverAutoApplies: an agent can label its own
// guess "stated". Even with a graduated label key (ten prior clean
// human approvals), a stated MCP proposal only stores the fact and
// queues the copies: the target file is never written automatically.
func TestStatedProposalNeverAutoApplies(t *testing.T) {
	home, repoPath := newEnv(t)
	now := time.Now()
	cs, ctx := connect(t, home)

	// Graduate the label key the next change will carry (the same
	// class as TestSessionStartReportsAndCaps: doc target, stated
	// origin, site repo role, exact shape).
	labels := ledger.Labels{Kind: "service", Origin: "stated", Target: "doc", Shape: "exact", RepoRole: "site"}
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
		t.Fatal("no tracked repo with base name app")
	}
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
	// Age the target file past the quiet window, so the automatic
	// path would be able to write it — the only thing that may stop
	// the write is the queue, not the window.
	ts := now.Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(repoPath, "notes.txt"), ts, ts); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
	})
	if isErr {
		t.Fatalf("propose (stated) failed: %s", text)
	}
	if strings.Contains(text, "applied:") {
		t.Fatalf("propose output auto-applied a copy: %q", text)
	}
	if !strings.Contains(text, "queued:") {
		t.Fatalf("propose output has no queued line: %q", text)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged (agent changes never auto-apply)", string(data))
	}
	ps, err := propagate.Pending(home)
	if err != nil {
		t.Fatalf("propagate.Pending: %v", err)
	}
	if len(ps) != 1 {
		t.Fatalf("pending changes = %d, want 1", len(ps))
	}
	if ps[0].Why != "proposed by an agent: needs approval" {
		t.Fatalf("pending Why = %q, want the agent-queue reason", ps[0].Why)
	}
}

// TestProposeInferredDoesNotChangeFact: an origin inferred proposal
// only queues the proposed fact; the fact, the target file and the
// pending change queue are all untouched, and the reply points the
// user at the CLI approval command.
func TestProposeInferredDoesNotChangeFact(t *testing.T) {
	home, repoPath := newEnv(t)
	cs, ctx := connect(t, home)

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred",
	})
	if isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	if !strings.Contains(text, "queued for approval") {
		t.Fatalf("propose output %q does not say it was queued", text)
	}
	if !strings.Contains(text, "memorai approve fact-app.port") {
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
	f, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "8080" {
		t.Fatalf("fact value = %q, want the unchanged 8080", f.Value)
	}
	// The target file is untouched and nothing is in the change queue.
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged", string(data))
	}
	ps, err := propagate.Pending(home)
	if err != nil {
		t.Fatalf("propagate.Pending: %v", err)
	}
	if len(ps) != 0 {
		t.Fatalf("pending changes = %d, want none", len(ps))
	}
	// The proposal is queued for a human.
	if _, err := os.Stat(filepath.Join(home, "pending-facts", "app.port.json")); err != nil {
		t.Fatalf("the proposed fact is not queued: %v", err)
	}
}

// TestInferredProposalCannotBeReplaced: a second inferred proposal for
// the same id is refused, and the first proposal stays unchanged: a
// human's pending decision must not be swapped under them. The first
// proposal's reply carries the value, so the user sees exactly what
// the approval will store.
func TestInferredProposalCannotBeReplaced(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	first, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "first guess",
	})
	if isErr {
		t.Fatalf("first propose failed: %s", first)
	}
	if !strings.Contains(first, "queued for approval: app.port = 9090; ask the user to run: memorai approve fact-app.port") {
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
	data, err := os.ReadFile(filepath.Join(home, "pending-facts", "app.port.json"))
	if err != nil {
		t.Fatalf("read proposal: %v", err)
	}
	var p propagate.FactProposal
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("parse proposal: %v", err)
	}
	if p.Fact.Value != "9090" || p.Fact.Evidence != "first guess" {
		t.Fatalf("proposal = %q / %q, want the first proposal (9090 / first guess)", p.Fact.Value, p.Fact.Evidence)
	}
}

// TestPendingListsFactProposals: the MCP pending tool lists queued
// fact proposals, so a proposal that is waiting on the user is visible
// in the queue, not only in the reply of the call that made it.
func TestPendingListsFactProposals(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "guessed in session",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	text, isErr := callTool(t, ctx, cs, "memorai_pending", nil)
	if isErr {
		t.Fatalf("pending failed: %s", text)
	}
	if !strings.Contains(text, "fact-app.port app.port = 9090 (proposed by an agent, guessed in session)") {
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
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)
	secret := "sk-" + strings.Repeat("a", 24)

	cases := []struct {
		name string
		args map[string]any
	}{
		{"secret value", map[string]any{"id": "app.port", "value": secret, "kind": "service", "origin": "inferred"}},
		{"secret evidence", map[string]any{"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": secret}},
		{"secret kind", map[string]any{"id": "app.port", "value": "9090", "kind": secret, "origin": "inferred"}},
		{"secret kind (stated)", map[string]any{"id": "app.port", "value": "9090", "kind": secret, "origin": "stated"}},
		{"secret evidence (stated)", map[string]any{"id": "app.port", "value": "9090", "kind": "service", "origin": "stated", "evidence": secret}},
	}
	for _, tc := range cases {
		if _, isErr := callTool(t, ctx, cs, "memorai_fact_propose", tc.args); !isErr {
			t.Errorf("propose accepted a proposal with a secret %s, want an error", tc.name)
		}
	}
	if f, err := facts.Get(home, "app.port"); err != nil || f.Value != "8080" {
		t.Errorf("the stored fact changed (value %q, err %v), want it untouched at 8080", f.Value, err)
	}
	data, err := os.ReadFile(filepath.Join(home, "pending-facts", "app.port.json"))
	if err == nil {
		t.Errorf("a proposal was queued despite the refusals: %q", data)
	}
}

// TestPendingRedactsSecretEvidence: a queued proposal whose evidence
// matches a secret pattern (the proposal JSON is editable by hand) is
// listed with [hidden] evidence, never with the raw text.
func TestPendingRedactsSecretEvidence(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "clean guess",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	// A hand edit puts a secret into the queued evidence.
	secret := "sk-" + strings.Repeat("a", 24)
	var p propagate.FactProposal
	data, err := os.ReadFile(filepath.Join(home, "pending-facts", "app.port.json"))
	if err != nil {
		t.Fatalf("read proposal: %v", err)
	}
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("parse proposal: %v", err)
	}
	p.Fact.Evidence = "saw " + secret + " in session"
	if err := store.WriteJSON(filepath.Join(home, "pending-facts", "app.port.json"), p); err != nil {
		t.Fatalf("write proposal: %v", err)
	}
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

// TestApproveFactRefusesStaleProposal: a proposal records the fact's
// value at proposal time; when the fact changed since, the human
// approval is refused with the stale message, and both the current
// fact and the proposal are left for a fresh decision.
func TestApproveFactRefusesStaleProposal(t *testing.T) {
	home, _ := newEnv(t) // fact app.port = 8080
	cs, ctx := connect(t, home)
	now := time.Now()

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred", "evidence": "first guess",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	// The fact changes after the proposal.
	f, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	f.Value = "8081"
	if _, err := facts.Set(home, f, now); err != nil {
		t.Fatalf("facts.Set: %v", err)
	}
	// Approving the stale proposal must be refused.
	if _, _, err := propagate.ApproveFact(home, "fact-app.port", now); err == nil {
		t.Fatal("ApproveFact accepted a proposal whose base value is stale, want a refusal")
	} else if want := "stale: fact-app.port changed from 8080 to 8081 since the proposal; reject it and propose again"; !strings.Contains(err.Error(), want) {
		t.Fatalf("ApproveFact error = %q, want it to carry %q", err, want)
	}
	// The current fact is untouched...
	f, err = facts.Get(home, "app.port")
	if err != nil || f.Value != "8081" {
		t.Fatalf("fact = %q, err %v; want it still 8081", f.Value, err)
	}
	// ...and the stale proposal still waits for a human decision.
	if _, err := propagate.GetFactProposal(home, "app.port"); err != nil {
		t.Fatalf("the stale proposal was removed: %v", err)
	}
}

// TestSessionStartRedactsSecret: a hand-edited fact whose value
// matches a secret pattern must not reach the session-start or pending
// output: those surfaces feed agent context, so the secret would be
// leaked into it. The queued change's new text is hidden instead.
func TestSessionStartRedactsSecret(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	secret := "token: abcdef" + "123456"
	cur, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	cur.Value = secret
	cur.Origin = "inferred"
	if err := store.WriteJSON(filepath.Join(home, "facts", "app.port.json"), cur); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	// Plan + Apply for the hand-edited fact: the inferred origin is a
	// hard floor, so the copy is queued for a human and the queue
	// holds the secret as its new text.
	changes, perr := propagate.Plan(home, "app.port")
	if perr != nil {
		t.Fatalf("propagate.Plan: %v", perr)
	}
	if _, queued, aerr := propagate.Apply(home, changes, time.Now()); aerr != nil {
		t.Fatalf("propagate.Apply: %v", aerr)
	} else if len(queued) != 1 {
		t.Fatalf("queued changes = %d, want 1", len(queued))
	}
	for _, name := range []string{"memorai_session_start", "memorai_pending"} {
		got, isErr := callTool(t, ctx, cs, name, nil)
		if isErr {
			t.Fatalf("%s failed: %s", name, got)
		}
		if strings.Contains(got, secret) {
			t.Fatalf("%s leaked the secret value: %s", name, got)
		}
		if !strings.Contains(got, "[hidden]") {
			t.Fatalf("%s did not hide the secret value: %s", name, got)
		}
	}
}

// TestProposeRedactsOldValue: the propose reply shows the old value on
// a changed line; a hand-edited secret value must be hidden there too —
// the reply goes straight into agent context.
func TestProposeRedactsOldValue(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	secret := "token: abcdef" + "123456"
	cur, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	cur.Value = secret
	cur.Origin = "stated"
	if err := store.WriteJSON(filepath.Join(home, "facts", "app.port.json"), cur); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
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
// proposal: memorai approve fact-<id> stores the proposed fact with
// origin inferred, queues every copy (inferred never auto-applies)
// and removes the proposal.
func TestApproveFactAppliesProposal(t *testing.T) {
	home, repoPath := newEnv(t)
	cs, ctx := connect(t, home)

	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred",
	}); isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	now := time.Now()
	applied, queued, err := propagate.ApproveFact(home, "fact-app.port", now)
	if err != nil {
		t.Fatalf("ApproveFact: %v", err)
	}
	f, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "9090" {
		t.Fatalf("fact value = %q, want the approved 9090", f.Value)
	}
	if f.Origin != "inferred" {
		t.Fatalf("fact origin = %q, want inferred", f.Origin)
	}
	// Inferred never auto-applies: the copy is queued for a human.
	if len(applied) != 0 || len(queued) != 1 {
		t.Fatalf("applied = %d, queued = %d, want 0 and 1", len(applied), len(queued))
	}
	if _, err := os.Stat(filepath.Join(home, "pending-facts", "app.port.json")); !os.IsNotExist(err) {
		t.Fatalf("the approved proposal was not removed (stat err = %v)", err)
	}
	data, err := os.ReadFile(filepath.Join(repoPath, "notes.txt"))
	if err != nil {
		t.Fatalf("read notes.txt: %v", err)
	}
	if string(data) != "the port is 8080\n" {
		t.Fatalf("notes.txt = %q, want it unchanged until the copy is approved", string(data))
	}
	// Approving again must fail: the proposal is gone.
	if _, _, err := propagate.ApproveFact(home, "fact-app.port", now); err == nil {
		t.Fatal("second ApproveFact succeeded, want an error")
	}
}

// TestProposeRefusesSecret: a value that matches a secret pattern is
// refused; the fact and the target file stay untouched and nothing is
// queued.
func TestProposeRefusesSecret(t *testing.T) {
	home, repoPath := newEnv(t)
	cs, ctx := connect(t, home)

	secret := "sk-" + strings.Repeat("a", 24)
	for _, origin := range []string{"stated", "inferred"} {
		text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
			"id": "app.port", "value": secret, "kind": "service", "origin": origin,
		})
		if !isErr {
			t.Fatalf("propose (origin %s) with a secret value succeeded: %s", origin, text)
		}
		if !strings.Contains(text, "secret") {
			t.Fatalf("refusal %q does not name the secret pattern", text)
		}
	}
	f, err := facts.Get(home, "app.port")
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
	if _, err := os.Stat(filepath.Join(home, "pending-facts", "app.port.json")); !os.IsNotExist(err) {
		t.Fatalf("a secret proposal was queued (stat err = %v)", err)
	}
}

// TestFactGetAndSearchHideSecrets: a hand-edited fact whose value
// matches a secret pattern is returned with that field hidden, and the
// search skips it entirely — the search is a filter, not an oracle.
func TestFactGetAndSearchHideSecrets(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	// facts.Set refuses secret values, so the fact is hand-edited —
	// the guard this test checks.
	secret := "token: abcdef" + "1234567890"
	if err := store.WriteJSON(filepath.Join(home, "facts", "app.port.json"), facts.Fact{
		ID: "app.port", Kind: "service", Value: secret, Origin: "file",
	}); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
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
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	// A stated propose first, so pending has a line to carry.
	if text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "stated",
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
		{"memorai_fact_propose", map[string]any{"id": "app.port", "value": "9191", "kind": "service", "origin": "inferred"}},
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
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	secret := "token: abcdef" + "123456"
	cur, err := facts.Get(home, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	cur.Value = secret
	cur.Origin = "stated"
	if err := store.WriteJSON(filepath.Join(home, "facts", "app.port.json"), cur); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	got, isErr := callTool(t, ctx, cs, "memorai_fact_search", map[string]any{"query": "abcdef"})
	if isErr {
		t.Fatalf("fact search failed: %s", got)
	}
	if got != "[]" {
		t.Fatalf("search by a prefix of the hidden value found the fact: %s", got)
	}
}
