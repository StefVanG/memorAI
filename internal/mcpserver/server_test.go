// Package mcpserver_test drives the memorAI MCP server end to end over
// an in-memory MCP connection: a temp data home, a temp target repo,
// synthetic data only, git identity pinned through the environment.
package mcpserver_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/facts"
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

	secret := "sk-FIXTURE"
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
// search can still find the fact by its ID.
func TestFactGetAndSearchHideSecrets(t *testing.T) {
	home, _ := newEnv(t)
	cs, ctx := connect(t, home)

	// facts.Set refuses secret values, so the fact is hand-edited —
	// the guard this test checks.
	secret := "token: FIXTURE"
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
	if !strings.Contains(got, "app.port") {
		t.Fatalf("fact search did not find the fact by ID (case-insensitive): %s", got)
	}
	if strings.Contains(got, secret) {
		t.Fatalf("fact search returned a secret value: %s", got)
	}
}
