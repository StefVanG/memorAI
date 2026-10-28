// Package gitx performs minimal, safe git writes in target
// repositories. It only ever stages and commits the single file the
// caller names, never pushes, and refuses to write while the repository
// is in a state where a commit would be unsafe: detached HEAD, an
// in-progress rebase, merge, cherry-pick or revert, a dirty target file
// (including edits hidden by assume-unchanged or skip-worktree), a
// path that contains a symlink, or a file touched more recently than
// the quiet window allows.
//
// It deliberately passes no git identity and modifies no environment:
// commits are made with the user's own configured identity, exactly as
// if the user had typed the git commands. memorAI never pushes, but
// the repo's own git hooks (e.g. post-commit) run as the user
// configured them.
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
	{"REVERT_HEAD", "a revert"},
}

// CanWrite reports whether memorAI may write relPath in the repo at
// repo and commit it. It returns ok=false with a human-readable reason
// when any of the following holds:
//   - relPath is empty, absolute or escapes the repo via ".."
//   - the file does not exist (or is a directory)
//   - the path contains a symlink: relPath itself is a symlink, or any
//     directory on the way to it is, because the write could land
//     anywhere the link points
//   - a rebase, merge, cherry-pick or revert is in progress; the
//     markers are located with git rev-parse --git-path, so worktrees
//     are handled
//   - HEAD is detached (git symbolic-ref -q fails)
//   - relPath has uncommitted changes (git status --porcelain is
//     non-empty for it)
//   - relPath is flagged assume-unchanged or skip-worktree (git
//     ls-files -v), because those flags hide local edits from git
//     status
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

	// Lstat each component of the path inside the repo: a symlinked
	// file or parent directory would send the write wherever the link
	// points, which may be outside the repo.
	cur := repo
	for _, comp := range strings.Split(relPath, string(filepath.Separator)) {
		cur = filepath.Join(cur, comp)
		link, err := os.Lstat(cur)
		if err != nil {
			return false, fmt.Sprintf("cannot stat %q: %v", relPath, err)
		}
		if link.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Sprintf("path %q contains a symlink", relPath)
		}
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

	// git status above is blind to local edits hidden by the
	// assume-unchanged or skip-worktree flags; ls-files -v exposes
	// them as "<tag> <path>" where the tag is lowercase (e.g. "h")
	// when assume-unchanged is set and "S" for skip-worktree.
	out, err = runGit(repo, "ls-files", "-v", "--", relPath)
	if err != nil {
		return false, fmt.Sprintf("cannot check index flags of %q: %v", relPath, err)
	}
	if out = strings.TrimSpace(out); out != "" {
		tag := out[0]
		if tag == 'S' || (tag >= 'a' && tag <= 'z') {
			return false, fmt.Sprintf("file %q has a hidden local edit (index flag %q)", relPath, tag)
		}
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
// commit sha. It scans git log -z --format=%H%x00%B for the exact line
// git writes into revert commit messages ("This reverts commit <sha>."),
// so a message that merely quotes the marker does not match, and
// returns the revert commit's SHA and found.
func RevertedBy(repo, sha string) (string, bool, error) {
	if !isFullSHA(sha) {
		return "", false, fmt.Errorf("memorai: %q is not a full 40-character commit hash", sha)
	}
	out, err := runGit(repo, "log", "-z", "--format=%H%x00%B")
	if err != nil {
		return "", false, err
	}
	// With -z every record is NUL-terminated: <sha>\0<msg>\0<sha>\0...
	// The message (the %B body) contains newlines, so the NUL is the
	// only safe record separator.
	records := strings.Split(out, "\x00")
	want := "This reverts commit " + sha + "."
	for i := 0; i+1 < len(records); i += 2 {
		for _, line := range strings.Split(records[i+1], "\n") {
			if strings.TrimSpace(line) == want {
				return strings.TrimSpace(records[i]), true, nil
			}
		}
	}
	return "", false, nil
}

// Unstage resets the index entry of relPath in the repo at repo back to
// HEAD, undoing the staging step of CommitFile after a failed commit.
// The working tree is left untouched. runGit passes --literal-pathspecs,
// so relPath is always treated as a literal file name.
func Unstage(repo, relPath string) error {
	if !filepath.IsLocal(relPath) {
		return fmt.Errorf("memorai: path %q is not a relative path inside the repo", relPath)
	}
	if _, err := runGit(repo, "restore", "--staged", "--", relPath); err != nil {
		return err
	}
	return nil
}

// HeadContent returns the committed (HEAD) bytes of relPath in the repo
// at repo, so a caller can verify that what it read from the working
// tree is exactly what is committed before it rewrites and commits the
// file. The bytes are returned unmodified: no trimming, no newline
// conversion. A file that is absent from HEAD is an error.
func HeadContent(repo, relPath string) ([]byte, error) {
	if !filepath.IsLocal(relPath) {
		return nil, fmt.Errorf("memorai: path %q is not a relative path inside the repo", relPath)
	}
	out, err := gitRaw(repo, "show", "HEAD:"+relPath)
	if err != nil {
		return nil, err
	}
	return out, nil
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
// Every command is run with --literal-pathspecs, so a path like
// ":(top)*" is a file name, not a pathspec pattern. The command
// inherits the caller's environment and git config unmodified, so the
// repo behaves exactly as it does for the user. The error carries
// git's output.
func runGit(dir string, args ...string) (string, error) {
	out, err := gitRaw(dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// gitRaw runs a git command in dir and returns its output untrimmed:
// for byte-exact content (file bytes from git show) trimming would
// corrupt the data. Same --literal-pathspecs and environment contract
// as runGit.
func gitRaw(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"--literal-pathspecs", "-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}
