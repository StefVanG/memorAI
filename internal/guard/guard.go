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
	lower := make([]string, 0, len(terms))
	orig := map[string]string{}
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
	var out []Finding
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil {
			return nil, fmt.Errorf("memorai: guard: %w", err)
		}
		if isBinary(data) {
			continue
		}
		for i, line := range strings.Split(string(data), "\n") {
			seen := map[string]bool{}
			for _, m := range secrets.Find(line) {
				if seen[m.Rule] {
					continue
				}
				seen[m.Rule] = true
				out = append(out, Finding{File: name, Line: i + 1, Kind: "secret", Text: m.Rule})
			}
			l := strings.ToLower(line)
			for _, term := range lower {
				if strings.Contains(l, term) {
					out = append(out, Finding{File: name, Line: i + 1, Kind: "term", Text: orig[term]})
				}
			}
		}
	}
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
	return out, nil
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
