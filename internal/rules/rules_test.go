package rules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/propagate"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

const (
	beginMarker = "<!-- memorai:rules:begin (generated from memorAI; edit the rules there, not here) -->"
	endMarker   = "<!-- memorai:rules:end -->"
)

func TestUpsertAppendsThenReplaces(t *testing.T) {
	body := "Use tabs for indentation."
	got, err := Upsert("# Mine\n", body)
	if err != nil {
		t.Fatalf("Upsert (append): %v", err)
	}
	if !strings.HasPrefix(got, "# Mine\n") {
		t.Errorf("appended content = %q, want the original \"# Mine\" first", got)
	}
	wantAppend := "# Mine\n" + "\n" + beginMarker + "\n" + body + "\n" + endMarker + "\n"
	if got != wantAppend {
		t.Errorf("append = %q\nwant      %q", got, wantAppend)
	}

	// A second upsert with a new body replaces only the section; the
	// hand-written text before and after the markers stays
	// byte-identical.
	marked := wantAppend + "\nTrailer\n"
	got2, err := Upsert(marked, "Use spaces for indentation.")
	if err != nil {
		t.Fatalf("Upsert (replace): %v", err)
	}
	if !strings.HasPrefix(got2, "# Mine\n\n") {
		t.Errorf("replaced content = %q, want the original text before the markers byte-identical", got2)
	}
	if !strings.HasSuffix(got2, "\nTrailer\n") {
		t.Errorf("replaced content = %q, want the text after the markers byte-identical", got2)
	}
	wantReplace := "# Mine\n\n" + beginMarker + "\n" + "Use spaces for indentation." + "\n" + endMarker + "\n\nTrailer\n"
	if got2 != wantReplace {
		t.Errorf("replace = %q\nwant      %q", got2, wantReplace)
	}

	// CRLF text outside the markers: every byte outside the section
	// is preserved; the section itself is written with LF (the \r that
	// used to trail the marker lines belonged to the section, not to
	// the outside text).
	crlf := "line one\r\nline two\r\n" + beginMarker + "\r\nold body\r\n" + endMarker + "\r\nline four\r\n"
	got3, err := Upsert(crlf, "new body")
	if err != nil {
		t.Fatalf("Upsert (CRLF): %v", err)
	}
	if !strings.HasPrefix(got3, "line one\r\nline two\r\n") {
		t.Errorf("CRLF content before the markers changed: %q", got3)
	}
	if !strings.HasSuffix(got3, "\nline four\r\n") {
		t.Errorf("CRLF content after the markers changed: %q", got3)
	}
	wantCRLF := "line one\r\nline two\r\n" + beginMarker + "\n" + "new body" + "\n" + endMarker + "\nline four\r\n"
	if got3 != wantCRLF {
		t.Errorf("CRLF replace = %q\nwant           %q", got3, wantCRLF)
	}
}

func TestUpsertRefusesBrokenMarkers(t *testing.T) {
	cases := map[string]string{
		"only begin": "# Mine\n\n" + beginMarker + "\nsome section\n",
		"only end":   "# Mine\n\n" + endMarker + "\nsome section\n",
		"two begins": beginMarker + "\nA\n" + beginMarker + "\nB\n" + endMarker + "\n",
		"two ends":   beginMarker + "\nA\n" + endMarker + "\n" + endMarker + "\n",
	}
	for name, content := range cases {
		got, err := Upsert(content, "body")
		if err == nil {
			t.Errorf("%s: Upsert succeeded, want a refusal: %q", name, got)
		}
		if got != content {
			t.Errorf("%s: content changed to %q, want it untouched", name, got)
		}
	}
}

// newRulesEnv creates a data home with two global rules, a "site" role
// with one rule, a target repo (role site) whose rule files already
// carry the memorAI section, and a global config file outside any git
// repo. All files are aged so the quiet window never fires. It returns
// the home, the global config file path, the repo path and the repo ID.
func newRulesEnv(t *testing.T) (home, globalFile, repoPath, repoID string) {
	t.Helper()
	setTestIdentity(t)
	now := time.Now()

	home = t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	mustWrite(t, filepath.Join(home, "rules", "alpha.md"), "- First rule.\n- Second rule.\n")
	mustWrite(t, filepath.Join(home, "rules", "beta.md"), "- Third rule.\n")
	mustWrite(t, filepath.Join(home, "rules", "roles", "site", "extra.md"), "- Site-only rule.\n")

	globalDir := t.TempDir()
	globalFile = filepath.Join(globalDir, "CLAUDE.md")
	mustWrite(t, globalFile, "# Global\n\n"+beginMarker+"\n- Old body\n"+endMarker+"\n")
	// A second configured global file: it has no section yet, so the
	// first plan is a "new" shape that only appends.
	globalFile2 := filepath.Join(globalDir, "QWEN.md")
	mustWrite(t, globalFile2, "# Agent rules\n")
	writeConfig(t, home, store.Config{
		Roots:               []string{},
		LiveConfigDirs:      []string{},
		QuietMinutes:        10,
		GraduationThreshold: 10,
		GlobalRuleFiles:     []string{globalFile, globalFile2},
		RepoRuleFiles:       []string{"CLAUDE.md"},
		PrivateTerms:        []string{},
	})

	repoPath = filepath.Join(t.TempDir(), "r")
	newRepo(t, repoPath, map[string]string{
		"CLAUDE.md": "# Repo rules\n\n" + beginMarker + "\n- Old section\n" + endMarker + "\n",
		"README.md": "readme\n",
	})
	repoID = gitRootID(t, repoPath)
	if err := repos.Save(home, []repos.Repo{{ID: repoID, Path: repoPath, Role: "site"}}); err != nil {
		t.Fatalf("repos.Save: %v", err)
	}
	for _, p := range []string{globalFile, globalFile2, filepath.Join(repoPath, "CLAUDE.md")} {
		if err := os.Chtimes(p, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
			t.Fatalf("chtimes %s: %v", p, err)
		}
	}
	return home, globalFile, repoPath, repoID
}

func writeConfig(t *testing.T, home string, cfg store.Config) {
	t.Helper()
	if err := store.WriteJSON(filepath.Join(home, "config.json"), cfg); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestGlobalRulesAlwaysAsk(t *testing.T) {
	home, globalFile, _, _ := newRulesEnv(t)
	now := time.Now()

	cs, err := Plan(home, loadCfg(t, home))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(cs) != 3 {
		t.Fatalf("Plan returned %d changes, want 3: %v", len(cs), cs)
	}
	global := map[string]propagate.Change{}
	for _, c := range cs {
		if c.Repo == "global" {
			global[c.File] = c
		}
	}
	if len(global) != 2 {
		t.Fatalf("Plan produced %d global changes, want 2", len(global))
	}
	gc := global[globalFile]
	if gc.Labels.Kind != "rule" || gc.Labels.Origin != "stated" || gc.Labels.Target != "live_config" || gc.Labels.RepoRole != "global" {
		t.Errorf("global labels = %+v, want kind=rule origin=stated target=live_config repo_role=global", gc.Labels)
	}
	if gc.Labels.Shape != "exact" {
		t.Errorf("global shape = %q, want exact (the file has the markers)", gc.Labels.Shape)
	}
	if gc.RepoPath != "" || !filepath.IsAbs(gc.File) {
		t.Errorf("global RepoPath/File = %q/%q, want empty repo path and an absolute file", gc.RepoPath, gc.File)
	}
	if len(gc.Edits) != 1 || gc.Edits[0].Old != "# Global\n\n"+beginMarker+"\n- Old body\n"+endMarker+"\n" {
		t.Fatalf("global edit = %+v, want a single whole-file edit with the current content as Old", gc.Edits)
	}

	// Fifty approvals for the change's key: the hard floor still keeps
	// it queued.
	for i := 0; i < 50; i++ {
		if err := ledger.Append(home, ledger.Outcome{
			ChangeID: fmt.Sprintf("seed-%02d", i),
			Labels:   gc.Labels,
			Decision: "approved",
			By:       "human",
			At:       now.Add(-time.Duration(i+1) * time.Hour),
			Repo:     "global",
		}); err != nil {
			t.Fatalf("ledger.Append: %v", err)
		}
	}
	applied, queued, err := propagate.Apply(home, cs, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applied) != 0 || len(queued) != 3 {
		t.Fatalf("Apply applied %d, queued %d; want 0, 3 (the hard floor keeps rule changes queued)", len(applied), len(queued))
	}

	original, err := os.ReadFile(globalFile)
	if err != nil {
		t.Fatalf("read global file: %v", err)
	}
	if err := propagate.Approve(home, gc.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	got, err := os.ReadFile(globalFile)
	if err != nil {
		t.Fatalf("read global file after approve: %v", err)
	}
	if !strings.Contains(string(got), "- First rule.\n- Second rule.") || !strings.Contains(string(got), "- Third rule.") {
		t.Errorf("approved global file = %q, want the rendered rules body", got)
	}
	if strings.Contains(string(got), "- Old body") {
		t.Errorf("approved global file still holds the old section body: %q", got)
	}
	bak, err := os.ReadFile(globalFile + ".memorai-bak")
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if !bytes.Equal(bak, original) {
		t.Errorf("backup = %q, want the exact original bytes %q", bak, original)
	}
	outs, err := ledger.Load(home)
	if err != nil {
		t.Fatalf("ledger.Load: %v", err)
	}
	approved := 0
	for _, o := range outs {
		if o.Decision == "approved" && o.ChangeID == gc.ID {
			if o.Commit != "" {
				t.Errorf("approved global outcome has commit %q, want empty (no repo there)", o.Commit)
			}
			approved++
		}
	}
	if approved != 1 {
		t.Errorf("ledger has %d approved outcomes for the change, want 1", approved)
	}
	pending, err := propagate.Pending(home)
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if len(pending) != 2 {
		t.Errorf("%d pending changes left, want 2 (the other two stay queued)", len(pending))
	}
}

func TestPlanResolvesGlobalRulePaths(t *testing.T) {
	setTestIdentity(t)
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	mustWrite(t, filepath.Join(home, "rules", "a.md"), "- One.\n")

	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	tildeFile := filepath.Join(userHome, "x.md")
	mustWrite(t, tildeFile, "# Tilde\n")
	absFile := filepath.Join(t.TempDir(), "abs.md")
	mustWrite(t, absFile, "# Abs\n")
	writeConfig(t, home, store.Config{
		GraduationThreshold: 10,
		QuietMinutes:        10,
		GlobalRuleFiles:     []string{"~/x.md", absFile, "rel/x.md"},
		RepoRuleFiles:       []string{},
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cs, err := Plan(home, cfg)
	if err == nil {
		t.Fatal("Plan accepted a relative global rule path; want an error")
	}
	if !strings.Contains(err.Error(), "rel/x.md") {
		t.Errorf("error %q does not name the offending path", err)
	}
	if len(cs) != 2 {
		t.Fatalf("Plan returned %d changes, want 2 (tilde and absolute only):\n%v", len(cs), cs)
	}
	got := map[string]bool{}
	for _, c := range cs {
		got[c.File] = true
	}
	if !got[tildeFile] {
		t.Errorf("Plan did not resolve ~/x.md to %s; changes: %v", tildeFile, cs)
	}
	if !got[absFile] {
		t.Errorf("Plan dropped the absolute path %s; changes: %v", absFile, cs)
	}
}

// TestPlanRefusesSecretBody: a rule file whose rendered body matches a
// secret pattern is refused: Plan returns an error and plans nothing,
// so no change can carry the material into a rule file.
func TestPlanRefusesSecretBody(t *testing.T) {
	setTestIdentity(t)
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	secret := "token = abcdef" + "123456"
	mustWrite(t, filepath.Join(home, "rules", "bad.md"), "- A rule.\n"+secret+"\n")

	marked := filepath.Join(t.TempDir(), "CLAUDE.md")
	mustWrite(t, marked, "# Global\n\n"+beginMarker+"\n- Old body\n"+endMarker+"\n")
	writeConfig(t, home, store.Config{
		GraduationThreshold: 10,
		QuietMinutes:        10,
		GlobalRuleFiles:     []string{marked},
		RepoRuleFiles:       []string{},
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cs, err := Plan(home, cfg)
	if err == nil {
		t.Fatalf("Plan succeeded for a rules body that matches a secret pattern; want a refusal")
	}
	if len(cs) != 0 {
		t.Errorf("Plan returned %d changes for a secret body, want none:\n%v", len(cs), cs)
	}
}

func TestPlanEmptyBody(t *testing.T) {
	setTestIdentity(t)
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	// No rules/*.md files: the body renders empty.

	unmarked := filepath.Join(t.TempDir(), "unmarked.md")
	mustWrite(t, unmarked, "# Agent rules\n")
	marked := filepath.Join(t.TempDir(), "marked.md")
	mustWrite(t, marked, "# Global\n\n"+beginMarker+"\n- Old body\n"+endMarker+"\n")
	writeConfig(t, home, store.Config{
		GraduationThreshold: 10,
		QuietMinutes:        10,
		GlobalRuleFiles:     []string{unmarked, marked},
		RepoRuleFiles:       []string{},
	})
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cs, err := Plan(home, cfg)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	byFile := map[string]propagate.Change{}
	for _, c := range cs {
		byFile[c.File] = c
	}
	if _, ok := byFile[unmarked]; ok {
		t.Errorf("Plan proposes appending an empty section to a file without markers:\n%+v", byFile[unmarked])
	}
	c, ok := byFile[marked]
	if !ok {
		t.Fatalf("Plan produced no change for the marked file; want the section emptied:\n%v", cs)
	}
	want := "# Global\n\n" + beginMarker + "\n\n" + endMarker + "\n"
	if len(c.Edits) != 1 || c.Edits[0].New != want {
		t.Errorf("emptyed section edit = %+v, want New %q", c.Edits, want)
	}
}

func TestApproveRefusesStaleRuleChange(t *testing.T) {
	home, globalFile, repoPath, _ := newRulesEnv(t)
	now := time.Now()

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cs, err := Plan(home, cfg)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	byFile := map[string]propagate.Change{}
	for _, c := range cs {
		byFile[c.RepoPath+"\x00"+c.File] = c
	}
	gc := byFile["\x00"+globalFile]
	rc := byFile[repoPath+"\x00CLAUDE.md"]
	if _, ok := byFile[repoPath+"\x00CLAUDE.md"]; !ok {
		t.Fatalf("Plan produced no per-repo change:\n%v", cs)
	}

	// Queue both changes.
	if _, _, err := propagate.Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// The rule sources change while both changes sit in the queue:
	// the queued content no longer matches a fresh plan. The global
	// body gains a rule; the site role body is replaced, which is
	// what the per-repo change renders from.
	mustWrite(t, filepath.Join(home, "rules", "gamma.md"), "- New rule.\n")
	mustWrite(t, filepath.Join(home, "rules", "roles", "site", "extra.md"), "- Replaced site rule.\n")

	if err := propagate.Approve(home, gc.ID, now); err == nil {
		t.Fatal("Approve succeeded for a rule change whose sources changed since it was queued; want a refusal")
	}
	if err := propagate.Approve(home, rc.ID, now); err == nil {
		t.Fatal("Approve succeeded for a per-repo rule change whose sources changed since it was queued; want a refusal")
	}
	got, err := os.ReadFile(globalFile)
	if err != nil {
		t.Fatalf("read global file: %v", err)
	}
	if !strings.Contains(string(got), "- Old body") {
		t.Errorf("global file was written from a stale queue entry: %q", got)
	}
	repoRule, err := os.ReadFile(filepath.Join(repoPath, "CLAUDE.md"))
	if err != nil {
		t.Fatalf("read repo rule file: %v", err)
	}
	if !strings.Contains(string(repoRule), "- Old section") {
		t.Errorf("repo rule file was written from a stale queue entry: %q", repoRule)
	}
	if _, err := os.Stat(globalFile + ".memorai-bak"); !os.IsNotExist(err) {
		t.Errorf("a refused approval must not create a backup: stat err = %v", err)
	}
}

func TestPlanSkipsUpToDateFiles(t *testing.T) {
	home, globalFile, _, _ := newRulesEnv(t)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	// The global file already carries exactly the rendered body.
	body, err := Body(home, "")
	if err != nil {
		t.Fatalf("Body: %v", err)
	}
	mustWrite(t, globalFile, "# Global\n\n"+beginMarker+"\n"+body+"\n"+endMarker+"\n")

	cs, err := Plan(home, cfg)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for _, c := range cs {
		if c.File == globalFile {
			t.Errorf("Plan produced a change for the up-to-date file:\n%+v", c)
		}
	}
}

func TestRuleChangeIDIsStable(t *testing.T) {
	home, _, _, _ := newRulesEnv(t)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	first, err := Plan(home, cfg)
	if err != nil || len(first) == 0 {
		t.Fatalf("Plan = %d changes, err %v; want at least one", len(first), err)
	}
	second, err := Plan(home, cfg)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(first) != len(second) {
		t.Fatalf("two plans produced %d and %d changes", len(first), len(second))
	}
	for i := range first {
		if first[i].ID != second[i].ID || first[i].File != second[i].File {
			t.Errorf("plan %d changed between runs: %+v vs %+v", i, first[i], second[i])
		}
	}
}

func TestApproveHandEditedPendingRuleChange(t *testing.T) {
	home, globalFile, _, _ := newRulesEnv(t)
	now := time.Now()

	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	cs, err := Plan(home, cfg)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var target *propagate.Change
	for i := range cs {
		if cs[i].File == globalFile {
			target = &cs[i]
		}
	}
	if target == nil {
		t.Fatalf("Plan produced no change for the global file")
	}
	if _, _, err := propagate.Apply(home, cs, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Point the pending change at an unrelated file, as a hand-edit
	// would. The fresh plan never produces that file for this ID, so
	// the approval must be refused.
	victim := filepath.Join(filepath.Dir(globalFile), "other.md")
	mustWrite(t, victim, "untouched\n")
	p := filepath.Join(home, "pending", target.ID+".json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read pending: %v", err)
	}
	var c propagate.Change
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatalf("parse pending: %v", err)
	}
	c.File = victim
	data, err = json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal pending: %v", err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write pending: %v", err)
	}

	if err := propagate.Approve(home, target.ID, now); err == nil {
		t.Fatal("Approve succeeded on a hand-edited rule pending file; want a refusal")
	}
	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(got) != "untouched\n" {
		t.Errorf("the unrelated file was rewritten: %q", got)
	}
	if _, err := os.Stat(victim + ".memorai-bak"); !os.IsNotExist(err) {
		t.Errorf("a backup was created for the unrelated file: %v", err)
	}
}

// --- local test helpers (the rules package cannot import propagate's
// internal test helpers, so it keeps its own copies). ---

// setTestIdentity pins the git identity and disables commit signing
// for the whole test, all through the environment, so the tests never
// depend on the machine's git config.
func setTestIdentity(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
}

// gitRootID returns the root-commit ID of the repo at dir.
func gitRootID(t *testing.T, dir string) string {
	t.Helper()
	out, err := runGitOutput(t, dir, "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		t.Fatalf("root id: %v", err)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		t.Fatalf("repo at %s has no commits", dir)
	}
	return fields[0]
}

func runGitOutput(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// loadCfg reads the data home config, failing the test on error.
func loadCfg(t *testing.T, home string) store.Config {
	t.Helper()
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

// newRepo creates a git repo at dir with the initial branch "main",
// containing the given files and a single initial commit.
func newRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if _, err := runGitOutput(t, dir, "init", "-b", "main"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if _, err := runGitOutput(t, dir, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGitOutput(t, dir, "commit", "-m", "initial"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
}

// mustWrite writes content to path or fails the test, creating parent
// directories as needed.
func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
