// TestPortability is design test 9: the whole memory survives an
// encrypted backup and restore on another machine. Home A holds a
// repo under A/code plus a decision with a chain, a rule, a note
// and a fact (and a repo-scoped lesson whose evidence points at a
// repo file); the backup restores into an empty home B, whose
// config roots point at a copy of the repo under a different root
// and whose HOME is a different folder. Brief and query outputs
// equal A's — every evidence resolves, so no status annotations
// appear — the repo resolves by identity, and restore lists nothing
// unresolved. Then the repo copy is removed and the exact command
// memorai restore --check lists it as unresolved.
//
// Phase-2 scope: A also carries a backfilled session record — a
// Claude Code session under A's home, mined and approved before the
// backup. On B, where the session is not on disk, the record's
// evidence resolves source-gone, never stale, and the record's text
// and quote equal A's.
//
// Phase-3 scope: the same session is also mined by the model —
// `mine` against a fake local endpoint before the backup, the
// summary approved by the user. After the restore into B, where the
// session is not on disk, the summary is still recalled, and its
// evidence resolves source-gone, never stale, like the backfilled
// record.
//
// Phase-4 scope: A also carries a picture section bound to a repo
// file. It survives the backup and restore into B, where the repo
// copy sits under a different root: `picture` there serves the
// section with the same text, fresh — the bound file's hash matches
// the copy's content.
//
// Phase-5 scope: A also carries verified edges of all three
// relations (a user-stated setting edge, a parser-approved image
// edge, a user-stated whole-repo template edge) and a
// subject-linked lesson. On A the impact of the base image's
// Dockerfile returns all three relations, and the impact of the
// service's Dockerfile carries the subject-linked lesson; both
// equal B's after the restore. A repo left out of B's checkout
// shows its edge end unresolved, is listed by restore --check, and
// the check lists nothing once the repo is back under the root.
// On a disposable restored copy, retracting one edge changes the
// impact: the answer is computed from the store, never fixed.
package cli_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

func TestPortability(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	A := filepath.Join(base, "A")
	homeA := filepath.Join(A, "home")
	codeA := filepath.Join(A, "code")
	repoA := filepath.Join(codeA, "demo")
	newRepo(t, repoA, map[string]string{
		"src/main.go": "package main\n\nfunc main() {}\n",
		"Dockerfile":  "FROM reg.example/base:1.2\n",
	})
	repoHost := filepath.Join(codeA, "host")
	newRepo(t, repoHost, map[string]string{
		"hosts/web.env": "BASE_TAG=2026.11\n",
	})
	repoBase := filepath.Join(codeA, "base")
	newRepo(t, repoBase, map[string]string{
		"Dockerfile":   "ARG BASE_TAG=2026.11\nFROM reg.example/base:${BASE_TAG}\n",
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
	})
	repoTmpl := filepath.Join(codeA, "tmpl")
	newRepo(t, repoTmpl, map[string]string{
		"Dockerfile": "FROM reg.example/other:1.2\n",
	})
	if err := store.Init(homeA); err != nil {
		t.Fatalf("init A: %v", err)
	}
	// The config starts from init's (the full defaults) and is
	// modified, not rebuilt: a rebuilt Config marshals its unset
	// lists as JSON null, and a null clears the default history
	// roots — the backfill would never discover A's session.
	cfg, err := store.LoadConfig(homeA)
	if err != nil {
		t.Fatalf("LoadConfig A: %v", err)
	}
	cfg.Roots = []string{codeA}
	writeConfigFile(t, homeA, cfg)
	t.Setenv("MEMORAI_HOME", homeA)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
			t.Fatalf("memorai %v: exit %d\nstdout: %s\nstderr: %s", args, rc, out.String(), errOut.String())
		}
		return out.String()
	}
	// runRaw is for the steps whose exit code is part of the
	// assertion (restore --check with findings).
	runRaw := func(args ...string) (string, int) {
		t.Helper()
		var out, errOut bytes.Buffer
		rc := cli.Run(args, &out, &errOut, now)
		return out.String() + errOut.String(), rc
	}

	run("repos", "scan")

	// Phase-5 scope: verified edges of all three relations and a
	// subject-linked lesson (design tests 3 and 9). The impact of
	// the base image's Dockerfile must return all three relations,
	// and it rides the backup like every other memory.
	hostID, err := repos.Identity(repoHost, nil)
	if err != nil {
		t.Fatalf("host id: %v", err)
	}
	baseID, err := repos.Identity(repoBase, nil)
	if err != nil {
		t.Fatalf("base id: %v", err)
	}
	run("edge", "add", "host:hosts/web.env#BASE_TAG", "base:Dockerfile#BASE_TAG",
		"--relation", "setting", "--note", "the base image's tag comes from the host config")
	if got := run("edge", "suggest"); !strings.Contains(got, "proposed 1, already open 0, previously rejected 0, already verified 0") {
		t.Fatalf("edge suggest printed %q, want one candidate (base produces, demo builds)", got)
	}
	dSug := openDB(t, homeA)
	var edgeItemID int64
	if err := dSug.SQL().QueryRow(
		`SELECT id FROM review_items WHERE target='edge' AND state='open' AND proposer=?`,
		review.ParserProposer).Scan(&edgeItemID); err != nil {
		t.Fatalf("the parser's edge item is not open: %v", err)
	}
	dSug.Close()
	if got := run("approve", fmt.Sprintf("edge-%d", edgeItemID)); !strings.Contains(got, "approved") {
		t.Fatalf("approve the parser's edge: %s", got)
	}
	run("edge", "add", "base:", "tmpl:", "--relation", "template",
		"--note", "tmpl is a copy of the base repo")
	run("lesson", "cache-clear", "--repo", repoA,
		"--tried", "cleared the cache before the deploy",
		"--outcome", "deploys are clean",
		"--subject", "demo:Dockerfile")

	impactBaseA := run("impact", "base:Dockerfile")
	for _, want := range []string{
		"(setting)", "(image)", "(template)",
		"demo:Dockerfile:1", "tmpl:Dockerfile:1", "host:hosts/web.env:1#BASE_TAG",
	} {
		if !strings.Contains(impactBaseA, want) {
			t.Fatalf("impact of the base Dockerfile on A lacks %q:\n%s", want, impactBaseA)
		}
	}
	impactDemoA := run("impact", "demo:Dockerfile")
	for _, want := range []string{
		"base:Dockerfile",
		"lessons:",
		"lesson cache-clear: cleared the cache before the deploy → deploys are clean",
	} {
		if !strings.Contains(impactDemoA, want) {
			t.Fatalf("impact of demo on A lacks %q:\n%s", want, impactDemoA)
		}
	}

	// A picture section bound to a repo file (phase-4 scope): it
	// rides the backup like every other memory, and on B — where
	// the repo copy sits under a different root — the picture must
	// serve it fresh with the same text.
	withStdin(t, `{
		"sections": [{
			"title": "the demo app",
			"text": "main.go holds the whole demo; it prints nothing.",
			"files": ["src/main.go"],
			"read": ["src/main.go"]
		}]
	}`)
	run("picture", "update", "--repo", repoA)
	pictureA := run("picture", "--repo", repoA)
	if !strings.Contains(pictureA, "## the demo app") || !strings.Contains(pictureA, "fresh") {
		t.Fatalf("picture on A lacks the section or its fresh state:\n%s", pictureA)
	}
	run("note", "deploy.tz", "Europe/Amsterdam")
	run("decision", "db.driver", "--question", "which sqlite driver", "--choice", "modernc")
	run("decision", "db.driver", "--question", "which sqlite driver", "--choice", "libsql", "--why-changed", "vendor maintained")
	run("rule", "style.gofmt", "gofmt everything")
	run("fact", "set", "build.tool", "go", "--kind", "tool", "--evidence", "stated by the user")
	// A repo-scoped lesson whose evidence points at a repo file:
	// the reconcile after the restore must resolve it by repo
	// identity at its new path.
	d := openDB(t, homeA)
	rootID, err := repos.Identity(repoA, nil)
	if err != nil {
		t.Fatalf("root id: %v", err)
	}
	if _, _, err := records.Add(d, "test", records.Record{
		Kind: "lesson", Key: "deploy.order", Scope: "repo:" + rootID,
		Text: "deploy config after the service", Outcome: "deploys are clean",
		SourceClass: "S2",
		Evidence: []facts.Evidence{{
			SourceClass: "S2", Kind: "repo_file", RepoID: rootID,
			RelPath: "src/main.go", Summary: "the main.go in the demo repo",
		}},
	}, now); err != nil {
		t.Fatalf("add lesson: %v", err)
	}
	d.Close()

	// A backfilled session record (design test 9, phase-2 scope):
	// a Claude Code session under A's home carries a marked user
	// sentence; the backfill mines it, the user approves it, and
	// the record rides the backup. A's config keeps the default
	// history roots, which expand against A's home ($HOME is A):
	// on B the session is not on disk, so the evidence must
	// resolve source-gone, never stale.
	t.Setenv("HOME", A)
	writeJSONL(t, filepath.Join(A, ".claude", "projects", "proj", "aaaa1111-2222-4333-8444-555566667777.jsonl"),
		map[string]any{
			"type": "user", "sessionId": "aaaa1111-2222-4333-8444-555566667777",
			"uuid": "bbbb1111-0000-4000-8000-000000000001", "parentUuid": "",
			"timestamp": "2026-01-02T09:00:00.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "user", "content": "Always keep the logs in English."},
		})
	run("backfill")
	if n := approveMined(t, homeA, run); n != 2 {
		t.Fatalf("approved %d mined candidate(s), want 2 (the session rule and the superseded-decision lesson)", n)
	}
	// Phase-3 scope: the same session is also mined by the model —
	// `mine` against the fake local endpoint, the summary approved
	// by the user, the record rides the backup.
	ms := newModelServer(t, func(string, string) string {
		return `{"summary":"They wanted the logs in English and chose to keep the logs in English.","summary_lines":[1],"items":[]}`
	})
	cfg.Model = store.ModelConfig{
		Enabled: true, BaseURL: ms.srv.URL, Model: "test",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	writeConfigFile(t, homeA, cfg)
	if got := run("mine"); !strings.Contains(got, "mine: summarized 1") {
		t.Fatalf("mine did not summarize the session:\n%s", got)
	}
	if n := ms.requestCount(); n != 1 {
		t.Fatalf("mine sent %d requests, want 1 (the one session)", n)
	}
	dm := openDB(t, homeA)
	var modelItemID int64
	if err := dm.SQL().QueryRow(
		`SELECT id FROM review_items WHERE target='note' AND state='open' AND proposer=?`,
		review.ModelProposer).Scan(&modelItemID); err != nil {
		t.Fatalf("the model's summary is not open for review: %v", err)
	}
	dm.Close()
	if got := run("approve", fmt.Sprintf("note-%d", modelItemID)); !strings.Contains(got, "approved") {
		t.Fatalf("approve the model summary: %s", got)
	}
	// On A the session is on disk: the evidence resolves ok, so
	// the answer carries no status annotation.
	queryEnglishA := run("query", "English", "--repo", repoA)
	if !strings.Contains(queryEnglishA, "Always keep the logs in English.") {
		t.Fatalf("query English on A does not carry the backfilled rule:\n%s", queryEnglishA)
	}
	if !strings.Contains(queryEnglishA, "Session summary (claude-code, 2026-01-02)") {
		t.Fatalf("query English on A does not carry the model summary:\n%s", queryEnglishA)
	}
	if strings.Contains(queryEnglishA, "[source-gone]") || strings.Contains(queryEnglishA, "[stale]") {
		t.Fatalf("query English on A carries a status annotation:\n%s", queryEnglishA)
	}
	// The record as stored on A: the text and the quote the
	// restore must carry over unchanged.
	var minedKey string
	dA := openDB(t, homeA)
	if err := dA.SQL().QueryRow(
		`SELECT key FROM records WHERE kind='rule' AND scope='global'
		 AND status NOT IN ('superseded','retracted') AND text=?`,
		"Always keep the logs in English.").Scan(&minedKey); err != nil {
		t.Fatalf("the backfilled rule is not stored on A: %v", err)
	}
	recA, err := records.Get(dA, "rule", minedKey, "global")
	if err != nil {
		t.Fatalf("read the backfilled rule on A: %v", err)
	}
	dA.Close()

	briefA := run("brief", "--repo", repoA)
	querySqliteA := run("query", "sqlite", "--repo", repoA)
	queryDeployA := run("query", "deploy", "--repo", repoA)

	t.Setenv("MEMORAI_PASSPHRASE", "portability-backup-pass")
	backupPath := filepath.Join(A, "backup.age")
	run("backup", backupPath)

	// Machine B: a copy of the repo under a different root, a
	// different HOME (os.UserHomeDir reads $HOME), and its own
	// config but no store yet — the restore installs one and keeps
	// the config that is already there.
	B := filepath.Join(base, "B")
	homeB := filepath.Join(B, "home")
	codeB := filepath.Join(B, "code")
	repoB := filepath.Join(codeB, "demo")
	copyTree(t, repoA, repoB)
	repoHostB := filepath.Join(codeB, "host")
	copyTree(t, repoHost, repoHostB)
	copyTree(t, repoBase, filepath.Join(codeB, "base"))
	copyTree(t, repoTmpl, filepath.Join(codeB, "tmpl"))
	// A copy of host kept outside B's root: the unconfigured-repo
	// step removes it from the checkout and puts it back.
	hostStash := filepath.Join(base, "host-stash")
	copyTree(t, repoHost, hostStash)
	t.Setenv("HOME", B)
	if err := os.MkdirAll(homeB, 0o700); err != nil {
		t.Fatalf("mkdir B: %v", err)
	}
	writeConfigFile(t, homeB, store.Config{Roots: []string{codeB}})
	t.Setenv("MEMORAI_HOME", homeB)

	out, rc := runRaw("restore", backupPath)
	if rc != 0 {
		t.Fatalf("restore: exit %d: %s", rc, out)
	}
	if strings.Contains(out, "unresolved") {
		t.Fatalf("restore lists unresolved evidence:\n%s", out)
	}
	if !strings.Contains(out, repoB) {
		t.Fatalf("restore does not list the repo at its new path:\n%s", out)
	}
	if !strings.Contains(out, "config: kept") || !strings.Contains(out, "roots") {
		t.Fatalf("restore does not report the config it kept and its differing keys:\n%s", out)
	}

	// The same memory, from B: brief and query equal A's — every
	// evidence resolved, so no status annotations anywhere.
	if got := run("brief", "--repo", repoB); got != briefA {
		t.Fatalf("brief differs between A and B:\nA:\n%s\nB:\n%s", briefA, got)
	}
	if got := run("query", "sqlite", "--repo", repoB); got != querySqliteA {
		t.Fatalf("query sqlite differs:\nA:\n%s\nB:\n%s", querySqliteA, got)
	}
	if got := run("query", "deploy", "--repo", repoB); got != queryDeployA {
		t.Fatalf("query deploy differs:\nA:\n%s\nB:\n%s", queryDeployA, got)
	}
	// The picture section (phase-4 scope): the repo copy under B's
	// different root carries the same content, so the section is
	// fresh there, with the same text as on A.
	if got := run("picture", "--repo", repoB); got != pictureA {
		t.Fatalf("picture differs between A and B:\nA:\n%s\nB:\n%s", pictureA, got)
	}

	// The edges and the subject-linked lesson (phase-5 scope): the
	// impact on B equals A's — the walks and the render use the
	// repos' logical names, and every edge end resolves at the new
	// paths.
	if got := run("impact", "base:Dockerfile"); got != impactBaseA {
		t.Fatalf("impact of the base Dockerfile differs between A and B:\nA:\n%s\nB:\n%s", impactBaseA, got)
	}
	if got := run("impact", "demo:Dockerfile"); got != impactDemoA {
		t.Fatalf("impact of demo differs between A and B:\nA:\n%s\nB:\n%s", impactDemoA, got)
	}

	// A repo left out of the checkout shows its edge end
	// unresolved, restore --check lists the repo and the evidence,
	// and the repo back under the root (re-scanned) clears it.
	if err := os.RemoveAll(repoHostB); err != nil {
		t.Fatal(err)
	}
	out, rc = runRaw("restore", "--check")
	if rc != 1 {
		t.Fatalf("restore --check: exit %d, want 1 (a repo is missing):\n%s", rc, out)
	}
	if !strings.Contains(out, "repo missing: host (id "+hostID) {
		t.Fatalf("restore --check does not list the missing repo:\n%s", out)
	}
	if !strings.Contains(out, "unresolved: edge "+hostID+"|hosts/web.env|BASE_TAG|"+baseID+"|Dockerfile|BASE_TAG|setting hosts/web.env") {
		t.Fatalf("restore --check does not list the edge evidence as unresolved:\n%s", out)
	}
	if got := run("impact", "base:Dockerfile"); got == impactBaseA || !strings.Contains(got, "unresolved: repo not found") {
		t.Fatalf("the impact does not flag the missing repo's edge end:\n%s", got)
	}
	// The config edit: the repo is back under the root and
	// re-scanned; the check lists nothing.
	copyTree(t, hostStash, repoHostB)
	run("repos", "scan")
	out, rc = runRaw("restore", "--check")
	if rc != 0 {
		t.Fatalf("restore --check after the config edit: exit %d, want 0:\n%s", rc, out)
	}
	if strings.Contains(out, "unresolved") || strings.Contains(out, "repo missing") {
		t.Fatalf("restore --check lists findings after the config edit:\n%s", out)
	}
	if got := run("impact", "base:Dockerfile"); got != impactBaseA {
		t.Fatalf("impact differs after the config edit:\nA:\n%s\nB:\n%s", impactBaseA, got)
	}

	// The session-derived records on B: the session is not on this
	// machine, so the backfilled rule's and the model summary's
	// evidence resolve source-gone — never stale — and the records
	// themselves are unchanged from A's.
	queryEnglishB := run("query", "English", "--repo", repoB)
	if !strings.Contains(queryEnglishB, "Session summary (claude-code, 2026-01-02)") {
		t.Fatalf("query English on B does not carry the model summary:\n%s", queryEnglishB)
	}
	if !strings.Contains(queryEnglishB, "[source-gone]") {
		t.Fatalf("query English on B: the session evidence is not source-gone:\n%s", queryEnglishB)
	}
	if strings.Contains(queryEnglishB, "[stale]") {
		t.Fatalf("query English on B: the session evidence resolved stale:\n%s", queryEnglishB)
	}
	for _, l := range strings.Split(queryEnglishB, "\n") {
		if strings.Contains(l, "model summary, cited line") && !strings.Contains(l, "[source-gone]") {
			t.Fatalf("the model summary's evidence line is not source-gone:\n%s", l)
		}
	}
	dB := openDB(t, homeB)
	recB, err := records.Get(dB, "rule", minedKey, "global")
	if err != nil {
		dB.Close()
		t.Fatalf("the backfilled rule did not survive the restore: %v", err)
	}
	dB.Close()
	if recB.Text != recA.Text {
		t.Fatalf("the backfilled rule's text differs between A and B:\nA: %q\nB: %q", recA.Text, recB.Text)
	}
	if recB.Evidence[0].Quote != recA.Evidence[0].Quote {
		t.Fatalf("the backfilled rule's quote differs between A and B:\nA: %q\nB: %q",
			recA.Evidence[0].Quote, recB.Evidence[0].Quote)
	}

	// The repo copy goes away: the exact command memorai restore
	// --check lists the repo and its evidence as unresolved. It
	// takes no passphrase: the environment var is cleared.
	if err := os.RemoveAll(repoB); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMORAI_PASSPHRASE", "")
	out, rc = runRaw("restore", "--check")
	if rc != 1 {
		t.Fatalf("restore --check: exit %d, want 1 (findings):\n%s", rc, out)
	}
	if !strings.Contains(out, "unresolved: lesson deploy.order src/main.go") {
		t.Fatalf("restore --check does not list the evidence as unresolved:\n%s", out)
	}
	if !strings.Contains(out, "repo missing:") {
		t.Fatalf("restore --check does not list the missing repo:\n%s", out)
	}

	// Phase-5 scope, negative control: on a disposable restored
	// copy, retracting one edge changes the impact — the answer is
	// computed from the store, never fixed.
	C := filepath.Join(base, "C")
	homeC := filepath.Join(C, "home")
	codeC := filepath.Join(C, "code")
	if err := os.MkdirAll(homeC, 0o700); err != nil {
		t.Fatalf("mkdir C: %v", err)
	}
	copyTree(t, repoA, filepath.Join(codeC, "demo"))
	copyTree(t, hostStash, filepath.Join(codeC, "host"))
	copyTree(t, repoBase, filepath.Join(codeC, "base"))
	copyTree(t, repoTmpl, filepath.Join(codeC, "tmpl"))
	writeConfigFile(t, homeC, store.Config{Roots: []string{codeC}})
	t.Setenv("MEMORAI_HOME", homeC)
	t.Setenv("MEMORAI_PASSPHRASE", "portability-backup-pass")
	out, rc = runRaw("restore", backupPath)
	if rc != 0 {
		t.Fatalf("restore into C: exit %d: %s", rc, out)
	}
	dC := openDB(t, homeC)
	var settingRow int64
	if err := dC.SQL().QueryRow(
		`SELECT row FROM edges WHERE relation='setting' AND status='verified'`).Scan(&settingRow); err != nil {
		t.Fatalf("the setting edge is not verified on C: %v", err)
	}
	dC.Close()
	run("edge", "retract", strconv.FormatInt(settingRow, 10), "--reason", "negative control")
	if got := run("impact", "base:Dockerfile"); got == impactBaseA || strings.Contains(got, "(setting)") {
		t.Fatalf("retracting the edge did not change the impact:\n%s", got)
	}
}
