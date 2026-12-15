// Package recall tests: query, render, brief and instructions on
// the SQLite store (phase 1, task 3). Query answers in three
// passes — exact keys, scoped full-text search over records, fact
// keys and values — and every path filters by scope before
// limiting (design §4). A decision or lesson answer carries its
// chain of earlier versions and why each changed; a decision
// without a reason renders as "reason: not recorded", never
// invented (Review Focus 1); the instructions carry only the
// current in-scope rules with their citation, capped at 4096
// bytes (Review Focus 4). Every printed line goes through
// secrets.Redact.
package recall

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// newDB opens a fresh database for the test and closes it on
// cleanup.
func newDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "memorai.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// evidence builds one statement evidence with the given summary.
func evidence(summary string) []facts.Evidence {
	return []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: summary}}
}

// mustAdd stores r through the real write path (supersede, never
// delete) and fails the test on error.
func mustAdd(t *testing.T, d *db.DB, r records.Record, now time.Time) {
	t.Helper()
	if _, _, err := records.Add(d, "cli", r, now); err != nil {
		t.Fatalf("records.Add %s %s: %v", r.Kind, r.Key, err)
	}
}

// repoA and repoB are synthetic repo scopes (the repo's root
// commit id).
var (
	repoA = "repo:" + strings.Repeat("a", 40)
	repoB = "repo:" + strings.Repeat("b", 40)
)

// now0 is the tests' fixed clock, in UTC.
var now0 = time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)

// TestQueryScopeIsolation: a record in repo A never appears in a
// query scoped to global + repo B — every path of Query filters by
// scope before limiting, so an out-of-scope row cannot leak
// through or displace an in-scope hit (design §4).
func TestQueryScopeIsolation(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "note", Key: "secret-note", Scope: repoA,
		Text: "the launch password list", SourceClass: "S1",
		Evidence: evidence("stated in A")}, now0)
	mustAdd(t, d, records.Record{Kind: "note", Key: "shared-note", Scope: "global",
		Text: "the shared handbook", SourceClass: "S1",
		Evidence: evidence("stated globally")}, now0)

	answers, err := Query(d, "password", []string{"global", repoB}, 10, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	for _, a := range answers {
		if a.Key == "secret-note" {
			t.Fatalf("query scoped to global + %s returned the %s record:\n%s", repoB, repoA, Render(a))
		}
	}
	// An in-scope hit still comes back through the same query.
	answers, err = Query(d, "handbook", []string{"global", repoB}, 10, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	found := false
	for _, a := range answers {
		if a.Key == "shared-note" {
			found = true
		}
	}
	if !found {
		t.Fatalf("query did not return the in-scope global note (got %d answers)", len(answers))
	}
}

// TestQueryFindsDecisionByReasonWithChain (Review Focus 3): recall
// finds a decision by a word that appears only in its reason, and
// the answer carries both earlier choices, each with the reason the
// row that replaced it recorded.
func TestQueryFindsDecisionByReasonWithChain(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "decision", Key: "db.driver", Scope: "global",
		Text: "modernc", Question: "which sqlite driver?", SourceClass: "S1",
		Evidence: evidence("first choice")}, now0)
	mustAdd(t, d, records.Record{Kind: "decision", Key: "db.driver", Scope: "global",
		Text: "mattn", Question: "which sqlite driver?", Reason: "sqlx support",
		WhyChanged: "cgo was not allowed", SourceClass: "S1",
		Evidence: evidence("second choice")}, now0.Add(24*time.Hour))
	mustAdd(t, d, records.Record{Kind: "decision", Key: "db.driver", Scope: "global",
		Text: "modernc", Question: "which sqlite driver?", Reason: "pure Go and faster",
		WhyChanged: "the team standard moved back", SourceClass: "S1",
		Evidence: evidence("third choice")}, now0.Add(48*time.Hour))

	// "faster" appears only in the current row's reason — not in
	// the key, choice, question or earlier rows.
	answers, err := Query(d, "faster", []string{"global"}, 10, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(answers) != 1 || answers[0].Key != "db.driver" || answers[0].Record == nil {
		t.Fatalf("Query returned %d answers, want exactly the db.driver decision", len(answers))
	}
	a := answers[0]
	s := Render(a)
	// The chain: full history, oldest last, the current row last.
	if len(a.Chain) != 3 {
		t.Fatalf("Chain has %d rows, want 3 (the full history)", len(a.Chain))
	}
	if a.Chain[0].Text != "modernc" || a.Chain[2].Text != "modernc" {
		t.Fatalf("Chain order = %q … %q, want oldest (modernc) first and current last",
			a.Chain[0].Text, a.Chain[2].Text)
	}
	// Both earlier choices, each with why the row that replaced it
	// changed.
	for _, want := range []string{
		"reason: pure Go and faster",
		"before " + now0.Add(24*time.Hour).UTC().Format(time.RFC3339) + ": modernc — changed because: cgo was not allowed",
		"before " + now0.Add(48*time.Hour).UTC().Format(time.RFC3339) + ": mattn — changed because: the team standard moved back",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("render lacks %q:\n%s", want, s)
		}
	}
}

// TestQueryFindsDecisionByQuestion: a word that appears only in a
// decision's question — not in its key, choice or reason — still
// finds it (the FTS index covers the question column).
func TestQueryFindsDecisionByQuestion(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "decision", Key: "cache.ttl", Scope: "global",
		Text: "5m", Question: "how long should entries live?",
		Reason: "latency budget", SourceClass: "S1",
		Evidence: evidence("stated")}, now0)

	answers, err := Query(d, "should", []string{"global"}, 10, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(answers) != 1 || answers[0].Key != "cache.ttl" {
		t.Fatalf("Query returned %d answers, want the cache.ttl decision", len(answers))
	}
	if !strings.Contains(Render(answers[0]), "question: how long should entries live?") {
		t.Fatalf("render lacks the question line:\n%s", Render(answers[0]))
	}
}

// TestRenderReasonNotRecorded (Review Focus 1): a decision without
// a reason is stored as-is and shown as "reason: not recorded" —
// the reason is never invented.
func TestRenderReasonNotRecorded(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "decision", Key: "cache.ttl", Scope: "global",
		Text: "5m", Question: "how long do we cache?", Reason: "",
		SourceClass: "S1", Evidence: evidence("user config")}, now0)

	answers, err := Query(d, "cache.ttl", []string{"global"}, 10, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(answers) != 1 {
		t.Fatalf("Query returned %d answers, want 1", len(answers))
	}
	s := Render(answers[0])
	if !strings.Contains(s, "reason: not recorded") {
		t.Fatalf("render lacks \"reason: not recorded\":\n%s", s)
	}
	// The evidence summary is there; a renderer that copies it into
	// the reason line would print "reason: user config".
	if strings.Contains(s, "reason: user config") {
		t.Fatalf("render invented the reason from the evidence:\n%s", s)
	}
}

// TestBriefScopesAndCap: the brief carries a repo rule only when
// that repo's scope is in the query, and the output — headers,
// lines and the "… more" line — never passes maxBytes; the more
// line appears when the cap cuts anything.
func TestBriefScopesAndCap(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "rule", Key: "style", Scope: repoA,
		Text: "kebab-case names", SourceClass: "S1",
		Evidence: evidence("stated in A")}, now0)
	mustAdd(t, d, records.Record{Kind: "rule", Key: "tone", Scope: "global",
		Text: "keep replies short", SourceClass: "S1",
		Evidence: evidence("stated globally")}, now0)

	// Without repo A's scope the repo rule is absent.
	b, err := Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	if strings.Contains(b, "kebab-case names") {
		t.Fatalf("brief without %s carries its rule:\n%s", repoA, b)
	}
	if !strings.Contains(b, "keep replies short") {
		t.Fatalf("brief lacks the global rule:\n%s", b)
	}
	// With it, present, with its citation.
	b, err = Brief(d, []string{"global", repoA}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	if !strings.Contains(b, "style: kebab-case names [stated in A]") {
		t.Fatalf("brief with %s lacks the cited repo rule:\n%s", repoA, b)
	}

	// Cap: enough rules that a 300-byte budget must cut.
	for i := 0; i < 30; i++ {
		mustAdd(t, d, records.Record{Kind: "rule", Key: fmt.Sprintf("r%02d", i),
			Scope:       "global",
			Text:        "rule number " + strconv.Itoa(i) + " with a little more text to fill the budget",
			SourceClass: "S1", Evidence: evidence("stated")}, now0)
	}
	small, err := Brief(d, []string{"global", repoA}, 300, now0)
	if err != nil {
		t.Fatalf("Brief (capped): %v", err)
	}
	if len(small) > 300 {
		t.Fatalf("capped brief is %d bytes, want at most 300:\n%s", len(small), small)
	}
	if !strings.Contains(small, "… more: run memorai query") {
		t.Fatalf("capped brief lacks the more line:\n%s", small)
	}
	// An uncapped output has no more line.
	if strings.Contains(b, "… more: run memorai query") {
		t.Fatalf("uncapped brief carries the more line:\n%s", b)
	}
}

// TestBriefLessonLineKeepsOutcome: the brief's line for a lesson
// keeps both what was tried and what happened — "- <key>: <tried> →
// <outcome>" plus the evidence citation — so the outcome is never
// lost from the session-start report.
func TestBriefLessonLineKeepsOutcome(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "lesson", Key: "zstd", Scope: "global",
		Text: "shell out to zstd", Outcome: "the binary is not installed",
		SourceClass: "S1", Evidence: evidence("stated")}, now0)

	b, err := Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	want := "- zstd: shell out to zstd → the binary is not installed [stated]"
	if !strings.Contains(b, want) {
		t.Fatalf("brief lesson line lacks the outcome:\n%s", b)
	}
}

// TestBriefDecidedForYouSection: the session-start brief carries the
// same "Decided for you by the reviewer agent:" section as the
// summary — the in-window items approved or rejected by someone
// other than the user, one line each — inside the byte cap: the
// section's lines are part of the capped stream, so a small budget
// cuts them like any other line. Items the user decided are absent,
// and a decision outside the window (7 days) is reported to no one.
func TestBriefDecidedForYouSection(t *testing.T) {
	d := newDB(t)
	codex, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "cache.ttl", Kind: "service", Value: "5m", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now0.Add(-time.Hour))
	if err != nil {
		t.Fatalf("review.Propose: %v", err)
	}
	user, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "db.host", Kind: "service", Value: "db1", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, now0.Add(-time.Hour))
	if err != nil {
		t.Fatalf("review.Propose (user): %v", err)
	}
	if err := review.Approve(d, "codex", "checked the notes", codex.ID, now0); err != nil {
		t.Fatalf("review.Approve (codex): %v", err)
	}
	if err := review.Approve(d, "user", "verified at the terminal", user.ID, now0); err != nil {
		t.Fatalf("review.Approve (user): %v", err)
	}
	// A decision 10 days old is outside the 7-day window.
	old, err := review.Propose(d, store.Config{}, "mcp", facts.Fact{
		Key: "old.key", Kind: "service", Value: "1", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed long ago"}},
	}, now0.Add(-12*24*time.Hour))
	if err != nil {
		t.Fatalf("review.Propose (old): %v", err)
	}
	if err := review.Approve(d, "codex", "checked long ago", old.ID, now0.Add(-10*24*time.Hour)); err != nil {
		t.Fatalf("review.Approve (old): %v", err)
	}

	b, err := Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	header := "Decided for you by the reviewer agent:"
	if !strings.Contains(b, header) {
		t.Fatalf("brief lacks the decided section:\n%s", b)
	}
	if !strings.Contains(b, "fact-"+strconv.FormatInt(codex.ID, 10)+" approved by codex") {
		t.Fatalf("brief lacks the decided line:\n%s", b)
	}
	if !strings.Contains(b, "— checked: checked the notes") {
		t.Fatalf("brief lacks the checked note:\n%s", b)
	}
	if strings.Contains(b, "db.host") {
		t.Fatalf("the user-decided item is listed in the brief:\n%s", b)
	}
	if strings.Contains(b, "old.key") {
		t.Fatalf("the out-of-window decision is listed in the brief:\n%s", b)
	}

	// The section counts against the cap: a budget that fits the
	// rules but not the section's lines cuts, with the more line.
	small, err := Brief(d, []string{"global"}, 160, now0)
	if err != nil {
		t.Fatalf("Brief (capped): %v", err)
	}
	if len(small) > 160 {
		t.Fatalf("capped brief is %d bytes, want at most 160:\n%s", len(small), small)
	}
	if !strings.Contains(small, "… more: run memorai query") {
		t.Fatalf("capped brief lacks the more line:\n%s", small)
	}
}

// TestPreambleNamesImpact: the preamble names the impact call — the
// instructions every MCP session gets — and keeps the old preamble
// (PreambleV1) as its beginning, so an instruction file that still
// holds the old startup snippet is skipped by mining, not mined as a
// statement.
func TestPreambleNamesImpact(t *testing.T) {
	if !strings.Contains(Preamble, "Call memorai_impact before planning a change.") {
		t.Errorf("Preamble %q does not name memorai_impact", Preamble)
	}
	if !strings.HasPrefix(Preamble, PreambleV1+" ") {
		t.Errorf("Preamble %q does not keep the old preamble %q as its beginning", Preamble, PreambleV1)
	}
}

// TestInstructionsOnlyCurrentScopedRules (Review Focus 4): the
// instructions carry only the current rules in scope — a
// superseded rule's text and a rule from another repo are absent —
// each with its citation, and the whole text stays under 4096
// bytes.
func TestInstructionsOnlyCurrentScopedRules(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "rule", Key: "tone", Scope: "global",
		Text: "keep replies short", SourceClass: "S1",
		Evidence: evidence("the user's tone rule")}, now0)
	// A superseded rule: its old text must not reach the
	// instructions.
	mustAdd(t, d, records.Record{Kind: "rule", Key: "deploy", Scope: "global",
		Text: "old deploy rule text", SourceClass: "S1",
		Evidence: evidence("first deploy rule")}, now0)
	mustAdd(t, d, records.Record{Kind: "rule", Key: "deploy", Scope: "global",
		Text: "new deploy rule text", SourceClass: "S1",
		Evidence: evidence("the deploy rule as stated")}, now0.Add(time.Hour))
	// A rule for another repo: out of scope.
	mustAdd(t, d, records.Record{Kind: "rule", Key: "other", Scope: repoB,
		Text: "a rule for another repo", SourceClass: "S1",
		Evidence: evidence("elsewhere")}, now0)

	s, err := Instructions(d, []string{"global", repoA})
	if err != nil {
		t.Fatalf("Instructions: %v", err)
	}
	if len(s) > 4096 {
		t.Fatalf("instructions are %d bytes, want at most 4096", len(s))
	}
	for _, want := range []string{
		"keep replies short",
		"[the user's tone rule]",
		"new deploy rule text",
		"[the deploy rule as stated]",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("instructions lack %q:\n%s", want, s)
		}
	}
	for _, gone := range []string{"old deploy rule text", "a rule for another repo"} {
		if strings.Contains(s, gone) {
			t.Errorf("instructions carry %q, want it absent:\n%s", gone, s)
		}
	}
}

// TestQueryRedactsSecrets: the store can be edited by hand; a
// secret planted in a record's text comes out of a query as
// [hidden], never raw (design §8).
func TestQueryRedactsSecrets(t *testing.T) {
	d := newDB(t)
	mustAdd(t, d, records.Record{Kind: "note", Key: "launch", Scope: "global",
		Text: "launch checklist", SourceClass: "S1",
		Evidence: evidence("stated")}, now0)
	secret := "-----BEGIN " + "RSA PRIVATE KEY-----"
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		res, err := tx.Exec(
			`UPDATE records SET text=? WHERE key=? AND status NOT IN ('superseded','retracted')`,
			secret, "launch")
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fmt.Errorf("no current row for launch")
		}
		return []db.Event{{
			Actor: "test", Op: "hand-edit", Table: "records", RecordID: "launch",
			After: `{"text":[REDACTED]}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("hand edit: %v", err)
	}

	answers, err := Query(d, "launch", []string{"global"}, 10, nil)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(answers) != 1 || answers[0].Key != "launch" {
		t.Fatalf("Query returned %d answers, want the launch note", len(answers))
	}
	s := Render(answers[0])
	if strings.Contains(s, "RSA PRIVATE KEY") {
		t.Fatalf("render carries the secret:\n%s", s)
	}
	if !strings.Contains(s, "[hidden]") {
		t.Fatalf("render does not redact the secret:\n%s", s)
	}
}

// sha256Hex is data's fingerprint in the format the store records.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestQueryEvidenceStatus (phase 1, task 5): a query given a
// resolver fills Answer.EvidenceStatus in the evidence's own order,
// and Render appends " [<status>]" to each evidence line whose
// status is not ok. A query without a resolver — the tests and the
// brief — resolves nothing: no statuses, no brackets.
func TestQueryEvidenceStatus(t *testing.T) {
	d := newDB(t)
	var repoC = "repo:" + strings.Repeat("c", 40)
	repoDir := t.TempDir()
	content := []byte("use the main branch\n")
	if err := os.WriteFile(filepath.Join(repoDir, "rule.md"), content, 0o644); err != nil {
		t.Fatalf("write rule.md: %v", err)
	}
	res := &resolve.Resolver{
		Repos:    map[string]repos.Repo{repoC: {ID: repoC, Path: repoDir}},
		Sessions: resolve.SessionIndex{},
		Home:     t.TempDir(),
	}
	mustAdd(t, d, records.Record{Kind: "note", Key: "evid.status", Scope: "global",
		Text: "check the statuses", SourceClass: "S2",
		Evidence: []facts.Evidence{
			{Kind: "statement", Summary: "stated part"},
			{Kind: "repo_file", RepoID: repoC, RelPath: "rule.md",
				Fingerprint: sha256Hex(content), Summary: "in rule.md"},
			{Kind: "repo_file", RepoID: repoC, RelPath: "rule.md",
				Fingerprint: sha256Hex([]byte("changed text\n")), Summary: "changed rule.md"},
			{Kind: "session", Adapter: "codex",
				SessionFP: "codex:99999999-8888-4777-8666-555544443333", Summary: "from a session"},
			{Kind: "repo_file", RepoID: "repo:" + strings.Repeat("d", 40), RelPath: "doc.md",
				Summary: "in a lost repo"},
		}}, now0)

	answers, err := Query(d, "evid.status", []string{"global"}, 10, res)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(answers) != 1 || answers[0].Record == nil {
		t.Fatalf("Query returned %d answers, want the evid.status note", len(answers))
	}
	a := answers[0]
	want := []resolve.Status{
		resolve.OK, resolve.OK, resolve.Stale, resolve.SourceGone, resolve.Unresolved,
	}
	if len(a.EvidenceStatus) != len(want) {
		t.Fatalf("EvidenceStatus has %d entries, want %d", len(a.EvidenceStatus), len(want))
	}
	for i := range want {
		if a.EvidenceStatus[i] != want[i] {
			t.Errorf("EvidenceStatus[%d] = %q, want %q", i, a.EvidenceStatus[i], want[i])
		}
	}
	s := Render(a)
	for _, line := range []string{
		"evidence: stated part",
		"evidence: in rule.md",
		"evidence: changed rule.md [stale]",
		"evidence: from a session [source-gone]",
		"evidence: in a lost repo [unresolved]",
	} {
		if !strings.Contains(s, line) {
			t.Errorf("render lacks %q:\n%s", line, s)
		}
	}

	// Without a resolver nothing is resolved and no status bracket
	// appears (the tests and the brief run the query this way).
	plain, err := Query(d, "evid.status", []string{"global"}, 10, nil)
	if err != nil {
		t.Fatalf("Query (no resolver): %v", err)
	}
	if len(plain) != 1 {
		t.Fatalf("Query (no resolver) returned %d answers, want 1", len(plain))
	}
	if plain[0].EvidenceStatus != nil {
		t.Errorf("EvidenceStatus = %v, want nil without a resolver", plain[0].EvidenceStatus)
	}
	ps := Render(plain[0])
	for _, tok := range []string{"[stale]", "[source-gone]", "[unresolved]"} {
		if strings.Contains(ps, tok) {
			t.Errorf("render without a resolver carries %q:\n%s", tok, ps)
		}
	}
}

// briefGit runs git in dir with the system config disabled.
func briefGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=commit.gpgsign", "GIT_CONFIG_VALUE_0=false")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
}

// briefFixtureRepo creates a git repo at root/dirName holding files
// with a single initial commit, tracks it in d under the name with
// the role the bucket's repo_class reads, and returns its full
// identity.
func briefFixtureRepo(t *testing.T, d *db.DB, root, dirName, name, role string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dirName, err)
	}
	briefGit(t, dir, "init", "-b", "main")
	for n, content := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", n, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	briefGit(t, dir, "add", "-A")
	briefGit(t, dir, "commit", "-m", "initial")
	id, err := repos.Identity(dir, nil)
	if err != nil {
		t.Fatalf("repos.Identity(%s): %v", dirName, err)
	}
	if err := repos.Save(d, "test", []repos.Repo{{ID: id, Name: name, Path: dir, Role: role}}); err != nil {
		t.Fatalf("repos.Save(%s): %v", name, err)
	}
	return id
}

// TestBriefDoneAlone (phase 4, task 5): the brief carries the
// changes the ledger applied alone in its own scopes, in its own
// window — a policy note of repo A shows in A's brief, not B's; a
// policy global note shows in both; a policy edge A -> C shows in A's
// brief, not B's and not a global-only brief (an edge belongs to the
// repos its ends name); a policy approval that changed nothing
// (result none) shows nowhere; the section is capped at 20 lines
// with a pointer to memorai summary, and is quiet when there are
// none.
func TestBriefDoneAlone(t *testing.T) {
	d := newDB(t)
	cfg := store.Config{GraduationThreshold: 2, CleanWindowDays: 0, ReviewerAgent: "codex"}
	// The ledger counts from ledger_since (spec Q2): a fresh
	// database stamps the setting with the migration time, not the
	// test's clock, so the test moves it before its own approvals.
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE settings SET value='2026-01-01T00:00:00Z' WHERE key='ledger_since'`); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "set", Table: "settings", RecordID: "ledger_since",
			After: `{"value":"2026-01-01T00:00:00Z"}`,
		}}, nil
	})
	if err != nil {
		t.Fatalf("move ledger_since: %v", err)
	}

	root := t.TempDir()
	// A real repo A (role docs): the notes' scope and the edges' up
	// end; a real repo C (role service): the edges' down end.
	aID := briefFixtureRepo(t, d, root, "a", "a", "docs", map[string]string{
		"Dockerfile": "# base\n# of the image\nARG BASE=1.2\nFROM $BASE\nRUN echo done\n",
		"Makefile":   "all:\n\techo a\n",
		"build/a.sh": "#!/bin/sh\nexec a\n",
		"build/b.sh": "#!/bin/sh\nexec b\n",
		"build/c.sh": "#!/bin/sh\nexec c\n",
	})
	briefFixtureRepo(t, d, root, "c", "c", "service", map[string]string{
		"Dockerfile": "FROM reg.example/base:1.2\nRUN echo hi\n",
		"Makefile":   "all:\n\techo c\n",
		"build/b.sh": "#!/bin/sh\nuse a\n",
		"build/d.sh": "#!/bin/sh\nuse b\n",
		"build/f.sh": "#!/bin/sh\nuse c\n",
	})
	rs, err := repos.Load(d)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	scopeA := "repo:" + aID
	// The clean approvals are seeded older than the 7-day clean
	// window, so they count as clean at now0; the alone-applied
	// items go at now0.
	seedNow := now0.AddDate(0, 0, -8)
	note := func(key, scope, text string) records.Record {
		return records.Record{
			Kind: "note", Key: key, Scope: scope, Text: text, SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}
	}
	clean := func(key, scope, text string) {
		t.Helper()
		it, err := review.ProposeRecord(d, cfg, "mcp", note(key, scope, text), seedNow)
		if err != nil {
			t.Fatalf("ProposeRecord (%s): %v", key, err)
		}
		if err := review.Approve(d, "user", "checked", it.ID, seedNow); err != nil {
			t.Fatalf("Approve (%s): %v", key, err)
		}
	}
	edge := func(up, down, noteText string) edges.Edge {
		t.Helper()
		u, err := edges.ParseEnd(up, rs)
		if err != nil {
			t.Fatalf("ParseEnd %s: %v", up, err)
		}
		w, err := edges.ParseEnd(down, rs)
		if err != nil {
			t.Fatalf("ParseEnd %s: %v", down, err)
		}
		return edges.Edge{Up: u, Down: w, Relation: "image", Note: noteText}
	}
	cleanEdge := func(up, down, noteText string) {
		t.Helper()
		it, err := review.ProposeEdge(d, rs, cfg, "mcp", edge(up, down, noteText), seedNow)
		if err != nil {
			t.Fatalf("ProposeEdge (%s -> %s): %v", up, down, err)
		}
		if err := review.Approve(d, "user", "checked", it.ID, seedNow); err != nil {
			t.Fatalf("Approve (edge %s): %v", up, err)
		}
	}

	// Repo A's add bucket: four clean user approvals, then 21
	// alone-applied A notes — the cap's more line.
	for i := 1; i <= 4; i++ {
		clean("done.a.seed."+strconv.Itoa(i), scopeA, "a seed note for repo A")
	}
	aAlone := 0
	for i := 1; i <= 21; i++ {
		it, err := review.ProposeRecord(d, cfg, "mcp", note("done.a."+strconv.Itoa(i), scopeA, "an alone note for repo A "+strconv.Itoa(i)), now0)
		if err != nil {
			t.Fatalf("ProposeRecord (A alone %d): %v", i, err)
		}
		if it.State != "approved" || it.DecidedBy != "policy" {
			t.Fatalf("A alone note %d = %s/%s, want approved by policy", i, it.State, it.DecidedBy)
		}
		aAlone++
	}
	// The global add bucket: four clean user approvals, then one
	// alone-applied global note — visible in every brief.
	for i := 1; i <= 4; i++ {
		clean("done.g.seed."+strconv.Itoa(i), "global", "a seed global note")
	}
	gIt, err := review.ProposeRecord(d, cfg, "mcp", note("done.g.alone", "global", "an alone global note"), now0)
	if err != nil {
		t.Fatalf("ProposeRecord (global alone): %v", err)
	}
	if gIt.State != "approved" || gIt.DecidedBy != "policy" {
		t.Fatalf("global alone note = %s/%s, want approved by policy", gIt.State, gIt.DecidedBy)
	}
	// The global change bucket: four clean user approvals of
	// changes (seeded older than the window), then a fifth proposal
	// identical to the current row: the policy approval is a no-op,
	// stored as none, listed nowhere.
	for i := 1; i <= 5; i++ {
		key := "done.n." + strconv.Itoa(i)
		at := seedNow
		text := "the changed text"
		if i == 5 {
			at = now0
			text = "the current text"
		}
		if _, _, err := records.Add(d, "cli", records.Record{
			Kind: "note", Key: key, Scope: "global", Text: "the current text", SourceClass: "S1",
			Evidence: evidence("stated"),
		}, at); err != nil {
			t.Fatalf("records.Add (%s): %v", key, err)
		}
		it, err := review.ProposeRecord(d, cfg, "mcp", note(key, "global", text), at)
		if err != nil {
			t.Fatalf("ProposeRecord (no-op %d): %v", i, err)
		}
		if i < 5 {
			if err := review.Approve(d, "user", "checked", it.ID, at); err != nil {
				t.Fatalf("Approve (no-op %d): %v", i, err)
			}
		}
	}
	var noOpID int64
	if err := d.SQL().QueryRow(`SELECT id FROM review_items WHERE kind='note' AND fact_key='done.n.5'`).Scan(&noOpID); err != nil {
		t.Fatalf("read the no-op item: %v", err)
	}
	var noOpResult string
	if err := d.SQL().QueryRow(`SELECT COALESCE(result_tbl,'') FROM review_items WHERE id=?`, noOpID).Scan(&noOpResult); err != nil {
		t.Fatalf("read the no-op result: %v", err)
	}
	if noOpResult != "none" {
		t.Fatalf("no-op result = %q, want none", noOpResult)
	}
	// The edge bucket: four clean user approvals of A -> C image
	// edges (distinct file/setting combos), then one more, alone.
	cleanEdge("a:Dockerfile:3", "c:Dockerfile:1", "c runs a's base image 1")
	cleanEdge("a:Makefile:2", "c:Makefile:2", "c builds a 2")
	cleanEdge("a:build/a.sh:2", "c:build/b.sh:2", "c uses a 3")
	cleanEdge("a:build/b.sh:2", "c:build/d.sh:2", "c uses b 4")
	eIt, err := review.ProposeEdge(d, rs, cfg, "mcp", edge("a:build/c.sh:2", "c:build/f.sh:2", "c uses a's third image"), now0)
	if err != nil {
		t.Fatalf("ProposeEdge (alone): %v", err)
	}
	if eIt.State != "approved" || eIt.DecidedBy != "policy" {
		t.Fatalf("alone edge = %s/%s, want approved by policy", eIt.State, eIt.DecidedBy)
	}
	// The edge form the lines render: the ends' logical names with
	// path and line, the relation.
	const edgeForm = "a:build/c.sh:2 -> c:build/f.sh:2 (image)"

	// A's brief: every alone change in A or global — capped at 20
	// lines with the pointer to memorai summary.
	b, err := Brief(d, []string{"global", scopeA}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief (A): %v", err)
	}
	idx := strings.Index(b, "Done alone (memorai summary):")
	if idx < 0 {
		t.Fatalf("A brief lacks the Done alone section:\n%s", b)
	}
	sec := strings.Split(strings.TrimSuffix(b[idx:], "\n"), "\n")
	// 21 A notes + 1 global note + 1 A->C edge are visible; the
	// no-op is not: 23, capped at 20.
	if len(sec) != 22 {
		t.Fatalf("A brief Done alone section has %d lines, want the header, 20 lines and the more line:\n%s", len(sec), b)
	}
	// The cap drops Done-alone entries: the pointer names
	// memorai summary --all, which lifts summary's own 20-line cap
	// (plain memorai summary could not reach the dropped ones;
	// review round 2, D3).
	if want := "… " + strconv.Itoa(23-20) + " more (memorai summary --all)"; sec[21] != want {
		t.Fatalf("A brief more line = %q, want %q", sec[21], want)
	}
	if !strings.Contains(b[idx:], "an alone global note") {
		t.Fatalf("A brief lacks the alone global note:\n%s", b)
	}
	if want := "edge-" + strconv.FormatInt(eIt.ID, 10) + " (new) -> " + edgeForm; !strings.Contains(b[idx:], want) {
		t.Fatalf("A brief lacks the alone edge line:\n%s", b)
	}
	if want := "edge-" + strconv.FormatInt(noOpID, 10); strings.Contains(b, want) {
		t.Fatalf("A brief lists the no-op item:\n%s", b)
	}
	if aAlone != 21 {
		t.Fatalf("fixture applied %d A notes alone, want 21", aAlone)
	}

	// B's brief: the global note only — no A notes, no A -> C edge.
	b, err = Brief(d, []string{"global", repoB}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief (B): %v", err)
	}
	if !strings.Contains(b, "Done alone (memorai summary):") || !strings.Contains(b, "an alone global note") {
		t.Fatalf("B brief lacks the alone global note:\n%s", b)
	}
	if strings.Contains(b, "an alone note for repo A") {
		t.Fatalf("B brief carries repo A's alone notes:\n%s", b)
	}
	if strings.Contains(b, edgeForm) {
		t.Fatalf("B brief carries the A -> C edge:\n%s", b)
	}

	// A global-only brief: the global note, no edge (an edge belongs
	// to the repos its ends name).
	b, err = Brief(d, []string{"global"}, 8192, now0)
	if err != nil {
		t.Fatalf("Brief (global): %v", err)
	}
	if !strings.Contains(b, "an alone global note") {
		t.Fatalf("global brief lacks the alone global note:\n%s", b)
	}
	if strings.Contains(b, edgeForm) {
		t.Fatalf("global-only brief carries the A -> C edge:\n%s", b)
	}

	// The byte budget cuts the Done alone section: the overflow
	// pointer names memorai summary --all with the dropped count,
	// and its space is reserved — the output never exceeds the
	// budget (review round 2, D3).
	t.Run("byte budget cuts the done alone section", func(t *testing.T) {
		full, err := Brief(d, []string{"global", scopeA}, 8192, now0)
		if err != nil {
			t.Fatalf("Brief (full): %v", err)
		}
		all := strings.Split(strings.TrimSuffix(full, "\n"), "\n")
		hi := -1
		for i, l := range all {
			if l == "Done alone (memorai summary):" {
				hi = i
				break
			}
		}
		if hi < 0 {
			t.Fatalf("full brief lacks the Done alone section:\n%s", full)
		}
		// The header plus three content lines, then the cut; 23
		// entries are visible, 3 are shown, 20 are dropped.
		keep := all[hi : hi+4]
		pointer := "… " + strconv.Itoa(23-3) + " more (memorai summary --all)"
		maxBytes := 0
		for _, l := range keep {
			maxBytes += len(l) + 1
		}
		maxBytes += len(pointer) + 1
		b, err := Brief(d, []string{"global", scopeA}, maxBytes, now0)
		if err != nil {
			t.Fatalf("Brief (cut): %v", err)
		}
		if len(b) > maxBytes {
			t.Fatalf("cut brief is %d bytes, want at most %d:\n%s", len(b), maxBytes, b)
		}
		lines := strings.Split(strings.TrimSuffix(b, "\n"), "\n")
		if len(lines) != len(keep)+1 {
			t.Fatalf("cut brief has %d lines, want the kept lines plus the pointer:\n%s", len(lines), b)
		}
		for i := range keep {
			if lines[i] != keep[i] {
				t.Fatalf("cut brief line %d = %q, want %q:\n%s", i, lines[i], keep[i], b)
			}
		}
		if lines[len(keep)] != pointer {
			t.Fatalf("cut brief pointer = %q, want %q:\n%s", lines[len(keep)], pointer, b)
		}
	})
}

// TestBriefDecidedScoped (phase 4, review round 1, C3): the brief's
// "Decided for you by the reviewer agent:" section lists only the
// decided items the brief's scopes can see — the same rule as Done
// alone: an item decided for repo A shows in A's brief and not in
// B's, and the mined count lines are reduced from the same filtered
// set.
func TestBriefDecidedScoped(t *testing.T) {
	d := newDB(t)
	cfg := store.Config{}
	note := func(key, scope string, proposer string) review.Item {
		t.Helper()
		it, err := review.ProposeRecord(d, cfg, proposer, records.Record{
			Kind: "note", Key: key, Scope: scope,
			Text: "a decided note for " + key, SourceClass: "S3",
			Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "mined from a session"}},
		}, now0)
		if err != nil {
			t.Fatalf("ProposeRecord (%s): %v", key, err)
		}
		return it
	}
	// A line-per-item decided note in repo A (an agent proposal the
	// reviewer agent approved) and one in repo B.
	itA := note("brief.decided.a", repoA, "mcp")
	if err := review.Approve(d, "codex", "checked A", itA.ID, now0); err != nil {
		t.Fatalf("Approve (A): %v", err)
	}
	itB := note("brief.decided.b", repoB, "mcp")
	if err := review.Approve(d, "codex", "checked B", itB.ID, now0); err != nil {
		t.Fatalf("Approve (B): %v", err)
	}
	// Mined items, decided for each repo: the count lines.
	itAMined := note("brief.decided.a.mined", repoA, "memorai-mining")
	if err := review.Approve(d, "codex", "checked the mined A", itAMined.ID, now0); err != nil {
		t.Fatalf("Approve (A mined): %v", err)
	}
	itBMined := note("brief.decided.b.mined", repoB, "memorai-mining")
	if err := review.Reject(d, "codex", "not now", itBMined.ID, now0); err != nil {
		t.Fatalf("Reject (B mined): %v", err)
	}

	b, err := Brief(d, []string{"global", repoA}, DefaultBriefBytes, now0)
	if err != nil {
		t.Fatalf("Brief (A): %v", err)
	}
	if !strings.Contains(b, "brief.decided.a:") {
		t.Fatalf("the %s brief misses the item decided for it:\n%s", repoA, b)
	}
	if strings.Contains(b, "brief.decided.b") {
		t.Fatalf("the %s brief lists the %s item:\n%s", repoA, repoB, b)
	}
	if !strings.Contains(b, "mined: 1 approved, 0 rejected by codex") {
		t.Fatalf("the %s brief's mined count is not its own:\n%s", repoA, b)
	}
	b, err = Brief(d, []string{"global", repoB}, DefaultBriefBytes, now0)
	if err != nil {
		t.Fatalf("Brief (B): %v", err)
	}
	if strings.Contains(b, "brief.decided.a") {
		t.Fatalf("the %s brief lists the %s item:\n%s", repoB, repoA, b)
	}
	if !strings.Contains(b, "brief.decided.b:") {
		t.Fatalf("the %s brief misses the item decided for it:\n%s", repoB, b)
	}
	if !strings.Contains(b, "mined: 0 approved, 1 rejected by codex") {
		t.Fatalf("the %s brief's mined count is not its own:\n%s", repoB, b)
	}
}

// TestPreambleNamesPicture: the preamble — the one text every agent
// surely receives — names both picture calls and when to make them;
// without it the picture went unused in every repo whose briefs did
// not ask for it (2026-12-15). It keeps the older preambles as its
// beginning, so mining still skips every pasted version.
func TestPreambleNamesPicture(t *testing.T) {
	for _, want := range []string{"memorai_picture ", "memorai_picture_update"} {
		if !strings.Contains(Preamble, want) {
			t.Errorf("Preamble %q does not name %s", Preamble, want)
		}
	}
	if !strings.HasPrefix(Preamble, PreambleV1+" Call memorai_impact before planning a change.") {
		t.Errorf("Preamble %q does not keep the impact preamble as its beginning", Preamble)
	}
}
