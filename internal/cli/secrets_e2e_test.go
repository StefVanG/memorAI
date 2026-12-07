// TestSecretsNeverStored is design test 4 at phase-2 scope: the
// mining pipeline never stores a secret, no matter which source
// carries it. Six canaries are planted at runtime, each through a
// different source class:
//
//   - a multiline PEM private key in a Claude Code user turn
//     (session, S1)
//   - a base64-looking opaque blob in a Codex user turn (session,
//     S1, the uncertain class)
//   - a high-entropy value next to "token:" in a Qwen Code user turn
//     (session, S1)
//   - URL credentials in a Claude Code instruction file (S2)
//   - a symlinked ~/.codex/AGENTS.md whose target is full of
//     canaries (S2; the link must be skipped and never read)
//   - an sk- key in the body of a revert commit of a tracked repo
//     (a repo mistake signal, S2)
//
// After the backfill, after the user approves every mined
// candidate, and after the doctor and the encrypted backup, each
// canary must be absent from the bytes of the store and its sidecar
// files, from the full-text index, from the audit table, from the
// output of every read command and from the MCP replies, and from
// the decrypted backup tar. A canary that only the doctor removed
// would be a failure of the mining path: the doctor is the backstop,
// not the route.
package cli_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/mcpserver"
	"github.com/StefVanG/memorai/internal/mining"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// e2eCanary is one planted secret: the bytes that must never be
// stored, indexed or printed, and the full-text term (a prefix)
// that must never match the records' index.
type e2eCanary struct {
	name string
	subs []string
	fts  string
}

// randHex returns n random bytes as a hex string (2n chars), so a
// canary is different on every run and no committed file carries a
// credential-shaped literal.
func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random: %v", err)
	}
	return hex.EncodeToString(b)
}

// longestAlnumRun is the longest run of letters and digits of s:
// the full-text token a long secret value becomes, for the index
// probe.
func longestAlnumRun(s string) string {
	var best, cur strings.Builder
	flush := func() {
		if cur.Len() > best.Len() {
			best.Reset()
			best.WriteString(cur.String())
		}
		cur.Reset()
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			cur.WriteByte(c)
		} else {
			flush()
		}
	}
	flush()
	return best.String()
}

// writeJSONL writes one JSON object per line to path.
func writeJSONL(t *testing.T, path string, lines ...any) {
	t.Helper()
	var b strings.Builder
	for _, l := range lines {
		data, err := json.Marshal(l)
		if err != nil {
			t.Fatalf("marshal session line: %v", err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	mustWrite(t, path, b.String())
}

// approveMined approves every open mined candidate as the user, the
// way the CLI does it, and returns how many it approved.
func approveMined(t *testing.T, home string, run func(args ...string) string) int {
	t.Helper()
	d := openDB(t, home)
	defer d.Close()
	rows, err := d.SQL().Query(
		`SELECT target, id FROM review_items WHERE state='open' AND proposer=? ORDER BY id`,
		review.MinerProposer)
	if err != nil {
		t.Fatalf("list mined items: %v", err)
	}
	var ids []string
	for rows.Next() {
		var target string
		var id int64
		if err := rows.Scan(&target, &id); err != nil {
			rows.Close()
			t.Fatalf("scan mined item: %v", err)
		}
		ids = append(ids, fmt.Sprintf("%s-%d", target, id))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("list mined items: %v", err)
	}
	rows.Close()
	for _, id := range ids {
		run("approve", id)
	}
	return len(ids)
}

// mustParseCount reads the integer at the end of the backfill line
// that starts with prefix.
func mustParseCount(t *testing.T, out, prefix string) int {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(l, prefix)))
			if err != nil {
				t.Fatalf("parse %q: %v", l, err)
			}
			return n
		}
	}
	t.Fatalf("no %q line in the backfill output:\n%s", prefix, out)
	return 0
}

func TestSecretsNeverStored(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	userHome := filepath.Join(base, "home")
	dataHome := filepath.Join(base, "memorai-home")
	codeRoot := filepath.Join(base, "code")
	fixture := filepath.Join(codeRoot, "fixture")
	// Both homes live in the temp dir: the test never reads the
	// machine's real home.
	t.Setenv("HOME", userHome)
	t.Setenv("MEMORAI_HOME", dataHome)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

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
	// The config starts from init's (the full defaults) and is
	// modified, not rebuilt: a rebuilt Config marshals its unset
	// lists as JSON null, and a null clears the default history
	// roots — the sessions would never be discovered.
	cfg, err := store.LoadConfig(dataHome)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.Roots = []string{codeRoot}
	cfg.ReviewerAgent = "codex"
	// The instruction files are the two the canaries need; the
	// memory files are an explicit empty list.
	cfg.InstructionFiles = []string{"~/.claude/CLAUDE.md", "~/.codex/AGENTS.md"}
	cfg.MemoryFiles = []string{}
	writeConfigFile(t, dataHome, cfg)

	// The fixture paths, named once: the writes below and the
	// preconditions after them both use them.
	claudeSession := filepath.Join(userHome, ".claude", "projects", "proj", "11112222-3333-4444-5555-66667777888a.jsonl")
	codexSession := filepath.Join(userHome, ".codex", "sessions", "rollout-2026-01-02T080000-22223333-4444-5555-6666-77778888999b.jsonl")
	qwenSession := filepath.Join(userHome, ".qwen", "projects", "proj", "chats", "33334444-5555-6666-7777-88889999000c.jsonl")
	claudeMD := filepath.Join(userHome, ".claude", "CLAUDE.md")
	agentsReal := filepath.Join(userHome, ".codex", "agents-real.md")

	// --- the canaries, built at runtime ---
	pemBody := randHex(t, 32) // 64 hex chars: one long index token
	// The whole block on the marked line: the rule marker and the
	// body reach the same candidate, the block spanning exactly as
	// a one-line pasted key does (Codex fix C.7) — the body on an
	// unmarked line never reaches a candidate, and its absence
	// would prove nothing.
	pemMark := "-----BEGIN OPENSSH " + "PRIVATE KEY-----"
	c1Sentence := "Always use this key: " + pemMark + pemBody + "-----END OPENSSH " + "PRIVATE KEY-----"
	claudeTurn := c1Sentence

	// Opaque base64: nine zero bytes (printable) followed by 39
	// high bytes — it decodes to over half non-printable, so the
	// uncertain class takes it even out of context.
	blobRaw := make([]byte, 48)
	for i := 9; i < 48; i++ {
		blobRaw[i] = byte(0xC0 + (i - 9))
	}
	blob := base64.StdEncoding.EncodeToString(blobRaw)
	codexTurn := "Remember the signing blob is: " + blob + "."

	tokVal := "tk" + randHex(t, 12) // 26 chars
	qwenTurn := "Remember the token: " + tokVal + " for the CI job."

	urlPass := "stgpass" + randHex(t, 8)
	sk5 := "sk-" + "link" + randHex(t, 16) // 36 chars after sk-
	pem5Body := randHex(t, 32)
	sk6 := "sk-" + "revert" + randHex(t, 16)

	// Self-check the fixtures through the same rules the mining
	// path uses: a canary the cleaner no longer drops is a broken
	// fixture, and the test fails here, not on a later assertion.
	checkDropped := func(name, text string, absent string, uncertain bool) {
		t.Helper()
		cleaned, d := secrets.Clean(text)
		if strings.Contains(cleaned, absent) {
			t.Fatalf("canary %s: secrets.Clean kept %q (cleaned %q): the fixture no longer matches the rules", name, absent, cleaned)
		}
		if uncertain && d.Uncertain < 1 {
			t.Fatalf("canary %s: secrets.Clean dropped %d uncertain span(s), want at least 1 (cleaned %q)", name, d.Uncertain, cleaned)
		}
		if !uncertain && d.Certain < 1 {
			t.Fatalf("canary %s: secrets.Clean dropped %d certain span(s), want at least 1 (cleaned %q)", name, d.Certain, cleaned)
		}
	}
	checkDropped("pem", c1Sentence, "PRIVATE KEY", false)
	checkDropped("blob", codexTurn, blob, true)
	checkDropped("token", qwenTurn, tokVal, false)
	urlCred := "postgres://ci-bot:" + urlPass + "@db.internal/staging"
	checkDropped("url", urlCred, urlPass, false)
	checkDropped("revert", "The upload used "+sk6+" for the registry; rotate it.", sk6, false)

	canaries := []e2eCanary{
		{name: "pem-in-claude-turn", subs: []string{"BEGIN OPENSSH PRIVATE KEY", pemBody}, fts: pemBody[:24] + "*"},
		{name: "base64-blob-in-codex-turn", subs: []string{blob}, fts: longestAlnumRun(blob) + "*"},
		{name: "token-in-qwen-turn", subs: []string{tokVal}, fts: tokVal[:20] + "*"},
		{name: "url-creds-in-instruction-file", subs: []string{urlPass}, fts: urlPass[:12] + "*"},
		{name: "symlinked-agents-md", subs: []string{sk5, pem5Body}, fts: longestAlnumRun(sk5) + "*"},
		{name: "sk-key-in-revert-body", subs: []string{sk6}, fts: longestAlnumRun(sk6) + "*"},
	}

	// --- the sources ---
	// The three sessions: one user turn each, the canary in the
	// marked sentence or in the unmarked line next to it.
	writeJSONL(t, claudeSession,
		map[string]any{
			"type": "user", "sessionId": "11112222-3333-4444-5555-66667777888a",
			"uuid": "11111111-0000-4000-8000-000000000001", "parentUuid": "",
			"timestamp": "2026-01-02T09:00:00.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "user", "content": claudeTurn},
		})
	writeJSONL(t, codexSession,
		map[string]any{
			"timestamp": "2026-01-02T08:00:00.000Z", "type": "session_meta",
			"payload": map[string]any{
				"id":        "22223333-4444-5555-6666-77778888999b",
				"timestamp": "2026-01-02T08:00:00.000Z", "cwd": "/tmp/proj",
				"originator": "codex_cli", "cli_version": "0.169.0",
				"git": map[string]any{"branch": "main"},
			},
		},
		map[string]any{
			"timestamp": "2026-01-02T08:00:05.000Z", "type": "response_item",
			"payload": map[string]any{
				"type": "message", "role": "user",
				"content": []map[string]any{{"type": "input_text", "text": codexTurn}},
			},
		})
	writeJSONL(t, qwenSession,
		map[string]any{
			"type": "user", "sessionId": "33334444-5555-6666-7777-88889999000c",
			"uuid": "44444444-0000-4000-8000-000000000001", "parentUuid": "",
			"timestamp": "2026-01-02T11:00:00.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "0.27.3", "provenance": "real_user",
			"message": map[string]any{"role": "user", "parts": []map[string]any{{"text": qwenTurn}}},
		})

	// The instruction file with the URL credentials.
	claudeMDText := "# Claude instructions\n\n- The staging database is at postgres://ci-bot:" + urlPass + "@db.internal/staging\n"
	mustWrite(t, claudeMD, claudeMDText)

	// The symlinked AGENTS.md: the target is full of canaries, the
	// link itself must be skipped and never read.
	mustWrite(t, agentsReal,
		"- registry key: "+sk5+"\n- backup key body: "+pem5Body+"\n")
	if err := os.Symlink(
		filepath.Join(userHome, ".codex", "agents-real.md"),
		filepath.Join(userHome, ".codex", "AGENTS.md")); err != nil {
		t.Fatalf("symlink AGENTS.md: %v", err)
	}

	// The tracked repo with the revert: the revert body carries
	// the sk- key, the reverted commit's subject is the lesson.
	newRepo(t, fixture, map[string]string{"upload.go": "package main\n"})
	mustWrite(t, filepath.Join(fixture, "upload.go"), "package main\n\nvar enabled = true\n")
	runGit(t, fixture, "add", "-A")
	runGit(t, fixture, "commit", "-m", "Add config upload")
	target := runGitOut(t, fixture, "rev-parse", "HEAD")
	runGit(t, fixture, "revert", "--no-commit", target)
	runGit(t, fixture, "commit", "-m", "Revert the bad upload",
		"-m", "This reverts commit "+target+".\n\nThe upload used "+sk6+" for the registry; rotate it.")

	// --- the preconditions: every canary reaches the mining path
	// (Codex fix C.7) --- A canary that never reaches a unit before
	// cleaning proves nothing: its absence in the store would hold
	// even if the mining path leaked it. Each check runs the real
	// path — the adapter parse plus Extract for the session
	// canaries, the file-unit path on the raw content for the file
	// canaries — before cleaning, and fails loudly when a fixture
	// stops reaching the path.
	reaches := func(name, adapter, path string, subs []string) {
		t.Helper()
		a, ok := history.ByName(adapter)
		if !ok {
			t.Fatalf("canary %s: adapter %q not registered", name, adapter)
		}
		s, err := a.Parse(path)
		if err != nil {
			t.Fatalf("canary %s: parse %s: %v", name, path, err)
		}
		cands, _ := mining.Extract(s, mining.ExtractConfigFrom(store.Config{}))
		for _, sub := range subs {
			ok := false
			for _, c := range cands {
				if strings.Contains(c.Text, sub) {
					ok = true
					break
				}
			}
			if !ok {
				t.Fatalf("canary %s: %q never reaches an Extract candidate: the fixture stops reaching the mining path", name, sub)
			}
		}
	}
	reachesFile := func(name, path string, subs []string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("canary %s: read %s: %v", name, path, err)
		}
		for _, sub := range subs {
			ok := false
			for _, u := range mining.FileUnits(string(data), false) {
				if strings.Contains(u, sub) {
					ok = true
					break
				}
			}
			if !ok {
				t.Fatalf("canary %s: %q never reaches a file unit: the fixture stops reaching the mining path", name, sub)
			}
		}
	}
	reaches("pem-in-claude-turn", "claude-code", claudeSession,
		[]string{"BEGIN OPENSSH PRIVATE KEY", pemBody})
	reaches("base64-blob-in-codex-turn", "codex", codexSession, []string{blob})
	reaches("token-in-qwen-turn", "qwen-code", qwenSession, []string{tokVal})
	reachesFile("url-creds-in-instruction-file", claudeMD, []string{urlPass})
	// The symlink itself is never read (the skip is asserted on the
	// coverage row): the check runs on the target, so the absence
	// below is proved to be the skip's work, not a marker's.
	reachesFile("symlinked-agents-md", agentsReal, []string{sk5, pem5Body})
	// The revert canary's unit is the revert body without git's
	// pointer line (the lesson's reason), read from the repo.
	var reasonLines []string
	for _, l := range strings.Split(runGitOut(t, fixture, "log", "-1", "--format=%b"), "\n") {
		if strings.HasPrefix(l, "This reverts commit ") {
			continue
		}
		reasonLines = append(reasonLines, l)
	}
	revertReason := strings.TrimSpace(strings.Join(reasonLines, "\n"))
	if !strings.Contains(revertReason, sk6) {
		t.Fatalf("canary sk-key-in-revert-body: %q never reaches the revert reason: the fixture stops reaching the mining path", sk6)
	}

	run("repos", "scan")

	// --- the backfill ---
	bfill := run("backfill")
	if n := mustParseCount(t, bfill, "backfill: proposed "); n != 5 {
		t.Fatalf("backfill proposed %d candidate(s), want 5 (one per planted source):\n%s", n, bfill)
	}
	if n := mustParseCount(t, bfill, "backfill: dropped certain "); n < 1 {
		t.Fatalf("backfill dropped %d certain span(s), want at least 1:\n%s", n, bfill)
	}
	if n := mustParseCount(t, bfill, "backfill: dropped uncertain "); n < 1 {
		t.Fatalf("backfill dropped %d uncertain span(s), want at least 1:\n%s", n, bfill)
	}

	d := openDB(t, dataHome)
	// The symlinked file is counted as skipped, never read.
	var state, reason string
	if err := d.SQL().QueryRow(
		`SELECT state, COALESCE(reason,'') FROM coverage WHERE source=? AND kind='file'`,
		"file:.codex/AGENTS.md").Scan(&state, &reason); err != nil {
		t.Fatalf("no coverage row for the symlinked AGENTS.md: %v", err)
	}
	if state != "skipped" || reason != "symlink" {
		t.Fatalf("symlinked AGENTS.md: state %q reason %q, want skipped/symlink", state, reason)
	}

	// --- the MCP sinks, connected as the configured reviewer ---
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.New(d, dataHome, fixture).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "codex", Version: "v0.0.0"}, nil)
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
		return text
	}

	// --- the absence assertion ---
	probeWords := []string{"key", "signing", "blob", "staging", "upload", "registry", "CI"}
	assertAbsent := func(phase string) {
		t.Helper()
		// 1. The raw store bytes: the database and its sidecars.
		for _, f := range []string{"memorai.db", "memorai.db-wal", "memorai.db-shm"} {
			b, err := os.ReadFile(filepath.Join(dataHome, f))
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s: read %s: %v", phase, f, err)
				}
				continue
			}
			for _, c := range canaries {
				for _, s := range c.subs {
					if bytes.Contains(b, []byte(s)) {
						t.Fatalf("%s: canary %s in %s: %q", phase, c.name, f, s)
					}
				}
			}
		}
		// 2. The full-text index.
		for _, c := range canaries {
			var n int
			if err := d.SQL().QueryRow(
				`SELECT COUNT(*) FROM records_fts WHERE records_fts MATCH ?`, c.fts).Scan(&n); err != nil {
				t.Fatalf("%s: fts match for %s: %v", phase, c.name, err)
			}
			if n != 0 {
				t.Fatalf("%s: canary %s matches the full-text index (%d row(s), term %q)", phase, c.name, n, c.fts)
			}
		}
		// 3. The audit table, every column of every row.
		rows, err := d.SQL().Query(
			`SELECT actor, op, tbl, record_id, COALESCE(before,''), COALESCE(after,'') FROM audit`)
		if err != nil {
			t.Fatalf("%s: list audit: %v", phase, err)
		}
		rowNo := 0
		for rows.Next() {
			var actor, op, tbl, rid, before, after string
			if err := rows.Scan(&actor, &op, &tbl, &rid, &before, &after); err != nil {
				rows.Close()
				t.Fatalf("%s: scan audit: %v", phase, err)
			}
			rowNo++
			hay := actor + "\x00" + op + "\x00" + tbl + "\x00" + rid + "\x00" + before + "\x00" + after
			for _, c := range canaries {
				for _, s := range c.subs {
					if strings.Contains(hay, s) {
						t.Fatalf("%s: canary %s in audit row %d: %q", phase, c.name, rowNo, s)
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("%s: list audit: %v", phase, err)
		}
		rows.Close()
		// 4. The read commands.
		outputs := []string{
			run("brief"),
			run("summary"),
			run("pending", "--mined"),
			run("coverage"),
		}
		for _, w := range probeWords {
			outputs = append(outputs, run("query", w), run("query", w, "--repo", fixture))
		}
		ids, err := d.SQL().Query(`SELECT target, id FROM review_items ORDER BY id`)
		if err != nil {
			t.Fatalf("%s: list review items: %v", phase, err)
		}
		for ids.Next() {
			var target string
			var id int64
			if err := ids.Scan(&target, &id); err != nil {
				ids.Close()
				t.Fatalf("%s: scan review item: %v", phase, err)
			}
			outputs = append(outputs, run("show", fmt.Sprintf("%s-%d", target, id)))
		}
		if err := ids.Err(); err != nil {
			ids.Close()
			t.Fatalf("%s: list review items: %v", phase, err)
		}
		ids.Close()
		// 5. The MCP replies.
		outputs = append(outputs, callMCP("memorai_review_next", map[string]any{"limit": 20}))
		for _, w := range probeWords {
			outputs = append(outputs, callMCP("memorai_query", map[string]any{"text": w}))
		}
		for i, o := range outputs {
			for _, c := range canaries {
				for _, s := range c.subs {
					if strings.Contains(o, s) {
						t.Fatalf("%s: canary %s in output %d: %q\n%s",
							phase, c.name, i, s, truncateForFailure(o))
					}
				}
			}
		}
	}
	assertAbsent("after backfill")

	// --- the user approves every mined candidate ---
	if n := approveMined(t, dataHome, run); n != 5 {
		t.Fatalf("approved %d mined candidate(s), want 5 (one per planted source)", n)
	}
	assertAbsent("after approvals")

	// --- the doctor: nothing to scrub (the mining path already
	// dropped everything), the canaries still drop ---
	dout := run("doctor")
	if !strings.Contains(dout, "scrubbed: 0 span(s)") {
		t.Fatalf("the doctor found spans to scrub: the mining path leaked secrets:\n%s", dout)
	}
	if !strings.Contains(dout, "doctor: ok") {
		t.Fatalf("doctor failed:\n%s", dout)
	}

	// --- the backup, passphrase from the environment ---
	const pass = "e2e-backup-pass"
	t.Setenv("MEMORAI_PASSPHRASE", pass)
	backupPath := filepath.Join(base, "backup.age")
	run("backup", backupPath)

	// The doctor's last run is reported.
	if got := run("summary"); !strings.Contains(got, "doctor: last run") {
		t.Fatalf("summary does not report the doctor's last run:\n%s", got)
	}

	// The decrypted backup tar, entry by entry.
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
	assertAbsent("after doctor and backup")
}

// truncateForFailure caps a failing output so the failure message
// stays readable.
func truncateForFailure(s string) string {
	const cap = 2000
	if len(s) <= cap {
		return s
	}
	return s[:cap] + "…"
}
