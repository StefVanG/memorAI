// Package repos discovers git repositories under the configured roots
// and tracks them in the data home, keyed by root commit hash.
package repos

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// Repo identifies one discovered repository. ID is the hash of the
// root commit, so it survives branch, merge and rename changes.
type Repo struct {
	ID     string `json:"id"`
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
// contains a .git (a repository), plus an error for every repository
// that has no commits yet. The walk never follows directory symlinks:
// a folder like references/omlx_app -> ~/.omlx stays outside, which
// later tasks rely on for the live_config hard floor.
func Scan(roots []string) ([]Repo, []error) {
	var repos []Repo
	var errs []error
	seen := map[string]string{} // root commit -> path kept first
	for _, root := range roots {
		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				errs = append(errs, err)
				return nil
			}
			// WalkDir never follows symlinks; the check makes the
			// contract explicit: a directory symlink stays a leaf.
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			if !d.IsDir() || !hasGit(p) {
				return nil
			}
			id, err := RootID(p)
			if err != nil {
				errs = append(errs, err)
				return fs.SkipDir
			}
			if first, ok := seen[id]; ok {
				// Two clones of the same project: keep the first,
				// report the second instead of dropping it silently.
				errs = append(errs, fmt.Errorf("duplicate root commit %s: %s and %s", id, first, p))
				return fs.SkipDir
			}
			seen[id] = p
			repos = append(repos, Repo{ID: id, Path: p, Role: "unknown", Remote: originURL(p)})
			return fs.SkipDir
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

// RootID identifies the repository at path by its root commit:
// git rev-list --max-parents=0 HEAD. A repository with several root
// commits (merged unrelated histories) gets the lexicographically
// smallest hash, so the ID is deterministic.
func RootID(path string) (string, error) {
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

// Save writes entities/repos/<id>.json for every scanned repo. A repo
// that is already tracked keeps its role; a repo that moved (same ID,
// new path) gets its path updated. Records for repos that vanished are
// left untouched. Save does not commit: the calling command commits
// the data home.
func Save(home string, rs []Repo) error {
	for _, r := range rs {
		path := filepath.Join(home, "entities", "repos", r.ID+".json")
		if data, err := os.ReadFile(path); err == nil {
			var existing Repo
			if json.Unmarshal(data, &existing) == nil && existing.Role != "" {
				r.Role = existing.Role
			}
		}
		if r.Role == "" {
			r.Role = "unknown"
		}
		if err := store.WriteJSON(path, r); err != nil {
			return err
		}
	}
	return nil
}

// Load reads every entities/repos/<id>.json into a map keyed by repo
// ID. A missing entities/repos directory is not an error.
func Load(home string) (map[string]Repo, error) {
	dir := filepath.Join(home, "entities", "repos")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]Repo{}, nil
		}
		return nil, fmt.Errorf("memorai: read %s: %w", dir, err)
	}
	out := map[string]Repo{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("memorai: read %s: %w", e.Name(), err)
		}
		var r Repo
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("memorai: parse %s: %w", e.Name(), err)
		}
		out[id] = r
	}
	return out, nil
}

// SetRole assigns a role to the tracked repo whose recorded path is
// path. role must be one of host-config, image, service, site, docs,
// tooling or unknown.
func SetRole(home, path, role string) error {
	if !roles[role] {
		return fmt.Errorf("memorai: invalid role %q", role)
	}
	rs, err := Load(home)
	if err != nil {
		return err
	}
	for _, r := range rs {
		if r.Path == path {
			r.Role = role
			if err := store.WriteJSON(filepath.Join(home, "entities", "repos", r.ID+".json"), r); err != nil {
				return err
			}
			return nil
		}
	}
	return fmt.Errorf("memorai: no tracked repo at %s", path)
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
// scheme is parsed with net/url and loses its userinfo; one that fails
// to parse is untrusted and fails closed to "". A URL without a
// scheme (scp-style like git@host:org/repo.git, or a local path) is
// returned unchanged unless it matches a secrets pattern.
func cleanRemote(raw string) string {
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		if u.User == nil {
			return raw
		}
		u.User = nil
		return u.String()
	}
	if secrets.Contains(raw) {
		return ""
	}
	return raw
}

// gitOutput runs a read-only git command in dir with the system config
// disabled and returns its trimmed output. The error carries git's
// output.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
