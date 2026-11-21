// Package resolve re-checks the evidence a record or fact points at
// (design §4): the result is computed each time, never stored. A
// statement is ok by definition; a repo file is unresolved while its
// repo (or the repo's recorded path) is missing, stale once the repo
// is present but the file is gone or its fingerprint differs; an
// instruction file (home_file) is stale when it is gone or changed;
// an agent history session is source-gone once it is no longer on
// disk — never stale, so a wiped machine reads as "the history is
// gone", not as "the record changed" (design §4, portability test
// 9). The session index is built from file names only: parsing every
// history takes ~15 s, and the resolver is rebuilt per query, so it
// must stay cheap. The resolver is read-only over the world: it
// opens evidence files for reading, and a file that cannot be opened
// safely is stale, not an error (design §2, §8).
package resolve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

// Status is the resolved state of one evidence (design §4).
type Status string

// The evidence statuses: ok (the source is present and unchanged, or
// carries no check); stale (the source is reachable and changed, or
// was removed where a removal is a change); source-gone (an agent
// history session no longer exists: the record keeps its summary and
// quote and stays usable, shown as such); unresolved (the repo or
// root is not found yet; it becomes resolvable again as soon as it
// is).
const (
	OK         Status = "ok"
	Stale      Status = "stale"
	SourceGone Status = "source-gone"
	Unresolved Status = "unresolved"
)

// SessionIndex is the set of agent sessions present on disk, keyed
// by adapter name and then session id (design §4). It is built from
// file names only (IndexSessions), never from parsing: a full parse
// of the histories takes ~15 s, and the resolver must be cheap
// enough to rebuild per query.
type SessionIndex map[string]map[string]bool

// Has reports whether the session the evidence (adapter, sessionFP)
// points at is in the index. sessionFP is the session's fingerprint,
// the adapter name plus ":" plus the session id
// (history.Session.Fingerprint); a fingerprint whose prefix does not
// name the adapter is not in the index.
func (s SessionIndex) Has(adapter, sessionFP string) bool {
	id, ok := strings.CutPrefix(sessionFP, adapter+":")
	return ok && id != "" && s[adapter][id]
}

// IndexSessions builds the session index for every configured
// history root, reading file names only (history.Discover's walk, so
// symlinks stay skipped). A root that is missing or unreadable — the
// agent is not installed — contributes no sessions and no error: a
// fresh machine has no histories, and its session evidence resolves
// to source-gone, which is the design's answer (design §4,
// portability test 9).
func IndexSessions(cfg store.Config) SessionIndex {
	idx := SessionIndex{}
	for _, hr := range cfg.History {
		if hr.Path == "" {
			continue
		}
		a, ok := history.ByName(hr.Adapter)
		if !ok {
			continue
		}
		f, err := history.Discover(a, hr.Path)
		if err != nil {
			continue
		}
		for _, p := range f.Sessions {
			id, ok := history.IDFromPath(hr.Adapter, p)
			if !ok {
				continue
			}
			if idx[hr.Adapter] == nil {
				idx[hr.Adapter] = map[string]bool{}
			}
			idx[hr.Adapter][id] = true
		}
	}
	return idx
}

// Resolver carries everything an evidence check needs: the tracked
// repos (by id, with their machine-local paths), the session index,
// and the user's home folder for home_file evidence. NewResolver
// builds one per query from the store and the data home's config;
// Resolve runs the check, reading files but never writing
// (read-only over the world, design §2).
type Resolver struct {
	Repos    map[string]repos.Repo
	Sessions SessionIndex
	Home     string
}

// NewResolver builds the resolver for the data home home: the
// tracked repos from the store, the session index from the
// configured history roots (file names only), and the user's home
// folder.
func NewResolver(d *db.DB, home string) (*Resolver, error) {
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return nil, err
	}
	rs, err := repos.Load(d)
	if err != nil {
		return nil, err
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = os.Getenv("HOME")
	}
	return &Resolver{Repos: rs, Sessions: IndexSessions(cfg), Home: homeDir}, nil
}

// Evidence resolves e to its status (design §4): statement is ok;
// repo_file is unresolved while the repo (or its recorded path) is
// missing, stale once the repo is present but the file is gone or
// the recorded fingerprint differs; home_file runs against the
// user's home folder, and is stale when the instruction file is
// gone or changed; session is source-gone when the session is not in
// sessions — never stale. Resolver.Resolve runs the same rules with
// r.Home in place of the user's home.
func Evidence(e facts.Evidence, rs map[string]repos.Repo, sessions SessionIndex) Status {
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.Getenv("HOME")
	}
	return evidence(e, rs, sessions, home)
}

// Resolve is Evidence with r.Home as the home_file base: the
// resolver carries its inputs, so a query resolves every evidence
// against the same repos, index and home it was built with.
func (r Resolver) Resolve(e facts.Evidence) Status {
	return evidence(e, r.Repos, r.Sessions, r.Home)
}

// evidence is the shared rule set behind Evidence and Resolve, with
// home the base folder for home_file evidence.
func evidence(e facts.Evidence, rs map[string]repos.Repo, sessions SessionIndex, home string) Status {
	switch e.Kind {
	case "statement":
		// A statement has no source to check; it is ok by definition.
		return OK
	case "repo_file":
		re, ok := rs[e.RepoID]
		if !ok {
			return Unresolved
		}
		if _, err := os.Stat(re.Path); err != nil {
			// The repo is tracked but its recorded path is gone (it
			// moved and no scan has run): unresolved, like a repo
			// that is not tracked yet — nothing in it can be
			// checked, and "the file changed" would be a lie
			// (design §4).
			return Unresolved
		}
		if parentSymlinked(re.Path, e.RelPath) {
			// OpenRegular's O_NOFOLLOW guards only the last
			// component: a parent folder replaced by a symlink
			// would hash a file outside the checkout, so the
			// evidence is flagged, not trusted — the check
			// edges.openInRepo applies at capture (design §8).
			return Stale
		}
		return fileStatus(filepath.Join(re.Path, e.RelPath), re.Path, e.Fingerprint)
	case "home_file":
		if home == "" {
			return Stale
		}
		return fileStatus(filepath.Join(home, e.RelPath), home, e.Fingerprint)
	case "session":
		if sessions.Has(e.Adapter, e.SessionFP) {
			return OK
		}
		return SourceGone
	case "repo_commit":
		// A commit, like a file: unresolved while the repo (or its
		// recorded path) is missing — nothing in it can be checked.
		re, ok := rs[e.RepoID]
		if !ok {
			return Unresolved
		}
		if _, err := os.Stat(re.Path); err != nil {
			return Unresolved
		}
		return commitStatus(re.Path, e.Fingerprint)
	}
	// The store is hand-editable: an evidence kind the schema does
	// not know fails visibly — not silently ok, and not stale,
	// which would claim the source changed.
	return Unresolved
}

// commitSHARe is a full commit sha: 40 lowercase hex chars. A
// repo_commit fingerprint matching nothing else is stale, not a
// candidate for git (Codex fix A.4).
var commitSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// commitStatus checks the commit a repo_commit evidence points at
// (its sha, in the fingerprint field): ok while the commit is in the
// repo's object database, stale once the repo is present but the
// commit is gone — a rewrite or a GC. Only a 40-char lowercase hex
// sha is checked at all: the store is hand-editable, and anything
// else — a reference like "HEAD", or a flag like "--foo" — is
// stale without being passed to git (Codex fix A.4). git runs
// read-only (cat-file -e), with a 60 s timeout and the controlled
// environment (repos.GitEnv), never the inherited one; a timeout or
// any failure is a gone commit, not an error (the world is
// read-only: the record stays usable, shown as stale, design §4).
// An empty fingerprint is stale: there is no commit to check.
func commitStatus(dir, sha string) Status {
	if sha == "" || !commitSHARe.MatchString(sha) {
		return Stale
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "cat-file", "-e", sha+"^{commit}")
	cmd.Env = repos.GitEnv()
	if err := cmd.Run(); err != nil {
		return Stale
	}
	return OK
}

// fileStatus is the shared check for repo_file and home_file
// evidence: the file must stay inside base (a hand-edited rel_path
// must not read outside the repo or the home folder), it is opened
// the way history.openSession opens a session — O_NOFOLLOW, regular
// files only — and hashed with SHA-256. A file that cannot be
// opened safely is missing, not an error (design §4: the record
// stays usable, shown as stale). The fingerprint, when set, must
// match the hash (hex, either case) or the file is stale.
func fileStatus(path, base, fingerprint string) Status {
	if !staysInside(base, path) {
		return Stale
	}
	f, err := OpenRegular(path)
	if err != nil {
		return Stale
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return Stale
	}
	if fingerprint == "" {
		return OK
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), fingerprint) {
		return Stale
	}
	return OK
}

// staysInside reports whether path, after cleaning, is inside base.
func staysInside(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// parentSymlinked reports whether any parent folder of the cleaned
// repo-relative path rel under top is a symlink, not a directory, or
// missing: OpenRegular's O_NOFOLLOW guards only the last component,
// so a tracked file whose parent was replaced by a link to outside
// the checkout would otherwise be hashed from outside the repo. The
// same rule edges.openInRepo applies at capture, applied here when
// the evidence is re-checked (design §8).
func parentSymlinked(top, rel string) bool {
	dir := top
	parts := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	for _, part := range parts[:len(parts)-1] {
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(dir, part)
		st, err := os.Lstat(next)
		if err != nil {
			return true
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return true
		}
		dir = next
	}
	return false
}

// OpenRegular opens path for reading without following symlinks
// (history.openSession's safety, design §8): O_NOFOLLOW on the
// open, then a regular-file requirement on the opened file. Shared
// by evidence hashing and the repo map's Go symbol extraction.
func OpenRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("resolve: not a regular file")
	}
	return f, nil
}
