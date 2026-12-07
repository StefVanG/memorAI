// The awareness acceptance tests (design tests 3, 8 and 9, phase 5):
// a host setting change walks the verified edges to the image, the
// services and the sites (TestAwareness); a revert in a tracked repo
// becomes a lesson that an agent sees in memorai_impact before
// planning, with its evidence, and a superseding lesson takes its
// place in the impact while the old one stays answerable by query
// (TestLessonBeforePlanning); and a secret on an edge's quoted line
// or in its note never reaches the store, the index, the WAL, the
// audit, the CLI or the MCP output or the backup (TestEdgeSecrets).
// Temp data home and temp git repos, synthetic data only, canaries
// built at runtime.
package cli_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/mcpserver"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// impactSection returns one section of a rendered impact: the text
// after "title:" up to the next section header.
func impactSection(s, title string) string {
	start := strings.Index(s, title+":\n")
	if start < 0 {
		return ""
	}
	rest := s[start+len(title)+2:]
	for _, h := range []string{"downstream:", "upstream:", "unknown:", "lessons:"} {
		if i := strings.Index(rest, h); i >= 0 {
			rest = rest[:i]
		}
	}
	return rest
}

// TestAwareness is design test 3 over the CLI: the host's setting
// edge is stated by the user (S1), the image edges come from the
// parser's edge suggest and are approved by a different decider (the
// user approving the parser's proposals, S2). The impact of the
// host's file lists the image, both services and the site, each hop
// with its file and line, and a file reached by two edges shows both
// hops. The impact of svc-a's Dockerfile lists what it inherits —
// the image's ARG lines and the host's settings — and has no svc-b
// hop in its downstream: svc-b is a sibling through the shared base
// image, and a node reached upstream is never expanded downstream.
// The MCP server's instructions carry the memorai_impact call.
func TestAwareness(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	home := filepath.Join(base, "home")
	root := filepath.Join(base, "code")
	t.Setenv("MEMORAI_HOME", home)
	t.Setenv("HOME", base)
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	run := func(args ...string) (string, string, int) {
		t.Helper()
		var out, errOut bytes.Buffer
		rc := cli.Run(args, &out, &errOut, now)
		return out.String(), errOut.String(), rc
	}
	if so, eo, rc := run("init"); rc != 0 {
		t.Fatalf("init exited %d: %s%s", rc, so, eo)
	}
	newRepo(t, filepath.Join(root, "host"), map[string]string{
		"hosts/web.env": "BASE=reg.example/base\nBASE_TAG=2026.11\n",
	})
	newRepo(t, filepath.Join(root, "image"), map[string]string{
		"Dockerfile":   "ARG BASE=reg.example/base\nARG BASE_TAG=2026.11\nFROM ${BASE}:${BASE_TAG}\nRUN echo base\n",
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
	})
	newRepo(t, filepath.Join(root, "svc-a"), map[string]string{
		"Dockerfile":   "FROM reg.example/base:1.2\nRUN echo a\n",
		"compose.yaml": "services:\n  svca:\n    build: .\n    image: reg.example/svc-a\n",
	})
	newRepo(t, filepath.Join(root, "svc-b"), map[string]string{
		"Dockerfile": "FROM reg.example/base:1.2\n",
	})
	newRepo(t, filepath.Join(root, "site"), map[string]string{
		"compose.yaml": "services:\n  site:\n    image: reg.example/svc-a:latest\n",
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	if so, eo, rc := run("repos", "scan"); rc != 0 {
		t.Fatalf("repos scan exited %d: %s%s", rc, so, eo)
	}

	// The host's settings, stated by the user (S1): two parallel
	// setting edges into the same file of the image — both must
	// show in the impact, the precise ones not hidden behind the
	// first-seen.
	if so, eo, rc := run("edge", "add", "host:hosts/web.env#BASE_TAG", "image:Dockerfile#BASE_TAG",
		"--relation", "setting", "--note", "the image's tag comes from the host config"); rc != 0 {
		t.Fatalf("edge add BASE_TAG exited %d: %s%s", rc, so, eo)
	}
	if so, eo, rc := run("edge", "add", "host:hosts/web.env#BASE", "image:Dockerfile#BASE",
		"--relation", "setting", "--note", "the image's registry comes from the host config"); rc != 0 {
		t.Fatalf("edge add BASE exited %d: %s%s", rc, so, eo)
	}
	// The image edges from the parser: proposed, approved by a
	// different decider (the user through the CLI; the parser
	// proposes and can never approve its own work).
	if so, eo, rc := run("edge", "suggest"); rc != 0 {
		t.Fatalf("edge suggest exited %d: %s%s", rc, so, eo)
	} else if !strings.Contains(so, "proposed 3, already open 0, previously rejected 0, already verified 0") {
		t.Fatalf("edge suggest printed %q, want 3 candidates (image->svc-a, image->svc-b, svc-a->site)", so)
	}
	d := openDB(t, home)
	rows, err := d.SQL().Query(
		`SELECT id FROM review_items WHERE target='edge' AND state='open' AND proposer=? ORDER BY id`,
		review.ParserProposer)
	if err != nil {
		t.Fatalf("list parser items: %v", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan parser item: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("parser items: %v", err)
	}
	rows.Close()
	if len(ids) != 3 {
		t.Fatalf("open parser edge items = %d, want 3", len(ids))
	}
	for _, id := range ids {
		if so, eo, rc := run("approve", fmt.Sprintf("edge-%d", id)); rc != 0 {
			t.Fatalf("approve edge-%d exited %d: %s%s", id, rc, so, eo)
		}
	}

	// The impact of the host's file (no setting named: the whole
	// file): the image, both services and the site, each hop with
	// its file and line, and both parallel setting hops into the
	// image's Dockerfile.
	so, eo, rc := run("impact", "host:hosts/web.env")
	if rc != 0 {
		t.Fatalf("impact (host file) exited %d: %s%s", rc, so, eo)
	}
	for _, want := range []string{
		"impact of host:hosts/web.env:",
		"1: host:hosts/web.env -> image:Dockerfile:2#BASE_TAG (setting)",
		"1: host:hosts/web.env -> image:Dockerfile:1#BASE (setting)",
		"2: image:Dockerfile -> svc-a:Dockerfile:1 (image)",
		"2: image:Dockerfile -> svc-b:Dockerfile:1 (image)",
		"3: svc-a:Dockerfile -> site:compose.yaml:3 (image)",
		"inherits: Dockerfile:1: ARG BASE=reg.example/base",
		"inherits: Dockerfile:2: ARG BASE_TAG=2026.11",
	} {
		if !strings.Contains(so, want) {
			t.Errorf("impact of the host file lacks %q:\n%s", want, so)
		}
	}

	// The impact of svc-a's Dockerfile: what it inherits upstream —
	// the image's ARG lines and the host's settings — and no svc-b
	// in its downstream (the sibling through the image is never
	// expanded downstream).
	so, eo, rc = run("impact", "svc-a:Dockerfile")
	if rc != 0 {
		t.Fatalf("impact (svc-a) exited %d: %s%s", rc, so, eo)
	}
	down := impactSection(so, "downstream")
	if !strings.Contains(down, "site:compose.yaml:3") {
		t.Errorf("svc-a downstream lacks the site:\n%s", down)
	}
	if strings.Contains(down, "svc-b") {
		t.Errorf("svc-a downstream carries the sibling svc-b — a node reached upstream must not be expanded downstream:\n%s", down)
	}
	up := impactSection(so, "upstream")
	for _, want := range []string{
		"inherits: Dockerfile:1: ARG BASE=reg.example/base",
		"inherits: Dockerfile:2: ARG BASE_TAG=2026.11",
		"2: image:Dockerfile -> host:hosts/web.env:2#BASE_TAG (setting)",
		"2: image:Dockerfile -> host:hosts/web.env:1#BASE (setting)",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("svc-a upstream lacks %q:\n%s", want, up)
		}
	}

	// The MCP server's instructions carry the memorai_impact call:
	// an agent that ignores the tool list still sees it in its
	// session's first message.
	keeper := openDB(t, home)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(keeper, home, filepath.Join(root, "host")).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "awareness-agent", Version: "v0.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	if !strings.Contains(cs.InitializeResult().Instructions, "Call memorai_impact before planning a change.") {
		t.Fatalf("the MCP instructions lack the memorai_impact call:\n%s", cs.InitializeResult().Instructions)
	}
}

// TestLessonBeforePlanning is design test 8 (the impact half): a
// revert commit in a tracked repo is mined by the backfill into a
// lesson candidate, a different decider approves it (and the
// reversed decision with its reason is recorded too), and a fresh
// MCP session — another client — calls memorai_impact on the base
// image's Dockerfile and gets the revert lesson with its evidence
// before any plan is made. A superseding lesson takes its place in
// the impact; the old one is still returned by query, with the
// reason it changed.
func TestLessonBeforePlanning(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	home := filepath.Join(base, "home")
	root := filepath.Join(base, "code")
	svcaDir := filepath.Join(root, "svc-a")
	t.Setenv("MEMORAI_HOME", home)
	t.Setenv("HOME", base)
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
			t.Fatalf("memorai %v: exit %d\nstdout: %s\nstderr: %s", args, rc, out.String(), errOut.String())
		}
		return out.String()
	}
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	newRepo(t, filepath.Join(root, "image"), map[string]string{
		"Dockerfile":   "ARG BASE=1.2\nARG BASE_TAG=2026.11\nFROM ${BASE}:${BASE_TAG}\nRUN echo base\n",
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
	})
	newRepo(t, svcaDir, map[string]string{
		"Dockerfile":   "FROM reg.example/base:1.2\nRUN echo a\n",
		"compose.yaml": "services:\n  svca:\n    build: .\n    image: reg.example/svc-a\n",
		"svc/app.go":   "package svc\n\nfunc Run() {}\n",
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	run("repos", "scan")

	// The mistake, in the world's own record: a commit that is
	// reverted, with a reason in the revert's body.
	mustWrite(t, filepath.Join(svcaDir, "svc", "app.go"), "package svc\n\nfunc Run() { // the feature\n}\n")
	runGit(t, svcaDir, "add", "-A")
	runGit(t, svcaDir, "commit", "-m", "add the feature")
	shaFeature := runGitOut(t, svcaDir, "rev-parse", "HEAD")
	runGit(t, svcaDir, "revert", "--no-commit", shaFeature)
	runGit(t, svcaDir, "commit", "-m", "Revert the broken change",
		"-m", "This reverts commit "+shaFeature+".", "-m", "the change was wrong")

	// The verified image edge (proposed by the parser, approved by
	// the user): the impact of the base image's Dockerfile reaches
	// svc-a.
	if got := run("edge", "suggest"); !strings.Contains(got, "proposed 1, already open 0, previously rejected 0, already verified 0") {
		t.Fatalf("edge suggest printed %q, want one candidate", got)
	}
	d := openDB(t, home)
	var edgeItemID int64
	if err := d.SQL().QueryRow(
		`SELECT id FROM review_items WHERE target='edge' AND state='open' AND proposer=?`,
		review.ParserProposer).Scan(&edgeItemID); err != nil {
		t.Fatalf("the parser's edge item is not open: %v", err)
	}
	if got := run("approve", fmt.Sprintf("edge-%d", edgeItemID)); !strings.Contains(got, "approved") {
		t.Fatalf("approve the edge: %s", got)
	}
	// A decision reversed with a reason: mined into a lesson too —
	// the old choice, the replacement, why it changed.
	run("decision", "cache.ttl", "--question", "how long to cache", "--choice", "300")
	run("decision", "cache.ttl", "--question", "how long to cache", "--choice", "600", "--why-changed", "re-measured")

	run("backfill")
	if n := approveMined(t, home, run); n != 2 {
		t.Fatalf("approved %d mined candidate(s), want 2 (the revert lesson and the reversed-decision lesson)", n)
	}

	// Both mined lessons are stored: the revert (the repo's scope,
	// the two commits as evidence) and the reversed decision.
	var minedKey, scope, outcome, reason string
	if err := d.SQL().QueryRow(
		`SELECT key, scope, outcome, reason FROM records
		 WHERE kind='lesson' AND text='add the feature' AND status NOT IN ('superseded','retracted')`).
		Scan(&minedKey, &scope, &outcome, &reason); err != nil {
		t.Fatalf("the revert lesson is not stored: %v", err)
	}
	if !strings.HasPrefix(scope, "repo:") || outcome != "reverted" || reason != "the change was wrong" {
		t.Fatalf("revert lesson = scope %q outcome %q reason %q, want the repo scope, reverted, the revert's reason",
			scope, outcome, reason)
	}
	var decText, decOutcome, decReason string
	if err := d.SQL().QueryRow(
		`SELECT text, outcome, reason FROM records
		 WHERE kind='lesson' AND text='300' AND status NOT IN ('superseded','retracted')`).
		Scan(&decText, &decOutcome, &decReason); err != nil {
		t.Fatalf("the reversed-decision lesson is not stored: %v", err)
	}
	if decOutcome != "replaced by: 600" || decReason != "re-measured" {
		t.Fatalf("decision lesson = outcome %q reason %q, want replaced by: 600, re-measured", decOutcome, decReason)
	}

	// A fresh MCP session, another client: before planning a
	// change to the base image, memorai_impact carries the revert
	// lesson with its evidence.
	keeper := openDB(t, home)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(keeper, home, filepath.Join(root, "image")).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "fresh-agent", Version: "v0.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	callMCP := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("mcp %s: %v", name, err)
		}
		var text string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		if res.IsError {
			t.Fatalf("mcp %s returned an error: %s", name, text)
		}
		return text
	}
	got := callMCP("memorai_impact", map[string]any{"target": "image:Dockerfile"})
	if !strings.Contains(got, "svc-a:Dockerfile:1") {
		t.Fatalf("the impact does not reach svc-a:\n%s", got)
	}
	for _, want := range []string{
		"lessons:",
		"lesson " + minedKey + ": add the feature → reverted",
		"why: the change was wrong",
		"evidence: commit " + shaFeature + " was reverted",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("the impact lacks %q:\n%s", want, got)
		}
	}

	// A superseding lesson: the same key and scope, replaced with a
	// reason. The impact no longer carries the old one…
	if got := run("lesson", minedKey, "--repo", svcaDir,
		"--tried", "reapplied the change behind the guard",
		"--outcome", "deployed clean",
		"--why-changed", "the guard was missing before",
		"--subject", "svc-a:svc/app.go"); got == "" {
		t.Fatalf("the superseding lesson stored no confirmation")
	}
	if got := run("impact", "image:Dockerfile"); strings.Contains(got, "add the feature") {
		t.Fatalf("the impact still carries the superseded lesson:\n%s", got)
	}
	// …but query returns it: the current row plus the chain — what
	// it said before, and why the row that replaced it changed.
	if got := run("query", minedKey, "--repo", svcaDir); got == "" {
		t.Fatalf("query returned nothing for the superseded lesson's key")
	} else {
		for _, want := range []string{
			"reapplied the change behind the guard",
			"deployed clean",
			"add the feature — changed because: the guard was missing before",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("query lacks %q:\n%s", want, got)
			}
		}
	}
}

// TestEdgeSecrets is the edges' half of the secrets floor: a
// canary on the line an edge quotes and a canary in the edge's note
// — the write succeeds and keeps the note's other words, and neither
// canary is in any table, the FTS index, the live WAL, the audit,
// the CLI output, the MCP output or the decrypted backup. The
// canaries are built at runtime (the repo is public).
func TestEdgeSecrets(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	home := filepath.Join(base, "home")
	root := filepath.Join(base, "code")
	repoA := filepath.Join(root, "a")
	t.Setenv("MEMORAI_HOME", home)
	t.Setenv("HOME", base)
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
			t.Fatalf("memorai %v: exit %d\nstdout: %s\nstderr: %s", args, rc, out.String(), errOut.String())
		}
		return out.String()
	}
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}

	// The canaries, built at runtime.
	lineTok := "tk" + randHex(t, 12) // the assignment shape: certain
	urlPass := "stgpass" + randHex(t, 8)
	newRepo(t, repoA, map[string]string{
		"Dockerfile": "# base\n# the deploy token: " + lineTok + "\nFROM scratch\n",
	})
	newRepo(t, filepath.Join(root, "b"), map[string]string{
		"Dockerfile": "FROM reg.example/a:1.2\n",
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{root}
	writeConfigFile(t, home, cfg)
	run("repos", "scan")

	// Self-check the fixtures through the same rules the write
	// path uses: a canary the cleaner no longer drops is a broken
	// fixture, and the test fails here, not on a later assertion.
	checkDropped := func(name, in, absent string) {
		t.Helper()
		cleaned, d := secrets.Clean(in)
		if strings.Contains(cleaned, absent) {
			t.Fatalf("canary %s: secrets.Clean kept %q (cleaned %q): the fixture no longer matches the rules",
				name, absent, cleaned)
		}
		if d.Certain < 1 {
			t.Fatalf("canary %s: secrets.Clean dropped %d certain span(s), want at least 1 (cleaned %q)",
				name, d.Certain, cleaned)
		}
	}
	tokenOnLine := "# the deploy token: " + lineTok
	urlCredsInNote := "postgres://ci-bot:" + urlPass + "@db.internal/staging"
	checkDropped("token-on-line", tokenOnLine, lineTok)
	checkDropped("url-creds-in-note", urlCredsInNote, urlPass)

	canaries := []e2eCanary{
		{name: "token-on-quoted-line", subs: []string{lineTok}, fts: lineTok[:20] + "*"},
		{name: "url-creds-in-note", subs: []string{urlPass}, fts: urlPass + "*"},
	}

	// The keeper stays open for the whole run: without it, the last
	// connection each CLI call closes checkpoints and deletes the
	// WAL, and the byte scan below could hold without checking a
	// byte.
	keeper := openDB(t, home)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(keeper, home, repoA).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "secrets-agent", Version: "v0.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	callMCP := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("mcp %s: %v", name, err)
		}
		var text string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		if res.IsError {
			t.Fatalf("mcp %s returned an error: %s", name, text)
		}
		return text
	}

	// The edge write: the quoted line carries the token canary, the
	// note carries the URL-credentials canary plus words that must
	// survive the cleaning.
	rep := callMCP("memorai_edge", map[string]any{
		"up": "a:Dockerfile:2", "down": "b:Dockerfile:1", "relation": "image",
		"note":    "staging db postgres://ci-bot:" + urlPass + "@db.internal/staging keep the rest",
		"said_by": "user",
	})
	if !strings.Contains(rep, "stored: edge a:Dockerfile:2 -> b:Dockerfile:1 (image)") {
		t.Fatalf("the edge write did not confirm the stored edge:\n%s", rep)
	}
	var note string
	if err := keeper.SQL().QueryRow(
		`SELECT note FROM edges WHERE status='verified'`).Scan(&note); err != nil {
		t.Fatalf("the edge's note is not stored: %v", err)
	}
	if !strings.Contains(note, "keep the rest") || !strings.Contains(note, "staging db") {
		t.Fatalf("the stored note lost its clean words: %q", note)
	}
	for _, s := range []string{lineTok, urlPass} {
		if strings.Contains(note, s) {
			t.Fatalf("the stored note carries the canary %q: %q", s, note)
		}
	}

	assertAbsent := func(phase string) {
		t.Helper()
		assertNoCanaryInTables(t, phase, home, canaries)
		assertNoCanaryInStoreFiles(t, phase, home, canaries, true)
		// The CLI output: what an agent reads in a terminal.
		// The known clean text first — an empty answer would hold
		// the canary absence below vacuously.
		list := run("edge", "list")
		if !strings.Contains(list, "#1 a:Dockerfile:2 -> b:Dockerfile:1 (image) [S1]") {
			t.Fatalf("%s: edge list lacks the stored edge:\n%s", phase, list)
		}
		imp := run("impact", "a:Dockerfile:2")
		if !strings.Contains(imp, "b:Dockerfile:1") {
			t.Fatalf("%s: impact lacks the hop:\n%s", phase, imp)
		}
		// The MCP output: what an agent reads through the server.
		mcpImp := callMCP("memorai_impact", map[string]any{"target": "a:Dockerfile:2"})
		if !strings.Contains(mcpImp, "b:Dockerfile:1") {
			t.Fatalf("%s: the MCP impact lacks the hop:\n%s", phase, mcpImp)
		}
		for _, text := range []string{list, imp, mcpImp, rep} {
			for _, c := range canaries {
				for _, s := range c.subs {
					if strings.Contains(text, s) {
						t.Fatalf("%s: canary %s in the %s output: %q", phase, c.name, text, s)
					}
				}
			}
		}
	}
	assertAbsent("after the edge write")

	// The backup: the keeper is closed first, so the backup reads a
	// consistent single-file store; the decrypted entries carry no
	// canary.
	keeper.Close()
	const pass = "edge-secrets-backup-pass"
	t.Setenv("MEMORAI_PASSPHRASE", pass)
	backupPath := filepath.Join(base, "backup.age")
	run("backup", backupPath)

	f, err := os.Open(backupPath)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer f.Close()
	id, err := age.NewScryptIdentity(pass)
	if err != nil {
		t.Fatalf("scrypt identity: %v", err)
	}
	dec, err := age.Decrypt(f, id)
	if err != nil {
		t.Fatalf("decrypt backup: %v", err)
	}
	tr := tar.NewReader(dec)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("backup tar: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("backup tar entry %s: %v", hdr.Name, err)
		}
		for _, c := range canaries {
			for _, s := range c.subs {
				if bytes.Contains(data, []byte(s)) {
					t.Fatalf("backup: canary %s in tar entry %s: %q", c.name, hdr.Name, s)
				}
			}
		}
	}
}
