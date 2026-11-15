// Package history reads agent history sessions (Claude Code, Codex CLI,
// Qwen Code) into one normalized form: sessions of typed turns (design
// §2, §7). It is read-only over the world: adapters only open files for
// reading. Discovery never follows symlinks, and a session whose shape
// the adapter does not know fails visibly with the offending entry,
// instead of being indexed half (design §7, §8). Turn text never
// reaches errors: failures name only the entry type or line number.
package history

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// maxLineBytes is the per-line size cap at the ingest boundary
// (design §8): a longer line fails the session as "line too long".
const maxLineBytes = 64 << 20

// maxDecodedBytes is the total-bytes cap at the ingest boundary
// (design §8, oversized inputs rejected): any session read — plain
// or compressed — consuming more bytes fails the session as
// "session over size limit". One place, used by every adapter via
// readLines. Tests lower it and restore it with t.Cleanup.
var maxDecodedBytes int64 = 1 << 30

// errOverSize fails a session whose total read bytes pass
// maxDecodedBytes.
var errOverSize = errors.New("session over size limit")

// Kind classifies one normalized turn (docs/history-formats.md).
type Kind string

const (
	User       Kind = "user"
	Meta       Kind = "meta"
	Assistant  Kind = "assistant"
	ToolCall   Kind = "tool_call"
	ToolResult Kind = "tool_result"
	Summary    Kind = "summary"
)

// Origin reports how a session was started (docs/history-formats.md,
// "Session origin"). A delegated or subagent session has its "user"
// turns written by a program or another agent, not by the person:
// pass 1 must not take them as the user's words.
type Origin string

const (
	Interactive Origin = "interactive"
	Delegated   Origin = "delegated"
	Subagent    Origin = "subagent"
)

// Turn is one normalized turn of a session. Text is set for user,
// meta, assistant and summary turns; Tool for tool_call turns;
// IsError for tool_result turns. One entry line can yield several
// turns (for example a user entry carrying a tool_result block).
type Turn struct {
	Line    int
	Time    string
	Kind    Kind
	Text    string
	Tool    string
	IsError bool
}

// Session is one agent's normalized session. ID is the session's
// identity (stable across machines); Digest is the hex SHA-256 over
// the decoded bytes of every accepted line (each line plus "\n", a
// dropped incomplete tail not included), so a copy of the same
// content — compressed or not — has the same Digest, and a session
// that grew is told from one already covered.
type Session struct {
	Adapter      string
	ID           string
	Path         string
	CWD          string
	GitBranch    string
	AgentVersion string
	Started      string
	Origin       Origin
	Digest       string
	Turns        []Turn
	Ignored      map[string]int
	Incomplete   bool
}

// Fingerprint is the session's identity for mining coverage (design
// §4): stable across machines, unlike Path.
func (s Session) Fingerprint() string { return s.Adapter + ":" + s.ID }

// Adapter reads one agent's history.
type Adapter interface {
	// Name is the adapter's config name (e.g. "claude-code").
	Name() string
	// IsSession reports whether a regular file at path is a session.
	IsSession(path string) bool
	// Parse reads one session file. Turn text never reaches the
	// returned error.
	Parse(path string) (Session, error)
}

// Found is the result of Discover under one root.
type Found struct {
	Sessions []string
	// Skipped counts entries that were not sessions, by reason
	// (currently only "symlink").
	Skipped map[string]int
}

// Discover walks root with filepath.WalkDir and reports the regular
// files the adapter recognizes as sessions. Symlinks are never
// followed (a symlinked file or dir counts as Skipped["symlink"],
// design §8). A missing root is an error naming it.
func Discover(a Adapter, root string) (Found, error) {
	f := Found{Skipped: map[string]int{}}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			f.Skipped["symlink"]++
		case d.Type().IsRegular() && a.IsSession(path):
			f.Sessions = append(f.Sessions, path)
		}
		return nil
	})
	if err != nil {
		return Found{}, err
	}
	return f, nil
}

// ByName returns the adapter registered under name, the config
// history key's adapter values: "claude-code", "codex" and
// "qwen-code".
func ByName(name string) (Adapter, bool) {
	switch name {
	case claudeAdapterName:
		return ClaudeCode(), true
	case codexAdapterName:
		return Codex(), true
	case qwenAdapterName:
		return QwenCode(), true
	}
	return nil, false
}

// openSession opens a session file for reading without following
// symlinks: O_NOFOLLOW on the open, then a regular-file requirement
// on the opened file (design §8). A symlink or non-regular file
// fails with "not a regular file". Open and stat failures name the
// file by its base name only, never the full path (design §7,
// never print content).
func openSession(path string) (*os.File, error) {
	base := filepath.Base(path)
	notRegular := fmt.Errorf("history: %s: not a regular file", base)
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		// O_NOFOLLOW fails a symlink with ELOOP; name it properly.
		if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return nil, notRegular
		}
		return nil, openError(base, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, openError(base, err)
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, notRegular
	}
	return f, nil
}

// openError rewrites a file error to name only the session's base
// name (design §7, never print content).
func openError(base string, err error) error {
	if pe, ok := err.(*os.PathError); ok {
		return fmt.Errorf("history: %s: %s", base, pe.Err)
	}
	return err
}

// readLines invokes fn for each newline-terminated line of r (line
// without its "\n", numbered from 1), with the 64 MiB per-line cap
// and the maxDecodedBytes total cap (a read that consumes more
// fails as "session over size limit", design §8). A final line
// without a trailing newline is a session still being written: if it
// is not valid JSON it is dropped and readLines reports incomplete =
// true; if it is valid JSON it is passed to fn and the session is
// complete. Invalid newline-terminated lines are not readLines' job:
// they are handed to fn, whose parse reports "invalid JSON at line n".
func readLines(r io.Reader, fn func(n int, line []byte) error) (incomplete bool, err error) {
	br := bufio.NewReaderSize(r, 1<<20)
	var line []byte
	lineNo := 0
	var consumed int64
	for {
		c, err := br.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, err
		}
		consumed++
		if consumed > maxDecodedBytes {
			return false, errOverSize
		}
		if c == '\n' {
			lineNo++
			if e := fn(lineNo, line); e != nil {
				return false, e
			}
			line = line[:0]
			continue
		}
		line = append(line, c)
		if len(line) > maxLineBytes {
			return false, fmt.Errorf("line too long at line %d", lineNo+1)
		}
	}
	if len(line) == 0 {
		return false, nil
	}
	if len(line) > maxLineBytes {
		return false, fmt.Errorf("line too long at line %d", lineNo+1)
	}
	if !json.Valid(line) {
		return true, nil
	}
	lineNo++
	if e := fn(lineNo, line); e != nil {
		return false, e
	}
	return false, nil
}

// errNoSessionID fails a session whose entries carry no identity.
var errNoSessionID = errors.New("no session id")

// safeValuePattern matches the values errors are allowed to quote
// (design §7, never print content): short identifier-shaped strings.
var safeValuePattern = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,64}$`)

// safeValue renders a value quoted into a parse error: the value
// itself if it matches safeValuePattern, otherwise <unprintable> —
// a value that does not match may be file text.
func safeValue(v string) string {
	if safeValuePattern.MatchString(v) {
		return v
	}
	return "<unprintable>"
}
