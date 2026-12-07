// Package guard scans a git repository's tracked files for material
// that must not be published: lines matching a secret pattern and
// lines carrying a private term. It is what a repo runs before it is
// made public (memorai guard, wired to git's pre-push hook by
// scripts/pre-push). Findings name the file, line and rule or term —
// never the secret text itself.
package guard

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/StefVanG/memorai/internal/secrets"
)

// Finding is one tracked line that must not be published. File is
// relative to the repo root and Line is 1-based. For a secret finding
// Text is the rule name (never the secret itself); for a term finding
// Text is the term.
type Finding struct {
	File string
	Line int
	Kind string // "secret" or "term"
	Text string
}

// minTermLen is the shortest term the scan looks for: shorter terms
// match on every word and only produce noise.
const minTermLen = 4

// maxNulProbe is how far into a file the binary probe looks: a NUL
// byte in the first 8 KiB marks the file binary and it is skipped
// (the same probe as facts.FindLiteral).
const maxNulProbe = 8 << 10

// zeroBlob is the object ID git uses for the "no blob" side of a diff
// entry (a file the commit adds, or none when it deletes one).
const zeroBlob = "0000000000000000000000000000000000000000"

// Check scans every tracked file of the git repository at repo for
// secret patterns and the given terms (case-insensitive; terms under
// minTermLen chars are skipped). Binary files are skipped. Findings
// are sorted by file, line, kind and text. Only the tracked content
// is scanned: untracked and modified-but-unstaged files are not in
// the list, and a dirty worktree is not an error.
func Check(repo string, terms []string) ([]Finding, error) {
	names, err := trackedFiles(repo)
	if err != nil {
		return nil, err
	}
	lower, orig := prepareTerms(terms)
	var out []Finding
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil {
			return nil, fmt.Errorf("memorai: guard: %w", err)
		}
		if isBinary(data) {
			continue
		}
		out = append(out, scanLines(data, name, lower, orig)...)
	}
	sortFindings(out)
	return out, nil
}

// CheckRange scans the commits a push would add: every commit of
// `git rev-list <revs...>` (callers pass the range the destination
// remote lacks, e.g. "<remote-sha>..<local-sha>" or "<local-sha>
// --not --remotes=<remote>"), its message and every blob it adds or
// changes. A merge commit is scanned with the combined diff: the
// files that differ from every parent, so the lines the conflict
// resolution itself introduces are covered (a merge with no flag
// shows as empty). Unlike Check, which reads the worktree, this reads
// the objects that the pushed refs name, so a secret removed only in
// an uncommitted worktree edit is still found. Findings carry File
// "<short-sha>:<path>" for a blob line (short-sha = the first 7 hash
// chars) and "<short-sha>:message" for a commit-message line; Line is
// 1-based within the blob or message. Binary blobs (a NUL in the
// first 8 KiB) are skipped. As with Check, findings carry the rule
// name or the term — never the secret text.
func CheckRange(repo string, revs []string, terms []string) ([]Finding, error) {
	lower, orig := prepareTerms(terms)
	outStr, err := gitOutput(repo, append([]string{"rev-list"}, revs...)...)
	if err != nil {
		return nil, err
	}
	var out []Finding
	for _, sha := range strings.Fields(outStr) {
		label := sha[:7]
		// The commit message is pushed with the commit.
		msg, err := gitOutput(repo, "log", "-1", "--format=%B", sha)
		if err != nil {
			return nil, err
		}
		out = append(out, scanLines([]byte(msg), label+":message", lower, orig)...)
		// The blobs the commit adds or changes. diff-tree -z emits
		// NUL-separated records then the path. A normal commit's
		// record is "<:oldmode> <newmode> <old> <new> <status>";
		// --cc makes a merge commit list the files that differ from
		// every parent — the lines the resolution itself adds — and
		// those records carry one sha per parent before the result,
		// so the new blob is the second-to-last field either way.
		// --root covers the initial commit.
		tree, err := gitOutput(repo, "diff-tree", "-r", "--no-commit-id", "--root", "-z", "--cc", "--raw", sha)
		if err != nil {
			return nil, err
		}
		recs := strings.Split(tree, "\x00")
		for i := 0; i+1 < len(recs); i += 2 {
			meta := strings.Fields(recs[i])
			if len(meta) < 5 {
				continue
			}
			newBlob := meta[len(meta)-2]
			if newBlob == zeroBlob {
				continue // deletion: nothing to scan in this commit
			}
			data, err := catBlob(repo, newBlob)
			if err != nil {
				return nil, err
			}
			if isBinary(data) {
				continue
			}
			out = append(out, scanLines(data, label+":"+recs[i+1], lower, orig)...)
		}
	}
	sortFindings(out)
	return out, nil
}

// prepareTerms normalizes terms for the scan: drop terms under
// minTermLen, dedupe case-insensitively, and keep the original
// spelling for reporting.
func prepareTerms(terms []string) (lower []string, orig map[string]string) {
	orig = map[string]string{}
	for _, term := range terms {
		if len(term) < minTermLen {
			continue
		}
		key := strings.ToLower(term)
		if _, ok := orig[key]; ok {
			continue
		}
		orig[key] = term
		lower = append(lower, key)
	}
	return lower, orig
}

// scanLines scans one blob or commit message for secret patterns and
// the prepared terms, returning findings under the file label. At most
// one secret finding per rule per line (a longer line can match a rule
// twice); a term finding per term per line.
func scanLines(data []byte, file string, lower []string, orig map[string]string) []Finding {
	var out []Finding
	for i, line := range strings.Split(string(data), "\n") {
		seen := map[string]bool{}
		for _, m := range secrets.Find(line) {
			if seen[m.Rule] {
				continue
			}
			seen[m.Rule] = true
			out = append(out, Finding{File: file, Line: i + 1, Kind: "secret", Text: m.Rule})
		}
		l := strings.ToLower(line)
		for _, term := range lower {
			if strings.Contains(l, term) {
				out = append(out, Finding{File: file, Line: i + 1, Kind: "term", Text: orig[term]})
			}
		}
	}
	return out
}

// sortFindings orders findings by file, line, kind and text: the
// deterministic order both scans report in.
func sortFindings(out []Finding) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Text < out[j].Text
	})
}

// trackedFiles returns the repo-relative paths of every tracked file,
// in git's order.
func trackedFiles(repo string) ([]string, error) {
	out, err := gitOutput(repo, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range strings.Split(out, "\x00") {
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// isBinary reports whether data carries a NUL byte in the first
// maxNulProbe bytes.
func isBinary(data []byte) bool {
	n := len(data)
	if n > maxNulProbe {
		n = maxNulProbe
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// catBlob returns the bytes of the git object id in repo: the content
// of a blob as committed, exactly what a push of that commit would
// transfer.
func catBlob(repo, id string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", repo}, "cat-file", "blob", id)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("memorai: guard: git cat-file blob: %v", err)
	}
	return out, nil
}

// gitOutput runs git in dir with the system config disabled and
// returns its stdout.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("memorai: guard: git %s: %v (is %s a git repository?)",
			strings.Join(args, " "), err, dir)
	}
	return string(out), nil
}
