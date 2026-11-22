// Edges between repos, files and settings (phase 5, task 1): the
// storage the user's stated edges land in, the end parser, and the
// evidence memorAI extracts itself from both ends (design §4, §5).
// Every write goes through db.Write (change plus audit event in one
// transaction, design §3); edges supersede and retract, never delete
// (design §4). Temp git repos in t.TempDir, synthetic data only, git
// identity pinned through the environment.
package edges_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/repos"
)

var now = time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)

// git runs a git command in dir with a fixed test author and signing
// disabled, so the tests never depend on the machine's global git
// config.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir,
		"-c", "user.name=test",
		"-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// newRepo creates a git repo at dir containing the given files with a
// single initial commit.
func newRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	git(t, dir, "init")
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-m", "initial")
}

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

// addRepo creates a git repo under root named dirName with the given
// files, tracks it in d under the logical name name, and returns its
// full repo identity.
func addRepo(t *testing.T, d *db.DB, root, dirName, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, dirName)
	newRepo(t, dir, files)
	id, err := repos.Identity(dir, nil)
	if err != nil {
		t.Fatalf("repos.Identity(%s): %v", dirName, err)
	}
	if err := repos.Save(d, "test", []repos.Repo{{ID: id, Name: name, Path: dir, Role: "unknown"}}); err != nil {
		t.Fatalf("repos.Save(%s): %v", name, err)
	}
	return id
}

func loadRS(t *testing.T, d *db.DB) map[string]repos.Repo {
	t.Helper()
	rs, err := repos.Load(d)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	return rs
}

func tableCount(t *testing.T, d *db.DB, name string) int {
	t.Helper()
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM ` + name).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", name, err)
	}
	return n
}

// addEnds parses both ends and adds the edge, the way the CLI does.
func addEnds(t *testing.T, d *db.DB, rs map[string]repos.Repo, up, down, relation, note string) (edges.Edge, error) {
	t.Helper()
	u, err := edges.ParseEnd(up, rs)
	if err != nil {
		return edges.Edge{}, err
	}
	dn, err := edges.ParseEnd(down, rs)
	if err != nil {
		return edges.Edge{}, err
	}
	return edges.Add(d, rs, "user", edges.Edge{Up: u, Down: dn, Relation: relation, Note: note, SourceClass: "S1"}, now)
}

// fixtureRepos is the shared fixture: repo a produces a base image
// (Dockerfile, ARG BASE=1.2 on line 3) and repo b consumes it
// (Dockerfile, FROM on line 1); a also holds the files the bad-end
// cases point at (the tracked symlink, the tracked package directory).
func fixtureRepos(t *testing.T, d *db.DB) (root string, idA, idB string) {
	t.Helper()
	root = t.TempDir()
	idA = addRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile":    "# base\n# of the image\nARG BASE=1.2\nFROM $BASE\nRUN echo done\n",
		"two_base.txt":  "BASE=1\nother\nBASE=2\n",
		"target.txt":    "a plain file\n",
		"pkg/inner.txt": "inner file\n",
	})
	idB = addRepo(t, d, root, "b", "b", map[string]string{
		"Dockerfile": "FROM reg.example/base:1.2\nRUN echo hi\n",
	})
	// A tracked symlink: git stores the link itself, so the file is
	// tracked and only the open can see it is a symlink.
	dirA := filepath.Join(root, "a")
	if err := os.Symlink("target.txt", filepath.Join(dirA, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	git(t, dirA, "add", "-A")
	git(t, dirA, "commit", "-m", "link")
	return root, idA, idB
}

// TestAddBuildsEvidenceForBothEnds: a user-stated edge stores one
// repo_file evidence row per end — memorAI's own quote of the end's
// line (cleaned), the line number, the whole-file sha256 — and the
// edge row plus both evidence rows plus their audit events commit in
// one transaction (three events, design §3).
func TestAddBuildsEvidenceForBothEnds(t *testing.T) {
	d := newDB(t)
	_, idA, idB := fixtureRepos(t, d)
	rs := loadRS(t, d)

	got, err := addEnds(t, d, rs, "a:Dockerfile#BASE", "b:Dockerfile:1", "image", "b runs a's base image")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got.Status != "verified" || got.SourceClass != "S1" || got.Row <= 0 {
		t.Fatalf("stored edge = %+v, want verified S1 with a row", got)
	}
	if got.Up.Line != 3 {
		t.Fatalf("up line = %d, want 3 (the ARG BASE line)", got.Up.Line)
	}
	if got.Down.Line != 1 {
		t.Fatalf("down line = %d, want 1", got.Down.Line)
	}
	if got.Note != "b runs a's base image" {
		t.Fatalf("note = %q", got.Note)
	}
	if len(got.Evidence) != 2 {
		t.Fatalf("evidence = %d rows, want 2 (up first, then down)", len(got.Evidence))
	}
	// The fingerprint is the whole file's sha256, not the line's.
	fpA := sha256.Sum256([]byte("# base\n# of the image\nARG BASE=1.2\nFROM $BASE\nRUN echo done\n"))
	evA := got.Evidence[0]
	if evA.Kind != "repo_file" || evA.RepoID != idA || evA.RelPath != "Dockerfile" {
		t.Fatalf("up evidence locator = %+v, want repo_file %s Dockerfile", evA, idA)
	}
	if evA.LineStart != 3 || evA.LineEnd != 3 {
		t.Fatalf("up evidence lines = %d-%d, want 3-3", evA.LineStart, evA.LineEnd)
	}
	if evA.Quote != "ARG BASE=1.2" {
		t.Fatalf("up quote = %q, want the line memorAI read", evA.Quote)
	}
	if evA.Fingerprint != hex.EncodeToString(fpA[:]) {
		t.Fatalf("up fingerprint = %q, want the whole file's sha256", evA.Fingerprint)
	}
	if evA.Summary == "" || evA.ObservedAt == "" {
		t.Fatalf("up evidence missing summary or observed_at: %+v", evA)
	}
	evB := got.Evidence[1]
	if evB.Kind != "repo_file" || evB.RepoID != idB || evB.RelPath != "Dockerfile" {
		t.Fatalf("down evidence locator = %+v, want repo_file %s Dockerfile", evB, idB)
	}
	if evB.LineStart != 1 || evB.Quote != "FROM reg.example/base:1.2" {
		t.Fatalf("down evidence = %+v, want line 1 quoted", evB)
	}
	if evB.Fingerprint == "" {
		t.Fatal("down evidence has no fingerprint")
	}

	// The edge write's three events — edge plus two evidence —
	// committed in one transaction: the same timestamp, nothing
	// else in the write.
	rows, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if len(rows) != 5 {
		t.Fatalf("audit rows = %d, want 5 (two repo saves, one edge write of three events)", len(rows))
	}
	if !(rows[0].At == rows[1].At && rows[1].At == rows[2].At) {
		t.Fatal("the edge write's events carry different timestamps: not one transaction")
	}
	var edgeEv, evEv int
	for _, r := range rows[0:3] {
		switch r.Table {
		case "edges":
			edgeEv++
			if r.Op != "add" || r.Actor != "user" {
				t.Fatalf("edge audit event = op %q actor %q, want add by user", r.Op, r.Actor)
			}
			if !strings.Contains(r.After, `"relation":"image"`) {
				t.Fatalf("edge audit After = %s, want the edge row", r.After)
			}
		case "evidence":
			evEv++
		default:
			t.Fatalf("unexpected audit table %q in the edge write", r.Table)
		}
	}
	if edgeEv != 1 || evEv != 2 {
		t.Fatalf("audit events in the edge write: %d edge, %d evidence; want 1 and 2", edgeEv, evEv)
	}
}

// TestAddSupersedesSameKey: stating the same edge again (same
// seven-part key) supersedes the old verified row and stores the new
// one linked to it: Current shows one, the store keeps both
// (design §4).
func TestAddSupersedesSameKey(t *testing.T) {
	d := newDB(t)
	_, _, _ = fixtureRepos(t, d)
	rs := loadRS(t, d)

	first, err := addEnds(t, d, rs, "a:Dockerfile:3", "b:Dockerfile:1", "image", "first note")
	if err != nil {
		t.Fatalf("first Add: %v", err)
	}
	second, err := addEnds(t, d, rs, "a:Dockerfile:3", "b:Dockerfile:1", "image", "second note")
	if err != nil {
		t.Fatalf("second Add: %v", err)
	}
	if second.Row == first.Row {
		t.Fatalf("the second edge reused row %d: supersede stores a new row", first.Row)
	}
	cur, err := edges.Current(d)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(cur) != 1 || cur[0].Row != second.Row || cur[0].Note != "second note" {
		t.Fatalf("Current = %+v, want one edge, the second one", cur)
	}
	var s1, v1, s2, v2 string
	var sup1, sup2 int64
	err = d.SQL().QueryRow(`SELECT status, COALESCE(valid_to,''), COALESCE(supersedes,0) FROM edges WHERE row=?`, first.Row).
		Scan(&s1, &v1, &sup1)
	if err != nil {
		t.Fatalf("read first row: %v", err)
	}
	err = d.SQL().QueryRow(`SELECT status, COALESCE(valid_to,''), COALESCE(supersedes,0) FROM edges WHERE row=?`, second.Row).
		Scan(&s2, &v2, &sup2)
	if err != nil {
		t.Fatalf("read second row: %v", err)
	}
	if s1 != "superseded" || v1 == "" || sup1 != 0 {
		t.Fatalf("first row = %q valid_to %q supersedes %d, want superseded with a valid_to", s1, v1, sup1)
	}
	if s2 != "verified" || v2 != "" || sup2 != first.Row {
		t.Fatalf("second row = %q valid_to %q supersedes %d, want verified superseding %d", s2, v2, sup2, first.Row)
	}
	// The second write's four events — supersede, add, two evidence
	// — committed in one transaction: the same timestamp.
	rows, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if len(rows) != 9 {
		t.Fatalf("audit rows = %d, want 9 (two repo saves, three + four events)", len(rows))
	}
	if !(rows[0].At == rows[1].At && rows[1].At == rows[2].At && rows[2].At == rows[3].At) {
		t.Fatal("the second write's events carry different timestamps: not one transaction")
	}
	var edgeEv, evEv int
	ops := map[string]bool{}
	for _, r := range rows[0:4] {
		switch r.Table {
		case "edges":
			edgeEv++
			ops[r.Op] = true
		case "evidence":
			evEv++
		default:
			t.Fatalf("unexpected audit table %q in the second write", r.Table)
		}
	}
	if edgeEv != 2 || evEv != 2 || !ops["supersede"] || !ops["add"] {
		t.Fatalf("second write events: edge=%d evidence=%d ops=%v, want 2+2 with supersede and add", edgeEv, evEv, ops)
	}
}

// TestAddRefusesBadEnds: every bad end or bad relation is an error
// naming the input, and nothing is stored — not a row, not an
// evidence, not an audit event for the attempt.
func TestAddRefusesBadEnds(t *testing.T) {
	d := newDB(t)
	root, _, _ := fixtureRepos(t, d)
	// Two tracked repos sharing the logical name "dup": the name is
	// then ambiguous (ResolveRepo names it).
	addRepo(t, d, root, "dup-a", "dup", map[string]string{"Dockerfile": "FROM x\n"})
	addRepo(t, d, root, "dup-b", "dup", map[string]string{"Dockerfile": "FROM y\n"})
	// A file on disk the repo does not track.
	if err := os.WriteFile(filepath.Join(root, "a", "untracked.txt"), []byte("nope\n"), 0o644); err != nil {
		t.Fatalf("write untracked: %v", err)
	}
	// A tracked directory replaced by a symlink to a folder outside
	// the checkout: only the parent-component check sees through it.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "inner.txt"), []byte("inner file\n"), 0o644); err != nil {
		t.Fatalf("write outside inner: %v", err)
	}
	pkg := filepath.Join(root, "a", "pkg")
	if err := os.RemoveAll(pkg); err != nil {
		t.Fatalf("remove pkg: %v", err)
	}
	if err := os.Symlink(outside, pkg); err != nil {
		t.Fatalf("symlink pkg: %v", err)
	}

	cases := []struct {
		name, up, down, relation, note, want string
	}{
		{"unknown repo", "zz:Dockerfile:1", "b:Dockerfile:1", "image", "", "zz"},
		{"ambiguous name", "dup:Dockerfile:1", "b:Dockerfile:1", "image", "", "dup"},
		{"untracked file", "a:untracked.txt:1", "b:Dockerfile:1", "image", "", "untracked.txt"},
		{"path escapes the repo", "a:../x:1", "b:Dockerfile:1", "image", "", "../x"},
		{"symlinked file", "a:link:1", "b:Dockerfile:1", "image", "", "link"},
		{"file in a symlinked folder", "a:pkg/inner.txt:1", "b:Dockerfile:1", "image", "", "pkg/inner.txt"},
		{"setting not in the file", "a:Dockerfile#NOPE", "b:Dockerfile:1", "image", "", "NOPE"},
		{"setting on two lines without a line", "a:two_base.txt#BASE", "b:Dockerfile:1", "image", "", "BASE"},
		{"file end with neither line nor setting", "a:Dockerfile", "b:Dockerfile:1", "image", "", "Dockerfile"},
		{"bad relation", "a:Dockerfile:3", "b:Dockerfile:1", "foo", "", "foo"},
		{"whole-repo end on an image edge", "a:", "b:Dockerfile:1", "image", "", "a:"},
		{"whole-repo template edge without a note", "a:", "b:", "template", "", "a:"},
	}
	for _, c := range cases {
		_, err := addEnds(t, d, loadRS(t, d), c.up, c.down, c.relation, c.note)
		if err == nil {
			t.Fatalf("%s: Add succeeded, want an error", c.name)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: error %q does not name %q", c.name, err.Error(), c.want)
		}
	}
	if n := tableCount(t, d, "edges"); n != 0 {
		t.Fatalf("%d edge rows stored after the refusals, want 0", n)
	}
	if n := tableCount(t, d, "evidence"); n != 0 {
		t.Fatalf("%d evidence rows stored after the refusals, want 0", n)
	}
	// The refusals wrote nothing: only the two fixture repo saves
	// (plus the two dup saves) are in the audit.
	if n := tableCount(t, d, "audit"); n != 4 {
		t.Fatalf("audit rows = %d after the refusals, want 4 (repo saves only)", n)
	}
}

// TestResolveRepo: the full identity, the logical name and a unique
// id prefix (8+ hex) all resolve; two repos that share the hex part
// and differ only in the -name suffix resolve by full ID and by
// name, and their shared hex prefix is refused as ambiguous.
func TestResolveRepo(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idA := addRepo(t, d, root, "a", "a", map[string]string{"Dockerfile": "FROM x\n"})
	addRepo(t, d, root, "b", "b", map[string]string{"Dockerfile": "FROM y\n"})

	// Two checkouts of the same root commit, named: the IDs share
	// the hex part and differ in the -name suffix.
	x := filepath.Join(root, "x")
	newRepo(t, x, map[string]string{"Dockerfile": "FROM t\n"})
	rootID := git(t, x, "rev-list", "--max-parents=0", "HEAD")
	y := filepath.Join(root, "y")
	cmd := exec.Command("cp", "-R", x, y)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cp: %v: %s", err, out)
	}
	names := map[string]string{x: "x", y: "y"}
	idX, err := repos.Identity(x, names)
	if err != nil {
		t.Fatalf("Identity x: %v", err)
	}
	idY, err := repos.Identity(y, names)
	if err != nil {
		t.Fatalf("Identity y: %v", err)
	}
	if !strings.HasPrefix(idX, rootID+"-") || !strings.HasPrefix(idY, rootID+"-") {
		t.Fatalf("twin ids %q %q, want both rooted at %s with a -name suffix", idX, idY, rootID)
	}
	if err := repos.Save(d, "test", []repos.Repo{
		{ID: idX, Name: "x", Path: x, Role: "unknown"},
		{ID: idY, Name: "y", Path: y, Role: "unknown"},
	}); err != nil {
		t.Fatalf("repos.Save twins: %v", err)
	}
	rs := loadRS(t, d)

	if got, err := edges.ResolveRepo(idA, rs); err != nil || got.ID != idA {
		t.Fatalf("ResolveRepo(full id) = %+v, %v", got, err)
	}
	if got, err := edges.ResolveRepo("a", rs); err != nil || got.ID != idA {
		t.Fatalf("ResolveRepo(name) = %+v, %v", got, err)
	}
	if got, err := edges.ResolveRepo(idA[:10], rs); err != nil || got.ID != idA {
		t.Fatalf("ResolveRepo(unique prefix) = %+v, %v", got, err)
	}
	if got, err := edges.ResolveRepo(idX, rs); err != nil || got.ID != idX {
		t.Fatalf("ResolveRepo(twin full id) = %+v, %v", got, err)
	}
	if got, err := edges.ResolveRepo("y", rs); err != nil || got.ID != idY {
		t.Fatalf("ResolveRepo(twin name) = %+v, %v", got, err)
	}
	if _, err := edges.ResolveRepo(rootID[:8], rs); err == nil {
		t.Fatal("ResolveRepo(shared prefix) succeeded, want ambiguous")
	}
	if _, err := edges.ResolveRepo("nope", rs); err == nil {
		t.Fatal("ResolveRepo(unknown) succeeded, want an error")
	}
	if _, err := edges.ResolveRepo(idA[:4], rs); err == nil {
		t.Fatal("ResolveRepo(short prefix) succeeded, want an error: four hex is under the eight floor")
	}
}

// TestTemplateEdgeWholeRepo: a whole-repo template edge (a: -> b:)
// stores two statement evidence rows holding the cleaned note — the
// user's statement is the only evidence a whole-repo end has.
func TestTemplateEdgeWholeRepo(t *testing.T) {
	d := newDB(t)
	_, idA, idB := fixtureRepos(t, d)
	rs := loadRS(t, d)

	got, err := addEnds(t, d, rs, "a:", "b:", "template", "b copies a's layout and should follow it")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got.Up.Path != "" || got.Down.Path != "" {
		t.Fatalf("stored ends = %s, %s; want whole repos", got.Up.String(rs), got.Down.String(rs))
	}
	if len(got.Evidence) != 2 {
		t.Fatalf("evidence = %d rows, want 2", len(got.Evidence))
	}
	for i, wantRepo := range []string{idA, idB} {
		ev := got.Evidence[i]
		if ev.Kind != "statement" {
			t.Fatalf("evidence %d kind = %q, want statement", i, ev.Kind)
		}
		if ev.RepoID != wantRepo {
			t.Fatalf("evidence %d repo = %q, want %q", i, ev.RepoID, wantRepo)
		}
		if ev.Quote != "b copies a's layout and should follow it" {
			t.Fatalf("evidence %d quote = %q, want the cleaned note", i, ev.Quote)
		}
		if ev.Summary == "" {
			t.Fatalf("evidence %d has no summary", i)
		}
	}
	cur, err := edges.Current(d)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(cur) != 1 || cur[0].Relation != "template" {
		t.Fatalf("Current = %+v, want the template edge", cur)
	}
}

// TestRetract: retraction needs a reason; with one, the edge leaves
// Current and the row stays, retracted with the reason (design §4).
func TestRetract(t *testing.T) {
	d := newDB(t)
	_, _, _ = fixtureRepos(t, d)
	rs := loadRS(t, d)
	got, err := addEnds(t, d, rs, "a:Dockerfile:3", "b:Dockerfile:1", "image", "b runs a")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := edges.Retract(d, "user", got.Row, "", now); err == nil {
		t.Fatal("Retract without a reason succeeded, want an error")
	}
	if err := edges.Retract(d, "user", 999, "a reason", now); err == nil {
		t.Fatal("Retract of a missing row succeeded, want an error")
	}
	if err := edges.Retract(d, "user", got.Row, "no longer built from a", now); err != nil {
		t.Fatalf("Retract: %v", err)
	}
	cur, err := edges.Current(d)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(cur) != 0 {
		t.Fatalf("Current = %+v after retraction, want none", cur)
	}
	var status, reason, validTo string
	err = d.SQL().QueryRow(`SELECT status, COALESCE(reason,''), COALESCE(valid_to,'') FROM edges WHERE row=?`, got.Row).
		Scan(&status, &reason, &validTo)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if status != "retracted" || reason != "no longer built from a" || validTo == "" {
		t.Fatalf("row = %q reason %q valid_to %q, want retracted with the reason", status, reason, validTo)
	}
	if err := edges.Retract(d, "user", got.Row, "again", now); err == nil {
		t.Fatal("Retracting a retracted edge succeeded, want an error")
	}
}

// TestEdgeQuoteCleaned: a secret token on the end's line stays in the
// repo file (memorAI never writes there) but never in the stored
// quote: memorAI quotes the line through secrets.Clean, and the
// line's other words survive.
func TestEdgeQuoteCleaned(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// Built at runtime by concatenation: the committed source must
	// not carry a credential-shaped literal.
	canary := "AKIA" + strings.Repeat("Q", 16)
	addRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile": "ARG BASE=1.2 TOKEN=" + canary + "\nFROM $BASE\n",
	})
	addRepo(t, d, root, "b", "b", map[string]string{
		"Dockerfile": "FROM reg.example/base:1.2\n",
	})
	rs := loadRS(t, d)

	got, err := addEnds(t, d, rs, "a:Dockerfile:1", "b:Dockerfile:1", "image", "")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	quote := got.Evidence[0].Quote
	if strings.Contains(quote, canary) {
		t.Fatalf("stored quote carries the canary: %q", quote)
	}
	if !strings.Contains(quote, "ARG BASE=1.2") {
		t.Fatalf("stored quote lost the line's other words: %q", quote)
	}
	// The repo file is untouched: the canary is still on disk.
	raw, err := os.ReadFile(filepath.Join(root, "a", "Dockerfile"))
	if err != nil {
		t.Fatalf("read repo file: %v", err)
	}
	if !strings.Contains(string(raw), canary) {
		t.Fatal("the repo file lost the canary: memorAI wrote in the repo")
	}
	// The fingerprint covers the raw file, canary included.
	fp := sha256.Sum256(raw)
	if got.Evidence[0].Fingerprint != hex.EncodeToString(fp[:]) {
		t.Fatal("fingerprint is not the raw file's sha256")
	}
}

// TestParseEndRefusesSecretSetting: the setting after # is a key
// name, not free text — a pasted assignment carrying a token is
// refused before anything is read or stored, and the error names the
// problem without echoing the refused text (it would carry the
// secret to the terminal).
func TestParseEndRefusesSecretSetting(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	addRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile": "ARG BASE=1.2\nARG OTHER=2\nFROM $BASE\n",
	})
	rs := loadRS(t, d)

	// Built at runtime by concatenation: the committed source must
	// not carry a credential-shaped literal.
	token := "ghp_" + "Zq5" + "Zq5" + "Zq5" + "Zq5" + "Zq5" + "Zq5" +
		"Zq5" + "Zq5" + "Zq5" + "Zq5" + "Zq5" + "Zq5"

	_, err := edges.ParseEnd("a:Dockerfile:3#"+token, rs)
	if err == nil {
		t.Fatal("ParseEnd accepted a setting that carries a secret, want an error")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("refusal error echoes the refused setting: %q", err)
	}
	if !strings.Contains(err.Error(), "not a key name") {
		t.Fatalf("refusal error = %q, want it to say the setting is not a key name", err)
	}

	// The same refusal on the add path: nothing is stored — no
	// edge, no evidence, no audit row for the attempt.
	_, err = addEnds(t, d, rs, "a:Dockerfile:3#"+token, "a:Dockerfile:1", "setting", "")
	if err == nil {
		t.Fatal("Add with a secret setting succeeded, want an error")
	}
	if n := tableCount(t, d, "edges"); n != 0 {
		t.Fatalf("%d edge rows stored, want 0", n)
	}
	if n := tableCount(t, d, "evidence"); n != 0 {
		t.Fatalf("%d evidence rows stored, want 0", n)
	}
	if n := tableCount(t, d, "audit"); n != 1 {
		t.Fatalf("audit rows = %d after the refusal, want 1 (the repo save only)", n)
	}
}

// TestParseEndChecksSettingFirst (Codex re-review): the #selector is
// checked before any other part of the end is validated — an end
// that also fails a path check is refused with the selector's
// non-echoing error, never with a path error that prints the whole
// end (and with it the pasted secret in the selector). An empty
// selector is refused too: the # says a setting follows, and nothing
// after it is not a key name.
func TestParseEndChecksSettingFirst(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	addRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile": "FROM x\n",
	})
	rs := loadRS(t, d)

	// Built at runtime by concatenation: the committed source must
	// not carry a credential-shaped literal.
	selector := "TOKEN=" + "demo1234"

	// An absolute path AND a secret selector: the refusal is the
	// selector's (checked first), and it must not echo the end.
	_, err := edges.ParseEnd("a:/Dockerfile:1#"+selector, rs)
	if err == nil {
		t.Fatal("ParseEnd accepted an absolute path with a secret selector, want an error")
	}
	if strings.Contains(err.Error(), "demo1234") {
		t.Fatalf("refusal error echoes the secret: %q", err)
	}
	if !strings.Contains(err.Error(), "not a key name") {
		t.Fatalf("refusal error = %q, want the selector refusal (checked before the path)", err)
	}

	// The empty repo part AND a secret selector: the refusal is the
	// selector's (checked before the repo), and it must not echo the
	// end.
	_, err = edges.ParseEnd(":Dockerfile:1#"+selector, rs)
	if err == nil {
		t.Fatal("ParseEnd accepted an empty repo part with a secret selector, want an error")
	}
	if strings.Contains(err.Error(), "demo1234") {
		t.Fatalf("refusal error echoes the secret: %q", err)
	}
	if !strings.Contains(err.Error(), "not a key name") {
		t.Fatalf("empty-repo error = %q, want the selector refusal (checked before the repo)", err)
	}

	// The empty selector: nothing after the # is not a key name.
	_, err = edges.ParseEnd("a:Dockerfile:1#", rs)
	if err == nil {
		t.Fatal("ParseEnd accepted an empty selector, want an error")
	}
	if !strings.Contains(err.Error(), "not a key name") {
		t.Fatalf("empty-selector error = %q, want the selector refusal", err)
	}
}

// TestSettingIgnoresBareArgRedeclare: inside a stage, a global arg is
// re-declared with a bare "ARG V" (no =) to bring the value in; that
// line is not a set of V, so the end #V resolves to the ARG V=1
// line, not to the two-line ambiguity.
func TestSettingIgnoresBareArgRedeclare(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	addRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile": "ARG V=1\nFROM x:${V}\nARG V\n",
	})
	rs := loadRS(t, d)

	got, err := addEnds(t, d, rs, "a:Dockerfile#V", "a:Dockerfile:2", "setting", "x uses V")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got.Up.Line != 1 {
		t.Fatalf("up line = %d, want 1 (the ARG V=1 line: the bare ARG V re-declaration is not a set)", got.Up.Line)
	}
	if got.Evidence[0].Quote != "ARG V=1" {
		t.Fatalf("up quote = %q, want the ARG V=1 line", got.Evidence[0].Quote)
	}
}
