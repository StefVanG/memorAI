// The shared picture's acceptance tests (phase 4, task 4): the
// section's text passes the secret cleaner before it is stored, and
// no canary reaches any table, the FTS index, the WAL, the audit,
// the picture output or the backup (TestPictureSecrets); a worktree
// on an older commit reads a section written on the newer checkout
// as stale with the changed files (TestPictureWorktreeSeesStale); a
// section's unique word is served by the picture but never reaches
// the recall answers — query, find, brief (TestPictureNotInRecall).
// The portability of a section through backup and restore is the
// phase-4 scope of TestPortability, in portability_test.go.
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
	"github.com/StefVanG/memorai/internal/secrets"
)

// TestPictureSecrets is design test 4 on the picture's stores: the
// section's title and text carry canaries built at runtime (the same
// builders as secrets_e2e_test.go), written through the MCP update;
// none of them is in any table, the FTS index, the WAL (held open as
// in TestSecretsNeverReachModel), the audit, the picture output or a
// backup. The update's reply counts the spans the cleaning dropped,
// so the cleaning is proved to have run, not merely to have had
// nothing to do.
func TestPictureSecrets(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	userHome := filepath.Join(base, "home")
	dataHome := filepath.Join(base, "memorai-home")
	repo := filepath.Join(base, "code", "app")
	t.Setenv("HOME", userHome)
	t.Setenv("MEMORAI_HOME", dataHome)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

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
	newRepo(t, repo, map[string]string{
		"app.go": "package app\n\n// Add adds two integers.\nfunc Add(a, b int) int { return a + b }\n",
	})

	// --- the canaries, built at runtime ---
	tokVal := "tk" + randHex(t, 12) // 26 chars: the assignment shape takes it as certain
	urlPass := "stgpass" + randHex(t, 8)
	pemBody := randHex(t, 32)
	pemHead := "-----BEGIN OPENSSH " + "PRIVATE KEY-----"
	pem := pemHead + "\n" + pemBody + "\n-----END OPENSSH " + "PRIVATE KEY-----"
	entVal := highEntropyCanary(t)

	title := "the deploy token: " + tokVal
	text := "The app uploads to the registry.\n" +
		"The deploy token: " + tokVal + " must be rotated after the cut.\n" +
		"Staging database: postgres://ci-bot:" + urlPass + "@db.internal/staging\n" +
		"The signing key is pasted here:\n" + pem + "\n" +
		"Entropy probe: " + entVal

	// Self-check the fixtures through the same rules the update
	// path uses: a canary the cleaner no longer drops is a broken
	// fixture, and the test fails here, not on a later assertion.
	checkDropped := func(name, in, absent string, wantUncertain bool) {
		t.Helper()
		cleaned, d := secrets.Clean(in)
		if strings.Contains(cleaned, absent) {
			t.Fatalf("canary %s: secrets.Clean kept %q (cleaned %q): the fixture no longer matches the rules",
				name, absent, cleaned)
		}
		if wantUncertain && d.Uncertain < 1 {
			t.Fatalf("canary %s: secrets.Clean dropped %d uncertain span(s), want at least 1 (cleaned %q)",
				name, d.Uncertain, cleaned)
		}
		if !wantUncertain && d.Certain < 1 {
			t.Fatalf("canary %s: secrets.Clean dropped %d certain span(s), want at least 1 (cleaned %q)",
				name, d.Certain, cleaned)
		}
	}
	checkDropped("token-in-title", title, tokVal, false)
	tokenInText := "The deploy token: " + tokVal + " must be rotated."
	urlInText := "postgres://ci-bot:" + urlPass + "@db.internal/staging"
	checkDropped("token-in-text", tokenInText, tokVal, false)
	checkDropped("url-creds-in-text", urlInText, urlPass, false)
	checkDropped("pem-in-text", pem, "BEGIN OPENSSH PRIVATE KEY", false)
	checkDropped("entropy-in-text", "Entropy probe: "+entVal, entVal, true)

	canaries := []e2eCanary{
		{name: "token-in-title-and-text", subs: []string{tokVal}, fts: tokVal[:20] + "*"},
		{name: "url-creds-in-text", subs: []string{urlPass}, fts: urlPass + "*"},
		{name: "pem-in-text", subs: []string{"BEGIN OPENSSH PRIVATE KEY", pemBody}, fts: pemBody[:24] + "*"},
		{name: "entropy-in-text", subs: []string{entVal}, fts: entVal[:20] + "*"},
	}

	// --- the MCP update, with the canaries in the title and the
	// text --- The keeper stays open for the whole run: without it,
	// the last connection each CLI call closes checkpoints and
	// deletes the WAL, and the byte scan below could hold without
	// checking any of the WAL pages the update wrote along the way
	// (as in TestSecretsNeverReachModel).
	keeper := openDB(t, dataHome)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(keeper, dataHome, repo).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "v0.0.0"}, nil)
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
		// A tool error is a failed test: an empty or error answer
		// must not hold the canary-absence checks below vacuously.
		if res.IsError {
			t.Fatalf("mcp %s returned an error: %s", name, text)
		}
		return text
	}

	rep := callMCP("memorai_picture_update", map[string]any{
		"sections": []map[string]any{{
			"title": title, "text": text,
			"files": []string{"app.go"}, "read": []string{"app.go"},
		}},
	})
	if !strings.Contains(rep, "written: 1") {
		t.Fatalf("picture update does not report the written section:\n%s", rep)
	}
	// The reply's dropped line: the cleaning ran and counted its
	// spans — token twice (title and text), the url and the pem as
	// certain, the entropy probe as uncertain.
	var cert, unc int
	if _, err := fmt.Sscanf(strings.Split(rep, "\n")[1], "dropped: %d certain, %d uncertain", &cert, &unc); err != nil {
		t.Fatalf("picture update reply has no dropped line: %q", strings.Split(rep, "\n")[1])
	}
	if cert < 3 {
		t.Fatalf("the cleaning dropped %d certain span(s), want at least 3 (the token twice, the url, the pem):\n%s", cert, rep)
	}
	if unc < 1 {
		t.Fatalf("the cleaning dropped %d uncertain span(s), want at least 1 (the entropy probe):\n%s", unc, rep)
	}

	// The section is stored and cleaned: the stored text carries
	// the dropped marker where the canaries were.
	var storedText string
	if err := keeper.SQL().QueryRow(
		`SELECT text FROM picture_sections WHERE state='current'`).Scan(&storedText); err != nil {
		t.Fatalf("the section is not stored: %v", err)
	}
	if !strings.Contains(storedText, "[dropped]") {
		t.Fatalf("the stored text carries no [dropped] marker: the cleaning did not run:\n%s", storedText)
	}

	assertAbsent := func(phase string) {
		t.Helper()
		// 1. Every table of the store, including the audit, and the
		// FTS index's match terms.
		assertNoCanaryInTables(t, phase, dataHome, canaries)
		// 2. The raw store bytes, WAL and SHM; the WAL must exist,
		// so the scan of its bytes is not vacuous.
		assertNoCanaryInStoreFiles(t, phase, dataHome, canaries, true)
		// 3. The picture output: what the agent reads. The output
		// must carry the section's known clean text first — an error
		// or a map-only answer would hold the canary absence below
		// vacuously.
		pic := callMCP("memorai_picture", nil)
		for _, want := range []string{"## the deploy ", "The app uploads to the registry."} {
			if !strings.Contains(pic, want) {
				t.Fatalf("%s: the picture output does not carry the section's clean text %q:\n%s",
					phase, want, truncateForFailure(pic))
			}
		}
		for _, c := range canaries {
			for _, s := range c.subs {
				if strings.Contains(pic, s) {
					t.Fatalf("%s: canary %s in the picture output: %q\n%s",
						phase, c.name, s, truncateForFailure(pic))
				}
			}
		}
	}
	assertAbsent("after the update")

	// --- the backup, passphrase from the environment --- The
	// keeper is closed first: the last close checkpoints and
	// deletes the WAL, so the backup reads a consistent
	// single-file store.
	keeper.Close()
	const pass = "picture-backup-pass"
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

// TestPictureWorktreeSeesStale is Review Focus 5: a section written
// on the main checkout, bound to a file that changed in a commit; a
// git worktree on the previous commit — where the file still carries
// its old content — reads the section as stale with that file, while
// the main checkout reads it as fresh.
func TestPictureWorktreeSeesStale(t *testing.T) {
	_, repo, now := mainEnv(t)

	// The bound file changes in a commit; the section below is
	// written against the new content.
	mustWrite(t, filepath.Join(repo, "notes.txt"), "the port is 8081\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-m", "bump the port")

	withStdin(t, `{
		"sections": [{
			"title": "the app",
			"text": "the app serves notes; the port is 8081",
			"files": ["notes.txt"],
			"read": ["notes.txt"]
		}]
	}`)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"picture", "update", "--repo", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture update exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "written: 1") {
		t.Fatalf("picture update output %q does not report the written section", out.String())
	}

	// The worktree on the previous commit: notes.txt still carries
	// the old content there.
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", wt, "HEAD~1")

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"picture", "--repo", wt}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture in the worktree exited %d: %s%s", rc, out.String(), errOut.String())
	}
	wtOut := out.String()
	if !strings.Contains(wtOut, "## the app") {
		t.Fatalf("picture in the worktree has no section:\n%s", wtOut)
	}
	if !strings.Contains(wtOut, "stale: notes.txt changed since") {
		t.Fatalf("picture in the worktree does not show the section as stale with the changed file:\n%s", wtOut)
	}

	// The main checkout reads the same section as fresh: the
	// staleness is the worktree's older content, not a broken hash.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"picture", "--repo", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture in the main checkout exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "## the app") || !strings.Contains(out.String(), "fresh") {
		t.Fatalf("picture in the main checkout does not show the section as fresh:\n%s", out.String())
	}
}

// TestPictureNotInRecall: a section's unique word is in the store —
// the picture serves it — and in no recall answer: query, find and
// brief read the records and the configured roots, never the picture
// sections (a section is a working note, never a memory).
func TestPictureNotInRecall(t *testing.T) {
	_, repo, now := mainEnv(t)
	word := "zqv" + randHex(t, 8)

	withStdin(t, `{"sections":[{"title":"the notes","text":"the app serves notes for the site; `+
		word+` marks this picture section.","files":["notes.txt"],"read":["notes.txt"]}]}`)
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"picture", "update", "--repo", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture update exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "written: 1") {
		t.Fatalf("picture update output %q does not report the written section", out.String())
	}

	// Not vacuous: the word is stored and the picture serves it.
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"picture", "--repo", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("picture exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), word) {
		t.Fatalf("picture output carries no section word: the absence below would hold vacuously:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"query", word, "--repo", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("query exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), word) {
		t.Fatalf("query returned the section's word:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "no hits") {
		t.Fatalf("query for the section's word is not a no-hits answer:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"find", word}, &out, &errOut, now); rc != 0 {
		t.Fatalf("find exited %d: %s", rc, errOut.String())
	}
	if out.String() != "" {
		t.Fatalf("find returned a hit for the section's word:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"brief", "--repo", repo}, &out, &errOut, now); rc != 0 {
		t.Fatalf("brief exited %d: %s", rc, errOut.String())
	}
	if strings.Contains(out.String(), word) {
		t.Fatalf("brief carries the section's word:\n%s", out.String())
	}
}
