// Package repos discovers git repositories under the configured roots
// and tracks them in the data home's database, keyed by root commit
// hash. The recorded path is a machine-local cache, refreshed by a
// scan; records refer to repos by identity, never by location
// (design §2, §4).
package repos

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/secrets"
)

// NameFragment is the syntax of a repo_names name (the config's
// logical identity for a repo folder, design 2026-11-02 round 3) as a
// regex fragment: NameRe anchors it for whole-string validation, and
// the record's repo scope embeds it as <root>-<name>.
const NameFragment = `[a-z0-9][a-z0-9._-]*`

// NameRe validates a whole repo_names name.
var NameRe = regexp.MustCompile(`^` + NameFragment + `$`)

// Repo identifies one discovered repository. ID is the hash of the
// root commit, so it survives branch, merge and rename changes. Name
// is the logical name, defaulted to the base name of the path at first
// sight and kept when the repo moves.
type Repo struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	Role   string `json:"role"`
	Remote string `json:"remote"`
}

// roles are the values SetRole accepts. Every discovered repo starts
// as "unknown" until a human assigns a role.
var roles = map[string]bool{
	"host-config": true,
	"image":       true,
	"service":     true,
	"site":        true,
	"docs":        true,
	"tooling":     true,
	"unknown":     true,
}

// Scan walks roots and returns one Repo for every directory that
// contains a .git (a repository) — including repos nested inside
// other repos: the walk keeps descending after it records one, so a
// root that itself holds independent repos (not submodules) reports
// all of them, plus an error for every repository that has no commits
// yet. It never enters a directory the skip list covers (whole path
// components: skipping /a/b keeps /a/bc in scope) nor a linked git
// worktree: its .git file points into the main repo's
// .git/worktrees/, so it is the same repo, not a duplicate — a
// submodule's .git file points into .git/modules/ and is still a repo.
// It never follows directory symlinks: a folder like
// references/config -> ~/.app stays outside, which later tasks rely
// on for the live_config hard floor. And it never enters a .git
// directory, so git internals are never walked. names is the config's
// repo_names (already ~-expanded): a repo whose top folder matches a
// key is identified by <root>-<name>, so two projects that share a
// root commit (one started as a copy of the other) scan as two repos
// instead of one plus a duplicate.
func Scan(roots []string, skip []string, names map[string]string) ([]Repo, []error) {
	var repos []Repo
	var errs []error
	seen := map[string]string{} // root commit -> path kept first
	skipAbs := absList(skip)
	for _, root := range roots {
		// The walk runs on the cleaned absolute root, so every
		// visited path is absolute and the skip comparison (whole
		// components) needs no per-entry path processing.
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		walkErr := filepath.WalkDir(filepath.Clean(rootAbs), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				errs = append(errs, err)
				return nil
			}
			// WalkDir never follows symlinks; the check makes the
			// contract explicit: a directory symlink stays a leaf.
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			if d.Name() == ".git" {
				// Git internals: never walked (the worktree's
				// .git file is a file, not a directory, and is
				// still seen by hasGit on its parent).
				return fs.SkipDir
			}
			if underSkip(p, skipAbs) {
				// A configured folder the scan must not enter.
				return fs.SkipDir
			}
			if isWorktree(p) {
				// A linked worktree is the main repo, not a new one:
				// skip the directory and its subtree, silently.
				return fs.SkipDir
			}
			if !hasGit(p) {
				return nil
			}
			id, err := Identity(p, names)
			if err != nil {
				// A repo without commits cannot be identified;
				// report it, and keep descending — a nested repo
				// below it still counts.
				errs = append(errs, err)
				return nil
			}
			if first, ok := seen[id]; ok {
				// Two checkouts of the same project identity: keep
				// the first, report the second instead of dropping
				// it silently.
				errs = append(errs, fmt.Errorf("duplicate root commit %s: %s and %s; if they are separate projects, name one in \"repo_names\" in config.json", id, first, p))
				return nil
			}
			seen[id] = p
			repos = append(repos, Repo{ID: id, Name: filepath.Base(p), Path: p, Role: "unknown", Remote: originURL(p)})
			return nil
		})
		if walkErr != nil {
			errs = append(errs, walkErr)
		}
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].ID < repos[j].ID })
	return repos, errs
}

// hasGit reports whether p directly contains a .git entry (directory,
// or file as in git worktrees).
func hasGit(p string) bool {
	_, err := os.Lstat(filepath.Join(p, ".git"))
	return err == nil
}

// absList cleans and absolutizes paths; an entry whose absolute path
// cannot be determined is dropped (the scan then simply does not skip
// it).
func absList(paths []string) []string {
	var out []string
	for _, p := range paths {
		if a, err := filepath.Abs(p); err == nil {
			out = append(out, filepath.Clean(a))
		}
	}
	return out
}

// underSkip reports whether the cleaned absolute path p equals a skip
// entry or lies below one, comparing whole path components: /a/b
// skips /a/b/c but not /a/bc.
func underSkip(p string, skipAbs []string) bool {
	for _, s := range skipAbs {
		if p == s || strings.HasPrefix(p, s+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// isWorktree reports whether p is a linked git worktree: its .git is
// a regular file whose first line is "gitdir: <path>" and <path>
// contains /worktrees/ (the main repo's worktree metadata). A real
// clone's .git is a directory, and a submodule's .git file points
// into .git/modules/, so neither is a worktree.
func isWorktree(p string) bool {
	b, err := os.ReadFile(filepath.Join(p, ".git"))
	if err != nil {
		return false
	}
	first := string(b)
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	first = strings.TrimSpace(first)
	if !strings.HasPrefix(first, "gitdir:") {
		return false
	}
	return strings.Contains(first[len("gitdir:"):], "/worktrees/")
}

// RootID identifies the repository at path by its root commit:
// git rev-list --max-parents=0 HEAD. A repository with several root
// commits (merged unrelated histories) gets the lexicographically
// smallest hash, so the ID is deterministic. A repository with no
// commits has no HEAD at all; the failure of
// git rev-parse --verify -q HEAD tells the scan so, and it reports
// one line of its own instead of git's multi-line error text.
func RootID(path string) (string, error) {
	if _, err := gitOutput(path, "rev-parse", "--verify", "-q", "HEAD"); err != nil {
		return "", fmt.Errorf("%s has no commits yet; skipped", path)
	}
	out, err := gitOutput(path, "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		return "", fmt.Errorf("memorai: root id of %s: %w", path, err)
	}
	hashes := strings.Fields(out)
	if len(hashes) == 0 {
		return "", fmt.Errorf("memorai: %s has no commits", path)
	}
	sort.Strings(hashes)
	return hashes[0], nil
}

// Identity is the repo's identity at path: its root commit, plus the
// -<name> suffix when the repo's top folder is named in names (the
// config's repo_names, already ~-expanded at config read time). The
// top folder is git rev-parse --show-toplevel run in path, so any
// folder inside the repo identifies the repo; the root commit comes
// from the existing RootID logic run in path, so a failure names the
// path the caller had. Without a matching name the identity is the
// plain root commit, so every existing store keeps its IDs. The top
// folder is compared against the names keys with filepath.Clean after
// resolving symlinks on both sides (filepath.EvalSymlinks), because
// /tmp is /private/tmp on macOS; a key that cannot be resolved (a
// folder this machine does not have) falls back to its cleaned form.
func Identity(path string, names map[string]string) (string, error) {
	top, err := gitOutput(path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("memorai: identity of %s: %w", path, err)
	}
	root, err := RootID(path)
	if err != nil {
		return "", err
	}
	if name, ok := nameFor(top, names); ok {
		return root + "-" + name, nil
	}
	return root, nil
}

// nameFor returns the configured name whose cleaned, resolved key
// equals the repo's cleaned, resolved top folder.
func nameFor(top string, names map[string]string) (string, bool) {
	topClean := resolved(top)
	for key, name := range names {
		if resolved(key) == topClean {
			return name, true
		}
	}
	return "", false
}

// resolved cleans p and resolves its symlinks; a p that does not
// exist (a configured folder this machine does not have) falls back
// to the cleaned path.
func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r)
	}
	return filepath.Clean(p)
}

// repoRow is the JSON shape of a repos row in audit Before/After
// fields.
type repoRow struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	Remote string `json:"remote"`
	Path   string `json:"path"`
}

func repoJSON(r Repo) string {
	b, _ := json.Marshal(repoRow{ID: r.ID, Name: r.Name, Role: r.Role, Remote: r.Remote, Path: r.Path})
	return string(b)
}

// Save upserts every scanned repo into the repos table in one write.
// A repo that is already tracked keeps its name and its role (a role
// is assigned with SetRole, not by a scan); a repo that moved (same
// ID, new path) gets its path, remote and seen_at updated. Records
// for repos that vanished are left untouched. Every changed row
// carries an audit event in the same transaction (design §3).
func Save(d *db.DB, actor string, rs []Repo) error {
	if len(rs) == 0 {
		return nil
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var events []db.Event
		for _, r := range rs {
			var name, role, path, remote string
			err := tx.QueryRow(`SELECT name, role, path, remote FROM repos WHERE id=?`, r.ID).
				Scan(&name, &role, &path, &remote)
			switch {
			case err == sql.ErrNoRows:
				// First sight: the name is the base name of the path
				// (or the one given), the role the scanned one or
				// "unknown".
				if r.Name == "" {
					r.Name = filepath.Base(r.Path)
				}
				if r.Role == "" {
					r.Role = "unknown"
				}
				if _, err := tx.Exec(
					`INSERT INTO repos(id, name, role, remote, path, seen_at) VALUES (?, ?, ?, ?, ?, ?)`,
					r.ID, r.Name, r.Role, r.Remote, r.Path, nowStr); err != nil {
					return nil, err
				}
				events = append(events, db.Event{
					Actor: actor, Op: "save", Table: "repos", RecordID: r.ID,
					After: repoJSON(r),
				})
			case err != nil:
				return nil, err
			default:
				// Tracked: keep the stored name and role, refresh the
				// machine-local path, remote and seen_at.
				if _, err := tx.Exec(
					`UPDATE repos SET path=?, remote=?, seen_at=? WHERE id=?`,
					r.Path, r.Remote, nowStr, r.ID); err != nil {
					return nil, err
				}
				events = append(events, db.Event{
					Actor: actor, Op: "save", Table: "repos", RecordID: r.ID,
					Before: repoJSON(Repo{ID: r.ID, Name: name, Role: role, Remote: remote, Path: path}),
					After:  repoJSON(Repo{ID: r.ID, Name: name, Role: role, Remote: r.Remote, Path: r.Path}),
				})
			}
		}
		return events, nil
	})
}

// Load reads every tracked repo into a map keyed by repo ID.
func Load(d *db.DB) (map[string]Repo, error) {
	rows, err := d.SQL().Query(`SELECT id, name, role, remote, path FROM repos ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("memorai: load repos: %w", err)
	}
	defer rows.Close()
	out := map[string]Repo{}
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.ID, &r.Name, &r.Role, &r.Remote, &r.Path); err != nil {
			return nil, err
		}
		out[r.ID] = r
	}
	return out, rows.Err()
}

// SetRole assigns a role to the tracked repo whose recorded path is
// path. role must be one of host-config, image, service, site, docs,
// tooling or unknown. The old row is read inside the write
// transaction (BEGIN IMMEDIATE), so the audit Before is the row as it
// stood when the change committed: concurrent SetRole calls serialize
// on the write lock, and one that read the row before the write would
// record a Before another writer had already replaced (design §3).
func SetRole(d *db.DB, actor, path, role string) error {
	if !roles[role] {
		return fmt.Errorf("memorai: invalid role %q", role)
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var r Repo
		err := tx.QueryRow(`SELECT id, name, role, remote, path FROM repos WHERE path=?`, path).
			Scan(&r.ID, &r.Name, &r.Role, &r.Remote, &r.Path)
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("memorai: no tracked repo at %s", path)
		}
		if err != nil {
			return nil, fmt.Errorf("memorai: load repos: %w", err)
		}
		before := repoJSON(r)
		r.Role = role
		after := repoJSON(r)
		if _, err := tx.Exec(`UPDATE repos SET role=? WHERE id=?`, role, r.ID); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: actor, Op: "set-role", Table: "repos", RecordID: r.ID,
			Before: before, After: after,
		}}, nil
	})
}

// originURL returns the origin remote of the repo at path, or "" when
// it has none. Userinfo (user:token@) is stripped from URLs that parse
// with a scheme, so credentials in a remote URL never reach the data
// home.
func originURL(path string) string {
	raw, err := gitOutput(path, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return cleanRemote(strings.TrimSpace(raw))
}

// cleanRemote strips credentials from a remote URL. A URL with a
// scheme is parsed with net/url and loses its userinfo, query,
// force-query and fragment — a ?token=... in a remote URL is a
// credential, not configuration — and the result is refused ("") if
// it still matches a secrets pattern, because the rest cannot be
// proven credential-free. A URL that fails to parse is untrusted and
// fails closed to "". A URL without a scheme (scp-style like
// git@host:org/repo.git, or a local path) is returned unchanged
// unless it matches a secrets pattern.
func cleanRemote(raw string) string {
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		u.User = nil
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		cleaned := u.String()
		if secrets.Contains(cleaned) {
			return ""
		}
		return cleaned
	}
	if secrets.Contains(raw) {
		return ""
	}
	return raw
}

// GitEnv is the environment every git run the tool starts gets: a
// fixed PATH over the system tool locations, the current HOME, and
// the read-only guarantees — no system config (the machine's config
// is not part of a read-only, bounded run), no credential prompt (a
// prompt would hang the bound for nothing), no index locks (the
// read-only runs must not touch the repo's working state), no lazy
// fetch (a partial clone would fetch a missing object over the
// network and write it into the repo). The
// inherited environment is never part of it (Codex fix A.4): a
// GIT_TRACE in the parent environment would make the run write into
// a path the tool does not control, and nothing a read-only git run
// needs is worth inheriting.
func GitEnv() []string {
	return []string{
		"PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin",
		"HOME=" + os.Getenv("HOME"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		// Never fetch a missing object from a partial clone's
		// promisor remote: memorAI's git runs are read-only and
		// local. shortcut: git 2.45+ only; older git ignores it,
		// and no version gate is built for that rare setup
		// (SECURITY.md says so).
		"GIT_NO_LAZY_FETCH=1",
	}
}

// gitOutput runs a read-only git command in dir and returns its
// trimmed output. The error carries only the first line of git's
// output: a scan reports one line per problem, and git's follow-up
// hints are not the point. The run gets GitEnv(), the same restricted
// environment the picture's git runs use: an inherited GIT_DIR would
// point the identity at another repo, and an inherited file-valued
// GIT_TRACE would make the run write a file.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = strings.TrimSpace(msg[:i])
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimSpace(string(out)), nil
}
