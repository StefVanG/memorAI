package ledger

import (
	"os"
	"path/filepath"
	"strings"
)

// ClassifyTarget classifies a repository-relative path as live_config,
// ci, doc, config or code, in that order of precedence. A path whose
// resolved location is outside the repo root or inside one of
// liveDirs is live_config, even when the path itself looks like code.
// The relPath is normalized (cleaned, slash-separated) first, so
// "./.github/workflows/ci.yml" classifies exactly like
// ".github/workflows/ci.yml". The target file may not exist yet: the
// deepest existing ancestor is resolved and the missing tail is
// re-appended, and any other resolution failure fails closed to
// live_config. Credential material is not a class of its own: the
// result is still the normal class, and the credential floor is
// enforced by IsCredentialPath / IsCredentialTarget.
func ClassifyTarget(repoRoot, relPath string, liveDirs []string) string {
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	// The repo root must exist: a missing root cannot be verified to
	// contain the target. resolveExisting alone would not catch this,
	// because it re-appends the missing tail to an existing ancestor
	// and reports success.
	if _, err := os.Stat(repoRoot); err != nil {
		return "live_config"
	}
	repo, ok := resolveExisting(repoRoot)
	if !ok {
		return "live_config"
	}
	target, ok := resolveExisting(filepath.Join(repoRoot, relPath))
	if !ok {
		return "live_config"
	}
	if !insidePath(repo, target) {
		return "live_config"
	}
	for _, dir := range liveDirs {
		live, ok := resolveExisting(dir)
		if !ok {
			// An unresolvable live-config directory cannot be ruled
			// out, so the decision stays with a human.
			return "live_config"
		}
		if insidePath(live, target) {
			return "live_config"
		}
	}
	if isCIPath(relPath) {
		return "ci"
	}
	base := filepath.Base(relPath)
	ext := strings.ToLower(filepath.Ext(base))
	switch ext {
	case ".md", ".txt", ".rst", ".adoc":
		return "doc"
	case ".json", ".toml", ".yaml", ".yml", ".ini", ".conf", ".env":
		return "config"
	}
	if strings.HasPrefix(base, "Dockerfile") {
		return "config"
	}
	if strings.Contains(base, "compose") && (ext == ".yml" || ext == ".yaml") {
		return "config"
	}
	return "code"
}

// IsCredentialPath reports whether any component of relPath matches a
// credential pattern: .env*, *.pem, *.key, auth.json, or any name
// containing "secret" or "credential". Matching is case-insensitive,
// and the path is normalized first, so a secrets directory anywhere in
// the path is caught, not only a credential file name.
func IsCredentialPath(relPath string) bool {
	for _, comp := range strings.Split(filepath.ToSlash(filepath.Clean(relPath)), "/") {
		if isCredentialComponent(comp) {
			return true
		}
	}
	return false
}

func isCredentialComponent(comp string) bool {
	base := strings.ToLower(comp)
	if strings.HasPrefix(base, ".env") {
		return true
	}
	if strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") {
		return true
	}
	if base == "auth.json" {
		return true
	}
	return strings.Contains(base, "secret") || strings.Contains(base, "credential")
}

// IsCredentialTarget reports whether a change to relPath in the repo
// at repoRoot must stay human because it targets credential material:
// true when relPath is a credential path itself, or when the resolved
// target, relative to the resolved repo root, is one (a symlink named
// config/token.json that points into a secrets directory is caught).
// It fails closed: a repo root or target that cannot be resolved, or
// a target that resolves outside the repo root, reports true.
func IsCredentialTarget(repoRoot, relPath string) bool {
	if IsCredentialPath(relPath) {
		return true
	}
	// The repo root must exist: resolveExisting alone would re-append
	// the missing tail and report a success that verifies nothing.
	if _, err := os.Stat(repoRoot); err != nil {
		return true
	}
	repo, ok := resolveExisting(repoRoot)
	if !ok {
		return true
	}
	target, ok := resolveExisting(filepath.Join(repoRoot, relPath))
	if !ok {
		return true
	}
	if !insidePath(repo, target) {
		return true
	}
	rel, err := filepath.Rel(repo, target)
	if err != nil {
		return true
	}
	return IsCredentialPath(rel)
}

// isCIPath reports whether relPath names CI configuration.
func isCIPath(relPath string) bool {
	base := filepath.Base(relPath)
	switch base {
	case "Jenkinsfile", ".gitlab-ci.yml",
		"azure-pipelines.yml", ".drone.yml",
		"bitbucket-pipelines.yml", ".travis.yml":
		return true
	}
	if strings.HasPrefix(base, ".woodpecker") {
		return true
	}
	return strings.HasPrefix(relPath, ".github/") ||
		strings.HasPrefix(relPath, ".circleci/") ||
		strings.HasPrefix(relPath, ".buildkite/") ||
		strings.HasPrefix(relPath, ".gitlab/") ||
		strings.HasPrefix(relPath, ".gitea/workflows/") ||
		strings.HasPrefix(relPath, ".forgejo/workflows/") ||
		relPath == ".github" ||
		relPath == ".circleci"
}

// resolveExisting resolves symlinks in p as far as p exists: it finds
// the deepest existing ancestor, EvalSymlinks it, and re-appends the
// missing tail elements. ok is false when no ancestor exists or any
// EvalSymlinks call fails; callers treat that as fail-closed.
func resolveExisting(p string) (string, bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	var tail []string
	cur := abs
	for {
		if _, err := os.Lstat(cur); err == nil {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", false
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, true
		} else if !os.IsNotExist(err) {
			// Only a missing path is recoverable by re-appending the
			// missing tail; any other error (permission denied, ...)
			// means what is below cannot be verified, so fail closed.
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// insidePath reports whether p is root or lies under it, using a
// separator-aware prefix check so /repo2 is not inside /repo.
func insidePath(root, p string) bool {
	if p == root {
		return true
	}
	return strings.HasPrefix(p, root+string(filepath.Separator))
}
