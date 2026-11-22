package edges

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitIn runs a git command in dir with a fixed test author and
// signing disabled (the same pin the edges_test.go helper uses),
// internal to the package so the unexported tracked stays testable.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir,
		"-c", "user.name=test",
		"-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

// TestTrackedRequiresTheExactPath: tracked is the capture-side
// proof that rel is a tracked file — it must hold only for the
// exact path in the index. A directory that holds tracked files
// (a plain pathspec matches it) and a glob are not proof that the
// exact input path is tracked: they would let a directory or a
// pattern stand in for a file the edge quotes.
func TestTrackedRequiresTheExactPath(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "inner.txt"), []byte("inner\n"), 0o644); err != nil {
		t.Fatalf("write inner: %v", err)
	}
	// A non-ASCII name: git quotes it in ls-files output by default
	// ("caf\303\251.txt"), so the exact match must run on the -z
	// (NUL-separated, unquoted) output, not the quoted line.
	if err := os.WriteFile(filepath.Join(dir, "café.txt"), []byte("accents\n"), 0o644); err != nil {
		t.Fatalf("write café: %v", err)
	}
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-m", "initial")

	if !tracked(dir, "pkg/inner.txt") {
		t.Fatal("tracked(the exact file) = false, want true")
	}
	if !tracked(dir, "café.txt") {
		t.Fatal("tracked(a tracked non-ASCII file) = false, want true (git quotes it by default; -z must not)")
	}
	if tracked(dir, "pkg") {
		t.Fatal("tracked(a directory holding tracked files) = true, want false")
	}
	if tracked(dir, "pk*") {
		t.Fatal("tracked(a glob) = true, want false")
	}
	if tracked(dir, "nope.txt") {
		t.Fatal("tracked(a missing path) = true, want false")
	}
}
