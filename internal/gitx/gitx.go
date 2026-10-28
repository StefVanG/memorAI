// Package gitx performs minimal, safe git writes in target
// repositories. It only ever stages and commits the single file the
// caller names, never pushes, and refuses to write while the repository
// is in a state where a commit would be unsafe: detached HEAD, an
// in-progress rebase, merge or cherry-pick, a dirty target file, or a
// file touched more recently than the quiet window allows.
//
// It deliberately passes no git identity and modifies no environment:
// commits are made with the user's own configured identity, exactly as
// if the user had typed the git commands.
package gitx

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// writeBlockers are git control files or directories that mark an
// in-progress operation which must finish before memorAI may commit.
var writeBlockers = []struct {
	name  string
	state string
}{
	{"rebase-merge", "a rebase"},
	{"rebase-apply", "a rebase"},
	{"MERGE_HEAD", "a merge"},
	{"CHERRY_PICK_HEAD", "a cherry-pick"},
}

// CanWrite reports whether memorAI may write relPath in the repo at
// repo and commit it. It returns ok=false with a human-readable reason
// when any of the following holds:
//   - relPath is empty, absolute or escapes the repo via ".."
//   - the file does not exist (or is a directory)
//   - a rebase, merge or cherry-pick is in progress; the markers are
//     located with git rev-parse --git-path, so worktrees are handled
//   - HEAD is detached (git symbolic-ref -q fails)
//   - relPath has uncommitted changes (git status --porcelain is
//     non-empty for it)
//   - the file's mtime is within quiet of now
//
// Any git error that prevents establishing the repo's state is itself a
// refusal: when in doubt, memorAI does not write.
func CanWrite(repo, relPath string, quiet time.Duration, now time.Time) (bool, string) {
	if !filepath.IsLocal(relPath) {
		return false, fmt.Sprintf("path %q is not a relative path inside the repo", relPath)
	}
	info, err := os.Stat(filepath.Join(repo, relPath))
	if err != nil {
		return false, fmt.Sprintf("file %q does not exist in %s", relPath, repo)
	}
	if info.IsDir() {
		return false, fmt.Sprintf("path %q is a directory, not a file", relPath)
	}

	for _, b := range writeBlockers {
		p, err := runGit(repo, "rev-parse", "--git-path", b.name)
		if err != nil {
			return false, fmt.Sprintf("cannot check %s state: %v", b.name, err)
		}
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(repo, abs)
		}
		if _, err := os.Stat(abs); err == nil {
			return false, fmt.Sprintf("repo is in the middle of %s (%s present)", b.state, b.name)
		}
	}

	if _, err := runGit(repo, "symbolic-ref", "-q", "HEAD"); err != nil {
		return false, "HEAD is detached"
	}

	out, err := runGit(repo, "status", "--porcelain", "--", relPath)
	if err != nil {
		return false, fmt.Sprintf("cannot determine status of %q: %v", relPath, err)
	}
	if strings.TrimSpace(out) != "" {
		return false, fmt.Sprintf("file %q has uncommitted changes", relPath)
	}

	if age := now.Sub(info.ModTime()); age < quiet {
		return false, fmt.Sprintf("file %q was touched %s ago (quiet window is %s)",
			relPath, age.Round(time.Second), quiet)
	}
	return true, ""
}

// CommitFile stages relPath and commits only that path in the repo at
// repo with message msg, returning the new commit's full SHA. It never
// pushes, never stages or commits any other path, and passes no git
// identity: the commit is made with the user's own configured
// identity. Callers must check CanWrite first; CommitFile does not.
func CommitFile(repo, relPath, msg string) (string, error) {
	if !filepath.IsLocal(relPath) {
		return "", fmt.Errorf("memorai: path %q is not a relative path inside the repo", relPath)
	}
	if _, err := runGit(repo, "add", "--", relPath); err != nil {
		return "", err
	}
	if _, err := runGit(repo, "commit", "-m", msg, "--", relPath); err != nil {
		return "", err
	}
	sha, err := runGit(repo, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return sha, nil
}

// RevertedBy reports whether a commit on the current branch reverts the
// commit sha. It scans git log --format=%H%x00%B for the line git writes
// into revert commit messages ("This reverts commit <sha>"), matching
// the full 40-character hash, and returns the revert commit's SHA and
// found.
func RevertedBy(repo, sha string) (string, bool, error) {
	if !isFullSHA(sha) {
		return "", false, fmt.Errorf("memorai: %q is not a full 40-character commit hash", sha)
	}
	out, err := runGit(repo, "log", "--format=%H%x00%B")
	if err != nil {
		return "", false, err
	}
	// Records are NUL-separated: <sha>\0<message>\0<sha>\0<message>...
	// The message (the %B body) contains newlines, so the NUL is the
	// only safe record separator.
	records := strings.Split(out, "\x00")
	needle := "This reverts commit " + sha
	for i := 0; i+1 < len(records); i += 2 {
		if strings.Contains(records[i+1], needle) {
			return strings.TrimSpace(records[i]), true, nil
		}
	}
	return "", false, nil
}

// isFullSHA reports whether s is a 40-character hex string.
func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// runGit runs a git command in dir and returns its trimmed output.
// The command inherits the caller's environment and git config
// unmodified, so the repo behaves exactly as it does for the user. The
// error carries git's output.
func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
