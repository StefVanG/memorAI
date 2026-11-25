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
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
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
