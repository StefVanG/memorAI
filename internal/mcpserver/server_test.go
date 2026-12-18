// Package mcpserver_test drives the memorAI MCP server end to end over
// an in-memory MCP connection: a temp data home, a temp target repo,
// synthetic data only, git identity pinned through the environment.
package mcpserver_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/mcpserver"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/sightings"
	"github.com/StefVanG/memorai/internal/skill"
	"github.com/StefVanG/memorai/internal/store"
	"github.com/StefVanG/memorai/internal/usage"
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
	id, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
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

// connect wires a client named "test" to a server built for home
// whose working directory is a temp dir outside every repo (scope
// repo and the repo-local approval rule are unavailable). The context
// and the client session are closed when the test ends.
func connect(t *testing.T, home string, d *db.DB) (*mcp.ClientSession, context.Context) {
	return connectAs(t, home, t.TempDir(), "test", d)
}

// connectAs wires a client with the clientInfo name name to a server
// built for home whose working directory is workdir: the server
// resolves the repo it runs in from workdir at start-up, and the
// client name is the identity the server records (design §6). The
// context and the client session are closed when the test ends.
func connectAs(t *testing.T, home, workdir, name string, d *db.DB) (*mcp.ClientSession, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(d, home, workdir).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: name, Version: "v0.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, ctx
}

// setReviewerAgent rewrites the data home's config.json with the
// reviewer_agent key set to name, the way a user would by hand.
func setReviewerAgent(t *testing.T, home, name string) {
	t.Helper()
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.ReviewerAgent = name
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(home, "config.json"), data, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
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

// TestListsEveryTool: the server exposes the six phase-0 tools plus
// the four record tools, the three scoped review tools (approve,
// reject, show), the mined-queue tool (review_next), the two recall
// tools (query, brief), the two picture tools (picture,
// picture_update), the edge tool (memorai_edge) and the impact tool
// (memorai_impact) — and no bare approve, reject or edited tool: a
// decision tool must carry the "memorai_review_" prefix that scopes
// it (design §6).
func TestListsEveryTool(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		for _, banned := range []string{"memorai_approve", "memorai_reject", "memorai_edited"} {
			if tool.Name == banned {
				t.Fatalf("tool %q is a bare human-only operation", tool.Name)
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
		"memorai_note",
		"memorai_decision",
		"memorai_lesson",
		"memorai_rule",
		"memorai_review_approve",
		"memorai_review_reject",
		"memorai_review_show",
		"memorai_review_next",
		"memorai_query",
		"memorai_brief",
		"memorai_picture",
		"memorai_picture_update",
		"memorai_edge",
		"memorai_impact",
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

// TestSkillToolsAreRegistered (agent adoption, task 1): the skill's
// table is the list of tools an agent should call unprompted, so
// every name in it must be a registered MCP tool — a skill line
// that points at a tool the server does not offer is a broken
// promise.
func TestSkillToolsAreRegistered(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	seen := map[string]bool{}
	for _, tool := range res.Tools {
		seen[tool.Name] = true
	}
	for _, name := range skill.Tools() {
		if !seen[name] {
			t.Errorf("the skill names %s, which the server does not register", name)
		}
	}
}

// TestNoUnattendedMCPTool: unattended mode is user-only, from the
// CLI (design §6): the MCP tool list carries nothing named
// *unattended* — an agent can never switch itself into the ability
// to decide review items.
func TestNoUnattendedMCPTool(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range res.Tools {
		if strings.Contains(tool.Name, "unattended") {
			t.Fatalf("tool %q exposes unattended mode over MCP; only the CLI may switch it", tool.Name)
		}
	}
}

// TestReviewNextDescribesCoreClaimRule (phase 6, task 6): the
// decision rule for mined candidates is part of the tool contract,
// not of the invoking prompt — the instruction that got the first
// real batch to sound decisions must live in the tools/list
// description, so every reviewer client sees it: the quotes are cut
// excerpts and the core claim is what to judge.
func TestReviewNextDescribesCoreClaimRule(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var desc string
	for _, tool := range res.Tools {
		if tool.Name == "memorai_review_next" {
			desc = tool.Description
			break
		}
	}
	if desc == "" {
		t.Fatal("ListTools has no memorai_review_next")
	}
	for _, want := range []string{"core claim", "cut"} {
		if !strings.Contains(desc, want) {
			t.Errorf("memorai_review_next description has no %q: %s", want, desc)
		}
	}
}

// TestReviewDescriptionsStateRealEligibility (phase 6, task 8,
// Codex #7): the tools/list descriptions of memorai_review_next and
// memorai_review_approve state the eligibility the decision rule
// actually implements (review.MayDecide) and carry the same
// rejection criteria: mined candidates and items in a trial or auto
// bucket at once, other items while the user is away or after the
// configured wait, the reviewer's own proposals and a rule the user
// stated never — the core-claim rule scoped to items whose evidence
// is a session excerpt, the rest judged against their own evidence.
func TestReviewDescriptionsStateRealEligibility(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	descs := map[string]string{}
	for _, tool := range res.Tools {
		if tool.Name == "memorai_review_next" || tool.Name == "memorai_review_approve" {
			descs[tool.Name] = tool.Description
		}
	}
	for _, name := range []string{"memorai_review_next", "memorai_review_approve"} {
		desc, ok := descs[name]
		if !ok {
			t.Fatalf("ListTools has no %s", name)
		}
		for _, want := range []string{
			"core claim", "cut",
			"trial or auto",
			"unattended", "review_fallback_minutes",
			"own proposals", "user stated",
			"flagged", "own evidence",
			"unsupported or contradicted", "transient", "secret",
		} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s description has no %q:\n%s", name, want, desc)
			}
		}
	}
}

// TestToolSchemasSaidByEnum (phase rf, task 1, finding 13): the
// five attribution tools publish said_by in their input schemas —
// required, an enum of the two values, with a field description —
// so the client's model sees the constraint in tools/list; the
// server's own check stays behind it.
func TestToolSchemasSaidByEnum(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)

	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, name := range []string{"memorai_note", "memorai_decision", "memorai_lesson", "memorai_rule", "memorai_edge"} {
		var tool *mcp.Tool
		for _, tl := range res.Tools {
			if tl.Name == name {
				tool = tl
				break
			}
		}
		if tool == nil {
			t.Fatalf("ListTools has no %s", name)
		}
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("%s input schema is %T, want a JSON object", name, tool.InputSchema)
		}
		required, ok := schema["required"].([]any)
		if !ok {
			t.Fatalf("%s schema has no required list: %v", name, schema["required"])
		}
		hasSaidBy := false
		for _, r := range required {
			if r == "said_by" {
				hasSaidBy = true
			}
		}
		if !hasSaidBy {
			t.Fatalf("%s does not require said_by: required = %v", name, required)
		}
		props, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s schema has no properties: %v", name, schema["properties"])
		}
		saidBy, ok := props["said_by"].(map[string]any)
		if !ok {
			t.Fatalf("%s schema has no said_by property", name)
		}
		enum, ok := saidBy["enum"].([]any)
		if !ok {
			t.Fatalf("%s said_by has no enum: %v", name, saidBy)
		}
		if len(enum) != 2 || enum[0] != "user" || enum[1] != "agent" {
			t.Fatalf("%s said_by enum = %v, want [user agent]", name, enum)
		}
		desc, _ := saidBy["description"].(string)
		if desc == "" {
			t.Fatalf("%s said_by has no field description", name)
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
		{"memorai_query", map[string]any{"text": "port"}},
		{"memorai_brief", nil},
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

// TestNoteSaidByUserStoredDirectly: a record the agent records as
// said_by user — a note, a decision or a lesson — is stored
// directly: source class S1, statement evidence flagged as the
// agent's account (design §4). A rule is the exception (phase rf,
// task 1, finding 1): it is queued for the user's own confirmation.
func TestNoteSaidByUserStoredDirectly(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connectAs(t, home, t.TempDir(), "a", d)

	tool := func(name string, args map[string]any) string {
		text, isErr := callTool(t, ctx, cs, name, args)
		if isErr {
			t.Fatalf("%s (said_by user) failed: %s", name, text)
		}
		return text
	}
	stored := func(kind, key string) records.Record {
		r, err := records.Get(d, kind, key, "global")
		if err != nil {
			t.Fatalf("records.Get %s %s: %v", kind, key, err)
		}
		if r.SourceClass != "S1" {
			t.Fatalf("%s source class = %q, want S1 (stated by the user)", kind, r.SourceClass)
		}
		if len(r.Evidence) != 1 || r.Evidence[0].Kind != "statement" || !r.Evidence[0].AgentsAccount {
			t.Fatalf("%s evidence = %+v, want one statement evidence flagged as the agent's account", kind, r.Evidence)
		}
		return r
	}

	text := tool("memorai_note", map[string]any{
		"key": "style.greeting", "text": "say hi first", "scope": "global",
		"said_by": "user", "evidence": "the user asked at the start of the session",
	})
	if !strings.Contains(text, "stored: note style.greeting") {
		t.Fatalf("note reply %q does not confirm the store", text)
	}
	stored("note", "style.greeting")

	text = tool("memorai_decision", map[string]any{
		"key": "db.driver", "question": "which sqlite driver?", "choice": "modernc",
		"scope": "global", "said_by": "user", "evidence": "the user chose it in the session",
	})
	if !strings.Contains(text, "stored: decision db.driver") {
		t.Fatalf("decision reply %q does not confirm the store", text)
	}
	stored("decision", "db.driver")

	text = tool("memorai_lesson", map[string]any{
		"key": "port-pitfall", "tried": "changed the port", "outcome": "the site broke",
		"scope": "global", "said_by": "user", "evidence": "the user says so",
	})
	if !strings.Contains(text, "stored: lesson port-pitfall") {
		t.Fatalf("lesson reply %q does not confirm the store", text)
	}
	stored("lesson", "port-pitfall")
}

// TestRuleSaidByUserQueuesForUser (phase rf, task 1, finding 1): a
// rule the agent records as said_by user is never stored over MCP —
// only the user may decide it — so it is queued with the S1 source
// class the user's statement earns, and the reply says it waits for
// the user's confirmation.
func TestRuleSaidByUserQueuesForUser(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connectAs(t, home, t.TempDir(), "a", d)

	text, isErr := callTool(t, ctx, cs, "memorai_rule", map[string]any{
		"key": "style.tabs", "text": "always use tabs", "scope": "global",
		"said_by": "user", "evidence": "the user stated it in the session",
	})
	if isErr {
		t.Fatalf("rule (said_by user) failed: %s", text)
	}
	if !strings.Contains(text, "waits for your confirmation") {
		t.Fatalf("rule reply %q does not say it waits for the user's confirmation", text)
	}
	if _, err := records.Get(d, "rule", "style.tabs", "global"); err == nil {
		t.Fatal("the rule was stored over MCP, want it only queued for the user")
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want 1", len(items))
	}
	if items[0].Target != "rule" {
		t.Fatalf("item target = %q, want rule", items[0].Target)
	}
	if items[0].Record.SourceClass != "S1" {
		t.Fatalf("proposed source class = %q, want S1 (the user's statement)", items[0].Record.SourceClass)
	}
}

// TestLessonSubjectsMCP: memorai_lesson takes the files the lesson
// is about as subjects, in the ParseEnd form: the stored record
// carries them canonical — the repo resolved to its full identity,
// the line dropped — and a subject the store cannot resolve is an
// error, with nothing stored.
func TestLessonSubjectsMCP(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connect(t, home, d)
	id, err := repos.Identity(repoPath, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}

	text, isErr := callTool(t, ctx, cs, "memorai_lesson", map[string]any{
		"key": "port-pitfall", "tried": "changed the port", "outcome": "the site broke",
		"evidence": "the user says so", "said_by": "user",
		"subjects": []string{"app:notes.txt"},
	})
	if isErr {
		t.Fatalf("lesson (subjects) failed: %s", text)
	}
	if !strings.Contains(text, "stored: lesson port-pitfall") {
		t.Fatalf("lesson reply %q does not confirm the store", text)
	}
	r, err := records.Get(d, "lesson", "port-pitfall", "global")
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if len(r.Subjects) != 1 || r.Subjects[0] != id+":notes.txt" {
		t.Fatalf("stored subjects = %v, want the canonical %q", r.Subjects, id+":notes.txt")
	}

	// A subject with a line: the line is dropped, so the re-store is
	// the same content — a no-op.
	text, isErr = callTool(t, ctx, cs, "memorai_lesson", map[string]any{
		"key": "port-pitfall", "tried": "changed the port", "outcome": "the site broke",
		"evidence": "the user says so", "said_by": "user",
		"subjects": []string{"app:notes.txt:1"},
	})
	if isErr {
		t.Fatalf("lesson (line subject) failed: %s", text)
	}
	if !strings.Contains(text, "unchanged: lesson port-pitfall") {
		t.Fatalf("lesson reply %q, want unchanged (the line is dropped from the subject)", text)
	}

	// A subject the store cannot resolve: an error, nothing stored.
	text, isErr = callTool(t, ctx, cs, "memorai_lesson", map[string]any{
		"key": "bad", "tried": "x", "outcome": "y",
		"evidence": "e", "said_by": "user",
		"subjects": []string{"nowhere:notes.txt"},
	})
	if !isErr || !strings.Contains(text, "nowhere") {
		t.Fatalf("lesson (unknown repo) = %q, isError %v, want an error naming the repo", text, isErr)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM records WHERE kind='lesson'`).Scan(&n); err != nil {
		t.Fatalf("count lessons: %v", err)
	}
	if n != 1 {
		t.Fatalf("records has %d lesson rows, want 1 (the refusal stores nothing)", n)
	}
}

// TestDecisionSaidByAgentQueued (Review Focus 2): a decision the
// agent came up with itself is never stored: it becomes an open
// review item with source class S3, the client name as its proposer,
// and the record stays out of the store until a second party decides.
func TestDecisionSaidByAgentQueued(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connectAs(t, home, t.TempDir(), "a", d)

	text, isErr := callTool(t, ctx, cs, "memorai_decision", map[string]any{
		"key": "db.driver", "question": "which sqlite driver?", "choice": "mattn",
		"scope": "global", "said_by": "agent", "evidence": "guessed from the build errors",
	})
	if isErr {
		t.Fatalf("decision (said_by agent) failed: %s", text)
	}
	if !strings.Contains(text, "queued for review: decision-") {
		t.Fatalf("decision reply %q does not say it was queued for review", text)
	}
	if _, err := records.Get(d, "decision", "db.driver", "global"); err == nil {
		t.Fatal("the agent's own decision was stored, want it only queued")
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open review items = %d, want 1", len(items))
	}
	if items[0].Target != "decision" || items[0].Proposer != "a" {
		t.Fatalf("item target = %q proposer %q, want decision / a (the client name)",
			items[0].Target, items[0].Proposer)
	}
	if items[0].Record.SourceClass != "S3" {
		t.Fatalf("proposed source class = %q, want S3 (an agent's own idea)", items[0].Record.SourceClass)
	}
}

// TestProposerCannotApproveOwnRecord (Review Focus 2, task 8 rule): an
// agent's own proposal is refused to the same client name — even in a
// second session, identity is recorded, not authenticated (design §6)
// — and the item waits for the user: scope no longer matters for
// deciding, so a second party in the repo is refused too, until the
// configured reviewer agent decides it while the user is away.
func TestProposerCannotApproveOwnRecord(t *testing.T) {
	home, repoPath, d := newEnv(t)
	// The server runs inside the temp repo: scope repo resolves
	// against it for writing; deciding ignores the scope.
	ca, ctx := connectAs(t, home, repoPath, "a", d)

	text, isErr := callTool(t, ctx, ca, "memorai_rule", map[string]any{
		"key": "style.tabs", "text": "always use tabs", "scope": "repo",
		"said_by": "agent", "evidence": "guessed from the lint config",
	})
	if isErr {
		t.Fatalf("rule (said_by agent) failed: %s", text)
	}
	if !strings.Contains(text, "queued for review: rule-") {
		t.Fatalf("rule reply %q does not say it was queued", text)
	}
	items, err := review.Open(d)
	if err != nil || len(items) != 1 {
		t.Fatalf("review.Open: items %d, err %v", len(items), err)
	}
	id := fmt.Sprintf("rule-%d", items[0].ID)

	// The second session with the same client name is still the
	// proposer: with no reviewer agent configured, the item waits
	// for the user, and the refusal says so.
	cb, ctxB := connectAs(t, home, repoPath, "a", d)
	text, isErr = callTool(t, ctxB, cb, "memorai_review_approve", map[string]any{
		"id": id, "checked": "checked the lint config",
	})
	if !isErr {
		t.Fatalf("the proposer approved its own rule: %s", text)
	}
	if !strings.Contains(text, "this item waits for the user") {
		t.Fatalf("refusal %q does not say the item waits for the user", text)
	}
	if _, err := records.Get(d, "rule", "style.tabs", "repo:"+rootID(t, repoPath)); err == nil {
		t.Fatal("the rule was stored, want it still pending after a refused approval")
	}

	// A second party inside the repo is not enough on its own (task
	// 8 rule): the item still waits for the user.
	cc, ctxC := connectAs(t, home, repoPath, "b", d)
	text, isErr = callTool(t, ctxC, cc, "memorai_review_approve", map[string]any{
		"id": id, "checked": "checked the lint config",
	})
	if !isErr {
		t.Fatalf("an in-repo second party approved without being the reviewer agent: %s", text)
	}
	if !strings.Contains(text, "this item waits for the user") {
		t.Fatalf("refusal %q does not say the item waits for the user", text)
	}

	// The reviewer agent, while the user is away (unattended), decides it.
	setReviewerAgent(t, home, "b")
	now := time.Now()
	if err := review.SetUnattended(d, now.Add(time.Hour), now); err != nil {
		t.Fatalf("review.SetUnattended: %v", err)
	}
	text, isErr = callTool(t, ctxC, cc, "memorai_review_approve", map[string]any{
		"id": id, "checked": "checked the lint config",
	})
	if isErr {
		t.Fatalf("approval by the reviewer agent failed: %s", text)
	}
	if !strings.Contains(text, "approved: "+id) {
		t.Fatalf("approval reply %q does not confirm the approval", text)
	}
	r, err := records.Get(d, "rule", "style.tabs", "repo:"+rootID(t, repoPath))
	if err != nil {
		t.Fatalf("records.Get: %v", err)
	}
	if r.Text != "always use tabs" || r.SourceClass != "S3" {
		t.Fatalf("record = %q %q, want the proposed text with source class S3", r.Text, r.SourceClass)
	}
}

// rootID returns the root commit id of the repo at path (no
// repo_names: the plain root commit identity).
func rootID(t *testing.T, path string) string {
	t.Helper()
	id, err := repos.Identity(path, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	return id
}

// TestReviewShowReturnsTheDetail: memorai_review_show is read-only
// and available to any client: it returns the item's full detail —
// every field of the proposal, its evidence, and the current version
// it would replace — so the decider sees everything they approve
// (design §6).
func TestReviewShowReturnsTheDetail(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)
	now := time.Now()
	base := records.Record{
		Kind: "decision", Key: "db.driver", Scope: "global", Text: "modernc",
		Question: "which sqlite driver", Reason: "pure Go",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated"}},
	}
	if _, _, err := records.Add(d, "cli", base, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	it, err := review.ProposeRecord(d, store.Config{}, "mcp", records.Record{
		Kind: "decision", Key: "db.driver", Scope: "global", Text: "libsql",
		Question: "which sqlite driver, round two", Reason: "vendor maintained",
		WhyChanged: "revisited", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now)
	if err != nil {
		t.Fatalf("review.ProposeRecord: %v", err)
	}
	text, isErr := callTool(t, ctx, cs, "memorai_review_show", map[string]any{
		"id": fmt.Sprintf("decision-%d", it.ID),
	})
	if isErr {
		t.Fatalf("memorai_review_show errored: %s", text)
	}
	for _, want := range []string{
		"which sqlite driver, round two", // the proposed question
		"vendor maintained",              // the proposed reason
		"revisited",                      // the proposed why_changed
		"modernc",                        // the current version's choice
		"guessed in session",             // the proposal's evidence
	} {
		if !strings.Contains(text, want) {
			t.Errorf("memorai_review_show output lacks %q:\n%s", want, text)
		}
	}
}

// TestReviewerAgentDecidesWhileUserAway: the task 8 rule — the user
// first, the configured reviewer agent as backup: with reviewer_agent
// empty every MCP session is refused; a fresh item waits for the
// user even for the configured reviewer agent until the user is away
// (unattended mode); while the user is away, the reviewer agent
// decides and every other client stays refused.
func TestReviewerAgentDecidesWhileUserAway(t *testing.T) {
	home, _, d := newEnv(t)
	cA, ctxA := connectAs(t, home, t.TempDir(), "a", d)

	text, isErr := callTool(t, ctxA, cA, "memorai_note", map[string]any{
		"key": "app.owner", "text": "the service is mine", "scope": "global",
		"said_by": "agent", "evidence": "guessed from the repo",
	})
	if isErr {
		t.Fatalf("note (said_by agent) failed: %s", text)
	}
	items, err := review.Open(d)
	if err != nil || len(items) != 1 {
		t.Fatalf("review.Open: items %d, err %v", len(items), err)
	}
	id := fmt.Sprintf("note-%d", items[0].ID)

	cB, ctxB := connectAs(t, home, t.TempDir(), "b", d)
	// reviewer_agent is empty: no MCP session may decide the item.
	text, isErr = callTool(t, ctxB, cB, "memorai_review_approve", map[string]any{
		"id": id, "checked": "checked with the user",
	})
	if !isErr {
		t.Fatalf("b decided a global item with reviewer_agent empty: %s", text)
	}
	if !strings.Contains(text, "this item waits for the user") {
		t.Fatalf("refusal %q does not say the item waits for the user", text)
	}

	// Configure b as the reviewer agent: a fresh item still waits
	// for the user — the user is present and the fallback has not
	// run, so the refusal names the reviewer agent's two windows.
	setReviewerAgent(t, home, "b")
	text, isErr = callTool(t, ctxB, cB, "memorai_review_approve", map[string]any{
		"id": id, "checked": "checked with the user",
	})
	if !isErr {
		t.Fatalf("b decided a fresh item while the user is present: %s", text)
	}
	if !strings.Contains(text, "the reviewer agent may decide it after 15 minutes or while the user is away") {
		t.Fatalf("refusal %q does not name the reviewer agent's two windows", text)
	}

	// The user says away (unattended): b may decide now.
	now := time.Now()
	if err := review.SetUnattended(d, now.Add(time.Hour), now); err != nil {
		t.Fatalf("review.SetUnattended: %v", err)
	}
	text, isErr = callTool(t, ctxB, cB, "memorai_review_approve", map[string]any{
		"id": id, "checked": "checked with the user",
	})
	if isErr {
		t.Fatalf("the reviewer agent was refused while the user is away: %s", text)
	}
	if !strings.Contains(text, "approved: "+id) {
		t.Fatalf("approval reply %q does not confirm the approval", text)
	}

	// a (a different client name) is still refused on a fresh item,
	// unattended or not.
	if text, isErr := callTool(t, ctxA, cA, "memorai_note", map[string]any{
		"key": "app.maintainer", "text": "maintained by the platform team", "scope": "global",
		"said_by": "agent", "evidence": "guessed from the repo",
	}); isErr {
		t.Fatalf("second note failed: %s", text)
	}
	items, err = review.Open(d)
	if err != nil || len(items) != 1 {
		t.Fatalf("review.Open: items %d, err %v", len(items), err)
	}
	id2 := fmt.Sprintf("note-%d", items[0].ID)
	text, isErr = callTool(t, ctxA, cA, "memorai_review_approve", map[string]any{
		"id": id2, "checked": "checked with the user",
	})
	if !isErr {
		t.Fatalf("a decided an item that needs the reviewer agent: %s", text)
	}
	if !strings.Contains(text, "the reviewer agent may decide it after 15 minutes or while the user is away") {
		t.Fatalf("refusal %q does not name the reviewer agent's two windows", text)
	}
}

// TestFactProposalRecordsClientName: the fact proposal path records
// the real client name as proposer (it used to record a flat "mcp"
// for everyone), so the own-proposal hold applies to fact items
// too: with the proposer made the reviewer agent and unattended mode
// on, the decision rule refuses before any write — the reviewer's
// own item waits for the user, whatever the window (phase 4, review
// round 1, C6 moved the hold to MayDecide, ahead of the Approve
// proposer rule).
func TestFactProposalRecordsClientName(t *testing.T) {
	home, _, d := newEnv(t)
	cs, ctx := connectAs(t, home, t.TempDir(), "a", d)

	text, isErr := callTool(t, ctx, cs, "memorai_fact_propose", map[string]any{
		"id": "app.port", "value": "9090", "kind": "service", "origin": "inferred",
		"evidence": "guessed in session",
	})
	if isErr {
		t.Fatalf("propose (inferred) failed: %s", text)
	}
	items, err := review.Open(d)
	if err != nil || len(items) != 1 {
		t.Fatalf("review.Open: items %d, err %v", len(items), err)
	}
	if items[0].Proposer != "a" {
		t.Fatalf("proposer = %q, want the client name a", items[0].Proposer)
	}
	setReviewerAgent(t, home, "a")
	// The item is fresh and the user is present: without unattended
	// mode the routing rule would refuse first, so switch it on to
	// reach the proposer rule — the point of this test.
	now := time.Now()
	if err := review.SetUnattended(d, now.Add(time.Hour), now); err != nil {
		t.Fatalf("review.SetUnattended: %v", err)
	}
	id := "fact-" + strconv.FormatInt(items[0].ID, 10)
	text, isErr = callTool(t, ctx, cs, "memorai_review_approve", map[string]any{
		"id": id, "checked": "checked with the user",
	})
	if !isErr {
		t.Fatalf("a approved its own fact proposal: %s", text)
	}
	if !strings.Contains(text, "this item waits for the user") {
		t.Fatalf("refusal %q does not name the own-proposal hold", text)
	}
	items, err = review.Open(d)
	if err != nil || len(items) != 1 {
		t.Fatalf("review.Open after the refusal: items %d, err %v", len(items), err)
	}
}

// TestInitializeCarriesRules (Review Focus 4): the server's
// initialize response carries the preamble plus the current in-scope
// rules with their citation — the rules an agent must follow are in
// the agent's context from the first message, without a tool call. A
// rule from another repo is in the store but out of scope for this
// server's working directory: it must not appear.
func TestInitializeCarriesRules(t *testing.T) {
	home, repoPath, d := newEnv(t)
	now := time.Now()
	id := rootID(t, repoPath)
	if _, _, err := records.Add(d, "cli", records.Record{
		Kind: "rule", Key: "deploy.order", Scope: "repo:" + id,
		Text:        "deploy the API before the site",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "the user fixed it at the start of the project"}},
	}, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	// A rule of another repo: stored, but out of scope here.
	if _, _, err := records.Add(d, "cli", records.Record{
		Kind: "rule", Key: "style.tabs", Scope: "repo:" + strings.Repeat("b", 40),
		Text:        "always use tabs",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated in the other repo"}},
	}, now); err != nil {
		t.Fatalf("records.Add (other repo): %v", err)
	}

	cs, _ := connectAs(t, home, repoPath, "test", d)
	instr := cs.InitializeResult().Instructions
	if !strings.Contains(instr, recall.Preamble) {
		t.Errorf("instructions %q do not carry the preamble", instr)
	}
	if !strings.Contains(instr, "deploy.order: deploy the API before the site") {
		t.Errorf("instructions %q do not carry the in-scope rule", instr)
	}
	if !strings.Contains(instr, "[the user fixed it at the start of the project]") {
		t.Errorf("instructions %q do not carry the rule's citation", instr)
	}
	if strings.Contains(instr, "always use tabs") {
		t.Errorf("instructions %q carry a rule from another repo", instr)
	}
}

// TestQueryAndBriefTools: the query tool answers from the scoped
// store — records and facts, rendered, nothing out of scope — and the
// brief tool reports the current scoped decisions (with their
// citation) and the pending count.
func TestQueryAndBriefTools(t *testing.T) {
	home, repoPath, d := newEnv(t)
	now := time.Now()
	id := rootID(t, repoPath)
	if _, _, err := records.Add(d, "cli", records.Record{
		Kind: "decision", Key: "db.driver", Scope: "repo:" + id,
		Text:        "modernc",
		Question:    "which sqlite driver?",
		Reason:      "pure Go and no cgo",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "decided in the design review"}},
	}, now); err != nil {
		t.Fatalf("records.Add: %v", err)
	}
	// A decision of another repo: stored, but out of scope here.
	if _, _, err := records.Add(d, "cli", records.Record{
		Kind: "decision", Key: "cache.ttl", Scope: "repo:" + strings.Repeat("b", 40),
		Text:        "10 minutes",
		Question:    "how long to cache?",
		SourceClass: "S1",
		Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated elsewhere"}},
	}, now); err != nil {
		t.Fatalf("records.Add (other repo): %v", err)
	}

	cs, ctx := connectAs(t, home, repoPath, "test", d)
	text, isErr := callTool(t, ctx, cs, "memorai_query", map[string]any{"text": "cgo"})
	if isErr {
		t.Fatalf("query failed: %s", text)
	}
	if !strings.Contains(text, "decision db.driver [repo:"+id+"]") {
		t.Fatalf("query %q did not find the in-scope decision", text)
	}
	if !strings.Contains(text, "reason: pure Go and no cgo") {
		t.Fatalf("query %q did not render the reason", text)
	}
	if strings.Contains(text, "cache.ttl") {
		t.Fatalf("query %q found a record from another repo", text)
	}
	// The fact pass: newEnv's app.port is a global fact, found by
	// its exact key.
	text, isErr = callTool(t, ctx, cs, "memorai_query", map[string]any{"text": "app.port"})
	if isErr {
		t.Fatalf("query (fact key) failed: %s", text)
	}
	if !strings.Contains(text, "fact app.port [global]") {
		t.Fatalf("query %q did not find the global fact by key", text)
	}

	brief, isErr := callTool(t, ctx, cs, "memorai_brief", nil)
	if isErr {
		t.Fatalf("brief failed: %s", brief)
	}
	if !strings.Contains(brief, "Decisions") ||
		!strings.Contains(brief, "- db.driver: modernc [decided in the design review]") {
		t.Fatalf("brief %q did not carry the decision line", brief)
	}
	if strings.Contains(brief, "cache.ttl") {
		t.Fatalf("brief %q carried a record from another repo", brief)
	}
}

// TestPictureTools: the two picture tools over the in-process client.
// A server whose workdir is a temp git repo: an update stores one
// section, and the read returns the map line for the section's file
// plus the section as fresh, with the client's name as its writer.
// Outside a repo both tools refuse with the per-repo error, and the
// tool list holds twenty tools including both picture names.
func TestPictureTools(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connectAs(t, home, repoPath, "test", d)

	// Update one section bound to the repo's tracked notes.txt.
	text, isErr := callTool(t, ctx, cs, "memorai_picture_update", map[string]any{
		"sections": []map[string]any{{
			"title": "the app", "text": "the app serves notes",
			"files": []string{"notes.txt"}, "read": []string{"notes.txt"},
		}},
	})
	if isErr {
		t.Fatalf("picture update failed: %s", text)
	}
	if !strings.Contains(text, "written: 1") {
		t.Fatalf("picture update reply %q does not report the written section", text)
	}

	// The read carries the map line for the bound file and the section
	// as fresh, with the client's name as writer.
	text, isErr = callTool(t, ctx, cs, "memorai_picture", nil)
	if isErr {
		t.Fatalf("picture failed: %s", text)
	}
	if !strings.Contains(text, "notes.txt") {
		t.Fatalf("picture output has no map line for notes.txt:\n%s", text)
	}
	if !strings.Contains(text, "## the app") {
		t.Fatalf("picture output has no section:\n%s", text)
	}
	if !strings.Contains(text, "fresh") {
		t.Fatalf("picture output has no fresh state:\n%s", text)
	}
	if !strings.Contains(text, "written by test") {
		t.Fatalf("picture output has no writer (the client name):\n%s", text)
	}
	if !strings.Contains(text, "agent's account") {
		t.Fatalf("picture output does not flag the section as the agent's account:\n%s", text)
	}

	// Outside a repo the read refuses with the per-repo error.
	co, ctxO := connectAs(t, home, t.TempDir(), "test", d)
	if text, isErr := callTool(t, ctxO, co, "memorai_picture", nil); !isErr {
		t.Fatalf("picture outside a repo succeeded: %s", text)
	} else if !strings.Contains(text, "not in a repo") {
		t.Fatalf("picture outside a repo = %q, want the not-in-a-repo error", text)
	}
	// ...and so does the update.
	if text, isErr := callTool(t, ctxO, co, "memorai_picture_update", map[string]any{
		"sections": []map[string]any{{
			"title": "x", "text": "t", "files": []string{"notes.txt"}, "read": []string{"notes.txt"},
		}},
	}); !isErr {
		t.Fatalf("picture update outside a repo succeeded: %s", text)
	} else if !strings.Contains(text, "not in a repo") {
		t.Fatalf("picture update outside a repo = %q, want the not-in-a-repo error", text)
	}

	// The tool list holds twenty tools including both picture names.
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(res.Tools) != 20 {
		t.Fatalf("ListTools returned %d tools, want 20", len(res.Tools))
	}
	seen := map[string]bool{}
	for _, tool := range res.Tools {
		seen[tool.Name] = true
	}
	for _, name := range []string{"memorai_picture", "memorai_picture_update"} {
		if !seen[name] {
			t.Errorf("tool list is missing %q", name)
		}
	}
}

// TestPictureToolsWithoutCommit: a server started in a freshly
// initialized checkout with no commit yet — no root commit, no repo
// identity — refuses both picture tools instead of serving or
// writing an empty identity two sessions would share.
func TestPictureToolsWithoutCommit(t *testing.T) {
	setTestIdentity(t)
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	empty := t.TempDir()
	runGit(t, empty, "init", "-b", "main")

	cs, ctx := connectAs(t, home, empty, "test", d)
	if text, isErr := callTool(t, ctx, cs, "memorai_picture", nil); !isErr {
		t.Fatalf("picture in a repo without a commit succeeded: %s", text)
	} else if !strings.Contains(text, "no commit yet") {
		t.Fatalf("picture in a repo without a commit = %q, want the no-commit error", text)
	}
	sections := map[string]any{
		"sections": []map[string]any{{
			"title": "s", "text": "t", "files": []string{"a.txt"}, "read": []string{"a.txt"},
		}},
	}
	if text, isErr := callTool(t, ctx, cs, "memorai_picture_update", sections); !isErr {
		t.Fatalf("picture update in a repo without a commit succeeded: %s", text)
	} else if !strings.Contains(text, "no commit yet") {
		t.Fatalf("picture update in a repo without a commit = %q, want the no-commit error", text)
	}
}

// TestPictureToolsOtherRepo: a session started in a parent repo that
// ignores its subfolders (/*/), each one its own repo. Without repo
// the picture tools keep the session's repo, so a nested repo's file
// is refused with an error naming the parent checkout; with repo set
// to the nested checkout's absolute path the update stores the
// section for the nested repo and the read shows it, while the
// session's own picture stays without it. A relative repo and a
// folder outside every checkout are refused.
func TestPictureToolsOtherRepo(t *testing.T) {
	home, _, d := newEnv(t)
	parent := filepath.Join(t.TempDir(), "sites")
	newRepo(t, parent, map[string]string{".gitignore": "/*/\n", "README.md": "sites\n"})
	nested := filepath.Join(parent, "site-core")
	newRepo(t, nested, map[string]string{"lib/tag-config.mjs": "export default {}\n"})
	cs, ctx := connectAs(t, home, parent, "test", d)

	section := []map[string]any{{
		"title": "tag config", "text": "the tag config of site-core",
		"files": []string{"lib/tag-config.mjs"}, "read": []string{"lib/tag-config.mjs"},
	}}

	// Without repo: the session's repo (the parent), whose error names it.
	parentTop, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	text, isErr := callTool(t, ctx, cs, "memorai_picture_update", map[string]any{"sections": section})
	if !isErr {
		t.Fatalf("update of a nested repo's file without repo succeeded: %s", text)
	}
	if !strings.Contains(text, "not a tracked file of the checkout "+parentTop) {
		t.Fatalf("update without repo = %q, want the error naming the checkout %s", text, parentTop)
	}

	// With repo: stored for the nested repo.
	text, isErr = callTool(t, ctx, cs, "memorai_picture_update", map[string]any{"sections": section, "repo": nested})
	if isErr || !strings.Contains(text, "written: 1") {
		t.Fatalf("update with repo = %q (error %v), want written: 1", text, isErr)
	}
	text, isErr = callTool(t, ctx, cs, "memorai_picture", map[string]any{"repo": nested})
	if isErr || !strings.Contains(text, "## tag config") || !strings.Contains(text, "fresh") {
		t.Fatalf("picture with repo = %q (error %v), want the fresh section", text, isErr)
	}
	text, isErr = callTool(t, ctx, cs, "memorai_picture", nil)
	if isErr {
		t.Fatalf("picture without repo failed: %s", text)
	}
	if strings.Contains(text, "## tag config") {
		t.Fatalf("the session's own picture carries the nested repo's section:\n%s", text)
	}

	// A relative repo and a folder outside every checkout are refused.
	for _, bad := range []struct{ repo, want string }{
		{"site-core", "absolute"},
		{t.TempDir(), "not a git checkout"},
	} {
		for tool, args := range map[string]map[string]any{
			"memorai_picture":        {"repo": bad.repo},
			"memorai_picture_update": {"sections": section, "repo": bad.repo},
		} {
			text, isErr := callTool(t, ctx, cs, tool, args)
			if !isErr || !strings.Contains(text, bad.want) {
				t.Fatalf("%s with repo %q = %q (error %v), want an error with %q", tool, bad.repo, text, isErr, bad.want)
			}
		}
	}
}

// TestEdgeTool: memorai_edge states the user's edge — stored
// verified, S1, shown by the CLI's edge list — and queues the
// agent's: an open review item with the quotes memorAI took from
// both ends, nothing stored until a second party decides.
func TestEdgeTool(t *testing.T) {
	home, _, d := newEnv(t)
	// A second tracked repo the edge points at: the image whose
	// Dockerfile the app's notes.txt template edge quotes.
	root := t.TempDir()
	imgDir := filepath.Join(root, "img")
	newRepo(t, imgDir, map[string]string{"Dockerfile": "FROM golang:1.24\nCOPY notes.txt /app/\n"})
	idImg, err := repos.Identity(imgDir, nil)
	if err != nil {
		t.Fatalf("repos.Identity: %v", err)
	}
	if err := repos.Save(d, "test", []repos.Repo{{ID: idImg, Name: "img", Path: imgDir, Role: "image"}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}

	cs, ctx := connect(t, home, d)

	// said_by user: the edge is stored, verified, S1.
	text, isErr := callTool(t, ctx, cs, "memorai_edge", map[string]any{
		"up": "img:Dockerfile:1", "down": "app:notes.txt:1", "relation": "template",
		"note": "app copies img's layout", "said_by": "user",
	})
	if isErr {
		t.Fatalf("memorai_edge (user) failed: %s", text)
	}
	es, err := edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 1 {
		t.Fatalf("edges.Current = %d edges, want 1", len(es))
	}
	if es[0].SourceClass != "S1" || es[0].Relation != "template" || es[0].Note != "app copies img's layout" {
		t.Fatalf("stored edge = %+v, want the user-stated template edge with its note", es[0])
	}
	if len(es[0].Evidence) != 2 || es[0].Evidence[0].Quote != "FROM golang:1.24" {
		t.Fatalf("stored evidence = %+v, want both ends quoted", es[0].Evidence)
	}

	// The CLI's edge list shows the stored edge.
	t.Setenv("MEMORAI_HOME", home)
	var listOut strings.Builder
	if code := cli.Run([]string{"edge", "list"}, &listOut, io.Discard, time.Now()); code != 0 {
		t.Fatalf("edge list code = %d", code)
	}
	if want := "img:Dockerfile:1 -> app:notes.txt:1 (template) [S1]"; !strings.Contains(listOut.String(), want) {
		t.Fatalf("edge list output %q does not show the stored edge %q", listOut.String(), want)
	}

	// said_by agent: the edge is queued for review — an open item,
	// nothing stored until a second party decides.
	text, isErr = callTool(t, ctx, cs, "memorai_edge", map[string]any{
		"up": "img:Dockerfile:2", "down": "app:notes.txt:1", "relation": "template",
		"note": "the second line looks copied too", "said_by": "agent",
	})
	if isErr {
		t.Fatalf("memorai_edge (agent) failed: %s", text)
	}
	if !strings.Contains(text, "queued for review: edge-") {
		t.Fatalf("agent edge reply %q does not report the queued item", text)
	}
	open, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(open) != 1 || open[0].Target != "edge" || open[0].State != "open" {
		t.Fatalf("open items = %+v, want the one queued edge", open)
	}
	es, err = edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 1 {
		t.Fatalf("edges.Current = %d edges, want still 1 (the agent's is queued, not stored)", len(es))
	}
}

// TestImpactTool: the impact tool (the 20th) walks the verified
// edges both ways from the target and returns the same text the CLI
// prints: the hops with their files and lines, the inherited
// settings, and the unknown line for a target nothing is connected
// to. The repo is the server's checkout for the path form; the end
// form needs no checkout.
func TestImpactTool(t *testing.T) {
	home, _, d := newEnv(t)
	root := t.TempDir()
	mk := func(dirName, name, role string, files map[string]string) string {
		t.Helper()
		dir := filepath.Join(root, dirName)
		newRepo(t, dir, files)
		id, err := repos.Identity(dir, nil)
		if err != nil {
			t.Fatalf("repos.Identity %s: %v", dirName, err)
		}
		if err := repos.Save(d, "test", []repos.Repo{{ID: id, Name: name, Path: dir, Role: role}}); err != nil {
			t.Fatalf("repos.Save %s: %v", name, err)
		}
		return id
	}
	mk("host", "host", "host-config", map[string]string{"hosts/web.env": "BASE_TAG=2026.11\n"})
	mk("img", "img", "image", map[string]string{
		"Dockerfile":   "ARG BASE=1.2\nARG BASE_TAG=2026.11\nFROM ${BASE}:${BASE_TAG}\n",
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
	})
	mk("svca", "svc-a", "service", map[string]string{
		"Dockerfile":   "FROM reg.example/base:1.2\n",
		"compose.yaml": "services:\n  svca:\n    build: .\n    image: reg.example/svc-a\n",
	})
	mk("svcb", "svc-b", "service", map[string]string{
		"Dockerfile": "FROM reg.example/base:1.2\n",
	})
	mk("site2", "site2", "site", map[string]string{
		"compose.yaml": "services:\n  site:\n    image: reg.example/svc-a:latest\n",
	})
	now := time.Now()
	rs, err := repos.Load(d)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	// The user's stated setting edge, then the parser's image edges:
	// proposed, approved by a second party.
	up, err := edges.ParseEnd("host:hosts/web.env#BASE_TAG", rs)
	if err != nil {
		t.Fatalf("ParseEnd up: %v", err)
	}
	down, err := edges.ParseEnd("img:Dockerfile#BASE_TAG", rs)
	if err != nil {
		t.Fatalf("ParseEnd down: %v", err)
	}
	if _, err := edges.Add(d, rs, "user", edges.Edge{
		Up: up, Down: down,
		Relation: "setting", Note: "the image's tag comes from the host config", SourceClass: "S1",
	}, now); err != nil {
		t.Fatalf("edges.Add (setting): %v", err)
	}
	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("candidates = %d, want 3 (image->svc-a, image->svc-b, svc-a->site2)", len(cands))
	}
	rep, err := review.ProposeEdges(d, rs, store.Config{}, review.ParserProposer, cands, now)
	if err != nil {
		t.Fatalf("ProposeEdges: %v", err)
	}
	if rep.Proposed != 3 {
		t.Fatalf("ProposeEdges = %+v, want 3 proposed", rep)
	}
	open, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(open) != 3 {
		t.Fatalf("open = %d, want the 3 parser items", len(open))
	}
	for _, it := range open {
		if err := review.Approve(d, "cli", "the quoted lines hold", it.ID, now); err != nil {
			t.Fatalf("Approve %d: %v", it.ID, err)
		}
	}
	es, err := edges.Current(d)
	if err != nil {
		t.Fatalf("edges.Current: %v", err)
	}
	if len(es) != 4 {
		t.Fatalf("edges.Current = %d, want 4 (the setting edge + the 3 image edges)", len(es))
	}

	cs, ctx := connect(t, home, d)
	text, isErr := callTool(t, ctx, cs, "memorai_impact", map[string]any{
		"target": "host:hosts/web.env#BASE_TAG",
	})
	if isErr {
		t.Fatalf("memorai_impact failed: %s", text)
	}
	if !strings.Contains(text, "svc-a:Dockerfile:1") {
		t.Fatalf("impact output lacks the svc-a hop with its file and line:\n%s", text)
	}

	// The same target through the CLI: byte-identical render.
	t.Setenv("MEMORAI_HOME", home)
	var cliOut strings.Builder
	if code := cli.Run([]string{"impact", "host:hosts/web.env#BASE_TAG"}, &cliOut, io.Discard, now); code != 0 {
		t.Fatalf("CLI impact exited %d", code)
	}
	if text != cliOut.String() {
		t.Fatalf("MCP and CLI impact differ:\n--- MCP ---\n%s\n--- CLI ---\n%s", text, cliOut.String())
	}
}

// TestClientNameReserved (phase 4, task 1): the client name is
// recorded, not authenticated — but the names memorAI itself uses
// (the machine proposers, user, policy) are reserved: a client
// connecting under one of them is recorded as mcp:<name>, so it can
// never be read as the user, the policy decider or one of the
// internal proposers. Any other name is recorded as sent.
func TestClientNameReserved(t *testing.T) {
	for name, want := range map[string]string{
		"memorai-parser": "mcp:memorai-parser",
		"policy":         "mcp:policy",
		"user":           "mcp:user",
		"claude-code":    "claude-code",
	} {
		t.Run(name, func(t *testing.T) {
			home, _, d := newEnv(t)
			cs, ctx := connectAs(t, home, t.TempDir(), name, d)
			text, isErr := callTool(t, ctx, cs, "memorai_note", map[string]any{
				"key": "n." + name, "text": "a queued note", "scope": "global",
				"said_by": "agent", "evidence": "the agent's own idea",
			})
			if isErr {
				t.Fatalf("note failed: %s", text)
			}
			open, err := review.Open(d)
			if err != nil {
				t.Fatalf("review.Open: %v", err)
			}
			if len(open) != 1 {
				t.Fatalf("open items = %d, want the one queued note", len(open))
			}
			if open[0].Proposer != want {
				t.Fatalf("stored proposer = %q, want %q", open[0].Proposer, want)
			}
		})
	}
}

// TestMCPAppliedAloneReply (phase 4, task 3): a proposal whose
// bucket has earned auto is applied alone in the proposal's own
// transaction, and the reply says so — with the rule that allowed
// it and the undo route — instead of the queued wording: the user
// must see the change and be able to reverse it.
func TestMCPAppliedAloneReply(t *testing.T) {
	home, _, d := newEnv(t)
	// The ledger is on with the brief's numbers: 2 clean
	// approvals take a bucket to trial, 4 to auto, the window is a
	// day. The server loads the config per call, so it must be on
	// disk.
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.GraduationThreshold = 2
	cfg.CleanWindowDays = 1
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(home, "config.json"), data, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	// The ledger counts from ledger_since (the spec's Q2): a fresh
	// database stamps the setting with the migration time, not the
	// test's clock, so the test moves it before its own ten-day-old
	// approvals. The server's clock is time.Now, so the approvals
	// sit ten days in the past, past the one-day clean window.
	const since = "2026-01-01T00:00:00Z"
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE settings SET value=? WHERE key='ledger_since'`, since); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "set", Table: "settings", RecordID: "ledger_since",
			After: `{"value":"` + since + `"}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("move ledger_since: %v", err)
	}
	t0 := time.Now().AddDate(0, 0, -10)
	for i := 1; i <= 4; i++ {
		it, err := review.ProposeRecord(d, cfg, "mcp", records.Record{
			Kind: "note", Key: "reply.n" + strconv.Itoa(i), Scope: "global",
			Text: "a note for the reply test", SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}, t0)
		if err != nil {
			t.Fatalf("ProposeRecord (note %d): %v", i, err)
		}
		if err := review.Approve(d, "user", "checked", it.ID, t0); err != nil {
			t.Fatalf("Approve (note %d): %v", i, err)
		}
	}
	cs, ctx := connectAs(t, home, t.TempDir(), "a", d)
	text, isErr := callTool(t, ctx, cs, "memorai_note", map[string]any{
		"key": "reply.n5", "text": "a fifth note", "scope": "global",
		"said_by": "agent", "evidence": "guessed from the repo",
	})
	if isErr {
		t.Fatalf("note (said_by agent) failed: %s", text)
	}
	if !strings.Contains(text, "applied alone") || !strings.Contains(text, "memorai undo") {
		t.Fatalf("reply %q does not name the applied-alone outcome and the undo route", text)
	}
	open, err := review.Open(d)
	if err != nil {
		t.Fatalf("review.Open: %v", err)
	}
	if len(open) != 0 {
		t.Fatalf("open items = %d, want none (the proposal applied alone)", len(open))
	}
}

// TestSaidByValidationRedacted (Codex #6): the SDK's schema
// validation runs before the handler and copies the rejected value
// into the tool response — a secret in said_by must not leak there:
// the error is redacted (no value) and still says said_by must be
// one of user, agent.
func TestSaidByValidationRedacted(t *testing.T) {
	// The canary is built at runtime so no source line itself
	// matches a rule: this repo will be public.
	secret := "sk-" + strings.Repeat("b", 24)
	home, _, d := newEnv(t)
	cs, ctx := connect(t, home, d)
	text, isError := callTool(t, ctx, cs, "memorai_note", map[string]any{
		"evidence": "the user asked at the start of the session",
		"said_by":  secret,
	})
	if !isError {
		t.Fatalf("note (a secret in said_by) succeeded: %s", text)
	}
	if strings.Contains(text, secret) {
		t.Errorf("the error text carries the secret: %s", text)
	}
	for _, part := range []string{"user", "agent"} {
		if !strings.Contains(text, part) {
			t.Errorf("the error text lost the constraint, lacks %q: %s", part, text)
		}
	}
}

// waitForSightings polls sightings.List until want sees the rows or
// the budget runs out: the server handles incoming messages on an
// async goroutine (the go-sdk's jsonrpc layer), so the connected
// sighting written from the initialized notification can lag behind
// client.Connect returning.
func waitForSightings(t *testing.T, d *db.DB, want func([]sightings.Sighting) bool) []sightings.Sighting {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		all, err := sightings.List(d)
		if err != nil {
			t.Fatalf("sightings.List: %v", err)
		}
		if want(all) {
			return all
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for sightings; last: %#v", all)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestMCPInitializeRecordsConnected: a client that connects is
// recorded as a connected sighting for the repo the server runs in —
// the initialized notification carries the client's identity.
func TestMCPInitializeRecordsConnected(t *testing.T) {
	home, repoPath, d := newEnv(t)
	id := rootID(t, repoPath)
	connectAs(t, home, repoPath, "test-client", d)
	all := waitForSightings(t, d, func(all []sightings.Sighting) bool { return len(all) == 1 })
	if all[0].Client != "test-client" || all[0].Kind != sightings.Connected || all[0].Repo != id {
		t.Fatalf("sighting = (%s, %s, %s), want (test-client, connected, %s)", all[0].Client, all[0].Kind, all[0].Repo, id)
	}
}

// TestMCPLegacyInitializeRecordsConnected: a legacy-protocol client
// (no server/discover: the initialized notification is its identify)
// is recorded the same way, through the session's initialize params.
func TestMCPLegacyInitializeRecordsConnected(t *testing.T) {
	home, repoPath, d := newEnv(t)
	id := rootID(t, repoPath)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(d, home, repoPath).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "legacy-client", Version: "v0.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	all := waitForSightings(t, d, func(all []sightings.Sighting) bool { return len(all) == 1 })
	if all[0].Client != "legacy-client" || all[0].Kind != sightings.Connected || all[0].Repo != id {
		t.Fatalf("sighting = (%s, %s, %s), want (legacy-client, connected, %s)", all[0].Client, all[0].Kind, all[0].Repo, id)
	}
}

// TestMCPSessionStartToolRecordsReceiving: a session that calls
// memorai_session_start, or memorai_brief, is recorded as a receiving
// sighting for the client and the repo. Each tool is checked on its
// own, so one broken handler cannot hide behind the other; a second
// call overwrites the same row, it does not append.
func TestMCPSessionStartToolRecordsReceiving(t *testing.T) {
	for _, tool := range []string{"memorai_session_start", "memorai_brief"} {
		t.Run(tool, func(t *testing.T) {
			home, repoPath, d := newEnv(t)
			id := rootID(t, repoPath)
			cs, ctx := connectAs(t, home, repoPath, "test-client", d)
			for i := 0; i < 2; i++ {
				if _, isErr := callTool(t, ctx, cs, tool, nil); isErr {
					t.Fatalf("%s returned a tool error", tool)
				}
			}
			all := waitForSightings(t, d, func(all []sightings.Sighting) bool { return len(all) == 2 })
			var n int
			for _, s := range all {
				if s.Kind == sightings.Receiving {
					n++
					if s.Client != "test-client" || s.Repo != id {
						t.Fatalf("receiving sighting = (%s, %s, %s), want (test-client, receiving, %s)", s.Client, s.Kind, s.Repo, id)
					}
				}
			}
			if n != 1 {
				t.Fatalf("receiving sightings = %d among %#v, want 1", n, all)
			}
		})
	}
}

// TestToolCallsCounted (agent adoption, task 3, review focus 3): a
// client that is none of the three connected tools — a desktop app —
// calls the server's tools: every call is counted under its own name
// per tool, and the counting leaves the calls' results unchanged.
func TestToolCallsCounted(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connectAs(t, home, repoPath, "some-desktop-app", d)
	for i := 0; i < 2; i++ {
		text, isErr := callTool(t, ctx, cs, "memorai_brief", nil)
		if isErr {
			t.Fatalf("memorai_brief returned a tool error: %s", text)
		}
		if text == "" {
			t.Fatalf("memorai_brief returned no text")
		}
	}
	text, isErr := callTool(t, ctx, cs, "memorai_query", map[string]any{"text": "app.port"})
	if isErr {
		t.Fatalf("memorai_query returned a tool error: %s", text)
	}
	got, err := usage.Counts(d, []string{"some-desktop-app"}, time.Now(), 7)
	if err != nil {
		t.Fatalf("usage.Counts: %v", err)
	}
	want := map[string]int{"memorai_brief": 2, "memorai_query": 1}
	if len(got) != len(want) {
		t.Fatalf("Counts = %#v, want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("Counts[%q] = %d, want %d", k, got[k], v)
		}
	}
}

// TestUnknownToolNotCounted: a call of a tool the server does not
// have is refused by the SDK and stores nothing — otherwise any
// client could write names of its choosing into the counts — while a
// call of a real tool that fails on its arguments is still a use and
// is counted.
func TestUnknownToolNotCounted(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connectAs(t, home, repoPath, "some-desktop-app", d)
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "memorai_no_such_tool"}); err == nil {
		t.Fatalf("calling an unknown tool returned no error")
	}
	if _, isErr := callTool(t, ctx, cs, "memorai_query", map[string]any{}); !isErr {
		t.Fatalf("memorai_query without text did not fail")
	}
	got, err := usage.Counts(d, []string{"some-desktop-app"}, time.Now(), 7)
	if err != nil {
		t.Fatalf("usage.Counts: %v", err)
	}
	if len(got) != 1 || got["memorai_query"] != 1 {
		t.Fatalf("Counts = %#v, want only memorai_query: 1", got)
	}
}

// TestMCPFailedSessionStartRecordsNoReceiving: when the session-start
// report fails (an unreadable config), the tool still answers without
// an error, but no receiving sighting is recorded: no rules reached
// the session.
func TestMCPFailedSessionStartRecordsNoReceiving(t *testing.T) {
	home, repoPath, d := newEnv(t)
	cs, ctx := connectAs(t, home, repoPath, "test-client", d)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatalf("corrupt config.json: %v", err)
	}
	text, isErr := callTool(t, ctx, cs, "memorai_session_start", nil)
	if isErr || !strings.Contains(text, "memorai: ") {
		t.Fatalf("memorai_session_start = %q (error %v), want the error line as text", text, isErr)
	}
	all, err := sightings.List(d)
	if err != nil {
		t.Fatalf("sightings.List: %v", err)
	}
	for _, s := range all {
		if s.Kind == sightings.Receiving {
			t.Fatalf("receiving sighting %#v recorded for a failed report", s)
		}
	}
}
