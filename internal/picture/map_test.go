package picture

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// git runs a git command in dir with a fixed test author and signing
// disabled.
func git(t *testing.T, dir string, args ...string) string {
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

// newRepo creates a git repo at dir containing the given files and
// commits them. Returns the repo top directory path.
func newRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	git(t, dir, "init")
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-m", "initial")
	return dir
}

func TestMapListsTrackedFilesWithLastCommit(t *testing.T) {
	dir := t.TempDir()
	repo := newRepo(t, dir, map[string]string{
		"a.go":  "package main\n",
		"b.txt": "hello\n",
	})
	// Untracked file should not appear.
	if err := os.WriteFile(filepath.Join(repo, "untracked.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}
	if len(m.Files) != 2 {
		t.Fatalf("Files has %d entries, want 2: %+v", len(m.Files), m.Files)
	}

	for _, f := range m.Files {
		wantHash := git(t, repo, "log", "-1", "--format=%h", "--", f.Path)
		if f.LastCommit != wantHash {
			t.Errorf("LastCommit for %s = %q, want %q", f.Path, f.LastCommit, wantHash)
		}
		if f.LastDate == "" {
			t.Errorf("LastDate for %s is empty", f.Path)
		}
	}
}

func TestMapGoSymbols(t *testing.T) {
	dir := t.TempDir()
	goSrc := `package main

func Add(a, b int) int { return a + b }
func sub(x int) int    { return x - 1 }

type Counter struct{ n int }
func (c *Counter) Inc() { c.n++ }
`
	testSrc := `package main

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 { t.Fatal() }
}
`
	repo := newRepo(t, dir, map[string]string{
		"main.go":      goSrc,
		"main_test.go": testSrc,
	})

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}

	var mainEntry *FileEntry
	for i := range m.Files {
		if m.Files[i].Path == "main.go" {
			mainEntry = &m.Files[i]
		}
	}
	if mainEntry == nil {
		t.Fatal("main.go not in map")
	}

	kinds := map[string]string{} // name -> kind
	for _, s := range mainEntry.Symbols {
		kinds[s.Name] = s.Kind
	}
	if kinds["Add"] != "func" {
		t.Errorf("Add kind = %q, want func", kinds["Add"])
	}
	if kinds["sub"] != "func" {
		t.Errorf("sub kind = %q, want func", kinds["sub"])
	}
	if kinds["Counter"] != "type" {
		t.Errorf("Counter kind = %q, want type", kinds["Counter"])
	}
	if kinds["Inc"] != "method" {
		t.Errorf("Inc kind = %q, want method", kinds["Inc"])
	}

	// Check signatures.
	sigMap := map[string]string{}
	for _, s := range mainEntry.Symbols {
		sigMap[s.Name] = s.Signature
	}
	if sigMap["Add"] != "func Add(a, b int) int" {
		t.Errorf("Add signature = %q, want %q", sigMap["Add"], "func Add(a, b int) int")
	}
	if sigMap["Inc"] != "func (c *Counter) Inc()" {
		t.Errorf("Inc signature = %q, want %q", sigMap["Inc"], "func (c *Counter) Inc()")
	}

	// Test function in _test.go.
	var testEntry *FileEntry
	for i := range m.Files {
		if m.Files[i].Path == "main_test.go" {
			testEntry = &m.Files[i]
		}
	}
	if testEntry == nil {
		t.Fatal("main_test.go not in map")
	}
	found := false
	for _, s := range testEntry.Symbols {
		if s.Name == "TestAdd" && s.Kind == "test" {
			found = true
		}
	}
	if !found {
		t.Errorf("TestAdd not found as test kind in main_test.go: %+v", testEntry.Symbols)
	}
}

func TestMapFilterByPaths(t *testing.T) {
	dir := t.TempDir()
	repo := newRepo(t, dir, map[string]string{
		"pkg/a/x.go": "package a\n",
		"pkg/a/y.go": "package a\n",
		"pkg/b/z.go": "package b\n",
	})

	m, err := BuildMap(repo, []string{"pkg/a/x.go"})
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}

	for _, f := range m.Files {
		if !strings.HasPrefix(f.Path, "pkg/a/") {
			t.Errorf("filter returned %s, want only pkg/a/ files", f.Path)
		}
	}
	foundX, foundY := false, false
	for _, f := range m.Files {
		if f.Path == "pkg/a/x.go" {
			foundX = true
		}
		if f.Path == "pkg/a/y.go" {
			foundY = true
		}
	}
	if !foundX || !foundY {
		t.Errorf("expected both pkg/a/x.go and pkg/a/y.go, got x=%v y=%v", foundX, foundY)
	}
}

func TestMapNonGoAndBrokenGo(t *testing.T) {
	dir := t.TempDir()
	repo := newRepo(t, dir, map[string]string{
		"script.py": "print('hello')\n",
		"README.md": "# Title\n",
		"data.bin":  "\x00\x01\x02\xff",
		"broken.go": "package main\nfunc broken( {\n",
	})

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}
	if len(m.Files) != 4 {
		t.Fatalf("Files has %d entries, want 4", len(m.Files))
	}

	for _, f := range m.Files {
		if f.Path == "broken.go" {
			if len(f.Symbols) != 0 {
				t.Errorf("broken.go has %d symbols, want 0", len(f.Symbols))
			}
		}
		if f.Path == "script.py" || f.Path == "README.md" || f.Path == "data.bin" {
			if len(f.Symbols) != 0 {
				t.Errorf("%s has %d symbols, want 0", f.Path, len(f.Symbols))
			}
		}
	}
}

func TestMapCapsToPackageSummary(t *testing.T) {
	dir := t.TempDir()

	// Build a repo with 401 tracked files: 200 in pkg/one, 200 in
	// pkg/two, and 1 at the root.
	files := map[string]string{
		"root.go": "package main\n",
	}
	for i := 0; i < 200; i++ {
		files[filepath.Join("pkg", "one", "f"+itoa(i)+".go")] = "package one\n"
	}
	for i := 0; i < 200; i++ {
		files[filepath.Join("pkg", "two", "f"+itoa(i)+".go")] = "package two\n"
	}

	repo := newRepo(t, dir, files)

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}

	rendered := m.Render()

	// Above 400 entries: per-package summary, no per-file lines.
	if strings.Contains(rendered, "root.go") {
		t.Errorf("Render should not contain per-file lines above 400 entries, but found root.go")
	}
	if !strings.Contains(rendered, "pkg/one/") {
		t.Errorf("Render should contain pkg/one/ summary")
	}
	if !strings.Contains(rendered, "pkg/two/") {
		t.Errorf("Render should contain pkg/two/ summary")
	}

	// Each directory line: "<dir>/: <n> files, <m> Go symbols"
	if !strings.Contains(rendered, "200 files") {
		t.Errorf("Render should show 200 files per package, got:\n%s", rendered)
	}
}

func TestMapHasAndKnows(t *testing.T) {
	dir := t.TempDir()
	goSrc := `package a

func Add(a, b int) int { return a + b }
type Counter struct{ n int }
func (c *Counter) Inc() { c.n++ }
`
	repo := newRepo(t, dir, map[string]string{
		"pkg/a/x.go": goSrc,
	})

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}

	if !m.Has("pkg/a/x.go") {
		t.Error("Has(pkg/a/x.go) = false, want true")
	}
	if m.Has("nope.go") {
		t.Error("Has(nope.go) = true, want false")
	}

	if !m.Knows("Add") {
		t.Error("Knows(Add) = false, want true")
	}
	if !m.Knows("Counter.Inc") {
		t.Error("Knows(Counter.Inc) = false, want true")
	}
	if m.Knows("Missing") {
		t.Error("Knows(Missing) = true, want false")
	}
}

// itoa is a minimal int-to-string for test file names (avoids importing
// strconv just for this).
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
