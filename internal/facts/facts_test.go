package facts

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

// git runs a git command in dir with a fixed test author and signing
// disabled, so the tests never depend on the machine's global git
// config.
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
// returns its root commit hash.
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
	return git(t, dir, "rev-parse", "HEAD")
}

// newHomeTracking inits a data home, creates a repo under root with
// the given files, and tracks it. It returns the home and the repo ID.
func newHomeTracking(t *testing.T, root string, files map[string]string) (string, string) {
	t.Helper()
	repoPath := filepath.Join(root, "app")
	newRepo(t, repoPath, files)
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	rs, errs := repos.Scan([]string{root})
	if len(rs) != 1 || len(errs) != 0 {
		t.Fatalf("Scan = %d repos, %d errs, want 1, 0: %+v %v", len(rs), len(errs), rs, errs)
	}
	if err := repos.Save(home, rs); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	return home, rs[0].ID
}

func TestSetKeepsHistory(t *testing.T) {
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	if _, err := Set(home, Fact{ID: "app.version", Kind: "version", Value: "1.0", Origin: "stated"}, now); err != nil {
		t.Fatalf("Set 1.0: %v", err)
	}
	if _, err := Set(home, Fact{ID: "app.version", Kind: "version", Value: "1.1", Origin: "stated"}, now.Add(time.Hour)); err != nil {
		t.Fatalf("Set 1.1: %v", err)
	}

	f, err := Get(home, "app.version")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if f.Value != "1.1" {
		t.Errorf("Value = %q, want %q", f.Value, "1.1")
	}
	if len(f.History) != 1 {
		t.Fatalf("History has %d entries, want 1: %+v", len(f.History), f.History)
	}
	if f.History[0].Value != "1.0" {
		t.Errorf("History[0].Value = %q, want %q", f.History[0].Value, "1.0")
	}
	if f.History[0].ValidTo == "" {
		t.Errorf("History[0].ValidTo is empty, want the time the value was replaced")
	}

	log := git(t, home, "log", "--format=%s")
	for _, want := range []string{"fact: app.version = 1.0", "fact: app.version = 1.1"} {
		if !strings.Contains(log, want) {
			t.Errorf("home log missing commit message %q:\n%s", want, log)
		}
	}
}

func TestSetRejectsSecretValue(t *testing.T) {
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	secret := "sk-" + strings.Repeat("a", 24)
	if _, err := Set(home, Fact{ID: "app.key", Kind: "key", Value: secret, Origin: "stated"}, time.Now()); err == nil {
		t.Fatal("Set accepted a value matching the openai_style_key rule, want an error")
	}
	if _, err := os.Stat(filepath.Join(home, "facts", "app.key.json")); !os.IsNotExist(err) {
		t.Errorf("facts/app.key.json exists after a rejected Set (stat err=%v), want no file", err)
	}
}

// TestSetHeldRefusesSecretField: a secret in ANY string field of the
// fact (not just the value) is refused: the home JSON is agent-facing
// storage and a hand-crafted id, kind, owner or evidence must not
// carry a credential past the Set boundary.
func TestSetHeldRefusesSecretField(t *testing.T) {
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	secret := "sk-" + strings.Repeat("a", 24)
	cases := []struct {
		field string
		fact  Fact
	}{
		{"value", Fact{ID: "app.port", Kind: "service", Value: secret, Origin: "stated"}},
		{"kind", Fact{ID: "app.port", Kind: secret, Value: "8080", Origin: "stated"}},
		{"owner", Fact{ID: "app.port", Kind: "service", Value: "8080", Owner: secret, Origin: "stated"}},
		{"evidence", Fact{ID: "app.port", Kind: "service", Value: "8080", Origin: "stated", Evidence: secret}},
	}
	for _, tc := range cases {
		if _, err := Set(home, tc.fact, time.Now()); err == nil {
			t.Errorf("Set accepted a %s field matching a secret pattern, want an error", tc.field)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "facts", "app.port.json")); !os.IsNotExist(err) {
		t.Errorf("facts/app.port.json exists after rejected Sets (stat err=%v), want no file", err)
	}
}

func TestCopiesAndDrift(t *testing.T) {
	root := t.TempDir()
	home, repoID := newHomeTracking(t, root, map[string]string{
		"README.md": "The app is on `1.0`\n",
	})
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	if _, err := Set(home, Fact{ID: "app.version", Kind: "version", Value: "1.0", Origin: "stated"}, now); err != nil {
		t.Fatalf("Set 1.0: %v", err)
	}
	pattern := "The app is on `(?P<v>[^`]+)`"
	if err := AddUse(home, "app.version", Use{Repo: repoID, Path: "README.md", Pattern: pattern}); err != nil {
		t.Fatalf("AddUse: %v", err)
	}
	if _, err := Set(home, Fact{ID: "app.version", Kind: "version", Value: "1.1", Origin: "stated"}, now.Add(time.Hour)); err != nil {
		t.Fatalf("Set 1.1: %v", err)
	}

	copies, errs := Drift(home)
	if len(errs) != 0 {
		t.Fatalf("Drift returned errors: %v", errs)
	}
	if len(copies) != 1 {
		t.Fatalf("Drift returned %d copies, want 1 (file still says 1.0, fact says 1.1): %+v", len(copies), copies)
	}
	if copies[0].Value != "1.0" {
		t.Errorf("Copy Value = %q, want %q (the stale value in the repo file)", copies[0].Value, "1.0")
	}
	if copies[0].Line != 1 {
		t.Errorf("Copy Line = %d, want 1", copies[0].Line)
	}
}

func TestPatternLostIsReported(t *testing.T) {
	root := t.TempDir()
	home, repoID := newHomeTracking(t, root, map[string]string{
		"README.md": "no version string here\n",
	})
	if _, err := Set(home, Fact{ID: "app.version", Kind: "version", Value: "1.0", Origin: "stated"}, time.Now()); err != nil {
		t.Fatalf("Set: %v", err)
	}
	pattern := "The app is on `(?P<v>[^`]+)`"
	if err := AddUse(home, "app.version", Use{Repo: repoID, Path: "README.md", Pattern: pattern}); err != nil {
		t.Fatalf("AddUse: %v", err)
	}

	f, err := Get(home, "app.version")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if _, errs := Copies(home, f); len(errs) == 0 {
		t.Fatal("Copies returned no error for a use with zero matches, want one containing 'pattern lost'")
	} else {
		var joined strings.Builder
		for _, e := range errs {
			joined.WriteString(e.Error())
			joined.WriteByte('\n')
		}
		if !strings.Contains(joined.String(), "pattern lost") {
			t.Errorf("Copies errors do not mention 'pattern lost': %s", joined.String())
		}
	}
}

func TestFindLiteralDotIsLiteral(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"a.txt": "released 0.7.3rc1 on tuesday\n",
		"b.txt": "released 0X7X3rc1 on tuesday\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	hits, err := FindLiteral([]string{root}, "0.7.3rc1")
	if err != nil {
		t.Fatalf("FindLiteral: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("FindLiteral returned %d hits, want 1 (a regex dot would also match b.txt): %+v", len(hits), hits)
	}
	if !strings.HasSuffix(hits[0].File, "a.txt") {
		t.Errorf("hit File = %q, want the file containing the literal", hits[0].File)
	}
	if hits[0].Line != 1 {
		t.Errorf("hit Line = %d, want 1", hits[0].Line)
	}
}

func TestAddUseRefusesEscapingPath(t *testing.T) {
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	if _, err := Set(home, Fact{ID: "app.version", Kind: "version", Value: "1.0", Origin: "stated"}, time.Now()); err != nil {
		t.Fatalf("Set: %v", err)
	}
	factPath := filepath.Join(home, "facts", "app.version.json")
	before, err := os.ReadFile(factPath)
	if err != nil {
		t.Fatalf("read fact: %v", err)
	}
	for _, p := range []string{"../outside.md", "/etc/hosts", ""} {
		if err := AddUse(home, "app.version", Use{Repo: "abc123", Path: p, Pattern: "(?P<v>[^`]+)"}); err == nil {
			t.Errorf("AddUse accepted path %q, want an error", p)
		}
	}
	after, err := os.ReadFile(factPath)
	if err != nil {
		t.Fatalf("read fact: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("fact file changed after AddUse refused escaping paths, want it untouched")
	}
}

func TestCopiesSkipsEscapingPath(t *testing.T) {
	root := t.TempDir()
	home, repoID := newHomeTracking(t, root, map[string]string{
		"README.md": "The app is on `1.0`\n",
	})
	if _, err := Set(home, Fact{ID: "app.version", Kind: "version", Value: "1.0", Origin: "stated"}, time.Now()); err != nil {
		t.Fatalf("Set: %v", err)
	}
	// A real file outside the repo that the escaping path resolves to:
	// without the check, Copies reads it and reports copies from it.
	if err := os.WriteFile(filepath.Join(root, "outside.md"), []byte("The app is on `9.9`\n"), 0o644); err != nil {
		t.Fatalf("write outside.md: %v", err)
	}
	// Simulate a fact JSON edited by hand: AddUse now refuses such
	// paths, but an old or edited file can still contain one.
	f, err := Get(home, "app.version")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	f.WhereUsed = []Use{{Repo: repoID, Path: "../outside.md", Pattern: "(?P<v>[^`]+)"}}
	if err := store.WriteJSON(filepath.Join(home, "facts", "app.version.json"), f); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}

	copies, errs := Copies(home, f)
	if len(errs) == 0 {
		t.Fatal("Copies returned no error for a use with an escaping path, want one")
	}
	var joined strings.Builder
	for _, e := range errs {
		joined.WriteString(e.Error())
		joined.WriteByte('\n')
	}
	if !strings.Contains(joined.String(), "../outside.md") {
		t.Errorf("Copies errors do not refer to the escaping path: %s", joined.String())
	}
	if len(copies) != 0 {
		t.Errorf("Copies returned %d copies for an escaping path, want none: %+v", len(copies), copies)
	}
}

func TestFindLiteralHidesSecretLines(t *testing.T) {
	root := t.TempDir()
	// Built at runtime so the source line itself matches no rule.
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("api_key = abcdef"+"gh12345 version 0.7.3rc1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	hits, err := FindLiteral([]string{root}, "0.7.3rc1")
	if err != nil {
		t.Fatalf("FindLiteral: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("FindLiteral returned %d hits, want 1: %+v", len(hits), hits)
	}
	if strings.Contains(hits[0].Text, "abcdefgh12345") {
		t.Errorf("hit Text leaks the secret from the line: %q", hits[0].Text)
	}
	if hits[0].Text != "[line hidden: matches a secret pattern]" {
		t.Errorf("hit Text = %q, want the hidden-line marker", hits[0].Text)
	}
}

func TestFindLiteralRefusesEmpty(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := FindLiteral([]string{root}, ""); err == nil {
		t.Fatal("FindLiteral accepted an empty literal, want an error (it would match every line)")
	}
}
