package repos

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/StefVanG/memorai/internal/db"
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

// newRepo creates a git repo at dir containing the given files and
// returns its root commit hash.
func newRepo(t *testing.T, dir string, files map[string]string) string {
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
	return git(t, dir, "rev-parse", "HEAD")
}

func TestIdentityIgnoresGitDir(t *testing.T) {
	// Two repos with different root commits, so a git run that looks
	// into the wrong git directory resolves a different identity.
	aDir := t.TempDir()
	idA := newRepo(t, aDir, map[string]string{"a.txt": "a"})
	bDir := t.TempDir()
	idB := newRepo(t, bDir, map[string]string{"b.txt": "b"})
	if idA == idB {
		t.Fatal("the two test repos share a root commit; the test needs different identities")
	}
	want, err := Identity(aDir, nil)
	if err != nil {
		t.Fatalf("Identity(a): %v", err)
	}
	// An inherited GIT_DIR points at the other repo's git directory;
	// the identity must still be the one of the checkout named.
	t.Setenv("GIT_DIR", filepath.Join(bDir, ".git"))
	got, err := Identity(aDir, nil)
	if err != nil {
		t.Fatalf("Identity(a) with GIT_DIR set: %v", err)
	}
	if got != want {
		t.Errorf("Identity(a) with GIT_DIR set = %q, want %q: the git run must not inherit the caller's environment", got, want)
	}
}

func TestScanFindsReposAndSkipsSymlinks(t *testing.T) {
	root := t.TempDir()
	idA := newRepo(t, filepath.Join(root, "a"), map[string]string{"a.txt": "a"})
	idB := newRepo(t, filepath.Join(root, "nested", "b"), map[string]string{"b.txt": "b"})
	// Directory symlink inside repo a. The walker must not follow it:
	// b is already discovered via nested/b, and following the symlink
	// would report b under the wrong path (a/link).
	if err := os.Symlink("../nested/b", filepath.Join(root, "a", "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	empty := filepath.Join(root, "c")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatalf("mkdir c: %v", err)
	}
	git(t, empty, "init")

	repos, errs := Scan([]string{root}, nil, nil)

	if len(repos) != 2 {
		t.Fatalf("Scan returned %d repos, want 2: %+v", len(repos), repos)
	}
	ids := map[string]bool{repos[0].ID: true, repos[1].ID: true}
	if !ids[idA] || !ids[idB] {
		t.Errorf("Scan IDs = %v, want %v and %v", repos, idA, idB)
	}
	paths := map[string]bool{repos[0].Path: true, repos[1].Path: true}
	for _, want := range []string{
		filepath.Join(root, "a"),
		filepath.Join(root, "nested", "b"),
	} {
		if !paths[want] {
			t.Errorf("Scan paths = %v, want %s among them", paths, want)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("Scan returned %d errors, want 1 (repo c without commits): %v", len(errs), errs)
	}
	if !strings.Contains(errs[0].Error(), empty) {
		t.Errorf("error %q does not refer to repo %s", errs[0], empty)
	}
}

// TestScanFindsNestedRepos: repos nested inside a repo are found too —
// the walk keeps descending after it records a repo, so a root that
// itself holds independent repos (not submodules) reports all of
// them. The walk never enters a .git directory: a repo buried inside
// one is neither returned nor reported.
func TestScanFindsNestedRepos(t *testing.T) {
	root := t.TempDir()
	outer := filepath.Join(root, "outer")
	idOuter := newRepo(t, outer, map[string]string{"top.txt": "top"})
	inner1 := filepath.Join(outer, "a", "inner1")
	idInner1 := newRepo(t, inner1, map[string]string{"in1.txt": "one"})
	inner2 := filepath.Join(outer, "b", "c", "inner2")
	idInner2 := newRepo(t, inner2, map[string]string{"in2.txt": "two"})
	// A repo inside the outer's .git: if the walk ever entered .git,
	// this one would surface as a no-commits error — it must not.
	ghost := filepath.Join(outer, ".git", "ghost")
	if err := os.MkdirAll(ghost, 0o755); err != nil {
		t.Fatalf("mkdir ghost: %v", err)
	}
	git(t, ghost, "init")

	repos, errs := Scan([]string{root}, nil, nil)
	if len(errs) != 0 {
		t.Fatalf("Scan returned %d errors, want 0 (nothing under a .git is visited): %v", len(errs), errs)
	}
	if len(repos) != 3 {
		t.Fatalf("Scan returned %d repos, want 3 (outer plus the two nested): %+v", len(repos), repos)
	}
	got := map[string]string{}
	for _, r := range repos {
		got[r.ID] = r.Path
	}
	for id, want := range map[string]string{idOuter: outer, idInner1: inner1, idInner2: inner2} {
		if got[id] != want {
			t.Errorf("repo %s at %q, want %q", id, got[id], want)
		}
	}
	// No returned repo may live under a .git directory.
	for _, r := range repos {
		if strings.Contains(r.Path, string(filepath.Separator)+".git"+string(filepath.Separator)) {
			t.Errorf("repo %q lives under a .git directory", r.Path)
		}
	}
}

// TestScanSkipsWorktrees: a linked worktree is the same repo as its
// main checkout, not a duplicate: its .git entry is a regular file
// reading "gitdir: <main>/.git/worktrees/<name>", and the scan skips
// the directory and its subtree with no error. A submodule's .git
// file points into .git/modules/ instead of /worktrees/, so it stays
// a repo (the check is on the gitdir target, not the file's presence).
func TestScanSkipsWorktrees(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "app")
	id := newRepo(t, app, map[string]string{"a.txt": "a"})
	// A linked worktree inside the repo: git worktree add makes
	// .worktrees/w with a .git file pointing into .git/worktrees/.
	git(t, app, "worktree", "add", ".worktrees/w")

	repos, errs := Scan([]string{root}, nil, nil)
	if len(errs) != 0 {
		t.Fatalf("Scan returned %d errors, want 0 (a worktree is the main repo, not a duplicate): %v", len(errs), errs)
	}
	if len(repos) != 1 {
		t.Fatalf("Scan returned %d repos, want 1 (the main checkout): %+v", len(repos), repos)
	}
	if repos[0].ID != id {
		t.Errorf("Scan ID = %s, want %s (the main checkout)", repos[0].ID, id)
	}
	if repos[0].Path != app {
		t.Errorf("Scan path = %q, want %q", repos[0].Path, app)
	}
}

// TestScanSkipList: skip is a list of folders the scan must not enter
// (LoadConfig has already expanded their ~): a repo under a skipped
// folder is not returned, neither is a repo whose path equals a skip
// entry, and the match compares whole path components — skipping
// /a/b skips /a/b/c but not /a/bc. Skipping never errors.
func TestScanSkipList(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "b", "inner")
	newRepo(t, inside, map[string]string{"i.txt": "i"})
	exact := filepath.Join(root, "exact")
	newRepo(t, exact, map[string]string{"e.txt": "e"})
	sibling := newRepo(t, filepath.Join(root, "bc", "repo"), map[string]string{"s.txt": "s"})

	repos, errs := Scan([]string{root}, []string{filepath.Join(root, "b"), exact}, nil)
	if len(errs) != 0 {
		t.Fatalf("Scan returned %d errors, want 0 (a skipped folder is not an error): %v", len(errs), errs)
	}
	if len(repos) != 1 {
		t.Fatalf("Scan returned %d repos, want 1 (only %s; %s and %s are skipped): %+v",
			len(repos), filepath.Join(root, "bc", "repo"), inside, exact, repos)
	}
	if repos[0].ID != sibling {
		t.Errorf("Scan ID = %s, want %s (skipping /a/b must not skip /a/bc: whole components)", repos[0].ID, sibling)
	}
	if repos[0].Path != filepath.Join(root, "bc", "repo") {
		t.Errorf("Scan path = %q, want %q", repos[0].Path, filepath.Join(root, "bc", "repo"))
	}
}

// TestScanNoCommitRepoOneLine: a repo with no commits is one line of
// scan error — "<path> has no commits yet; skipped", the text the CLI
// prints under its memorai: prefix — not git's multi-line
// "ambiguous argument 'HEAD'" output.
func TestScanNoCommitRepoOneLine(t *testing.T) {
	root := t.TempDir()
	empty := filepath.Join(root, "fresh")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatalf("mkdir fresh: %v", err)
	}
	git(t, empty, "init")

	repos, errs := Scan([]string{root}, nil, nil)
	if len(repos) != 0 {
		t.Fatalf("Scan returned %d repos, want 0: %+v", len(repos), repos)
	}
	if len(errs) != 1 {
		t.Fatalf("Scan returned %d errors, want 1: %v", len(errs), errs)
	}
	want := empty + " has no commits yet; skipped"
	if errs[0].Error() != want {
		t.Errorf("Scan error = %q, want %q", errs[0].Error(), want)
	}
	if strings.Contains(errs[0].Error(), "\n") {
		t.Errorf("Scan error has more than one line: %q", errs[0].Error())
	}
}

func TestSaveKeepsRoleAndFollowsMove(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	p1 := filepath.Join(root, "app")
	id := newRepo(t, p1, map[string]string{"main.go": "package main"})

	rs, errs := Scan([]string{root}, nil, nil)
	if len(rs) != 1 || len(errs) != 0 {
		t.Fatalf("Scan = %d repos, %d errs, want 1 repo, 0 errs: %+v %v", len(rs), len(errs), rs, errs)
	}
	if err := Save(d, "cli", rs); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := SetRole(d, "cli", p1, "image"); err != nil {
		t.Fatalf("SetRole: %v", err)
	}

	p2 := filepath.Join(root, "app-moved")
	if err := os.Rename(p1, p2); err != nil {
		t.Fatalf("rename: %v", err)
	}
	rs2, errs2 := Scan([]string{root}, nil, nil)
	if len(rs2) != 1 || len(errs2) != 0 {
		t.Fatalf("rescan = %d repos, %d errs, want 1, 0", len(rs2), len(errs2))
	}
	if rs2[0].ID != id {
		t.Fatalf("rescan ID = %s, want %s (same repo after move)", rs2[0].ID, id)
	}
	if err := Save(d, "cli", rs2); err != nil {
		t.Fatalf("Save after move: %v", err)
	}

	loaded, err := Load(d)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	r := loaded[id]
	if r.Path != p2 {
		t.Errorf("Path = %q, want %q (moved repo keeps its record with the new path)", r.Path, p2)
	}
	if r.Role != "image" {
		t.Errorf("Role = %q, want %q (previously assigned role must survive a rescan)", r.Role, "image")
	}
}

// TestSaveKeepsNameAndRoleWhenRepoMoves: a repo that moves (same ID,
// new path) keeps the name given at first sight and the role assigned
// before: records follow the identity, not the location (design §4).
func TestSaveKeepsNameAndRoleWhenRepoMoves(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	id := strings.Repeat("a", 40)
	pA := filepath.Join(root, "alpha-service")
	if err := Save(d, "cli", []Repo{{ID: id, Path: pA, Role: "docs"}}); err != nil {
		t.Fatalf("Save at A: %v", err)
	}
	// A rescan after the move discovers the same ID under a new path
	// and the default role.
	pB := filepath.Join(root, "alpha-service-moved")
	if err := Save(d, "cli", []Repo{{ID: id, Path: pB, Role: "unknown"}}); err != nil {
		t.Fatalf("Save at B: %v", err)
	}

	loaded, err := Load(d)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	r := loaded[id]
	if r.Path != pB {
		t.Errorf("Path = %q, want %q (the moved location)", r.Path, pB)
	}
	if r.Role != "docs" {
		t.Errorf("Role = %q, want %q (kept from first sight)", r.Role, "docs")
	}
	if r.Name != "alpha-service" {
		t.Errorf("Name = %q, want %q (base name of the path at first sight)", r.Name, "alpha-service")
	}
}

func TestScanStripsRemoteCredentials(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a")
	newRepo(t, p, map[string]string{"a.txt": "a"})
	// Built at runtime so the source line itself matches no rule: the
	// quote before "://" keeps the url_credentials pattern from
	// reaching across the seam.
	git(t, p, "remote", "add", "origin", "https"+"://someone:abc123secret@example.invalid/x.git")

	repos, errs := Scan([]string{root}, nil, nil)
	if len(repos) != 1 || len(errs) != 0 {
		t.Fatalf("Scan = %d repos, %d errs, want 1 repo, 0 errs: %+v %v", len(repos), len(errs), repos, errs)
	}
	if repos[0].Remote != "https://example.invalid/x.git" {
		t.Errorf("Remote = %q, want %q (userinfo must never reach the data home)",
			repos[0].Remote, "https://example.invalid/x.git")
	}
}

func TestCleanRemoteFailsClosed(t *testing.T) {
	// %zz is an invalid percent escape, so url.Parse fails; a URL with
	// a scheme that does not parse is untrusted and must not be
	// echoed back.
	// Built at runtime so the source line itself matches no rule.
	if got := cleanRemote("https://user:" + "secret@host/%zz"); got != "" {
		t.Errorf("cleanRemote = %q, want \"\" for an unparseable URL containing '@'", got)
	}
	// Unparseable without '@': fails closed too — a URL that cannot be
	// parsed cannot be proven credential-free.
	if got := cleanRemote("https://host/%zz"); got != "" {
		t.Errorf("cleanRemote = %q, want \"\" for an unparseable URL", got)
	}
	// A parseable URL still loses its userinfo.
	if got := cleanRemote("https://user:" + "secret@host/x.git"); got != "https://host/x.git" {
		t.Errorf("cleanRemote = %q, want the URL without userinfo", got)
	}
	// scp-style remotes have no scheme and pass through unchanged.
	if got := cleanRemote("git@github.com:org/repo.git"); got != "git@github.com:org/repo.git" {
		t.Errorf("cleanRemote = %q, want the scp-style remote unchanged", got)
	}
	// A local path passes through unchanged.
	if got := cleanRemote("/srv/git/repo.git"); got != "/srv/git/repo.git" {
		t.Errorf("cleanRemote = %q, want the local path unchanged", got)
	}
	// A token embedded in a scheme-less remote fails closed.
	if got := cleanRemote("ghp_" + strings.Repeat("a", 36) + "@github.com:org/repo.git"); got != "" {
		t.Errorf("cleanRemote = %q, want \"\" for a remote containing a token", got)
	}
}

// TestScanDropsRemoteQueryAndFragment: a remote URL with a scheme
// loses its query, force-query and fragment as well as its userinfo —
// a ?token=... in an origin URL is a credential, and a secret that
// survives the cleanup (in the host or path) fails the remote to "".
func TestScanDropsRemoteQueryAndFragment(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a")
	newRepo(t, p, map[string]string{"a.txt": "a"})
	// Built at runtime so the source line itself matches no rule.
	token := "abcdef" + "123456"
	git(t, p, "remote", "add", "origin", "https://host/org/repo.git?token="+token)

	repos, errs := Scan([]string{root}, nil, nil)
	if len(repos) != 1 || len(errs) != 0 {
		t.Fatalf("Scan = %d repos, %d errs, want 1 repo, 0 errs: %+v %v", len(repos), len(errs), repos, errs)
	}
	if repos[0].Remote != "https://host/org/repo.git" {
		t.Errorf("Remote = %q, want %q (a remote's query is credential material and never reaches the data home)",
			repos[0].Remote, "https://host/org/repo.git")
	}
	if strings.Contains(repos[0].Remote, token) {
		t.Errorf("Remote = %q carries the token", repos[0].Remote)
	}
	// A secret that survives the query/fragment/userinfo cleanup
	// (it sits in the path) cannot be proven credential-free: "".
	if got := cleanRemote("https://host/token=" + token + "/repo.git"); got != "" {
		t.Errorf("cleanRemote = %q, want \"\" for a remote that still matches a secret pattern", got)
	}
	// A fragment-only URL keeps nothing of its fragment.
	if got := cleanRemote("https://host/org/repo.git#ref=spec"); got != "https://host/org/repo.git" {
		t.Errorf("cleanRemote = %q, want the URL without its fragment", got)
	}
}

// TestSetRoleConcurrentAuditChains: N goroutines (two *db.DB on one
// file, like two memorai processes) each SetRole the same repo to a
// distinct role. The audit Before of each set-role event must be the
// row as it stood when that change committed — with the old row read
// inside the write transaction, the events chain: every Before role
// equals the previous event's After role, and the final role is the
// last event's After role. A read outside the transaction let two
// writers read the same old role, so the second event recorded a
// Before that was never current.
func TestSetRoleConcurrentAuditChains(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memorai.db")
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

	id := strings.Repeat("b", 40)
	if err := Save(ds[0], "cli", []Repo{{ID: id, Name: "app", Path: "/srv/app", Role: "unknown"}}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	roles := []string{"docs", "service", "image", "site", "tooling", "host-config"}
	const n = 12
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = SetRole(ds[i%2], "cli", "/srv/app", roles[i%len(roles)])
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent SetRole %d failed (want all serialized, none failing): %v", i, err)
		}
	}

	rows, err := ds[0].SQL().Query(
		`SELECT before, after FROM audit WHERE tbl='repos' AND op='set-role' AND record_id=? ORDER BY id`, id)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	defer rows.Close()
	type roleJSON struct {
		Role string `json:"role"`
	}
	var prevAfter string
	sawFirst := false
	events := 0
	for rows.Next() {
		var before, after string
		if err := rows.Scan(&before, &after); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		var b, a roleJSON
		if err := json.Unmarshal([]byte(before), &b); err != nil {
			t.Fatalf("unmarshal before %q: %v", before, err)
		}
		if err := json.Unmarshal([]byte(after), &a); err != nil {
			t.Fatalf("unmarshal after %q: %v", after, err)
		}
		if !sawFirst {
			// The first set-role starts from the saved role.
			if b.Role != "unknown" {
				t.Errorf("first event Before role = %q, want \"unknown\" (the saved role)", b.Role)
			}
			sawFirst = true
		} else if b.Role != prevAfter {
			t.Errorf("event %d Before role = %q, want %q (the previous event's After role)", events, b.Role, prevAfter)
		}
		prevAfter = a.Role
		events++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("audit rows: %v", err)
	}
	if events != n {
		t.Fatalf("audit has %d set-role events, want %d (every concurrent SetRole commits one)", events, n)
	}
	// The stored role is what the last event recorded as After.
	loaded, err := Load(ds[0])
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if r := loaded[id]; r.Role != prevAfter {
		t.Errorf("stored role = %q, want %q (the last committed change)", r.Role, prevAfter)
	}
}

func TestScanReportsDuplicateClone(t *testing.T) {
	root := t.TempDir()
	newRepo(t, filepath.Join(root, "a"), map[string]string{"a.txt": "a"})
	git(t, root, "clone", filepath.Join(root, "a"), filepath.Join(root, "a2"))

	repos, errs := Scan([]string{root}, nil, nil)
	if len(repos) != 1 {
		t.Fatalf("Scan returned %d repos, want 1 (duplicates keep the first): %+v", len(repos), repos)
	}
	var dup string
	for i := range errs {
		if strings.Contains(errs[i].Error(), "duplicate root commit") {
			dup = errs[i].Error()
		}
	}
	if dup == "" {
		t.Fatalf("Scan returned no duplicate-root-commit error: %v", errs)
	}
	for _, want := range []string{filepath.Join(root, "a"), filepath.Join(root, "a2")} {
		if !strings.Contains(dup, want) {
			t.Errorf("duplicate error %q does not refer to %s", dup, want)
		}
	}
}

// TestIdentityPlainAndNamed: the identity of a repo at path is its
// root commit, plus the -<name> suffix when the repo's top folder is
// named in names (the config's repo_names, already ~-expanded): two
// clones sharing a root commit are the same identity without names,
// and separate projects when one clone is named. The top-folder
// match resolves symlinks on both sides, so a key written through
// the resolved path (macOS /private/tmp against /tmp) still matches.
func TestIdentityPlainAndNamed(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a")
	id := newRepo(t, a, map[string]string{"a.txt": "a"})
	b := filepath.Join(root, "b")
	git(t, root, "clone", a, b)

	for _, p := range []string{a, b} {
		got, err := Identity(p, nil)
		if err != nil {
			t.Fatalf("Identity(%s, nil): %v", p, err)
		}
		if got != id {
			t.Errorf("Identity(%s, nil) = %s, want %s (no names: the plain root commit)", p, got, id)
		}
	}

	names := map[string]string{b: "starter"}
	gotA, err := Identity(a, names)
	if err != nil {
		t.Fatalf("Identity(a, names): %v", err)
	}
	if gotA != id {
		t.Errorf("Identity(a, names) = %s, want %s (the unnamed clone keeps the root commit)", gotA, id)
	}
	gotB, err := Identity(b, names)
	if err != nil {
		t.Fatalf("Identity(b, names): %v", err)
	}
	if gotB != id+"-starter" {
		t.Errorf("Identity(b, names) = %s, want %s (the named clone gets the -name suffix)", gotB, id+"-starter")
	}

	// The key is the resolved path, the repo is seen through the
	// symlinked one: the comparison must match on both sides.
	resolved, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	names = map[string]string{resolved: "starter"}
	gotB, err = Identity(b, names)
	if err != nil {
		t.Fatalf("Identity(b, resolved names): %v", err)
	}
	if gotB != id+"-starter" {
		t.Errorf("Identity(b, resolved names) = %s, want %s (symlinks resolved on both sides)", gotB, id+"-starter")
	}
}

// TestScanNamedDuplicateIsNotDuplicate: two clones sharing a root
// commit scan as one repo plus a duplicate error until repo_names
// gives one of them a name — then both are returned, no error.
func TestScanNamedDuplicateIsNotDuplicate(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a")
	id := newRepo(t, a, map[string]string{"a.txt": "a"})
	b := filepath.Join(root, "b")
	git(t, root, "clone", a, b)

	names := map[string]string{b: "starter"}
	repos, errs := Scan([]string{root}, nil, names)
	if len(errs) != 0 {
		t.Fatalf("Scan with names returned %d errors, want 0 (named clones are separate projects): %v", len(errs), errs)
	}
	if len(repos) != 2 {
		t.Fatalf("Scan with names returned %d repos, want 2 (both clones): %+v", len(repos), repos)
	}
	byID := map[string]string{}
	for _, r := range repos {
		byID[r.ID] = r.Path
	}
	if byID[id] != a {
		t.Errorf("repo %s at %q, want %s (the unnamed clone)", id, byID[id], a)
	}
	if byID[id+"-starter"] != b {
		t.Errorf("repo %s-starter at %q, want %s (the named clone)", id, byID[id+"-starter"], b)
	}
}

func TestRootIDDeterministicWithTwoRoots(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "two-roots")
	newRepo(t, dir, map[string]string{"a.txt": "alpha"})

	// Create a second root commit on an orphan branch and merge it,
	// so the repo has two unrelated root commits. Remember the branch
	// name first: after an orphan checkout, HEAD@{1} is unborn, so
	// "git checkout -" cannot return to the original branch.
	branch := git(t, dir, "rev-parse", "--abbrev-ref", "HEAD")
	git(t, dir, "checkout", "--orphan", "orphan")
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta"), 0o644); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-m", "orphan root")
	git(t, dir, "checkout", branch)
	git(t, dir, "merge", "--allow-unrelated-histories", "--no-ff", "-m", "merge orphan", "orphan")

	// Independent expectation: the lexicographically smallest of the
	// root commits git itself reports.
	lines := strings.Fields(git(t, dir, "rev-list", "--max-parents=0", "HEAD"))
	if len(lines) != 2 {
		t.Fatalf("repo has %d root commits, want 2: %v", len(lines), lines)
	}
	sort.Strings(lines)
	want := lines[0]

	got, err := RootID(dir)
	if err != nil {
		t.Fatalf("RootID: %v", err)
	}
	if got != want {
		t.Errorf("RootID = %s, want %s (smallest of the two root commits)", got, want)
	}
	again, err := RootID(dir)
	if err != nil {
		t.Fatalf("RootID second call: %v", err)
	}
	if again != got {
		t.Errorf("RootID = %s then %s, want a deterministic ID", got, again)
	}
}

// TestGitEnvNoLazyFetch: memorAI's git runs are read-only and local.
// In a partial clone a lookup of a missing object would fetch it from
// the promisor remote (network, and a write into the checkout);
// GitEnv turns that off, so the object stays missing.
func TestGitEnvNoLazyFetch(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin")
	newRepo(t, origin, map[string]string{"big.txt": "a blob the clone leaves out\n"})
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	blob := git(t, origin, "rev-parse", "HEAD:big.txt")
	clone := filepath.Join(root, "clone")
	git(t, root, "clone", "--quiet", "--no-checkout", "--filter=blob:none", "file://"+origin, clone)

	// The lookup under memorAI's environment: the blob is not here.
	cmd := exec.Command("git", "-C", clone, "cat-file", "-e", blob)
	cmd.Env = GitEnv()
	if err := cmd.Run(); err == nil {
		t.Fatalf("cat-file -e found the filtered blob under GitEnv: it was fetched")
	}
	// And it is still not here afterwards: nothing was fetched.
	check := exec.Command("git", "-C", clone, "cat-file", "-e", blob)
	check.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1")
	if err := check.Run(); err == nil {
		t.Fatalf("the filtered blob is in the clone after the lookup: it was fetched")
	}
}
