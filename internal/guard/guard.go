// Package guard scans a git repository's tracked files for material
// that must not be published: lines matching a secret pattern and
// lines carrying a private term. It is what a repo runs before it is
// made public (memorai guard, wired to git's pre-push hook by
// scripts/pre-push). Findings name the file, line and rule or term —
// never the secret text itself.
package guard

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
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

// MinTermLen is the shortest term the scan looks for: shorter terms
// match on every word and only produce noise. Terms under it are not
// silently dropped — the caller reports each one on stderr (see
// ShortTermWarning).
const MinTermLen = 4

// maxNulProbe is how far into a file the binary probe looks: a NUL
// byte in the first 8 KiB marks the file binary and it is skipped
// (the same probe as facts.FindLiteral).
const maxNulProbe = 8 << 10

// zeroBlob is the object ID git uses for the "no blob" side of a diff
// entry (a file the commit adds, or none when it deletes one).
const zeroBlob = "0000000000000000000000000000000000000000"

// Check scans every tracked file of the git repository at repo for
// secret patterns and the given terms (case-insensitive; terms under
// MinTermLen chars are skipped). A file's or directory's NAME is
// scanned as well — a term in a path is a finding on its own,
// reported with Line 0 (there is no line in a name). Binary files
// are skipped; a submodule checkout is not read (only its path), a
// symlink is scanned as its target text (what git stores), never
// followed, and a tracked file deleted in the worktree is skipped. Findings are sorted by file, line, kind and text.
// Only the tracked content is scanned: untracked and
// modified-but-unstaged files are not in the list, and a dirty
// worktree is not an error.
func Check(repo string, terms []string) ([]Finding, error) {
	names, err := trackedFiles(repo)
	if err != nil {
		return nil, err
	}
	lower, orig := prepareTerms(terms)
	var out []Finding
	for _, name := range names {
		out = append(out, pathFinding(name, name, lower, orig)...)
		full := filepath.Join(repo, name)
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the worktree, not yet staged
		}
		if err != nil {
			return nil, fmt.Errorf("memorai: guard: %w", err)
		}
		var data []byte
		switch {
		case info.IsDir():
			// A submodule gitlink: another repository's checkout,
			// guarded on its own — only its path is scanned here.
			continue
		case info.Mode()&fs.ModeSymlink != 0:
			// What git stores for a symlink is its target text;
			// following it would read (or fail on) something that
			// is not part of this repository.
			target, err := os.Readlink(full)
			if err != nil {
				return nil, fmt.Errorf("memorai: guard: %w", err)
			}
			data = []byte(target)
		default:
			data, err = os.ReadFile(full)
			if err != nil {
				return nil, fmt.Errorf("memorai: guard: %w", err)
			}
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
// --not <destination sha>"), its message and every blob it adds or
// changes. A merge commit is scanned with the combined diff: the
// files that differ from every parent, so the lines the conflict
// resolution itself introduces are covered (a merge with no flag
// shows as empty). Unlike Check, which reads the worktree, this reads
// the objects that the pushed refs name, so a secret removed only in
// an uncommitted worktree edit is still found. As with Check, a
// file's or directory's name is scanned too (Line 0), and Findings
// carry File "<short-sha>:<path>" for a blob or path line (short-sha
// = the first 7 hash chars) and "<short-sha>:message" for a
// commit-message line; Line is 1-based within the blob or message.
// Binary blobs (a NUL in the first 8 KiB) are skipped. Submodule
// gitlinks (mode 160000) carry another repository's commit sha, not
// a blob of this one: their pointer is not read, only their path is
// scanned. As with Check, findings carry the rule name or the term —
// never the secret text.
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
			path := recs[i+1]
			if meta[1] == "160000" {
				// A submodule pointer: the sha is a commit in
				// another repository, not a blob here — the
				// pointer is not read, the path is scanned.
				out = append(out, pathFinding(path, label+":"+path, lower, orig)...)
				continue
			}
			newBlob := meta[len(meta)-2]
			if newBlob == zeroBlob {
				// A deletion publishes nothing: removing a
				// private-named path must not be refused.
				continue
			}
			out = append(out, pathFinding(path, label+":"+path, lower, orig)...)
			data, err := catObject(repo, "blob", newBlob)
			if err != nil {
				return nil, err
			}
			if isBinary(data) {
				continue
			}
			out = append(out, scanLines(data, label+":"+path, lower, orig)...)
		}
	}
	sortFindings(out)
	return out, nil
}

// CheckTag scans an annotated tag object: its name, tagger line and
// annotation are transferred with the tag, so a term or secret in the
// annotation is a finding even when the tagged commit is already at
// the destination. The finding file is "<short-sha>:tag" and Line is
// 1-based within the tag object.
func CheckTag(repo, tagSHA string, terms []string) ([]Finding, error) {
	data, err := catObject(repo, "tag", tagSHA)
	if err != nil {
		return nil, err
	}
	lower, orig := prepareTerms(terms)
	out := scanLines(data, tagSHA[:7]+":tag", lower, orig)
	sortFindings(out)
	return out, nil
}

// Scan scans one text (a path, a ref name, a message) for secret
// patterns and the given terms, returning findings under file. It is
// the same scan a file's content gets, for the names a push
// publishes.
func Scan(text, file string, terms []string) []Finding {
	lower, orig := prepareTerms(terms)
	return scanLines([]byte(text), file, lower, orig)
}

// prepareTerms normalizes terms for the scan: drop terms under
// MinTermLen, dedupe case-insensitively, and keep the original
// spelling for reporting.
func prepareTerms(terms []string) (lower []string, orig map[string]string) {
	orig = map[string]string{}
	for _, term := range terms {
		if len(term) < MinTermLen {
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

// pathFinding scans a file or directory name for terms and secret
// patterns, reporting it on Line 0 (a name has no line).
func pathFinding(path, label string, lower []string, orig map[string]string) []Finding {
	out := scanLines([]byte(path), label, lower, orig)
	for i := range out {
		out[i].Line = 0
	}
	return out
}

// ShortTermWarning is the one stderr line for a term the scan skips
// because it is under MinTermLen. A term that itself matches a secret
// pattern is not echoed: the warning must not print the thing it
// warns about.
func ShortTermWarning(term string) string {
	if secrets.Contains(term) {
		return fmt.Sprintf("guard: term ignored (under %d chars, matches a secret pattern)", MinTermLen)
	}
	return fmt.Sprintf("guard: term %q ignored (under %d chars)", term, MinTermLen)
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

// catObject returns the bytes of the git object of type typ and id in
// repo: for a blob, the content as committed, exactly what a push of
// that commit would transfer; for a tag, the tag object itself.
func catObject(repo, typ, id string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", repo}, "cat-file", typ, id)...)
	cmd.Env = guardLocalEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("memorai: guard: git cat-file %s: %v", typ, err)
	}
	return out, nil
}

// Toplevel returns the git repository root containing dir
// (`git rev-parse --show-toplevel`): a nested path (repo/internal)
// resolves to the root, so the guard covers the whole repository and
// the own-name check sees the root's base name.
func Toplevel(dir string) (string, error) {
	out, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	top := strings.TrimSpace(out)
	if top == "" {
		return "", fmt.Errorf("memorai: guard: git rev-parse --show-toplevel: empty result")
	}
	return top, nil
}

// PushURL is the URL the push actually goes to for remote: the
// remote's pushurl when it has one, its fetch URL otherwise; when
// remote is not a configured remote name, it is used as a URL as-is.
func PushURL(repo, remote string) (string, error) {
	out, err := gitDestOutput(repo, "remote", "get-url", "--push", remote)
	if err != nil {
		return remote, nil
	}
	url := strings.TrimSpace(out)
	if url == "" {
		return remote, nil
	}
	return strings.Fields(url)[0], nil
}

// RemoteShas lists the object ids the destination at url advertises
// (every ref, via `git ls-remote url`), unique and sorted: the real
// state of the push destination, not the local tracking refs (which
// may be stale, or reflect a different URL than the pushurl).
func RemoteShas(repo, url string) ([]string, error) {
	out, err := gitDestOutput(repo, "ls-remote", "--", url)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var shas []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		shas = append(shas, f[0])
	}
	sort.Strings(shas)
	return shas, nil
}

// ObjectPresent reports whether id exists in the local object store
// (any type: a commit, a tag, a blob). A destination sha that is not
// present locally cannot bound a rev-list range, so the caller uses
// it conservatively.
func ObjectPresent(repo, id string) bool {
	return gitExit(repo, "cat-file", "-e", id) == nil
}

// ObjectType returns the git object type of id (commit, tag, blob,
// tree).
func ObjectType(repo, id string) (string, error) {
	out, err := gitOutput(repo, "cat-file", "-t", id)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// guardLocalEnv is the environment of the guard's local reads: no
// system config, and no lazy fetch — in a partial clone a missing
// object is an error (the guard fails closed), never a fetch from the
// remote (git 2.45+; older git ignores the setting).
func guardLocalEnv() []string {
	return append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1")
}

// gitOutput runs git in dir with the local-read environment and
// returns its stdout.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = guardLocalEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("memorai: guard: git %s: %v (is %s a git repository?)",
			strings.Join(args, " "), err, dir)
	}
	return string(out), nil
}

// gitDestOutput runs git in dir WITH the system config and returns
// its stdout. It is for the calls that resolve or contact the push
// destination: the push itself reads the system config, so the guard
// must too — on macOS the credential helper (osxkeychain) and any
// url.insteadOf rewrite can live there, and without them ls-remote
// cannot read a private remote and the guard would refuse every push.
func gitDestOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		// Only the subcommand is named: the arguments carry the
		// destination URL, which may embed a credential.
		return "", fmt.Errorf("memorai: guard: git %s on the push destination failed: %v", args[0], err)
	}
	return string(out), nil
}

// gitExit runs git in dir with the local-read environment and reports
// whether it succeeded.
func gitExit(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = guardLocalEnv()
	return cmd.Run()
}
