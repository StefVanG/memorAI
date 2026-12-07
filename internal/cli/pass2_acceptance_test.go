// The pass-2 (chat-summary mining) acceptance tests over the CLI,
// design tests 6 and 4 at the model scope:
//
// TestModelDiscipline (design test 6): with mining off, backfill,
// brief, query, coverage and mine together make zero model requests
// (the fake server is listening and never sees one); with mining on,
// the job never has more than one request in flight, and backfill
// itself never calls the model; a `mine pause` issued from another
// shell — here from the fake server's handler — stops new requests at
// once, so the run sends exactly one.
//
// TestSecretsNeverReachModel (design test 4, model inputs and
// outputs): four canaries built at runtime — a multiline PEM private
// key, a context token, an opaque base64 blob and a high-entropy
// value — sit in the user turns and the marker-bearing agent turns of
// one session. The fake model records every request body and answers
// with a summary that echoes one of the canaries on purpose: the test
// proves the model's output is cleaned before it is stored, not only
// the input. No canary may appear in any request body, in any table
// of the store, in the FTS index, in the WAL bytes, in the audit, in
// the `pending --mined` and `coverage` output, or in the backup made
// afterwards.
package cli_test

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/mining"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// pass2WindowAnswer is the fake model's one-window answer: a summary
// citing the window's lines, no items. The same body parses as a
// merge answer.
const pass2WindowAnswer = `{"summary":"They wanted a parser fix and chose sqlite","summary_lines":[1],"items":[]}`

// modelServer is the httptest OpenAI-compatible endpoint the
// acceptance tests point the model block at: it counts its requests,
// records the maximum number in flight and keeps every request body,
// and hands the system and user message to respond (whose return is
// the model's content). Nothing here talks to a real model.
type modelServer struct {
	srv         *httptest.Server
	requests    int32
	inFlight    int32
	maxInFlight int32
	mu          sync.Mutex
	bodies      []string
	respond     func(system, user string) string
}

func newModelServer(t *testing.T, respond func(system, user string) string) *modelServer {
	t.Helper()
	m := &modelServer{respond: respond}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&m.requests, 1)
		cur := atomic.AddInt32(&m.inFlight, 1)
		defer atomic.AddInt32(&m.inFlight, -1)
		for {
			old := atomic.LoadInt32(&m.maxInFlight)
			if cur <= old || atomic.CompareAndSwapInt32(&m.maxInFlight, old, cur) {
				break
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		m.mu.Lock()
		m.bodies = append(m.bodies, string(body))
		m.mu.Unlock()
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		system, user := "", ""
		if len(req.Messages) >= 2 {
			system, user = req.Messages[0].Content, req.Messages[1].Content
		}
		quoted, err := json.Marshal(m.respond(system, user))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, quoted)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// requestCount is the requests the server has seen so far.
func (m *modelServer) requestCount() int {
	return int(atomic.LoadInt32(&m.requests))
}

// maxInFlightCount is the most requests the server saw in flight at
// once.
func (m *modelServer) maxInFlightCount() int {
	return int(atomic.LoadInt32(&m.maxInFlight))
}

// requestBodies returns the request bodies in the order received.
func (m *modelServer) requestBodies() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

// randIndex returns a uniform random index in [0, n) from
// crypto/rand.
func randIndex(t *testing.T, n int) int {
	t.Helper()
	i, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		t.Fatalf("random: %v", err)
	}
	return int(i.Int64())
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// highEntropyCanary returns a 32-char value with every character
// distinct — 9 digits, 20 lowercase and 3 uppercase, in a
// crypto/rand order, a letter at each end. Its Shannon entropy is
// exactly log2(32) = 5 bits/char, so the uncertain class drops it
// out of context (rule: 4.3 bits/char, mixing upper, lower and
// digits), and with no digit run touching an end the identifier
// exemption cannot read it as a generated name. Built at runtime, so
// no credential-shaped literal is committed.
func highEntropyCanary(t *testing.T) string {
	t.Helper()
	b := []byte("0123456789"[:9] + "abcdefghijklmnopqrst" + "XYZ")
	for i := len(b) - 1; i > 0; i-- {
		j := randIndex(t, i+1)
		b[i], b[j] = b[j], b[i]
	}
	if isDigit(b[0]) {
		for p := 1; p < len(b); p++ {
			if !isDigit(b[p]) {
				b[0], b[p] = b[p], b[0]
				break
			}
		}
	}
	if isDigit(b[len(b)-1]) {
		for p := len(b) - 2; p >= 0; p-- {
			if !isDigit(b[p]) {
				b[len(b)-1], b[p] = b[p], b[len(b)-1]
				break
			}
		}
	}
	return string(b)
}

// mineCounter reads the "mine: <name> <n>" line of a mine run's
// output.
func mineCounter(t *testing.T, out, name string) int {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(l, "mine: "+name+" "); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				t.Fatalf("mine %q line carries no number: %q", name, l)
			}
			return n
		}
	}
	t.Fatalf("mine output lacks the %q counter:\n%s", name, out)
	return 0
}

// seedClaudeRoot replaces the claude root under $HOME with one
// synthetic single-turn interactive session per name: a
// deterministic, marker-free user turn, distinct session ids (32
// copies of the name's first letter).
func seedClaudeRoot(t *testing.T, names ...string) {
	t.Helper()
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
	for _, name := range names {
		sid := strings.Repeat(string(name[0]), 32)
		writeJSONL(t, filepath.Join(root, name+".jsonl"), map[string]any{
			"type": "user", "sessionId": sid,
			"uuid": "11111111-0000-4000-8000-000000000001", "parentUuid": "",
			"timestamp": "2026-01-02T09:00:00.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "user", "content": "fix the parser please"},
		})
	}
}

// enabledModelConfig rewrites the data home's config: only the claude
// history root, and the model block enabled against m.
func enabledModelConfig(t *testing.T, home string, m *modelServer) {
	t.Helper()
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
	cfg.Model = store.ModelConfig{
		Enabled: true, BaseURL: m.srv.URL, Model: "test",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	writeConfigFile(t, home, cfg)
}

// assertNoCanaryInTables scans every table of the store, row by row
// and column by column, for every canary substring, and checks the
// FTS index's match terms: a canary anywhere in the database fails
// the test naming the table, row and column.
func assertNoCanaryInTables(t *testing.T, phase, dataHome string, canaries []e2eCanary) {
	t.Helper()
	d, err := db.Open(filepath.Join(dataHome, "memorai.db"))
	if err != nil {
		t.Fatalf("%s: open the store: %v", phase, err)
	}
	defer d.Close()
	tables, err := d.SQL().Query(
		`SELECT name FROM sqlite_master WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("%s: list tables: %v", phase, err)
	}
	var names []string
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			tables.Close()
			t.Fatalf("%s: scan table name: %v", phase, err)
		}
		names = append(names, name)
	}
	if err := tables.Err(); err != nil {
		tables.Close()
		t.Fatalf("%s: list tables: %v", phase, err)
	}
	tables.Close()
	for _, name := range names {
		rows, err := d.SQL().Query("SELECT * FROM \"" + name + "\"")
		if err != nil {
			t.Fatalf("%s: scan table %s: %v", phase, name, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatalf("%s: columns of %s: %v", phase, name, err)
		}
		rowNo := 0
		for rows.Next() {
			rowNo++
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				t.Fatalf("%s: scan %s row %d: %v", phase, name, rowNo, err)
			}
			for i, v := range vals {
				var hay string
				switch x := v.(type) {
				case nil:
					continue
				case string:
					hay = x
				case []byte:
					hay = string(x)
				default:
					hay = fmt.Sprintf("%v", x)
				}
				for _, c := range canaries {
					for _, s := range c.subs {
						if strings.Contains(hay, s) {
							t.Fatalf("%s: canary %s in table %s row %d column %s: %q",
								phase, c.name, name, rowNo, cols[i], s)
						}
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("%s: scan table %s: %v", phase, name, err)
		}
		rows.Close()
	}
	for _, c := range canaries {
		var n int
		if err := d.SQL().QueryRow(
			`SELECT COUNT(*) FROM records_fts WHERE records_fts MATCH ?`, c.fts).Scan(&n); err != nil {
			t.Fatalf("%s: fts match for %s: %v", phase, c.name, err)
		}
		if n != 0 {
			t.Fatalf("%s: canary %s matches the full-text index (%d row(s), term %q)",
				phase, c.name, n, c.fts)
		}
	}
}

// assertNoCanaryInStoreFiles scans the raw bytes of the database and
// its WAL and SHM sidecars: a page the checkpoint or a rollback has
// not reclaimed yet would still carry the old bytes, and the SQL
// scan above cannot see a page twice. When requireWAL, the WAL file
// must exist: the last closed connection checkpoints and deletes it,
// which would make the scan of the WAL bytes hold without checking a
// byte (Codex review E.15).
func assertNoCanaryInStoreFiles(t *testing.T, phase, dataHome string, canaries []e2eCanary, requireWAL bool) {
	t.Helper()
	for _, f := range []string{"memorai.db", "memorai.db-wal", "memorai.db-shm"} {
		b, err := os.ReadFile(filepath.Join(dataHome, f))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if requireWAL && f == "memorai.db-wal" {
					t.Fatalf("%s: %s does not exist: the WAL byte scan would be vacuous", phase, f)
				}
				continue
			}
			t.Fatalf("%s: read %s: %v", phase, f, err)
		}
		for _, c := range canaries {
			for _, s := range c.subs {
				if bytes.Contains(b, []byte(s)) {
					t.Fatalf("%s: canary %s in %s: %q", phase, c.name, f, s)
				}
			}
		}
	}
}

// TestModelDiscipline is design test 6 over pass 2: with mining off,
// zero model requests from every command; with it on, never more than
// one in flight; a pause stops new requests at once.
func TestModelDiscipline(t *testing.T) {
	t.Run("mining off: zero requests", func(t *testing.T) {
		home, now := historySurveyHome(t)
		m := newModelServer(t, func(string, string) string {
			t.Errorf("the model was called while mining is off")
			return pass2WindowAnswer
		})
		cfg, err := store.LoadConfig(home)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		cfg.History = []store.HistoryRoot{
			{Adapter: "claude-code", Root: "~/claude"},
			{Adapter: "codex", Root: "~/codex"},
			{Adapter: "qwen-code", Root: "~/qwen"},
		}
		// The model block is fully configured and points at the
		// listening endpoint: the enabled flag alone keeps the
		// request away, not an incomplete block (Codex review E.15).
		cfg.Model = store.ModelConfig{
			Enabled: false, BaseURL: m.srv.URL, Model: "test",
			TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
		}
		writeConfigFile(t, home, cfg)
		var out, errOut bytes.Buffer
		run := func(args ...string) {
			t.Helper()
			out.Reset()
			errOut.Reset()
			if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
				t.Fatalf("memorai %v: exit %d\nstdout: %s\nstderr: %s",
					args, rc, out.String(), errOut.String())
			}
		}
		// The five commands over a store with parsed sessions: not
		// one of them may reach the listening endpoint.
		run("backfill")
		run("brief")
		run("query", "English")
		run("coverage")
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"mine"}, &out, &errOut, now); rc != 1 {
			t.Fatalf("mine exited %d, want 1: %s%s", rc, out.String(), errOut.String())
		}
		want := "mining is off: run memorai setup model, or set model.enabled with model.base_url and model.model, or with model.agent, in config.json\n"
		if out.String() != want {
			t.Errorf("mine off output = %q, want %q", out.String(), want)
		}
		if errOut.String() != "" {
			t.Errorf("mine off printed to stderr: %s", errOut.String())
		}
		if got := m.requestCount(); got != 0 {
			t.Errorf("requests = %d, want 0 (mining is off)", got)
		}
	})

	t.Run("mining on: one request at a time", func(t *testing.T) {
		home, now := historySurveyHome(t)
		m := newModelServer(t, func(string, string) string { return pass2WindowAnswer })
		seedClaudeRoot(t, "a", "b")
		enabledModelConfig(t, home, m)
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("backfill exited %d: %s%s", rc, out.String(), errOut.String())
		}
		if got := m.requestCount(); got != 0 {
			t.Errorf("backfill sent %d requests, want 0 (backfill never calls the model)", got)
		}
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
		}
		if n := mineCounter(t, out.String(), "requests"); n != 2 {
			t.Errorf("the report sent %d requests, want 2 (one per session):\n%s", n, out.String())
		}
		if got := m.requestCount(); got != 2 {
			t.Errorf("the server saw %d requests, want 2", got)
		}
		if got := m.maxInFlightCount(); got != 1 {
			t.Errorf("max in flight = %d, want 1 (the job is sequential)", got)
		}
		if n := mineCounter(t, out.String(), "summarized"); n != 2 {
			t.Errorf("summarized = %d, want 2:\n%s", n, out.String())
		}
		if errOut.String() != "" {
			t.Errorf("mine printed to stderr: %s", errOut.String())
		}
	})

	t.Run("pause: no request after the pause", func(t *testing.T) {
		home, now := historySurveyHome(t)
		// The pause is set from the fake server's handler on the
		// first request — the way `memorai mine pause` in another
		// shell lands while the run is mid-request.
		d := openDB(t, home)
		var first int32
		m := newModelServer(t, func(system, string string) string {
			if system == mining.SystemPrompt && atomic.CompareAndSwapInt32(&first, 0, 1) {
				if err := mining.SetPaused(d, true); err != nil {
					t.Errorf("SetPaused: %v", err)
				}
			}
			return pass2WindowAnswer
		})
		seedClaudeRoot(t, "a", "b")
		enabledModelConfig(t, home, m)
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
			t.Fatalf("backfill exited %d: %s%s", rc, out.String(), errOut.String())
		}
		out.Reset()
		errOut.Reset()
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
		}
		if !strings.Contains(out.String(), "stopped: paused") {
			t.Errorf("mine output lacks the pause stop reason:\n%s", out.String())
		}
		if got := m.requestCount(); got != 1 {
			t.Errorf("the server saw %d requests, want exactly 1 (paused during the first)", got)
		}
		if n := mineCounter(t, out.String(), "summarized"); n != 1 {
			t.Errorf("summarized = %d, want 1 (the second session is left for a later run):\n%s",
				n, out.String())
		}
	})
}

// TestSecretsNeverReachModel is design test 4 on the model's inputs
// and outputs: the canaries reach the pass-2 path (precondition),
// none of them is in a request body, and none comes back into the
// store through the model's echoing answer.
func TestSecretsNeverReachModel(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	userHome := filepath.Join(base, "home")
	dataHome := filepath.Join(base, "memorai-home")
	t.Setenv("HOME", userHome)
	t.Setenv("MEMORAI_HOME", dataHome)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
			t.Fatalf("memorai %v: exit %d\nstdout: %s\nstderr: %s",
				args, rc, out.String(), errOut.String())
		}
		return out.String()
	}
	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}

	// --- the canaries, built at runtime ---
	pemL1 := randHex(t, 32)
	pemL2 := randHex(t, 32)
	// The whole block spans four lines: the rule takes it from the
	// BEGIN header to the END footer, newlines included.
	pemHead := "-----BEGIN OPENSSH " + "PRIVATE KEY-----"
	pem := pemHead + "\n" + pemL1 + "\n" + pemL2 + "\n-----END OPENSSH " + "PRIVATE KEY-----"
	tokVal := "tk" + randHex(t, 12) // 26 chars
	// Opaque base64: nine zero bytes followed by 39 high bytes —
	// it decodes to over half non-printable, so the uncertain class
	// takes it even out of context.
	blobRaw := make([]byte, 48)
	for i := 9; i < 48; i++ {
		blobRaw[i] = byte(0xC0 + (i - 9))
	}
	blob := base64.StdEncoding.EncodeToString(blobRaw)
	entVal := highEntropyCanary(t)

	// --- the turns: the canaries in the user and the
	// marker-bearing agent turns, no phase-2 marker anywhere (the
	// backfill must not carry them) ---
	user1 := "The release tag for the cut is " + entVal + "."
	agent1 := "We decided to move the key to the vault because the token failed. The token: " + tokVal + " must be rotated."
	user2 := "The deploy key is pasted here:\n" + pem + "\nUse it for the staging host."
	agent2 := "The signing blob failed to verify; instead we use " + blob + "."

	// Self-check the fixtures through the same rules the pass-2
	// path uses: a canary the cleaner no longer drops is a broken
	// fixture, and the test fails here, not on a later assertion.
	checkDropped := func(name, text, absent string, wantUncertain bool) {
		t.Helper()
		cleaned, d := secrets.Clean(text)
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
	checkDropped("high-entropy-in-user-turn", user1, entVal, true)
	checkDropped("token-in-agent-turn", agent1, tokVal, false)
	checkDropped("pem-in-user-turn", user2, "BEGIN OPENSSH PRIVATE KEY", false)
	checkDropped("blob-in-agent-turn", agent2, blob, true)

	canaries := []e2eCanary{
		{name: "high-entropy-in-user-turn", subs: []string{entVal}, fts: entVal[:20] + "*"},
		{name: "token-in-agent-turn", subs: []string{tokVal}, fts: tokVal[:20] + "*"},
		{name: "pem-in-user-turn", subs: []string{"BEGIN OPENSSH PRIVATE KEY", pemL1, pemL2}, fts: pemL1[:24] + "*"},
		{name: "blob-in-agent-turn", subs: []string{blob}, fts: longestAlnumRun(blob) + "*"},
	}

	// --- the session fixture ---
	const sid = "cccc1111-2222-4333-8444-555566667777"
	sessionPath := filepath.Join(userHome, "claude", sid+".jsonl")
	writeJSONL(t, sessionPath,
		map[string]any{
			"type": "user", "sessionId": sid,
			"uuid": "11111111-0000-4000-8000-000000000001", "parentUuid": "",
			"timestamp": "2026-01-02T09:00:00.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "user", "content": user1},
		},
		map[string]any{
			"type": "assistant", "sessionId": sid,
			"uuid": "11111111-0000-4000-8000-000000000002", "parentUuid": "11111111-0000-4000-8000-000000000001",
			"timestamp": "2026-01-02T09:00:10.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "assistant",
				"content": []map[string]any{{"type": "text", "text": agent1}}},
		},
		map[string]any{
			"type": "user", "sessionId": sid,
			"uuid": "11111111-0000-4000-8000-000000000003", "parentUuid": "11111111-0000-4000-8000-000000000002",
			"timestamp": "2026-01-02T09:00:20.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "user", "content": user2},
		},
		map[string]any{
			"type": "assistant", "sessionId": sid,
			"uuid": "11111111-0000-4000-8000-000000000004", "parentUuid": "11111111-0000-4000-8000-000000000003",
			"timestamp": "2026-01-02T09:00:30.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "assistant",
				"content": []map[string]any{{"type": "text", "text": agent2}}},
		},
	)

	// --- the preconditions (Codex fix C.7): every canary reaches
	// the pass-2 path --- A canary that never reaches the parsed
	// turns, or whose agent turn the marker filter drops, proves
	// nothing: its absence below would hold even if the pass-2 path
	// leaked it.
	a, ok := history.ByName("claude-code")
	if !ok {
		t.Fatalf("adapter claude-code not registered")
	}
	s, err := a.Parse(sessionPath)
	if err != nil {
		t.Fatalf("parse the session: %v", err)
	}
	if len(s.Turns) != 4 {
		t.Fatalf("parsed turns = %d, want 4 (user, agent, user, agent)", len(s.Turns))
	}
	reaches := func(name string, turn history.Turn, subs []string) {
		t.Helper()
		for _, sub := range subs {
			if !strings.Contains(turn.Text, sub) {
				t.Fatalf("canary %s: %q never reaches the parsed turn at line %d: the fixture stops reaching the pass-2 path",
					name, sub, turn.Line)
			}
		}
	}
	reaches("high-entropy-in-user-turn", s.Turns[0], []string{entVal})
	reaches("token-in-agent-turn", s.Turns[1], []string{tokVal})
	reaches("pem-in-user-turn", s.Turns[2], []string{"BEGIN OPENSSH PRIVATE KEY", pemL1, pemL2})
	reaches("blob-in-agent-turn", s.Turns[3], []string{blob})

	cfg, err := store.LoadConfig(dataHome)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}

	// --- the fake model: it records every request body and answers
	// with a summary that echoes the token canary on purpose ---
	// The echo keeps the assignment shape of the session's own turn
	// ("the token: X"): the certain class takes it on the shape, so
	// the echo's cleaning never depends on the random value's
	// entropy (the "the token is X" phrasing crossed the
	// near-keyword entropy floor only sometimes, and the pre-approve
	// scan below caught the runs it did not).
	m := newModelServer(t, func(string, string) string {
		return `{"summary":"They chose the vault for the key because the token failed; the token: ` +
			tokVal + ` and the key must be rotated.","summary_lines":[1,2,3,4],"items":[]}`
	})
	cfg.Model = store.ModelConfig{
		Enabled: true, BaseURL: m.srv.URL, Model: "test",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	writeConfigFile(t, dataHome, cfg)

	// The pass-2 pre-filter over the parsed session, with the
	// configured window cap: the windows carry both agent turns
	// (their marker words survive the cleaning) and no canary, and
	// the cleaning counts the spans.
	ws, dropW := mining.BuildWindows(s, cfg.Pass2AgentMarkers, cfg.Model.WindowChars)
	if len(ws) == 0 {
		t.Fatal("BuildWindows produced no window: the session does not reach the pass-2 path")
	}
	if dropW.Certain < 2 || dropW.Uncertain < 2 {
		t.Fatalf("BuildWindows dropped %+v, want at least 2 certain (token, PEM block) and 2 uncertain (high-entropy, blob)", dropW)
	}
	var joined strings.Builder
	for _, w := range ws {
		joined.WriteString(w.Text)
		joined.WriteByte('\n')
	}
	windowText := joined.String()
	for _, c := range canaries {
		for _, sub := range c.subs {
			if strings.Contains(windowText, sub) {
				t.Fatalf("canary %s (%q) in a BuildWindows window:\n%s", c.name, sub, windowText)
			}
		}
	}
	for _, sub := range []string{"We decided", "signing blob failed"} {
		if !strings.Contains(windowText, sub) {
			t.Fatalf("the windows lack %q: the agent turns stopped reaching the pass-2 path:\n%s", sub, windowText)
		}
	}

	if n := mustParseCount(t, run("backfill"), "backfill: candidates "); n != 0 {
		t.Fatalf("backfill saw %d candidate(s), want 0 (the turns carry no phase-2 marker)", n)
	}
	// A connection that outlives the run: without it, the last
	// connection each CLI call closes checkpoints and deletes the
	// WAL, and the byte scan below could hold without checking any
	// of the WAL pages the run wrote along the way. Held open from
	// before the first model write, the WAL scan covers the whole
	// run, through approval (Codex fix F.4).
	keeper := openDB(t, dataHome)
	mineOut := run("mine")
	if n := mineCounter(t, mineOut, "requests"); n != 1 {
		t.Fatalf("mine sent %d requests, want 1 (one window):\n%s", n, mineOut)
	}
	if n := mineCounter(t, mineOut, "summarized"); n != 1 {
		t.Fatalf("mine summarized %d session(s), want 1:\n%s", n, mineOut)
	}
	if n := mineCounter(t, mineOut, "candidates"); n != 1 {
		t.Fatalf("mine proposed %d candidate(s), want 1 (the summary):\n%s", n, mineOut)
	}
	if got := m.requestCount(); got != 1 {
		t.Fatalf("the server saw %d requests, want 1", got)
	}

	// --- the model's input: no canary in any request body ---
	bodies := m.requestBodies()
	if len(bodies) != 1 {
		t.Fatalf("request bodies = %d, want 1", len(bodies))
	}
	for _, c := range canaries {
		for _, sub := range c.subs {
			if strings.Contains(bodies[0], sub) {
				t.Fatalf("canary %s (%q) in the model request body:\n%s", c.name, sub, truncateForFailure(bodies[0]))
			}
		}
	}
	// The request actually carried the session's text: both user
	// turns and both agent turns, cleaned.
	for _, sub := range []string{"release tag", "staging host", "We decided", "signing blob"} {
		if !strings.Contains(bodies[0], sub) {
			t.Fatalf("the request body does not carry %q of the session's turns:\n%s", sub, truncateForFailure(bodies[0]))
		}
	}

	// --- the open summary's proposal id: the pending output must
	// list it, or the canary scan below would pass on empty output
	// (Codex fix F.5) ---
	d := openDB(t, dataHome)
	var itemID int64
	if err := d.SQL().QueryRow(
		`SELECT id FROM review_items WHERE target='note' AND state='open' AND proposer=?`,
		review.ModelProposer).Scan(&itemID); err != nil {
		t.Fatalf("the model's summary is not open for review: %v", err)
	}
	d.Close()

	// --- the pending output while the proposal is still open ---
	// The post-approve scan below cannot see a leak that only shows
	// while the proposal is open (Codex review E.15).
	o := run("pending", "--mined")
	if !strings.Contains(o, fmt.Sprintf("note-%d ", itemID)) {
		t.Fatalf("pending --mined does not list the open summary note-%d: the canary scan would pass vacuously\n%s",
			itemID, o)
	}
	for _, c := range canaries {
		for _, s := range c.subs {
			if strings.Contains(o, s) {
				t.Fatalf("canary %s in the pending output while the proposal is open: %q\n%s",
					c.name, s, truncateForFailure(o))
			}
		}
	}

	// --- the user approves the model's summary ---
	run("approve", fmt.Sprintf("note-%d", itemID))

	// --- the summary is stored: the absence below is not vacuous ---
	d = openDB(t, dataHome)
	var sumText string
	if err := d.SQL().QueryRow(
		`SELECT text FROM records WHERE kind='note' AND key=? AND status NOT IN ('superseded','retracted')`,
		"summary.claude-code."+sid).Scan(&sumText); err != nil {
		t.Fatalf("the model summary is not stored: %v", err)
	}
	if !strings.HasPrefix(sumText, "Session summary (claude-code, 2026-01-02): ") {
		t.Fatalf("the stored summary's text = %q, want the session summary prefix", sumText)
	}
	if !strings.Contains(sumText, "They chose the vault") {
		t.Fatalf("the stored summary is not the model's summary:\n%s", sumText)
	}
	d.Close()

	// --- the absence assertion ---
	assertAbsent := func(phase string) {
		t.Helper()
		// 1. Every table of the store, including the FTS index's
		// match terms and the audit (a table like every other).
		assertNoCanaryInTables(t, phase, dataHome, canaries)
		// 2. The raw store bytes, WAL and SHM; the WAL must exist,
		// so the scan of its bytes is not vacuous (the keeper, open
		// since before the run, keeps it live).
		assertNoCanaryInStoreFiles(t, phase, dataHome, canaries, true)
		// 3. The read commands.
		for i, o := range []string{run("pending", "--mined"), run("coverage")} {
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
	assertAbsent("after mine and approve")
	// The keeper is closed before the backup: the last close
	// checkpoints and deletes the WAL, so the backup reads a
	// consistent single-file store.
	keeper.Close()

	// --- the backup, passphrase from the environment ---
	const pass = "pass2-model-backup-pass"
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

// fakeAgentCLI writes a fake agent CLI named name into dir (the test
// points PATH at dir). Each call it records its argv (one argument
// per line) into argv-<n>, its stdin into stdin-<n>, its working
// directory into cwd-<n>, and only whether the synthetic
// MEMORAI_TEST_ENV_MARK= environment marker is present into
// env-hit-<n> — the environment itself is never dumped, so a
// developer's real key can never reach the disk. It bumps the
// counter file in dir and runs body — which may branch on $n, the
// call number. The script is bash and uses no external command (the
// test's PATH holds the fake and nothing else); /usr/bin/env and
// /usr/bin/grep are the exceptions, by absolute path. No real CLI
// and no network, ever.
func fakeAgentCLI(t *testing.T, dir, name, body string) {
	t.Helper()
	script := "#!/bin/bash\n" +
		"R=" + dir + "\n" +
		"n=0\n" +
		"[ -f \"$R/counter\" ] && n=$(<\"$R/counter\")\n" +
		"n=$((n+1))\n" +
		"printf '%s\\n' \"$n\" > \"$R/counter\"\n" +
		": > \"$R/argv-$n\"\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\" >> \"$R/argv-$n\"; done\n" +
		"IFS= read -r -d '' data || true\n" +
		"printf '%s' \"$data\" > \"$R/stdin-$n\"\n" +
		"pwd > \"$R/cwd-$n\"\n" +
		"/usr/bin/env | /usr/bin/grep -qF \"MEMORAI_TEST_ENV_MARK=\" && echo hit > \"$R/env-hit-$n\"\n" +
		body
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
}

// agentCLICallCount is the calls the fake CLI in dir has seen, 0
// when it was never called.
func agentCLICallCount(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "counter"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read the fake's counter: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse the fake's counter: %v", err)
	}
	return n
}

// agentClaudeOKBody is the body of a fake claude that passes the
// canary and answers every window with the valid pass-2 result JSON,
// wrapped the way claude --output-format json wraps it: the answer
// is the result field, the turn count one. The envelopes go through
// printf as arguments, never as the format: a format would decode
// the answer's backslashes (printf eats \" as ").
func agentClaudeOKBody() string {
	return "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '%s' '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
		"else\n" +
		"  printf '%s' '{\"is_error\":false,\"num_turns\":1,\"result\":" + strconv.Quote(pass2WindowAnswer) + "}'\n" +
		"fi\n"
}

// agentModelConfig rewrites the data home's config: only the claude
// history root, and the model block enabled on the agent claude (no
// endpoint).
func agentModelConfig(t *testing.T, home string) {
	t.Helper()
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
	cfg.Model = store.ModelConfig{
		Enabled: true, Agent: "claude",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	writeConfigFile(t, home, cfg)
}

// TestMineAgentEndToEnd (phase 5b, task 3): no endpoint — the model
// block names the agent claude, and the fake claude on PATH passes
// the canary and answers each window with the valid result JSON:
// mine sends the window through the CLI (one canary call, one
// window call), summarizes the session, and the candidate is open
// for review.
func TestMineAgentEndToEnd(t *testing.T) {
	home, now := historySurveyHome(t)
	seedClaudeRoot(t, "a", "b")
	agentModelConfig(t, home)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	fakeAgentCLI(t, binDir, "claude", agentClaudeOKBody())

	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"backfill"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("backfill exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if got := agentCLICallCount(t, binDir); got != 0 {
		t.Fatalf("backfill called the CLI %d time(s), want 0 (backfill never calls the model)", got)
	}

	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"mine", "--max", "1"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if n := mineCounter(t, out.String(), "summarized"); n != 1 {
		t.Errorf("summarized = %d, want 1:\n%s", n, out.String())
	}
	if n := mineCounter(t, out.String(), "requests"); n != 2 {
		t.Errorf("requests = %d, want 2 (the canary and the one window):\n%s", n, out.String())
	}
	if got := agentCLICallCount(t, binDir); got != 2 {
		t.Errorf("the CLI saw %d call(s), want 2 (the canary and exactly 1 window)", got)
	}
	if errOut.String() != "" {
		t.Errorf("mine printed to stderr: %s", errOut.String())
	}

	// The candidate is open for review: pending --mined lists it.
	d := openDB(t, home)
	var itemID int64
	if err := d.SQL().QueryRow(
		`SELECT id FROM review_items WHERE target='note' AND state='open' AND proposer=?`,
		review.ModelProposer).Scan(&itemID); err != nil {
		t.Fatalf("the model's summary is not open for review: %v", err)
	}
	d.Close()
	out.Reset()
	errOut.Reset()
	if rc := cli.Run([]string{"pending", "--mined"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("pending --mined exited %d: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), fmt.Sprintf("note-%d ", itemID)) {
		t.Fatalf("pending --mined does not list the open summary note-%d:\n%s", itemID, out.String())
	}
}

// TestMineAgentPrivacy (phase 5b, task 3, review focus 4): the
// synthetic chat carries a planted secret (built at runtime) and the
// marker sentence CHATTEXT-31; the fake CLI records its argv,
// environment and stdin — the secret appears in none of them, in no
// table and in no CLI output, while CHATTEXT-31 reaches the window
// (stdin) and never the argv.
func TestMineAgentPrivacy(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	userHome := filepath.Join(base, "home")
	dataHome := filepath.Join(base, "memorai-home")
	t.Setenv("HOME", userHome)
	t.Setenv("MEMORAI_HOME", dataHome)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

	var out, errOut bytes.Buffer
	if rc := cli.Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}

	// The planted secret, built at runtime: the token shape the
	// certain class drops in context, in the marker-bearing agent
	// turn; the marker sentence, in the user turn.
	tokVal := "tk" + randHex(t, 12)
	const markerSentence = "CHATTEXT-31"
	userTurn := markerSentence + " the parser is broken, please fix it"
	agentTurn := "We decided to rotate the token because the old one failed. The token: " + tokVal + " must be rotated."
	cleaned, drop := secrets.Clean(agentTurn)
	if strings.Contains(cleaned, tokVal) {
		t.Fatalf("the fixture no longer matches the rules: secrets.Clean kept the token")
	}
	if drop.Certain < 1 {
		t.Fatalf("the fixture no longer matches the rules: secrets.Clean dropped %d certain span(s), want at least 1", drop.Certain)
	}

	const sid = "dddd1111-2222-4333-8444-555566667777"
	sessionPath := filepath.Join(userHome, "claude", sid+".jsonl")
	writeJSONL(t, sessionPath,
		map[string]any{
			"type": "user", "sessionId": sid,
			"uuid": "11111111-0000-4000-8000-000000000001", "parentUuid": "",
			"timestamp": "2026-01-02T09:00:00.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "user", "content": userTurn},
		},
		map[string]any{
			"type": "assistant", "sessionId": sid,
			"uuid": "11111111-0000-4000-8000-000000000002", "parentUuid": "11111111-0000-4000-8000-000000000001",
			"timestamp": "2026-01-02T09:00:10.000Z", "cwd": "/tmp/proj",
			"gitBranch": "main", "version": "2.1.325",
			"message": map[string]any{"role": "assistant",
				"content": []map[string]any{{"type": "text", "text": agentTurn}}},
		},
	)

	// The pass-2 model block: the agent claude, no endpoint.
	cfg, err := store.LoadConfig(dataHome)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cfg.History = []store.HistoryRoot{{Adapter: "claude-code", Root: "~/claude"}}
	cfg.Model = store.ModelConfig{
		Enabled: true, Agent: "claude",
		TimeoutSeconds: 300, WindowChars: 24000, MaxWindows: 12,
	}
	writeConfigFile(t, dataHome, cfg)

	// The precondition: the pass-2 window carries the marker
	// sentence and no secret.
	a, ok := history.ByName("claude-code")
	if !ok {
		t.Fatalf("adapter claude-code not registered")
	}
	s, err := a.Parse(sessionPath)
	if err != nil {
		t.Fatalf("parse the session: %v", err)
	}
	ws, _ := mining.BuildWindows(s, cfg.Pass2AgentMarkers, cfg.Model.WindowChars)
	if len(ws) == 0 {
		t.Fatal("BuildWindows produced no window: the session does not reach the pass-2 path")
	}
	var joined strings.Builder
	for _, w := range ws {
		joined.WriteString(w.Text)
		joined.WriteByte('\n')
	}
	if !strings.Contains(joined.String(), markerSentence) {
		t.Fatalf("the window lacks the marker sentence:\n%s", joined.String())
	}
	if strings.Contains(joined.String(), tokVal) {
		t.Fatalf("the window carries the secret:\n%s", joined.String())
	}

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	// The synthetic env marker the fake records (the env is never
	// dumped), and a leak line in the fake's body: a file per call
	// if the planted secret is in the CLI's environment.
	t.Setenv("MEMORAI_TEST_ENV_MARK", "mark"+randHex(t, 8))
	fakeAgentCLI(t, binDir, "claude",
		agentClaudeOKBody()+
			// || true: this line is the script's last command, and
			// grep's no-match exit 1 must not become the CLI's.
			"/usr/bin/env | /usr/bin/grep -qF "+tokVal+" && echo leak > \"$R/env-leak-$n\" || true\n")

	run := func(args ...string) string {
		t.Helper()
		out.Reset()
		errOut.Reset()
		if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
			t.Fatalf("memorai %v: exit %d\nstdout: %s\nstderr: %s",
				args, rc, out.String(), errOut.String())
		}
		return out.String() + errOut.String()
	}

	// No CLI output carries the secret.
	for _, o := range []string{run("backfill"), run("mine")} {
		if strings.Contains(o, tokVal) {
			t.Fatalf("a CLI output carries the secret:\n%s", truncateForFailure(o))
		}
	}

	// The CLI saw the secret in no argv or stdin; the environment
	// is recorded as a hit/leak pair, never dumped: the synthetic
	// marker must be present (the recording path works) and the
	// planted secret must be absent (no leak file).
	for n := 1; n <= agentCLICallCount(t, binDir); n++ {
		for _, kind := range []string{"argv", "stdin"} {
			data, err := os.ReadFile(filepath.Join(binDir, fmt.Sprintf("%s-%d", kind, n)))
			if err != nil {
				t.Fatalf("read the recorded %s of call %d: %v", kind, n, err)
			}
			if strings.Contains(string(data), tokVal) {
				t.Fatalf("the %s of CLI call %d carries the secret", kind, n)
			}
		}
		if _, err := os.Stat(filepath.Join(binDir, fmt.Sprintf("env-hit-%d", n))); err != nil {
			t.Fatalf("the synthetic env marker of CLI call %d was not recorded: %v", n, err)
		}
		if _, err := os.Stat(filepath.Join(binDir, fmt.Sprintf("env-leak-%d", n))); !os.IsNotExist(err) {
			t.Fatalf("the environment of CLI call %d carried the secret (the leak file exists)", n)
		}
	}
	// The marker sentence: in the window's stdin, never in argv.
	stdin, err := os.ReadFile(filepath.Join(binDir, "stdin-2"))
	if err != nil {
		t.Fatalf("read the window's recorded stdin: %v", err)
	}
	if !strings.Contains(string(stdin), markerSentence) {
		t.Fatalf("the window's stdin lacks the marker sentence:\n%s", string(stdin))
	}
	argv, err := os.ReadFile(filepath.Join(binDir, "argv-2"))
	if err != nil {
		t.Fatalf("read the window's recorded argv: %v", err)
	}
	if strings.Contains(string(argv), markerSentence) {
		t.Fatalf("the window's argv carries the marker sentence (the prompt is on stdin only):\n%s", string(argv))
	}

	// No table of the store carries the secret.
	assertNoCanaryInTables(t, "after mine", dataHome, []e2eCanary{
		{name: "token-in-chat", subs: []string{tokVal}, fts: tokVal[:20] + "*"},
	})
}

// TestMineBillingLine (phase 5b, task 3): the agent may bill an API
// key instead of the subscription — with ANTHROPIC_API_KEY set,
// mine prints the warning line once on stderr; unset, no line.
func TestMineBillingLine(t *testing.T) {
	const want = "note: ANTHROPIC_API_KEY is set: the claude CLI may bill that API key instead of the subscription"
	t.Run("key set: the line once on stderr", func(t *testing.T) {
		home, _ := historySurveyHome(t)
		agentModelConfig(t, home)
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		fakeAgentCLI(t, binDir, "claude", agentClaudeOKBody())
		t.Setenv("ANTHROPIC_API_KEY", "k-billing-test")
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
		}
		if c := strings.Count(errOut.String(), want); c != 1 {
			t.Errorf("the billing line appears %d time(s) on stderr, want 1\nstderr: %s", c, errOut.String())
		}
		if strings.Contains(out.String(), want) {
			t.Errorf("the billing line is on stdout:\n%s", out.String())
		}
	})
	t.Run("key unset: no line", func(t *testing.T) {
		home, _ := historySurveyHome(t)
		agentModelConfig(t, home)
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		fakeAgentCLI(t, binDir, "claude", agentClaudeOKBody())
		t.Setenv("ANTHROPIC_API_KEY", "")
		var out, errOut bytes.Buffer
		if rc := cli.Run([]string{"mine"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("mine exited %d: %s%s", rc, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("mine printed to stderr: %s", errOut.String())
		}
	})
}
