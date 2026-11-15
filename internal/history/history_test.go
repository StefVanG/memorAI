package history

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// copyTree copies dir to a fresh temp dir, preserving structure.
func copyTree(t *testing.T, dir string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), filepath.Base(dir))
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

// fixtureProj is the checked-in Claude Code fixture tree.
func fixtureProj(t *testing.T) string {
	t.Helper()
	p := filepath.Join("testdata", "claude", "proj")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixtures missing: %v", err)
	}
	return p
}

func TestDiscoverSkipsSymlinksAndNonSessions(t *testing.T) {
	proj := copyTree(t, fixtureProj(t))

	// A symlinked file with a session name, pointing at a real session.
	if err := os.Symlink(filepath.Join(proj, "s1.jsonl"), filepath.Join(proj, "linked.jsonl")); err != nil {
		t.Fatal(err)
	}
	// A side directory holding a session file, reached only through a symlinked dir.
	side := filepath.Join(filepath.Dir(proj), "side")
	if err := os.MkdirAll(side, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(side, "s9.jsonl"), []byte("not walked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(side, filepath.Join(proj, "linkeddir")); err != nil {
		t.Fatal(err)
	}

	a := ClaudeCode()
	f, err := Discover(a, proj)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	var got []string
	for _, p := range f.Sessions {
		rel, err := filepath.Rel(proj, p)
		if err != nil {
			t.Fatalf("Rel: %v", err)
		}
		got = append(got, filepath.ToSlash(rel))
	}
	sort.Strings(got)
	want := []string{"badblock.jsonl", "s1.jsonl", "s1/subagents/agent-a1.jsonl", "sdk.jsonl", "tail.jsonl", "unknown.jsonl"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("sessions = %v, want %v", got, want)
	}
	if n := f.Skipped["symlink"]; n != 2 {
		t.Errorf("Skipped[\"symlink\"] = %d, want 2", n)
	}
}

func TestDiscoverMissingRoot(t *testing.T) {
	_, err := Discover(ClaudeCode(), filepath.Join(t.TempDir(), "no-such-root"))
	if err == nil || !strings.Contains(err.Error(), "no-such-root") {
		t.Fatalf("err = %v, want an error naming the missing root", err)
	}
}

func TestParseRefusesSymlink(t *testing.T) {
	proj := copyTree(t, fixtureProj(t))
	a := ClaudeCode()
	f, err := Discover(a, proj)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	var s1 string
	for _, p := range f.Sessions {
		if filepath.Base(p) == "s1.jsonl" {
			s1 = p
		}
	}
	if s1 == "" {
		t.Fatal("s1.jsonl not discovered")
	}
	if err := os.Remove(s1); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(proj, "tail.jsonl")
	if err := os.Symlink(target, s1); err != nil {
		t.Fatal(err)
	}
	_, err = a.Parse(s1)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Parse(symlink) err = %v, want 'not a regular file'", err)
	}
}

func TestLineTooLong(t *testing.T) {
	over := make([]byte, maxLineBytes+1)
	for i := range over {
		over[i] = 'a'
	}
	_, err := readLines(strings.NewReader(string(over)), func(n int, line []byte) error { return nil })
	if err == nil || err.Error() != "line too long at line 1" {
		t.Fatalf("err = %v, want 'line too long at line 1'", err)
	}
}

func TestSessionSizeCap(t *testing.T) {
	old := maxDecodedBytes
	maxDecodedBytes = 1 << 20
	t.Cleanup(func() { maxDecodedBytes = old })

	// A plain, uncompressed session larger than the lowered 1 MiB
	// cap: the cap applies to every session read, not just the
	// compressed ones (design §8, oversized inputs rejected).
	var b strings.Builder
	pad := strings.Repeat("x", 100)
	for i := 0; i < 30000; i++ {
		fmt.Fprintf(&b, `{"type":"user","sessionId":"s","message":{"role":"user","content":%q}}`+"\n", pad)
	}
	sess := filepath.Join(t.TempDir(), "big.jsonl")
	if err := os.WriteFile(sess, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ClaudeCode().Parse(sess)
	if err == nil || err.Error() != "session over size limit" {
		t.Fatalf("err = %v, want 'session over size limit'", err)
	}
}

func TestParseErrorNeverPrintsContent(t *testing.T) {
	// A quoted value in a parse error that is not a short
	// identifier is file text: it becomes <unprintable> (design §7,
	// never print content).
	_, err := parseClaudeReader(strings.NewReader(`{"type":"x y\nz"}` + "\n"))
	if err == nil || err.Error() != `unknown entry type "<unprintable>" at line 1` {
		t.Fatalf("err = %v, want unknown entry type \"<unprintable>\" at line 1", err)
	}
	// A short identifier-shaped value is quoted as is.
	_, err = parseClaudeReader(strings.NewReader(`{"type":"brand-new-type"}` + "\n"))
	if err == nil || err.Error() != `unknown entry type "brand-new-type" at line 1` {
		t.Fatalf("err = %v, want the type quoted as is", err)
	}
}

func TestParseErrorNamesBaseNameOnly(t *testing.T) {
	// An open failure names the session by its base name only,
	// never the full path (design §7, never print content).
	dir := t.TempDir()
	_, err := ClaudeCode().Parse(filepath.Join(dir, "nosuch.jsonl"))
	if err == nil {
		t.Fatal("err = nil, want an open error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "nosuch.jsonl") {
		t.Errorf("err = %q, want it to name the file base name", msg)
	}
	if strings.Contains(msg, dir) {
		t.Errorf("err = %q, must not contain the full path %q", msg, dir)
	}
}

func TestReadLinesTailRules(t *testing.T) {
	valid := `{"type":"user","sessionId":"s","message":{"role":"user","content":"hello"}}`
	cut := `{"type":"user","sessionId":"s","message":{"role":"user","content":"cut`

	// A valid last line without a trailing newline is kept and passed to fn.
	var lines []int
	incomplete, err := readLines(strings.NewReader(valid+"\n"+valid), func(n int, line []byte) error {
		lines = append(lines, n)
		return nil
	})
	if err != nil || incomplete || len(lines) != 2 || lines[0] != 1 || lines[1] != 2 {
		t.Fatalf("incomplete = %v, err = %v, lines = %v, want false, nil, [1 2]", incomplete, err, lines)
	}

	// An invalid last line without a trailing newline is dropped: incomplete, no fn call for it.
	called := []int{}
	incomplete, err = readLines(strings.NewReader(valid+"\n"+cut), func(n int, line []byte) error {
		called = append(called, n)
		return nil
	})
	if err != nil || !incomplete {
		t.Fatalf("incomplete = %v, err = %v, want true, nil", incomplete, err)
	}
	if len(called) != 1 || called[0] != 1 {
		t.Fatalf("fn called for lines %v, want only [1]", called)
	}

	// An empty reader: no lines, not incomplete.
	incomplete, err = readLines(strings.NewReader(""), func(n int, line []byte) error {
		t.Fatal("fn called with no input")
		return nil
	})
	if err != nil || incomplete {
		t.Fatalf("incomplete = %v, err = %v, want false, nil", incomplete, err)
	}
}
