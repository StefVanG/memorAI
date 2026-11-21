// Package resolve tests (phase 1, task 5): the evidence status, one
// test per rule of design §4 — statement ok; repo_file unresolved
// while the repo (or its recorded path) is missing, stale once the
// repo is present but the file is gone or its fingerprint differs;
// home_file stale when the instruction file is gone or changed;
// session source-gone when the session is not on disk, never stale.
// The session index is built from file names only, with
// history.Discover's symlink skipping, so a missing root (the agent
// is not installed) contributes no sessions and no error. Synthetic
// data and temp dirs only.
package resolve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

// sha256Hex is data's fingerprint in the format the store records.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// mustWriteFile writes data to path, creating the parent dirs.
func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestEvidenceStatement: a statement has no source to check; it is
// ok by definition.
func TestEvidenceStatement(t *testing.T) {
	st := Evidence(facts.Evidence{Kind: "statement", Summary: "the user said so"}, nil, SessionIndex{})
	if st != OK {
		t.Errorf("statement evidence = %q, want ok", st)
	}
}

// TestEvidenceRepoFile: the design §4 rules for a repo file —
// unresolved while the repo (or its recorded path) is missing, stale
// once the repo is present but the file is gone or the fingerprint
// differs, ok otherwise.
func TestEvidenceRepoFile(t *testing.T) {
	repoDir := t.TempDir()
	tracked := map[string]repos.Repo{
		"repo-present": {ID: "repo-present", Path: repoDir},
	}
	// A tracked repo whose recorded path is gone (it moved and no
	// scan has run): unresolved, like a repo that is not tracked.
	movedDir := filepath.Join(t.TempDir(), "moved-away")
	moved := map[string]repos.Repo{
		"repo-moved": {ID: "repo-moved", Path: movedDir},
	}
	content := []byte("the rule text\n")
	mustWriteFile(t, filepath.Join(repoDir, "doc.md"), content)
	fp := sha256Hex(content)

	ev := func(mut func(*facts.Evidence)) facts.Evidence {
		e := facts.Evidence{Kind: "repo_file", RepoID: "repo-present", RelPath: "doc.md", Summary: "in doc.md"}
		mut(&e)
		return e
	}
	cases := []struct {
		name  string
		ev    facts.Evidence
		repos map[string]repos.Repo
		want  Status
	}{
		{"untracked repo is unresolved",
			ev(func(e *facts.Evidence) { e.RepoID = "repo-none" }), tracked, Unresolved},
		{"tracked repo with a missing path is unresolved",
			ev(func(e *facts.Evidence) { e.RepoID = "repo-moved" }), moved, Unresolved},
		{"missing file in a present repo is stale",
			ev(func(e *facts.Evidence) { e.RelPath = "gone.md" }), tracked, Stale},
		{"fingerprint differs is stale",
			ev(func(e *facts.Evidence) { e.Fingerprint = sha256Hex([]byte("other text\n")) }), tracked, Stale},
		{"fingerprint matches is ok",
			ev(func(e *facts.Evidence) { e.Fingerprint = fp }), tracked, OK},
		{"no fingerprint is ok",
			ev(func(*facts.Evidence) {}), tracked, OK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if st := Evidence(tc.ev, tc.repos, SessionIndex{}); st != tc.want {
				t.Errorf("evidence status = %q, want %q", st, tc.want)
			}
		})
	}
}

// TestResolveRefusesSymlinkedParent: a repo_file evidence whose
// parent folder was replaced by a symlink to a folder outside the
// checkout does not resolve ok: OpenRegular's O_NOFOLLOW guards only
// the last component, and a file that would be read from outside the
// repo must be flagged, not trusted — the check edges.openInRepo
// applies at capture, and resolve applies the same rule when it
// re-checks (design §8).
func TestResolveRefusesSymlinkedParent(t *testing.T) {
	repoDir := t.TempDir()
	outside := t.TempDir()
	mustWriteFile(t, filepath.Join(outside, "pkg", "doc.md"), []byte("outside the checkout\n"))
	if err := os.Symlink(filepath.Join(outside, "pkg"), filepath.Join(repoDir, "pkg")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	tracked := map[string]repos.Repo{"repo": {ID: "repo", Path: repoDir}}
	ev := facts.Evidence{Kind: "repo_file", RepoID: "repo", RelPath: "pkg/doc.md", Summary: "under pkg/"}
	if st := Evidence(ev, tracked, SessionIndex{}); st == OK {
		t.Errorf("repo_file evidence under a symlinked parent = ok, want not ok (the file reads from outside the repo)")
	}
	// The control: the same evidence in a checkout whose parent is a
	// real directory resolves ok.
	repoDir2 := t.TempDir()
	mustWriteFile(t, filepath.Join(repoDir2, "pkg", "doc.md"), []byte("inside\n"))
	tracked2 := map[string]repos.Repo{"repo2": {ID: "repo2", Path: repoDir2}}
	ev2 := facts.Evidence{Kind: "repo_file", RepoID: "repo2", RelPath: "pkg/doc.md", Summary: "under pkg/"}
	if st := Evidence(ev2, tracked2, SessionIndex{}); st != OK {
		t.Errorf("repo_file evidence under a real parent = %q, want ok", st)
	}
}

// TestEvidenceHomeFile: an instruction file (rel_path relative to
// the user's home folder) is stale when it is gone or changed, ok
// otherwise; a rel_path that would read outside the home folder is
// stale, not an error and not a read. The free Evidence function
// resolves against the user's home — here a temp dir through $HOME —
// and Resolver.Resolve against r.Home.
func TestEvidenceHomeFile(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	mustWriteFile(t, filepath.Join(homeDir, ".claude", "CLAUDE.md"), []byte("# rules\n"))
	fp := sha256Hex([]byte("# rules\n"))

	ev := func(mut func(*facts.Evidence)) facts.Evidence {
		e := facts.Evidence{Kind: "home_file", RelPath: ".claude/CLAUDE.md", Summary: "the instruction file"}
		mut(&e)
		return e
	}
	cases := []struct {
		name string
		ev   facts.Evidence
		want Status
	}{
		{"missing file is stale",
			ev(func(e *facts.Evidence) { e.RelPath = ".claude/NOPE.md" }), Stale},
		{"fingerprint differs is stale",
			ev(func(e *facts.Evidence) { e.Fingerprint = sha256Hex([]byte("# other\n")) }), Stale},
		{"fingerprint matches is ok",
			ev(func(e *facts.Evidence) { e.Fingerprint = fp }), OK},
		{"no fingerprint is ok",
			ev(func(*facts.Evidence) {}), OK},
		{"a rel_path that escapes the home is stale",
			ev(func(e *facts.Evidence) { e.RelPath = "../outside.md" }), Stale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if st := Evidence(tc.ev, nil, SessionIndex{}); st != tc.want {
				t.Errorf("evidence status = %q, want %q", st, tc.want)
			}
		})
	}
	// The resolver runs the same rules against r.Home, not the
	// ambient home: with r.Home set to a different empty dir the
	// file is gone and stale.
	if st := (&Resolver{Home: homeDir}).Resolve(ev(func(*facts.Evidence) {})); st != OK {
		t.Errorf("Resolve with r.Home = the file's dir = %q, want ok", st)
	}
	if st := (&Resolver{Home: t.TempDir()}).Resolve(ev(func(*facts.Evidence) {})); st != Stale {
		t.Errorf("Resolve with an empty r.Home = %q, want stale", st)
	}
}

// TestEvidenceSession: a session evidence is ok while the session is
// in the index and source-gone once it is not — never stale, so a
// wiped machine reads as "the history is gone", not as "the record
// changed" (design §4). The fingerprint is adapter + ":" + id; one
// that names another adapter is not in the index either.
func TestEvidenceSession(t *testing.T) {
	const (
		u1 = "11111111-2222-4333-8444-555555555555"
		u2 = "99999999-8888-4777-8666-555544443333"
	)
	sessions := SessionIndex{"codex": {u1: true}}
	ev := func(adapter, fp string) facts.Evidence {
		return facts.Evidence{Kind: "session", Adapter: adapter, SessionFP: fp, Summary: "from a session"}
	}
	cases := []struct {
		name string
		ev   facts.Evidence
		idx  SessionIndex
		want Status
	}{
		{"session in the index is ok", ev("codex", "codex:"+u1), sessions, OK},
		{"session not in the index is source-gone", ev("codex", "codex:"+u2), sessions, SourceGone},
		{"an empty index is source-gone", ev("codex", "codex:"+u1), SessionIndex{}, SourceGone},
		{"a fingerprint naming another adapter is source-gone", ev("codex", "claude-code:"+u1), sessions, SourceGone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if st := Evidence(tc.ev, nil, tc.idx); st != tc.want {
				t.Errorf("evidence status = %q, want %q", st, tc.want)
			}
		})
	}
}

// TestEvidenceUnknownKind: the store is hand-editable, so an
// evidence kind the schema does not know must fail visibly — not
// silently ok, and not stale (which would claim the source changed).
func TestEvidenceUnknownKind(t *testing.T) {
	st := Evidence(facts.Evidence{Kind: "no-such-kind", Summary: "s"}, nil, SessionIndex{})
	if st != Unresolved {
		t.Errorf("unknown evidence kind = %q, want unresolved", st)
	}
}

// TestRepoCommitEvidenceResolves (phase 2, task 5): a repo_commit
// evidence points at a commit — its sha in the fingerprint field:
// ok while the commit is in the repo's object database, stale once
// the repo is present but the commit is gone (a rewrite or a GC),
// unresolved while the repo (or its recorded path) is missing.
func TestRepoCommitEvidenceResolves(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	repoDir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	mustWriteFile(t, filepath.Join(repoDir, "f.txt"), []byte("x\n"))
	git("add", "-A")
	git("commit", "-m", "the commit")
	sha := git("rev-parse", "HEAD")

	tracked := map[string]repos.Repo{
		"repo-present": {ID: "repo-present", Path: repoDir},
	}
	// A tracked repo whose recorded path is gone (it moved and no
	// scan has run): unresolved, like a repo that is not tracked.
	moved := map[string]repos.Repo{
		"repo-moved": {ID: "repo-moved", Path: filepath.Join(t.TempDir(), "moved-away")},
	}
	bogus := "0123456789abcdef0123456789abcdef01234567" // 40 hex, not in the repo

	ev := func(mut func(*facts.Evidence)) facts.Evidence {
		e := facts.Evidence{Kind: "repo_commit", RepoID: "repo-present", Fingerprint: sha, Summary: "a commit"}
		mut(&e)
		return e
	}
	cases := []struct {
		name  string
		ev    facts.Evidence
		repos map[string]repos.Repo
		want  Status
	}{
		{"the commit is in the repo, ok",
			ev(func(*facts.Evidence) {}), tracked, OK},
		{"a commit that is gone is stale",
			ev(func(e *facts.Evidence) { e.Fingerprint = bogus }), tracked, Stale},
		{"no fingerprint is stale",
			ev(func(e *facts.Evidence) { e.Fingerprint = "" }), tracked, Stale},
		{"an untracked repo is unresolved",
			ev(func(e *facts.Evidence) { e.RepoID = "repo-none" }), tracked, Unresolved},
		{"a tracked repo with a missing path is unresolved",
			ev(func(e *facts.Evidence) { e.RepoID = "repo-moved" }), moved, Unresolved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if st := Evidence(tc.ev, tc.repos, SessionIndex{}); st != tc.want {
				t.Errorf("evidence status = %q, want %q", st, tc.want)
			}
		})
	}
}

// TestCommitStatusRejectsNonHex (Codex fix A.4): the commit check
// accepts only a 40-char lowercase hex sha and runs git for nothing
// else: a fingerprint like "HEAD" or "--foo" would otherwise be
// passed to git as-is (a reference, or a flag, in the read-only
// run). The real sha still resolves, and "HEAD" proves the git call
// is gone for non-hex input (before the fix it resolved to ok).
func TestCommitStatusRejectsNonHex(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	repoDir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	mustWriteFile(t, filepath.Join(repoDir, "f.txt"), []byte("x\n"))
	git("add", "-A")
	git("commit", "-m", "the commit")
	sha := git("rev-parse", "HEAD")

	if st := commitStatus(repoDir, sha); st != OK {
		t.Fatalf("commitStatus(real sha) = %q, want ok", st)
	}
	for _, want := range []string{
		"--foo",              // a flag, not a sha
		"HEAD",               // a rev, not a sha
		strings.ToUpper(sha), // not lowercase
		sha[:39],             // too short
		sha + "0",            // too long
	} {
		if st := commitStatus(repoDir, want); st != Stale {
			t.Errorf("commitStatus(%q) = %q, want stale (git must not run with it)", want, st)
		}
	}
}

// TestIndexSessions: the index holds, per adapter, every session id
// a configured root's file names carry — claude sessions and their
// subagents, codex rollouts (the first UUID of a two-UUID name),
// qwen chats. Discover's walk never follows symlinks, and a root
// that is missing (the agent is not installed) contributes nothing
// and no error: the machine is read-only, and its session evidence
// resolves to source-gone (design §4, portability test 9).
func TestIndexSessions(t *testing.T) {
	root := t.TempDir()
	uid1 := "9f6a1b2c-3d4e-4f50-8162-738495a6b7c8" // a claude session
	aid1 := "a1"                                   // its subagent
	uid2 := "0e1d2c3b-4a59-4867-95f4-e3d2c1b0a9f8" // a codex session
	uid3 := "2b3c4d5e-6f70-4811-9223-344556677889" // the first UUID of a two-UUID name
	qid1 := "3c4d5e6f-7081-4922-a334-455667788990" // a qwen session

	// The empty files carry the name only: IndexSessions reads
	// names, never contents.
	claudeRoot := filepath.Join(root, "claude")
	mustWriteFile(t, filepath.Join(claudeRoot, uid1+".jsonl"), []byte("{}\n"))
	mustWriteFile(t, filepath.Join(claudeRoot, uid1, "subagents", "agent-"+aid1+".jsonl"), []byte("{}\n"))
	codexRoot := filepath.Join(root, "codex", "2026", "01", "02")
	mustWriteFile(t, filepath.Join(codexRoot, "rollout-2026-01-02T08:00:00.000Z-"+uid2+".jsonl"), []byte("{}\n"))
	mustWriteFile(t, filepath.Join(codexRoot, "rollout-2026-01-02T08:01:00.000Z-"+uid3+"_"+qid1+".jsonl.zst"), []byte("{}\n"))
	mustWriteFile(t, filepath.Join(codexRoot, "rollout-a.jsonl"), []byte("{}\n")) // no UUID: not indexable from the name
	qwenRoot := filepath.Join(root, "qwen")
	mustWriteFile(t, filepath.Join(qwenRoot, "chats", qid1+".jsonl"), []byte("{}\n"))

	// A session file reached only through a symlink: Discover never
	// follows it, so it is not in the index.
	outside := filepath.Join(root, "outside")
	mustWriteFile(t, filepath.Join(outside, uid2+".jsonl"), []byte("{}\n"))
	if err := os.Symlink(filepath.Join(outside, uid2+".jsonl"), filepath.Join(claudeRoot, "linked.jsonl")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	cfg := store.Config{History: []store.HistoryRoot{
		{Adapter: "claude-code", Root: "~/.claude/projects", Path: claudeRoot},
		{Adapter: "codex", Root: "~/.codex/sessions", Path: codexRoot},
		// A root that is missing (the agent is not installed): no
		// sessions, no error.
		{Adapter: "codex", Root: "~/.codex/archived_sessions", Path: filepath.Join(root, "no-such-root")},
		{Adapter: "qwen-code", Root: "~/.qwen/projects", Path: qwenRoot},
	}}
	idx := IndexSessions(cfg)

	for _, tc := range []struct {
		adapter string
		fp      string
		want    bool
	}{
		{"claude-code", "claude-code:" + uid1, true},
		{"claude-code", "claude-code:" + uid1 + "/" + aid1, true},
		{"codex", "codex:" + uid2, true},
		{"codex", "codex:" + uid3, true}, // the first UUID of the two-UUID name
		{"qwen-code", "qwen-code:" + qid1, true},
		{"claude-code", "claude-code:linked", false},                   // the symlinked file
		{"codex", "codex:" + qid1, false},                              // qid1 is not a codex session
		{"codex", "codex:99999999-8888-4777-8666-555544443333", false}, // gone
		{"codex", "claude-code:" + uid2, false},                        // the fingerprint names another adapter
	} {
		if got := idx.Has(tc.adapter, tc.fp); got != tc.want {
			t.Errorf("Has(%q, %q) = %v, want %v", tc.adapter, tc.fp, got, tc.want)
		}
	}
}

// TestNewResolver: the resolver the CLI and the MCP query build
// once per call — the tracked repos from the store, the session
// index from the configured history roots, and the user's home
// folder for home_file evidence.
func TestNewResolver(t *testing.T) {
	home := t.TempDir()
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	uid := "9f6a1b2c-3d4e-4f50-8162-738495a6b7c8"
	mustWriteFile(t, filepath.Join(userHome, ".claude", "projects", uid+".jsonl"), []byte("{}\n"))
	cfg := store.Config{History: []store.HistoryRoot{
		{Adapter: "claude-code", Root: "~/.claude/projects"},
	}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), data, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	repoDir := t.TempDir()
	if err := repos.Save(d, "test", []repos.Repo{{ID: "repo-x", Name: "x", Path: repoDir}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}

	res, err := NewResolver(d, home)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	if _, ok := res.Repos["repo-x"]; !ok {
		t.Errorf("resolver has no tracked repo: %v", res.Repos)
	}
	if !res.Sessions.Has("claude-code", "claude-code:"+uid) {
		t.Error("the resolver's session index lacks the configured session")
	}
	if res.Home != userHome {
		t.Errorf("resolver home = %q, want %q", res.Home, userHome)
	}
}
