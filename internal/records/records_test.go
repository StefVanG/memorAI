// Package records tests: notes, decisions, lessons and rules on
// SQLite with an FTS5 index (phase 1, task 1). Every write goes
// through db.Write (change plus audit events in one transaction);
// records supersede, never delete (design §4); a decision or lesson
// that replaces another must say why it changed (Review Focus 1);
// search finds a record by a word in any indexed column, on current
// rows only (Review Focus 3).
package records

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
)

// newDB opens a fresh database for the test and closes it on cleanup.
func newDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "memorai.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// tableCount returns the number of rows in name.
func tableCount(t *testing.T, d *db.DB, name string) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM ` + name).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", name, err)
	}
	return n
}

// evidence builds one statement evidence with the given summary.
func evidence(summary string) []facts.Evidence {
	return []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: summary}}
}

// note builds a valid global note.
func note(key, text string) Record {
	return Record{Kind: "note", Key: key, Scope: "global", Text: text,
		SourceClass: "S1", Evidence: evidence("stated")}
}

// mustAdd stores r and fails the test on error; it returns the old
// current record (zero when r is the first row of its key).
func mustAdd(t *testing.T, d *db.DB, r Record, now time.Time) Record {
	t.Helper()
	old, _, err := Add(d, "cli", r, now)
	if err != nil {
		t.Fatalf("Add %s %s: %v", r.Kind, r.Key, err)
	}
	return old
}

// repoA is a synthetic repo scope (the repo's root commit id).
var repoA = "repo:" + strings.Repeat("a", 40)

// TestRecordScopeAcceptsNamedRepo: a repo scope may carry the
// repo_names name suffix, <root>-<name> (design 2026-11-02, round 3):
// a named scope is stored and found, and a scope whose name breaks
// the name syntax is refused.
func TestRecordScopeAcceptsNamedRepo(t *testing.T) {
	d := newDB(t)
	now := time.Now()
	root := strings.Repeat("a", 40)

	r := note("style", "tabs")
	r.Scope = "repo:" + root + "-starter"
	mustAdd(t, d, r, now)
	got, err := Get(d, "note", "style", "repo:"+root+"-starter")
	if err != nil {
		t.Fatalf("Get (named scope): %v", err)
	}
	if got.Text != "tabs" {
		t.Errorf("record text = %q, want tabs", got.Text)
	}

	bad := note("style", "tabs")
	bad.Scope = "repo:" + root + "-Bad!"
	if _, _, err := Add(d, "cli", bad, now); err == nil {
		t.Fatal("Add accepted a scope with an invalid name; want a refusal")
	}
}

// TestDecisionSupersedeNeedsWhy (Review Focus 1): a decision that
// replaces another must say why it changed; the refusal changes
// nothing, and with the reason recorded the old row stays in the
// history as superseded with valid_to set.
func TestDecisionSupersedeNeedsWhy(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	first := Record{Kind: "decision", Key: "db.driver", Scope: "global",
		Text: "modernc", Question: "which sqlite driver?", Reason: "pure Go",
		SourceClass: "S1", Evidence: evidence("stated")}
	mustAdd(t, d, first, now)

	second := first
	second.Text = "mattn"
	_, _, err := Add(d, "cli", second, now.Add(time.Hour))
	if err == nil {
		t.Fatal("Add of a changed decision without WhyChanged succeeded, want a refusal")
	}
	want := "memorai: decision db.driver replaces an earlier one; say why it changed"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	// The refusal changed nothing.
	cur, err := Get(d, "decision", "db.driver", "global")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Text != "modernc" {
		t.Fatalf("current choice = %q, want the unchanged modernc", cur.Text)
	}
	if n := tableCount(t, d, "records"); n != 1 {
		t.Fatalf("records has %d rows, want 1 (a refusal stores nothing)", n)
	}

	second.WhyChanged = "the team standard moved to mattn"
	mustAdd(t, d, second, now.Add(2*time.Hour))
	h, err := History(d, "decision", "db.driver", "global")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(h) != 2 {
		t.Fatalf("History has %d rows, want 2 (supersede, never delete)", len(h))
	}
	if h[0].Text != "mattn" || h[0].Status != "stated-unverified" {
		t.Fatalf("newest row = %q %q, want mattn stated-unverified", h[0].Text, h[0].Status)
	}
	if h[0].WhyChanged != "the team standard moved to mattn" {
		t.Fatalf("newest row WhyChanged = %q, want the recorded reason", h[0].WhyChanged)
	}
	if h[1].Status != "superseded" {
		t.Fatalf("older row Status = %q, want superseded", h[1].Status)
	}
	wantTo := now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	if h[1].ValidTo != wantTo {
		t.Fatalf("older row ValidTo = %q, want %q", h[1].ValidTo, wantTo)
	}
	if h[0].Supersedes != h[1].Row {
		t.Fatalf("newest row Supersedes = %d, want the older row %d", h[0].Supersedes, h[1].Row)
	}
}

// TestDecisionWithoutReasonIsStored (Review Focus 1): a decision
// without a reason is stored as-is, the reason staying empty —
// "reason not recorded" is a display concern, never invented here.
func TestDecisionWithoutReasonIsStored(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	mustAdd(t, d, Record{Kind: "decision", Key: "cache.ttl", Scope: "global",
		Text: "5m", Question: "how long do we cache?", Reason: "",
		SourceClass: "S1", Evidence: evidence("stated")}, now)
	cur, err := Get(d, "decision", "cache.ttl", "global")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Reason != "" {
		t.Fatalf("Reason = %q, want empty (stored as-is)", cur.Reason)
	}
}

// TestSameContentNoop: an Add with the same content as the current
// row changes nothing: no new row, no audit event.
func TestSameContentNoop(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	mustAdd(t, d, note("app.team", "the platform team"), now)
	auditBefore := tableCount(t, d, "audit")

	old, changed, err := Add(d, "cli", note("app.team", "the platform team"), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("second Add: %v", err)
	}
	if changed {
		t.Fatal("no-op Add reported a change, want changed false")
	}
	if old.Text != "the platform team" || old.Kind != "note" {
		t.Fatalf("no-op Add returned %q %q, want the current record", old.Kind, old.Text)
	}
	if n := tableCount(t, d, "records"); n != 1 {
		t.Fatalf("records has %d rows, want 1 (the no-op adds no row)", n)
	}
	if n := tableCount(t, d, "audit"); n != auditBefore {
		t.Fatalf("audit has %d rows, want %d (the no-op adds no audit event)", n, auditBefore)
	}
}

// TestSearchFindsByReason (Review Focus 3): search finds a decision
// by a word that appears only in its reason; after the decision is
// superseded by a record without that word, the old row is no longer
// returned (the FTS triggers keep the index in step with the
// supersede, and Search filters to current rows).
func TestSearchFindsByReason(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	mustAdd(t, d, Record{Kind: "decision", Key: "db.driver", Scope: "global",
		Text: "modernc", Question: "which sqlite driver?",
		Reason:      "pure Go, we avoid the cgo toolchain",
		SourceClass: "S1", Evidence: evidence("stated")}, now)

	got, err := Search(d, "cgo", []string{"global"}, 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || got[0].Key != "db.driver" {
		t.Fatalf("Search = %d records, want the db.driver decision found by its reason", len(got))
	}

	mustAdd(t, d, Record{Kind: "decision", Key: "db.driver", Scope: "global",
		Text: "mattn", Question: "which sqlite driver?",
		Reason: "the team standard now", WhyChanged: "revisited the choice",
		SourceClass: "S1", Evidence: evidence("stated again")}, now.Add(time.Hour))
	got, err = Search(d, "cgo", []string{"global"}, 10)
	if err != nil {
		t.Fatalf("Search after supersede: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Search after supersede = %d records, want none (the old row is no longer current)", len(got))
	}
}

// TestSearchFindsByQuestion (Review Focus 3): a word that appears
// only in the question finds the decision.
func TestSearchFindsByQuestion(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	mustAdd(t, d, Record{Kind: "decision", Key: "cache.store", Scope: "global",
		Text: "redis", Question: "which cache store for the leaderboard?",
		Reason: "it is fast", SourceClass: "S1", Evidence: evidence("stated")}, now)
	got, err := Search(d, "leaderboard", []string{"global"}, 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || got[0].Key != "cache.store" {
		t.Fatalf("Search = %d records, want the cache.store decision found by its question", len(got))
	}
}

// TestSearchQuotesUserText: FTS5 syntax characters in the user's text
// are quoted, so they cannot produce an FTS error.
func TestSearchQuotesUserText(t *testing.T) {
	d := newDB(t)
	for _, text := range []string{`a AND (b`, `say "hi`} {
		if _, err := Search(d, text, []string{"global"}, 10); err != nil {
			t.Fatalf("Search(%q) returned an error: %v", text, err)
		}
	}
}

// TestSearchFiltersScopeBeforeLimit: the scope filter runs in SQL
// before the bm25 ordering and the LIMIT, so out-of-scope matches can
// never displace in-scope ones.
func TestSearchFiltersScopeBeforeLimit(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		mustAdd(t, d, Record{Kind: "note", Key: fmt.Sprintf("n%d", i), Scope: repoA,
			Text: "shared alpha note", SourceClass: "S1", Evidence: evidence("stated")}, now)
	}
	mustAdd(t, d, note("g1", "shared alpha note"), now)

	got, err := Search(d, "shared", []string{"global"}, 1)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 1 || got[0].Key != "g1" || got[0].Scope != "global" {
		t.Fatalf("Search = %+v, want only the global record (scope filtered before LIMIT)", got)
	}
}

// TestSameKeyTwoScopes: a record's identity is (kind, key, scope):
// the same key may exist once globally and once per repo, both
// current.
func TestSameKeyTwoScopes(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	mustAdd(t, d, Record{Kind: "rule", Key: "style", Scope: "global",
		Text: "tabs only", SourceClass: "S1", Evidence: evidence("stated")}, now)
	mustAdd(t, d, Record{Kind: "rule", Key: "style", Scope: repoA,
		Text: "spaces only", SourceClass: "S1", Evidence: evidence("stated")}, now)

	g, err := Get(d, "rule", "style", "global")
	if err != nil {
		t.Fatalf("Get global: %v", err)
	}
	if g.Text != "tabs only" {
		t.Fatalf("global rule = %q, want tabs only", g.Text)
	}
	a, err := Get(d, "rule", "style", repoA)
	if err != nil {
		t.Fatalf("Get repo: %v", err)
	}
	if a.Text != "spaces only" {
		t.Fatalf("repo rule = %q, want spaces only", a.Text)
	}
	cur, err := Current(d, "rule", []string{"global", repoA})
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(cur) != 2 {
		t.Fatalf("Current has %d rows, want both scopes current", len(cur))
	}
}

// TestCurrentByScope: Current returns only the rows whose scope is
// asked for.
func TestCurrentByScope(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	mustAdd(t, d, Record{Kind: "rule", Key: "style", Scope: "global",
		Text: "tabs only", SourceClass: "S1", Evidence: evidence("stated")}, now)
	mustAdd(t, d, Record{Kind: "rule", Key: "style", Scope: repoA,
		Text: "spaces only", SourceClass: "S1", Evidence: evidence("stated")}, now)

	got, err := Current(d, "rule", []string{"global"})
	if err != nil {
		t.Fatalf("Current global: %v", err)
	}
	if len(got) != 1 || got[0].Scope != "global" {
		t.Fatalf("Current global = %+v, want only the global rule", got)
	}
	got, err = Current(d, "rule", []string{"global", repoA})
	if err != nil {
		t.Fatalf("Current both: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Current both = %+v, want both scopes", got)
	}
}

// TestRecordSecretRefused: a secret in any string field is refused
// before the write; nothing is stored, and the error names the field
// only, never the value.
func TestRecordSecretRefused(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	// Built at runtime so the source line itself matches no rule.
	secret := "sk-" + strings.Repeat("a", 24)
	r := note("app.team", "the platform team")
	r.Reason = secret

	_, _, err := Add(d, "cli", r, now)
	if err == nil {
		t.Fatal("Add accepted a record with a secret reason")
	}
	want := "memorai: reason matches a secret pattern; not stored"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	if n := tableCount(t, d, "records"); n != 0 {
		t.Fatalf("records has %d rows, want none", n)
	}
	if n := tableCount(t, d, "audit"); n != 0 {
		t.Fatalf("audit has %d rows, want none (a refusal commits nothing)", n)
	}
}

// TestValidateErrorsDoNotEchoSecrets: a caller-supplied coordinate
// that fails the syntax check may carry a secret pattern; the
// validation error redacts the value — it names the field, never
// the value.
func TestValidateErrorsDoNotEchoSecrets(t *testing.T) {
	// Built at runtime so the source line itself matches no rule.
	secret := "AKIA" + strings.Repeat("B", 16)
	cases := []Record{
		{Kind: "note", Key: "bad." + secret, Scope: "global", Text: "x",
			SourceClass: "S1", Evidence: evidence("stated")},
		{Kind: "note", Key: "app.team", Scope: "repo:" + secret, Text: "x",
			SourceClass: "S1", Evidence: evidence("stated")},
	}
	for i, r := range cases {
		err := Validate(r)
		if err == nil {
			t.Fatalf("case %d: Validate passed, want a refusal", i)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("case %d: the error echoes the secret: %v", i, err)
		}
		if !strings.Contains(err.Error(), "[hidden]") {
			t.Fatalf("case %d: the error does not redact the value: %v", i, err)
		}
	}
}

// TestValidateMissingSummaryNamesKind: a record without an evidence
// summary is refused with the record's kind in the message, not the
// facts text naming a fact (the facts text is kept for facts).
func TestValidateMissingSummaryNamesKind(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	r := note("style", "use tabs")
	r.Evidence = []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: ""}}

	_, _, err := Add(d, "cli", r, now)
	if err == nil {
		t.Fatal("Add accepted a record without an evidence summary")
	}
	want := "memorai: a note needs evidence with a summary"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	if n := tableCount(t, d, "records"); n != 0 {
		t.Fatalf("records has %d rows, want none", n)
	}
}

// TestValidateEmptyTextNamesKind: a record without text is refused
// with the record's kind in the message — "note", not "record",
// which names the table, not the kind.
func TestValidateEmptyTextNamesKind(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	r := note("app.team", "")

	_, _, err := Add(d, "cli", r, now)
	if err == nil {
		t.Fatal("Add accepted a record without text")
	}
	want := "memorai: note app.team needs text"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	if n := tableCount(t, d, "records"); n != 0 {
		t.Fatalf("records has %d rows, want none", n)
	}
}

// TestConcurrentAddSameKeySerializes: two processes adding the same
// record at once must serialize, not fail. AddTx reads the current
// row inside its write transaction (BEGIN IMMEDIATE), so each writer
// sees the row the previous one committed and supersedes it; with the
// read outside the transaction, two writers see the same "current"
// and the second insert hits the records_current unique index
// (constraint failed).
func TestConcurrentAddSameKeySerializes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memorai.db")
	// Two handles on the same file, like two memorai processes.
	var ds [2]*db.DB
	for i := range ds {
		d, err := db.Open(path)
		if err != nil {
			t.Fatalf("db.Open %d: %v", i, err)
		}
		ds[i] = d
	}
	for _, d := range ds {
		t.Cleanup(func() { d.Close() })
	}

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := note("k", fmt.Sprintf("v%d", i))
			r.Evidence = evidence(fmt.Sprintf("concurrent add %d", i))
			if _, _, err := Add(ds[i%2], "cli", r, time.Now()); err != nil {
				errs[i] = err
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent Add %d failed (want all %d serialized, none failing): %v", i, n, err)
		}
	}

	h, err := History(ds[0], "note", "k", "global")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(h) != n {
		t.Fatalf("History has %d rows, want %d (every concurrent Add must land): %+v", len(h), n, h)
	}
	current := 0
	rows := make(map[int64]bool, len(h))
	for _, r := range h {
		rows[r.Row] = true
		if r.Status != "superseded" {
			current++
		}
	}
	if current != 1 {
		t.Errorf("History has %d current rows, want exactly 1 (one current row per record)", current)
	}
	for _, r := range h {
		if r.Supersedes == 0 {
			continue // the first-ever row supersedes nothing
		}
		if !rows[r.Supersedes] {
			t.Errorf("row %d supersedes %d, which is not a row of k: %+v", r.Row, r.Supersedes, h)
		}
	}
}

// TestMigration2KeepsFacts: a database created at schema version 1
// (only migration 1, with a stored fact and an open fact review item)
// opened by the new code runs the pending migrations (2 through the
// current one) and keeps everything: the fact is intact, the item is
// intact with target 'fact', and the version is current. The version-1
// file is built by hand with a plain database/sql connection, from the
// exported migration-1 SQL.
func TestMigration2KeepsFacts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memorai.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(db.SchemaV1()); err != nil {
		t.Fatalf("create v1 schema: %v", err)
	}
	if _, err := raw.Exec("PRAGMA user_version=1"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO facts(key, value, kind, source_class, status, valid_from) ` +
		`VALUES ('app.port', '8080', 'service', 'S1', 'stated-unverified', '2026-11-15T12:00:00Z')`); err != nil {
		t.Fatalf("insert v1 fact: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO review_items(kind, fact_key, proposal, base_value, proposer, created_at, state) ` +
		`VALUES ('fact', 'app.port', '{}', '8080', 'mcp', '2026-11-15T12:00:00Z', 'open')`); err != nil {
		t.Fatalf("insert v1 review item: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("db.Open (migrate): %v", err)
	}
	t.Cleanup(func() { d.Close() })

	var version int
	if err := d.SQL().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("PRAGMA user_version: %v", err)
	}
	if version != db.CurrentVersion() {
		t.Fatalf("user_version = %d, want %d (migrations 2 through the current one applied)",
			version, db.CurrentVersion())
	}
	f, err := facts.Get(d, "app.port")
	if err != nil {
		t.Fatalf("facts.Get: %v", err)
	}
	if f.Value != "8080" {
		t.Fatalf("fact value = %q, want the intact 8080", f.Value)
	}
	var target, state, key, baseValue string
	var baseRow int
	if err := d.SQL().QueryRow(
		`SELECT target, state, fact_key, base_value, base_row FROM review_items WHERE id=1`).
		Scan(&target, &state, &key, &baseValue, &baseRow); err != nil {
		t.Fatalf("read review item: %v", err)
	}
	if target != "fact" || state != "open" || key != "app.port" || baseValue != "8080" || baseRow != 0 {
		t.Fatalf("review item = %q %q %q %q %d, want fact open app.port 8080 0 (the v1 item intact)",
			target, state, key, baseValue, baseRow)
	}
}

// TestLessonSubjectOnlyChangeSupersedes (phase 5, task 5): the
// subjects are part of the record's content: an Add with the same
// lesson text but a different subject is not a no-op — without a
// why_changed it is refused like any other change of a lesson, and
// with one it supersedes the current row (the old subjects stay in
// the history). The same subjects in another order are the same
// content: a no-op.
func TestLessonSubjectOnlyChangeSupersedes(t *testing.T) {
	d := newDB(t)
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	subjRepo := strings.Repeat("a", 40)
	subjA := subjRepo + ":Dockerfile#BUN_VERSION"
	subjB := subjRepo + ":Dockerfile#GO_VERSION"
	subjC := subjRepo + ":go.mod#GO_VERSION"
	first := Record{Kind: "lesson", Key: "tag-pitfall", Scope: "global",
		Text: "bump the base tag", Outcome: "the services broke",
		SourceClass: "S1", Evidence: evidence("stated"), Subjects: []string{subjA}}
	mustAdd(t, d, first, now)

	second := first
	second.Subjects = []string{subjB, subjC}
	_, _, err := Add(d, "cli", second, now.Add(time.Hour))
	if err == nil {
		t.Fatal("Add of a lesson with new subjects and no WhyChanged succeeded, want a refusal")
	}
	want := "memorai: lesson tag-pitfall replaces an earlier one; say why it changed"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
	// The refusal changed nothing.
	if n := tableCount(t, d, "records"); n != 1 {
		t.Fatalf("records has %d rows, want 1 (a refusal stores nothing)", n)
	}

	second.WhyChanged = "the pitfall is in the go version, not bun"
	mustAdd(t, d, second, now.Add(2*time.Hour))
	h, err := History(d, "lesson", "tag-pitfall", "global")
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(h) != 2 {
		t.Fatalf("History has %d rows, want 2 (supersede, never delete)", len(h))
	}
	if h[0].Status != "stated-unverified" || len(h[0].Subjects) != 2 ||
		h[0].Subjects[0] != subjB || h[0].Subjects[1] != subjC {
		t.Fatalf("newest row = %+v, want the new subjects current", h[0])
	}
	if h[1].Status != "superseded" || h[1].ValidTo == "" || len(h[1].Subjects) != 1 ||
		h[1].Subjects[0] != subjA {
		t.Fatalf("older row = %+v, want the old subject superseded with a valid_to", h[1])
	}

	// The same subjects in another order are the same content: a
	// no-op, no new row, no refusal.
	third := second
	third.Subjects = []string{subjC, subjB}
	_, changed, err := Add(d, "cli", third, now.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("reordered-subjects Add: %v", err)
	}
	if changed {
		t.Fatal("an Add with the same subjects in another order reported a change, want a no-op")
	}
	if n := tableCount(t, d, "records"); n != 2 {
		t.Fatalf("records has %d rows, want 2 (the no-op adds no row)", n)
	}
}
