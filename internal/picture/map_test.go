package picture

import (
	"fmt"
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

func TestMapDoesNotFollowLinks(t *testing.T) {
	dir := t.TempDir()
	repo := newRepo(t, dir, map[string]string{"a.go": "package main\n"})
	outside := t.TempDir()
	outsideGo := filepath.Join(outside, "outside.go")
	if err := os.WriteFile(outsideGo, []byte("package outside\n\nfunc OutsideSecretFunc() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideGo, filepath.Join(repo, "link.go")); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "link.go")
	git(t, repo, "commit", "-m", "add link")

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}
	if !m.Has("link.go") {
		t.Error("Has(link.go) = false, want true: a tracked link stays listed")
	}
	if m.Knows("OutsideSecretFunc") {
		t.Error("Knows(OutsideSecretFunc) = true, want false: the map must not follow links")
	}
}

func TestMapFromSubfolder(t *testing.T) {
	dir := t.TempDir()
	repo := newRepo(t, dir, map[string]string{
		"root.go":    "package main\n",
		"pkg/a/x.go": "package a\n",
		"pkg/a/y.go": "package a\n",
		"pkg/b/z.go": "package b\n",
	})

	fromRoot, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap(repo): %v", err)
	}
	fromSub, err := BuildMap(filepath.Join(repo, "pkg", "a"), nil)
	if err != nil {
		t.Fatalf("BuildMap(repo/pkg/a): %v", err)
	}

	if len(fromRoot.Files) != len(fromSub.Files) {
		t.Fatalf("BuildMap from a subfolder has %d files, from the root %d", len(fromSub.Files), len(fromRoot.Files))
	}
	for i := range fromRoot.Files {
		if fromRoot.Files[i].Path != fromSub.Files[i].Path {
			t.Errorf("Files[%d] from subfolder = %q, from root = %q", i, fromSub.Files[i].Path, fromRoot.Files[i].Path)
		}
	}
}

func TestMapRenderDropsSymbolsWhenLarge(t *testing.T) {
	dir := t.TempDir()
	src := "package main\n\n"
	for i := 0; i < 40; i++ {
		src += fmt.Sprintf("func LongFunction%02d(longParamName int, anotherParamName string) (int, string) { return longParamName, anotherParamName }\n", i)
	}
	files := map[string]string{}
	for i := 0; i < 30; i++ {
		files[filepath.Join("big", "f"+itoa(i)+".go")] = src
	}
	repo := newRepo(t, dir, files)

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}

	rendered := m.Render()
	lines := strings.Split(strings.TrimRight(rendered, "\n"), "\n")
	if len(lines) != 30 {
		t.Fatalf("Render has %d lines, want 30 file lines", len(lines))
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "  ") {
			t.Errorf("symbol line survived above 24 KiB: %q", line)
		}
		if !strings.Contains(line, "40 symbols") {
			t.Errorf("file line %q does not contain 40 symbols", line)
		}
	}
	if len(rendered) > 24<<10 {
		t.Errorf("Render is %d bytes, want <= %d", len(rendered), 24<<10)
	}
}

func TestMapNonASCIIPath(t *testing.T) {
	dir := t.TempDir()
	repo := newRepo(t, dir, map[string]string{
		"città.go": "package main\n",
	})

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}
	for _, f := range m.Files {
		if f.Path == "città.go" {
			if f.LastCommit == "" {
				t.Errorf("LastCommit for città.go is empty, want the commit that added it")
			}
			return
		}
	}
	t.Error("città.go not in map")
}

func TestMapKnowsExactReceiver(t *testing.T) {
	dir := t.TempDir()
	src := `package a

type Count struct{ n int }
type Counter struct{ n int }
func (c *Counter) Inc() { c.n++ }
`
	repo := newRepo(t, dir, map[string]string{"pkg/a/x.go": src})

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}
	if m.Knows("Count.Inc") {
		t.Error(`Knows("Count.Inc") = true, want false: the receiver must match exactly`)
	}
	if !m.Knows("Counter.Inc") {
		t.Error(`Knows("Counter.Inc") = false, want true`)
	}
}

func TestMapKnowsConstsAndVars(t *testing.T) {
	dir := t.TempDir()
	src := `package main

const (
	renderMaxBytes = 24 << 10
	maxGoFileSize  = 1 << 20
)

var sharedCounter int

func Add(a, b int) int { return a + b }
`
	repo := newRepo(t, dir, map[string]string{"main.go": src})

	m, err := BuildMap(repo, nil)
	if err != nil {
		t.Fatalf("BuildMap: %v", err)
	}

	for _, name := range []string{"renderMaxBytes", "maxGoFileSize", "sharedCounter"} {
		if !m.Knows(name) {
			t.Errorf("Knows(%s) = false, want true: top-level consts and vars are indexed", name)
		}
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
	kinds, sigs := map[string]string{}, map[string]string{}
	for _, s := range mainEntry.Symbols {
		kinds[s.Name] = s.Kind
		sigs[s.Name] = s.Signature
	}
	if kinds["renderMaxBytes"] != "const" || kinds["sharedCounter"] != "var" {
		t.Errorf("kinds = %v, want const for renderMaxBytes and var for sharedCounter", kinds)
	}
	if sigs["renderMaxBytes"] != "const renderMaxBytes" || sigs["sharedCounter"] != "var sharedCounter" {
		t.Errorf("signatures = %v, want \"const <name>\" / \"var <name>\"", sigs)
	}

	// Render prints no const/var line, and the symbol counts
	// (level 2 "N symbols", level 3 per-package) exclude them: the
	// map's size stays as measured in fixes H.
	rendered := m.Render()
	for _, line := range strings.Split(rendered, "\n") {
		if strings.Contains(line, "const ") || strings.Contains(line, "var ") {
			t.Errorf("Render prints a const/var line: %q", line)
		}
	}
	if n := renderedSymbolCount(mainEntry.Symbols); n != 1 {
		t.Errorf("renderedSymbolCount = %d, want 1 (only Add renders)", n)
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
