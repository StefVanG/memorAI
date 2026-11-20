package picture

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
)

// store opens a fresh data-home store for the test.
func store(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// mustUpdate calls Update and fails the test on error.
func mustUpdate(t *testing.T, d *db.DB, dir, repo string, in []SectionInput) UpdateReport {
	t.Helper()
	rep, err := Update(d, dir, repo, "test", in, time.Now())
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	return rep
}

// auditCount returns the number of rows in the audit table.
func auditCount(t *testing.T, d *db.DB) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	return n
}

// currentCount returns the number of current sections for repo.
func currentCount(t *testing.T, d *db.DB, repo string) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(
		`SELECT COUNT(*) FROM picture_sections WHERE repo=? AND state='current'`, repo).Scan(&n); err != nil {
		t.Fatalf("count current sections: %v", err)
	}
	return n
}

// sectionRow is one picture_sections row as the tests read it back.
type sectionRow struct {
	id         int64
	state      string
	supersedes int64
	reason     string
}

// sectionRows reads every picture_sections row for repo, ordered by id.
func sectionRows(t *testing.T, d *db.DB, repo string) []sectionRow {
	t.Helper()
	rows, err := d.SQL().Query(
		`SELECT id, state, supersedes, reason FROM picture_sections WHERE repo=? ORDER BY id`, repo)
	if err != nil {
		t.Fatalf("query picture_sections: %v", err)
	}
	defer rows.Close()
	var out []sectionRow
	for rows.Next() {
		var r sectionRow
		var sup sql.NullInt64
		if err := rows.Scan(&r.id, &r.state, &sup, &r.reason); err != nil {
			t.Fatalf("scan picture_sections: %v", err)
		}
		r.supersedes = sup.Int64
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate picture_sections: %v", err)
	}
	return out
}

func TestUpdateNewSectionFresh(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{
		"a.go": "package main\n\nfunc Add(a, b int) int { return a + b }\n",
	})
	d := store(t)

	rep := mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "the add function", Text: "Add returns the sum.",
		Files: []string{"a.go"}, Read: []string{"a.go"},
	}})
	if rep.Written != 1 {
		t.Errorf("Written = %d, want 1", rep.Written)
	}

	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(cur) != 1 || cur[0].Title != "the add function" || cur[0].State != "current" {
		t.Fatalf("Current = %+v, want one current section titled %q", cur, "the add function")
	}
	if len(cur[0].Files) != 1 || cur[0].Files[0].Path != "a.go" || cur[0].Files[0].Hash == "" {
		t.Errorf("Files = %+v, want a.go with a hash", cur[0].Files)
	}

	fr := Check(repo, cur[0])
	if fr.State != "fresh" {
		t.Errorf("Check = %+v, want fresh", fr)
	}
	if auditCount(t, d) != 1 {
		t.Errorf("audit rows = %d, want 1", auditCount(t, d))
	}
}

func TestUpdateNewSectionNeedsRead(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)

	_, err := Update(d, repo, "repo-test", "test", []SectionInput{{
		Title: "s", Text: "t", Files: []string{"a.go"}, Read: []string{},
	}}, time.Now())
	if err == nil {
		t.Fatal("Update with an unread bound file on a new section succeeded; it must be refused")
	}
	if !strings.Contains(err.Error(), "a.go") {
		t.Errorf("error %q does not name the unread file", err)
	}
	if cur, _ := Current(d, "repo-test"); len(cur) != 0 {
		t.Errorf("Current has %d sections, want none", len(cur))
	}
	if auditCount(t, d) != 0 {
		t.Errorf("audit rows = %d, want 0", auditCount(t, d))
	}
}

func TestCheckStaleAfterChange(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t", Files: []string{"a.go"}, Read: []string{"a.go"},
	}})

	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package main\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	fr := Check(repo, cur[0])
	if fr.State != "stale" {
		t.Errorf("Check state = %q, want stale", fr.State)
	}
	if len(fr.Changed) != 1 || fr.Changed[0] != "a.go" {
		t.Errorf("Changed = %v, want [a.go]", fr.Changed)
	}
}

func TestPartialReadKeepsOldHash(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{
		"a.go": "package main\n", "b.go": "package main\n",
	})
	d := store(t)
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t", Files: []string{"a.go", "b.go"}, Read: []string{"a.go", "b.go"},
	}})

	// b.go changes on disk; the update says only a.go was read.
	if err := os.WriteFile(filepath.Join(repo, "b.go"), []byte("package main\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t2", Files: []string{"a.go", "b.go"}, Read: []string{"a.go"},
	}})
	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	fr := Check(repo, cur[0])
	if fr.State != "stale" {
		t.Errorf("Check state = %q, want stale: a partial read must not make the changed file look checked", fr.State)
	}
	if len(fr.Changed) != 1 || fr.Changed[0] != "b.go" {
		t.Errorf("Changed = %v, want [b.go]", fr.Changed)
	}

	// Reading both files refreshes b.go's hash.
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t3", Files: []string{"a.go", "b.go"}, Read: []string{"a.go", "b.go"},
	}})
	cur, err = Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if fr := Check(repo, cur[0]); fr.State != "fresh" {
		t.Errorf("Check state = %+v, want fresh after re-reading both files", fr)
	}
}

func TestUpdateSupersedes(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "first", Files: []string{"a.go"}, Read: []string{"a.go"},
	}})
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "second", Files: []string{"a.go"}, Read: []string{"a.go"},
	}})

	rows := sectionRows(t, d, "repo-test")
	if len(rows) != 2 {
		t.Fatalf("picture_sections has %d rows, want 2 (superseded never deleted)", len(rows))
	}
	if rows[0].state != "superseded" {
		t.Errorf("older row state = %q, want superseded", rows[0].state)
	}
	if rows[1].state != "current" {
		t.Errorf("newer row state = %q, want current", rows[1].state)
	}
	if rows[1].supersedes != rows[0].id {
		t.Errorf("newer row supersedes = %d, want the older row %d", rows[1].supersedes, rows[0].id)
	}

	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(cur) != 1 || cur[0].Text != "second" {
		t.Errorf("Current = %+v, want only the new row", cur)
	}
}

func TestRetire(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t", Files: []string{"a.go"}, Read: []string{"a.go"},
	}})

	// Retiring without a reason is refused.
	if _, err := Update(d, repo, "repo-test", "test", []SectionInput{{
		Title: "s", Retire: true,
	}}, time.Now()); err == nil {
		t.Fatal("retire without a reason succeeded; it must be refused")
	}

	rep := mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Retire: true, Reason: "the code is gone",
	}})
	if rep.Retired != 1 {
		t.Errorf("Retired = %d, want 1", rep.Retired)
	}
	if cur, _ := Current(d, "repo-test"); len(cur) != 0 {
		t.Errorf("Current has %d sections, want none", len(cur))
	}
	rows := sectionRows(t, d, "repo-test")
	if len(rows) != 1 || rows[0].state != "retired" || rows[0].reason != "the code is gone" {
		t.Errorf("rows = %+v, want one retired row with the reason", rows)
	}
}

func TestUpdateRefusesEscapingPaths(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "out.go")
	if err := os.WriteFile(outsideFile, []byte("package outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := newRepo(t, t.TempDir(), map[string]string{
		"link.go": "package main\n", // replaced by a symlink below
	})
	if err := os.Remove(filepath.Join(repo, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repo, "link.go")); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "link.go")
	git(t, repo, "commit", "-m", "link")
	if err := os.WriteFile(filepath.Join(repo, "untracked.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ name, path string }{
		{"dotdot", "../x.go"},
		{"absolute", "/etc/hosts"},
		{"symlink", "link.go"},
		{"untracked", "untracked.go"},
	}
	d := store(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Update(d, repo, "repo-test", "test", []SectionInput{{
				Title: "s", Text: "t", Files: []string{c.path}, Read: []string{c.path},
			}}, time.Now())
			if err == nil {
				t.Fatalf("bound path %q was accepted; it must be refused", c.path)
			}
			if !strings.Contains(err.Error(), c.path) {
				t.Errorf("error %q does not name the path %q", err, c.path)
			}
		})
	}
	if cur, _ := Current(d, "repo-test"); len(cur) != 0 {
		t.Errorf("Current has %d sections, want none", len(cur))
	}
	if auditCount(t, d) != 0 {
		t.Errorf("audit rows = %d, want 0", auditCount(t, d))
	}
}

func TestUpdateLimits(t *testing.T) {
	repo := t.TempDir()
	files := map[string]string{}
	for i := 1; i <= 15; i++ {
		files[fmt.Sprintf("a%d.go", i)] = "package main\n"
	}
	for i := 1; i <= 30; i++ {
		files[fmt.Sprintf("s%d.go", i)] = "package main\n"
	}
	repoDir := newRepo(t, repo, files)
	d := store(t)

	// Text over the limit is refused, naming the title.
	long := strings.Repeat("x", 2001)
	_, err := Update(d, repoDir, "repo-test", "test", []SectionInput{{
		Title: "long text", Text: long, Files: []string{"a1.go"}, Read: []string{"a1.go"},
	}}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "long text") {
		t.Fatalf("2001-char text: error = %v, want refusal naming the title", err)
	}
	if currentCount(t, d, "repo-test") != 0 {
		t.Fatal("a refused section was stored")
	}

	// Sixty new sections are accepted.
	var in []SectionInput
	for i := 1; i <= 60; i++ {
		f := fmt.Sprintf("s%d.go", i%30+1)
		in = append(in, SectionInput{
			Title: fmt.Sprintf("sec %02d", i), Text: "t", Files: []string{f}, Read: []string{f},
		})
	}
	mustUpdate(t, d, repoDir, "repo-test", in)
	if n := currentCount(t, d, "repo-test"); n != 60 {
		t.Fatalf("current sections = %d, want 60", n)
	}

	// The 61st in a call of its own is refused; nothing from the call is stored.
	_, err = Update(d, repoDir, "repo-test", "test", []SectionInput{{
		Title: "sec 61", Text: "t", Files: []string{"a1.go"}, Read: []string{"a1.go"},
	}}, time.Now())
	if err == nil {
		t.Fatal("the 61st current section was accepted; it must be refused")
	}
	if n := currentCount(t, d, "repo-test"); n != 60 {
		t.Errorf("current sections = %d, want 60 after the refused call", n)
	}

	// A new section plus a retire in the same call stays at 60: accepted.
	rep := mustUpdate(t, d, repoDir, "repo-test", []SectionInput{{
		Title: "sec 61", Text: "t", Files: []string{"a1.go"}, Read: []string{"a1.go"},
	}, {
		Title: "sec 01", Retire: true, Reason: "merged into sec 61",
	}})
	if rep.Written != 1 || rep.Retired != 1 {
		t.Errorf("report = %+v, want 1 written and 1 retired", rep)
	}
	if n := currentCount(t, d, "repo-test"); n != 60 {
		t.Errorf("current sections = %d, want 60", n)
	}
	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	var has61, has1 bool
	for _, s := range cur {
		if s.Title == "sec 61" {
			has61 = true
		}
		if s.Title == "sec 01" {
			has1 = true
		}
	}
	if !has61 || has1 {
		t.Errorf("Current has sec 61=%v sec 01=%v, want sec 61 in and sec 01 out", has61, has1)
	}
}

func TestUpdateCleansSecrets(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)

	// A token canary built at runtime: the openai_style_key pattern.
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	secret := "sk-" + hex.EncodeToString(b) // 24 hex chars after sk-
	text := "the token is " + secret + " and the rest is fine"

	rep := mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: text, Files: []string{"a.go"}, Read: []string{"a.go"},
	}})
	if rep.DroppedCertain < 1 {
		t.Errorf("DroppedCertain = %d, want at least 1", rep.DroppedCertain)
	}
	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if strings.Contains(cur[0].Text, secret) {
		t.Errorf("stored text still carries the secret: %q", cur[0].Text)
	}
	if !strings.Contains(cur[0].Text, "[dropped]") {
		t.Errorf("stored text lost the dropped marker: %q", cur[0].Text)
	}
	// The audit must not carry it either.
	for _, r := range mustAudit(t, d) {
		if strings.Contains(r.Before+""+r.After, secret) {
			t.Errorf("audit row %d carries the secret", r.ID)
		}
	}
}

// mustAudit returns the audit rows, failing the test on error.
func mustAudit(t *testing.T, d *db.DB) []db.AuditRow {
	t.Helper()
	rows, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	return rows
}

func TestUpdateWarnsUnknownIdentifiers(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{
		"a.go": "package main\n\nfunc Add(a, b int) int { return a + b }\n",
	})
	d := store(t)

	rep := mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s",
		Text:  "`Add` works; `Missing` does not exist; neither does `Gone`.",
		Files: []string{"a.go"}, Read: []string{"a.go"},
	}})
	if len(rep.Warnings) != 2 {
		t.Fatalf("Warnings = %v, want two (Missing and Gone)", rep.Warnings)
	}
	for _, w := range rep.Warnings {
		if strings.Contains(w, "Add") {
			t.Errorf("warning for the known identifier Add: %q", w)
		}
	}
	joined := strings.Join(rep.Warnings, "\n")
	if !strings.Contains(joined, "Missing") || !strings.Contains(joined, "Gone") {
		t.Errorf("warnings %v must name Missing and Gone", rep.Warnings)
	}

	// The section is stored despite the warnings: they are not errors.
	if cur, _ := Current(d, "repo-test"); len(cur) != 1 {
		t.Errorf("Current has %d sections, want 1", len(cur))
	}
}

func TestUpdateWarningsAreQuiet(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{
		"resolve/resolve.go": "package resolve\n\nfunc OpenRegular() {}\n",
		"picture/map.go": `package picture

type RepoMap struct{}
func (m RepoMap) Knows() bool { return true }
const renderMaxBytes = 1
func BuildMap() {}
`,
	})
	d := store(t)

	text := "The map lives in `picture/map.go` (also `map.go` from a subfolder); " +
		"`quality.go` does not exist here. `resolve.OpenRegular` guards the bound " +
		"files while `resolve.Missing` does not; `RepoMap.Knows` is real and " +
		"`RepoMap.Nope` is not. The size cap is `renderMaxBytes`, `BuildMap()` " +
		"computes it, and `Unknown`, `filepath.Clean`, `parser.ParseFile`, " +
		"`O_NOFOLLOW` and `current` round out the trial's false alarms."
	rep := mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "quiet trial", Text: text,
		Files: []string{"picture/map.go"}, Read: []string{"picture/map.go"},
	}})
	if len(rep.Warnings) != 4 {
		t.Fatalf("Warnings = %v, want exactly 4 (quality.go, resolve.Missing, RepoMap.Nope, Unknown)", rep.Warnings)
	}
	joined := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"quality.go", "resolve.Missing", "RepoMap.Nope", "Unknown"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings %v miss %q", rep.Warnings, want)
		}
	}
	for _, quiet := range []string{"map.go", "resolve.OpenRegular", "RepoMap.Knows",
		"renderMaxBytes", "BuildMap", "filepath.Clean", "parser.ParseFile", "O_NOFOLLOW", "current"} {
		if strings.Contains(joined, quiet) {
			t.Errorf("warning for a span the map cannot tell: %q in %v", quiet, rep.Warnings)
		}
	}
	if !strings.Contains(joined, "is not a file of this checkout") {
		t.Errorf("warnings %v must name the missing file as such", rep.Warnings)
	}

	// The section is stored despite the warnings: they are not errors.
	if n := currentCount(t, d, "repo-test"); n != 1 {
		t.Errorf("Current has %d sections, want 1", n)
	}
}

func TestUpdateLimitsCountCharacters(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)

	// Text: 2,000 accented characters are 4,000 bytes; the byte count
	// used to refuse them at half the cap.
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: strings.Repeat("è", 2000),
		Files: []string{"a.go"}, Read: []string{"a.go"},
	}})

	// 2,001 characters are refused, naming the count.
	_, err := Update(d, repo, "repo-test", "test", []SectionInput{{
		Title: "s", Text: strings.Repeat("è", 2001),
		Files: []string{"a.go"}, Read: []string{"a.go"},
	}}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "2001") {
		t.Fatalf("2001-character text: error = %v, want refusal naming the count", err)
	}

	// Title: 80 characters (160 bytes) are accepted, 81 refused.
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: strings.Repeat("è", 80), Text: "t",
		Files: []string{"a.go"}, Read: []string{"a.go"},
	}})
	_, err = Update(d, repo, "repo-test", "test", []SectionInput{{
		Title: strings.Repeat("è", 81), Text: "t",
		Files: []string{"a.go"}, Read: []string{"a.go"},
	}}, time.Now())
	if err == nil {
		t.Fatal("an 81-character title was accepted; it must be refused")
	}
	if n := currentCount(t, d, "repo-test"); n != 2 {
		t.Errorf("Current has %d sections, want 2 (the two accepted)", n)
	}
}

func TestPictureRefusesSymlinkedParent(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{
		"pkg/a.go": "package pkg\n\nfunc Inside() {}\n",
	})
	d := store(t)

	// A section bound to pkg/a.go while the file is real: fresh.
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t", Files: []string{"pkg/a.go"}, Read: []string{"pkg/a.go"},
	}})
	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if fr := Check(repo, cur[0]); fr.State != "fresh" {
		t.Fatalf("Check = %+v, want fresh before the swap", fr)
	}

	// Replace the pkg directory with a symlink to another folder
	// that holds its own a.go; pkg/a.go stays in the index.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "a.go"), []byte("package pkg\n\nfunc Outside() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(repo, "pkg")
	if err := os.Remove(filepath.Join(pkgDir, "a.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pkgDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, pkgDir); err != nil {
		t.Fatal(err)
	}

	// The map does not read the file through the symlinked parent:
	// the outside file's symbol is not indexed.
	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}
	if m.Knows("Outside") {
		t.Error("the map indexes a symbol of the file outside the checkout: a symlinked parent was followed")
	}

	// Binding pkg/a.go refuses, naming the path.
	_, err = Update(d, repo, "repo-test", "test", []SectionInput{{
		Title: "bound", Text: "t", Files: []string{"pkg/a.go"}, Read: []string{"pkg/a.go"},
	}}, time.Now())
	if err == nil {
		t.Fatal("binding pkg/a.go behind a symlinked parent was accepted; it must be refused")
	}
	if !strings.Contains(err.Error(), "pkg/a.go") {
		t.Errorf("error %q does not name pkg/a.go", err)
	}

	// The section written before the swap is no longer fresh: its
	// bound file cannot be opened inside the checkout any more.
	cur, err = Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if fr := Check(repo, cur[0]); fr.State == "fresh" {
		t.Errorf("Check = %+v, the section with a bound file behind a symlinked parent must not be fresh", fr)
	}
}

func TestRetireCleansReason(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t", Files: []string{"a.go"}, Read: []string{"a.go"},
	}})

	// A token canary built at runtime: the openai_style_key pattern.
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	secret := "sk-" + hex.EncodeToString(b)

	rep := mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Retire: true, Reason: "the token " + secret + " was rotated",
	}})
	if rep.DroppedCertain < 1 {
		t.Errorf("DroppedCertain = %d, want at least 1 (the token in the reason)", rep.DroppedCertain)
	}
	rows := sectionRows(t, d, "repo-test")
	if len(rows) != 1 || rows[0].state != "retired" {
		t.Fatalf("rows = %+v, want one retired row", rows)
	}
	if strings.Contains(rows[0].reason, secret) {
		t.Errorf("stored reason carries the secret: %q", rows[0].reason)
	}
	for _, r := range mustAudit(t, d) {
		if strings.Contains(r.Before+""+r.After, secret) {
			t.Errorf("audit row %d carries the secret from the retire reason", r.ID)
		}
	}

	// A canary in the title of a missing section: the refusal does
	// not echo it.
	_, err := Update(d, repo, "repo-test", "test", []SectionInput{{
		Title: "gone: " + secret, Retire: true, Reason: "the code is gone",
	}}, time.Now())
	if err == nil {
		t.Fatal("retiring a missing section succeeded; it must be refused")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error %q carries the secret from the raw title", err)
	}
}

func TestFilesGone(t *testing.T) {
	repo := newRepo(t, t.TempDir(), map[string]string{"a.go": "package main\n"})
	d := store(t)
	mustUpdate(t, d, repo, "repo-test", []SectionInput{{
		Title: "s", Text: "t", Files: []string{"a.go"}, Read: []string{"a.go"},
	}})
	if err := os.Remove(filepath.Join(repo, "a.go")); err != nil {
		t.Fatal(err)
	}
	cur, err := Current(d, "repo-test")
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	fr := Check(repo, cur[0])
	if fr.State != "files-gone" {
		t.Errorf("Check state = %q, want files-gone", fr.State)
	}
	if len(fr.Changed) != 1 || fr.Changed[0] != "a.go" {
		t.Errorf("Changed = %v, want [a.go]", fr.Changed)
	}
}
