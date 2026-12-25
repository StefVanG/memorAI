// ui_memory_test.go: the Memory area of the memorai ui page (v1
// plan C, task 4). The store is seeded the way the user's CLI does
// it — real git repos tracked by a scan, records and a fact stored
// through the same Add and Set the commands run, the fact's copy
// registered with AddUse — and the real handler is driven with the
// session cookie, like the Review area's tests.
package cli

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
)

// uiGit runs git in dir with the system config disabled.
func uiGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	// A fixed identity and no signing: a CI runner has no git
	// identity of its own, so a commit there fails without one.
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=commit.gpgsign", "GIT_CONFIG_VALUE_0=false")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
}

// uiNewRepo creates a git repo at dir on branch main with the given
// files and a single initial commit.
func uiNewRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	uiGit(t, dir, "init", "-b", "main")
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	uiGit(t, dir, "add", "-A")
	uiGit(t, dir, "commit", "-m", "initial")
}

// uiMemorySeed seeds the store the memory tests serve: two tracked
// git repos under one root (alpha holds the fact's drifted copy,
// beta holds no records), a global rule, a repo-scoped decision, and
// a fact whose registered copy the file has drifted from. It returns
// the repos' identities, alpha's path, and the two stored records.
func uiMemorySeed(t *testing.T, s *uiServer) (idA, idB, dirA string, rule, decision records.Record) {
	t.Helper()
	root := t.TempDir()
	dirA = filepath.Join(root, "alpha")
	uiNewRepo(t, dirA, map[string]string{"notes.txt": "the port is 8080\n"})
	uiNewRepo(t, filepath.Join(root, "beta"), map[string]string{"readme.md": "beta repo\n"})
	scanned, errs := repos.Scan([]string{root}, nil, nil)
	if len(errs) != 0 {
		t.Fatalf("scan: %v", errs)
	}
	if len(scanned) != 2 {
		t.Fatalf("scan: %d repos, want 2", len(scanned))
	}
	if err := repos.Save(s.d, "user", scanned); err != nil {
		t.Fatalf("save the repos: %v", err)
	}
	rs, err := repos.Load(s.d)
	if err != nil {
		t.Fatalf("load the repos: %v", err)
	}
	for id, r := range rs {
		if r.Path == filepath.Clean(dirA) {
			idA = id
		}
	}
	if idA == "" {
		t.Fatalf("the alpha repo is not tracked: %v", rs)
	}
	for id := range rs {
		if id != idA {
			idB = id
		}
	}
	evid := []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user at the CLI"}}
	rule = records.Record{Kind: "rule", Key: "ui.mem.rule", Scope: "global",
		Text: "keep the replies short", SourceClass: "S1", Evidence: evid}
	if _, _, err := records.Add(s.d, "user", rule, uiReviewNow); err != nil {
		t.Fatalf("store the rule: %v", err)
	}
	decision = records.Record{Kind: "decision", Key: "ui.mem.driver", Scope: "repo:" + idA,
		Text: "modernc", Question: "which sqlite driver?", SourceClass: "S1", Evidence: evid}
	if _, _, err := records.Add(s.d, "user", decision, uiReviewNow); err != nil {
		t.Fatalf("store the decision: %v", err)
	}
	f := facts.Fact{Key: "app.port", Value: "8081", Kind: "service", SourceClass: "S1", Evidence: evid}
	if _, err := facts.Set(s.d, "user", f, uiReviewNow); err != nil {
		t.Fatalf("store the fact: %v", err)
	}
	if err := facts.AddUse(s.d, "user", "app.port", facts.Use{Repo: idA, Path: "notes.txt", Pattern: `port is (?P<v>\d+)`}); err != nil {
		t.Fatalf("register the copy: %v", err)
	}
	return idA, idB, dirA, rule, decision
}

// TestUIMemoryCounts: the view's counts are the current records of
// the view's scopes — global plus, for "all", every tracked repo,
// for a repo its own — and the facts, which are global. A repo with
// no records shows the global rule only; an unknown repo is a 400
// line, not a panic.
func TestUIMemoryCounts(t *testing.T) {
	s, _ := newTestUIServer(t)
	idA, idB, _, _, _ := uiMemorySeed(t, s)

	for target, what := range map[string]string{
		"/memory?repo=all":    "the all view",
		"/memory?repo=" + idA: "the repo view",
	} {
		rec := uiRequest(t, s, http.MethodGet, target, "", uiCookie(s), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d, want 200: %s", what, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		// The picker names every choice: "all" is a visible option,
		// not a blank line.
		if !strings.Contains(body, `<option value="all"`) || strings.Contains(body, `"all"></option>`) || strings.Contains(body, `"all" selected></option>`) {
			t.Errorf("%s: the picker's all option has no label: %s", what, body)
		}
		for _, want := range []string{"Rules 1", "Decisions 1", "Facts 1"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: the count is missing, want %s: %s", what, want, body)
			}
		}
	}

	rec := uiRequest(t, s, http.MethodGet, "/memory?repo="+idB, "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("the empty repo: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Rules 1") || !strings.Contains(body, "Decisions 0") {
		t.Errorf("the empty repo: the global rule and no repo decisions, want Rules 1 and Decisions 0: %s", body)
	}

	rec = uiRequest(t, s, http.MethodGet, "/memory?repo=nope", "", uiCookie(s), "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown repo: %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "nope") {
		t.Errorf("an unknown repo: the refusal names the value: %s", rec.Body.String())
	}
}

// TestUIMemorySessionText: the page shows the exact report the
// session-start hook prints for the repo — compared line by line
// with SessionStartAt for the same repo — and the brief's record
// lines carry their scope markers: the global rule is marked
// global, the repo's decision repo.
func TestUIMemorySessionText(t *testing.T) {
	s, _ := newTestUIServer(t)
	idA, _, dirA, rule, decision := uiMemorySeed(t, s)

	var buf bytes.Buffer
	if err := SessionStartAt(s.d, s.home, dirA, &buf, uiReviewNow); err != nil {
		t.Fatalf("SessionStartAt: %v", err)
	}
	rec := uiRequest(t, s, http.MethodGet, "/memory?repo="+idA, "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/memory?repo: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if !strings.Contains(body, template.HTMLEscapeString(line)) {
			t.Errorf("the session text: the hook's line is missing: %q\n%s", line, body)
		}
	}
	ruleLine := recall.ShortLine(rule)
	if !strings.Contains(body, `<span class="scope">global</span> `+template.HTMLEscapeString(ruleLine)) {
		t.Errorf("the global rule line: no global marker:\n%s", body)
	}
	decisionLine := recall.ShortLine(decision)
	if !strings.Contains(body, `<span class="scope">repo</span> `+template.HTMLEscapeString(decisionLine)) {
		t.Errorf("the repo decision line: no repo marker:\n%s", body)
	}
}

// TestUIMemorySearch: a search is memorai query for the view's
// scopes — the hit renders with its details link, and the link's
// page shows the record's text and its history line.
func TestUIMemorySearch(t *testing.T) {
	s, _ := newTestUIServer(t)
	idA, _, _, _, decision := uiMemorySeed(t, s)

	rec := uiRequest(t, s, http.MethodGet, "/memory?repo="+idA+"&q=modernc", "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("the search: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "modernc") {
		t.Errorf("the search: the hit is missing: %s", body)
	}
	v := url.Values{}
	v.Set("kind", decision.Kind)
	v.Set("key", decision.Key)
	v.Set("scope", decision.Scope)
	want := "/record?" + v.Encode()
	// The href is HTML: the & of the query are &amp; on the page.
	if !strings.Contains(body, `href="`+template.HTMLEscapeString(s.base+want)+`"`) {
		t.Errorf("the search: the details link is missing, want %s: %s", want, body)
	}

	rec = uiRequest(t, s, http.MethodGet, want, "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("the record page: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	if !strings.Contains(body, decision.Text) {
		t.Errorf("the record page: the text is missing: %s", body)
	}
	histLine := uiReviewNow.UTC().Format(time.RFC3339) + " stated-unverified " + decision.Text
	if !strings.Contains(body, histLine) {
		t.Errorf("the record page: the history line is missing, want %q: %s", histLine, body)
	}
}

// TestUIMemoryDrift: the page's drift box is memorai check's output
// for the same store — the drifted copy's line, the values
// redacted, the repo by its logical name: the shared driftLines is
// the proof the two cannot diverge.
func TestUIMemoryDrift(t *testing.T) {
	s, _ := newTestUIServer(t)
	uiMemorySeed(t, s)

	var out, errOut bytes.Buffer
	if rc := Run([]string{"check"}, &out, &errOut, uiReviewNow); rc != 1 {
		t.Fatalf("check exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	checkLine := strings.TrimSpace(out.String())
	if want := `drift: app.port has "8080" in alpha/notes.txt:1 (want "8081")`; checkLine != want {
		t.Fatalf("check's line is not the seeded drift: %q, want %q", checkLine, want)
	}

	rec := uiRequest(t, s, http.MethodGet, "/memory?repo=all", "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/memory: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), template.HTMLEscapeString(checkLine)) {
		t.Errorf("the drift box: the check's line is missing, want %q:\n%s", checkLine, rec.Body.String())
	}
}

// TestUIMemoryEmptyStore (review focus 5): a fresh home — no repos,
// no records, no facts — renders the memory page and every review
// tab with their empty state, no error.
func TestUIMemoryEmptyStore(t *testing.T) {
	s, _ := newTestUIServer(t)

	rec := uiRequest(t, s, http.MethodGet, "/memory", "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/memory: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"No drift.", "Nothing here."} {
		if !strings.Contains(body, want) {
			t.Errorf("/memory: the empty state is missing, want %q: %s", want, body)
		}
	}
	for _, tab := range []string{"waiting", "decided", "recent"} {
		rec := uiRequest(t, s, http.MethodGet, "/review?tab="+tab, "", uiCookie(s), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("/review?tab=%s: %d, want 200: %s", tab, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Nothing here.") {
			t.Errorf("/review?tab=%s: the empty state is missing: %s", tab, rec.Body.String())
		}
	}
}

// TestUIMemoryEscapes (review focus 2): record text is data, never
// markup — a record whose text holds an img tag with a quote in it
// is shown escaped on the memory page, in the search and on its
// details page, and the raw tag is in no body.
func TestUIMemoryEscapes(t *testing.T) {
	s, _ := newTestUIServer(t)
	uiMemorySeed(t, s)
	text := `"><img src=x onerror=alert(1)>`
	if _, _, err := records.Add(s.d, "user", records.Record{
		Kind: "rule", Key: "ui.mem.img", Scope: "global",
		Text: text, SourceClass: "S1",
		Evidence: []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user at the CLI"}},
	}, uiReviewNow); err != nil {
		t.Fatalf("store the record: %v", err)
	}

	for target, what := range map[string]string{
		"/memory?repo=all":                              "the memory page",
		"/memory?repo=all&q=onerror":                    "the search",
		"/record?kind=rule&key=ui.mem.img&scope=global": "the record page",
	} {
		rec := uiRequest(t, s, http.MethodGet, target, "", uiCookie(s), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d, want 200", what, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "<img") {
			t.Errorf("%s: the raw tag is in the body: %s", what, body)
		}
		if want := template.HTMLEscapeString(text); !strings.Contains(body, want) {
			t.Errorf("%s: the escaped text is missing, want %q: %s", what, want, body)
		}
	}
}

// TestUIMemoryMarkersSameLine: the markers come from the records the
// report was built from. A global and a repo rule that render the
// same line cannot be told apart by the text, so in the repo view the
// line says global/repo, never one of them by chance; the all view's
// report is global-only, so its line says global and nothing says
// repo.
func TestUIMemoryMarkersSameLine(t *testing.T) {
	s, _ := newTestUIServer(t)
	idA, _, _, rule, _ := uiMemorySeed(t, s)
	twin := rule
	twin.Scope = "repo:" + idA
	if _, _, err := records.Add(s.d, "user", twin, uiReviewNow); err != nil {
		t.Fatalf("store the twin rule: %v", err)
	}

	repoView := uiRequest(t, s, http.MethodGet, "/memory?repo="+idA, "", uiCookie(s), "").Body.String()
	if !strings.Contains(repoView, `<span class="scope">global/repo</span>`) {
		t.Errorf("the repo view: the twin line is not marked global/repo:\n%s", repoView)
	}
	allView := uiRequest(t, s, http.MethodGet, "/memory?repo=all", "", uiCookie(s), "").Body.String()
	if strings.Contains(allView, `<span class="scope">repo</span>`) || strings.Contains(allView, `global/repo`) {
		t.Errorf("the all view (global-only report) marks a line repo:\n%s", allView)
	}
	if !strings.Contains(allView, `<span class="scope">global</span>`) {
		t.Errorf("the all view: the global rule is not marked global:\n%s", allView)
	}
}

// TestUIRecordKeepsEvidenceState: the details page shows the record
// the way the search shows it — the resolved state of each evidence
// included (a source that changed since is marked) — and who decided
// it.
func TestUIRecordKeepsEvidenceState(t *testing.T) {
	s, _ := newTestUIServer(t)
	idA, _, _, _, _ := uiMemorySeed(t, s)
	r := records.Record{Kind: "decision", Key: "ui.mem.port", Scope: "repo:" + idA,
		Text: "8080", Question: "which port?", SourceClass: "S2", DecidedBy: "user",
		Evidence: []facts.Evidence{{SourceClass: "S2", Kind: "repo_file", RepoID: idA, RelPath: "notes.txt",
			Fingerprint: "sha256:" + strings.Repeat("0", 64), Summary: "the notes say so"}}}
	if _, _, err := records.Add(s.d, "user", r, uiReviewNow); err != nil {
		t.Fatalf("store the record: %v", err)
	}
	res, err := resolve.NewResolver(s.d, s.home)
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	answers, err := recall.Query(s.d, "ui.mem.port", []string{"global", "repo:" + idA}, queryLimit, res)
	if err != nil || len(answers) == 0 {
		t.Fatalf("query: %v (%d answers)", err, len(answers))
	}
	want := recall.Render(answers[0])
	if !strings.Contains(want, "[") {
		t.Fatalf("the fixture's evidence is not marked by the search: %s", want)
	}
	v := url.Values{}
	v.Set("kind", r.Kind)
	v.Set("key", r.Key)
	v.Set("scope", r.Scope)
	body := uiRequest(t, s, http.MethodGet, "/record?"+v.Encode(), "", uiCookie(s), "").Body.String()
	if !strings.Contains(body, template.HTMLEscapeString(want)) {
		t.Errorf("the details page lost what the search shows:\nwant %s\n%s", want, body)
	}
	if !strings.Contains(body, "decided by: user") {
		t.Errorf("the details page does not say who decided it:\n%s", body)
	}
}

// TestUIMemoryMarkersMovedRepo: when a tracked repo's folder is gone
// (moved, no scan since), its session-start report is the global-only
// one; the markers follow the report, so the twin line says global,
// and the page says the report is global only.
func TestUIMemoryMarkersMovedRepo(t *testing.T) {
	s, _ := newTestUIServer(t)
	idA, _, dirA, rule, _ := uiMemorySeed(t, s)
	twin := rule
	twin.Scope = "repo:" + idA
	if _, _, err := records.Add(s.d, "user", twin, uiReviewNow); err != nil {
		t.Fatalf("store the twin rule: %v", err)
	}
	if err := os.Rename(dirA, dirA+"-moved"); err != nil {
		t.Fatalf("move the repo: %v", err)
	}
	body := uiRequest(t, s, http.MethodGet, "/memory?repo="+idA, "", uiCookie(s), "").Body.String()
	if strings.Contains(body, "global/repo") || strings.Contains(body, `<span class="scope">repo</span>`) {
		t.Errorf("a global-only report carries a repo marker:\n%s", body)
	}
	if !strings.Contains(body, "global only") {
		t.Errorf("the page does not say the report is global only:\n%s", body)
	}
}

// TestUIMemoryOtherRepoInFolder: when another repo now sits in a
// tracked repo's recorded folder, the view of the tracked repo is the
// global-only report, never the other repo's lines under its name.
func TestUIMemoryOtherRepoInFolder(t *testing.T) {
	s, _ := newTestUIServer(t)
	idA, idB, dirA, _, _ := uiMemorySeed(t, s)
	evid := []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user at the CLI"}}
	if _, _, err := records.Add(s.d, "user", records.Record{Kind: "decision", Key: "ui.mem.beta", Scope: "repo:" + idB,
		Text: "beta-only choice", Question: "which?", SourceClass: "S1", DecidedBy: "user", Evidence: evid}, uiReviewNow); err != nil {
		t.Fatalf("store the beta decision: %v", err)
	}
	dirB := filepath.Join(filepath.Dir(dirA), "beta")
	if err := os.Rename(dirA, dirA+"-moved"); err != nil {
		t.Fatalf("move alpha: %v", err)
	}
	if err := os.Rename(dirB, dirA); err != nil {
		t.Fatalf("put beta in alpha's folder: %v", err)
	}
	body := uiRequest(t, s, http.MethodGet, "/memory?repo="+idA, "", uiCookie(s), "").Body.String()
	if strings.Contains(body, "beta-only choice") {
		t.Errorf("the alpha view shows beta's records:\n%s", body)
	}
	if !strings.Contains(body, "global only") {
		t.Errorf("the alpha view does not say the report is global only:\n%s", body)
	}
}
