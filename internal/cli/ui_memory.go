// ui_memory.go implements the Memory area of the memorai ui page
// (v1 plan C, task 4): the view's scoped counts, the same search the
// CLI query runs, the exact session-start text an agent receives
// here (with the scope markers), the drift the CLI check reports and
// the connected agents the CLI connect --status lists. Every box is
// the same read the CLI commands run, with the same redaction — the
// page computes nothing the CLI cannot show, and it stores nothing.
package cli

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// errUnknownMemoryRepo is the 400 of /memory?repo=: the value is not
// a tracked repo's identity — a line the page shows, never a panic.
var errUnknownMemoryRepo = errors.New("unknown repo")

// uiMemoryRepo is one option of the repo picker: the value the form
// posts (the identity, or "all") and the label shown (the logical
// name, the identity when none is stored).
type uiMemoryRepo struct {
	Value    string
	Label    string
	Selected bool
}

// uiMemoryAnswer is one search hit: the answer rendered the way the
// CLI query prints it, and the details link to its page.
type uiMemoryAnswer struct {
	Text    string
	Details string
}

// uiSessionLine is one line of the session-start report: the text,
// and the scope marker when the line is the brief's one-line form of
// a current record (global for a global record, repo for the repo's
// own) — the headers, counts, picture and drift lines carry none.
type uiSessionLine struct {
	Text   string
	Marker string
}

// uiMemoryData is the /memory page: the repo picker, the search box
// (it keeps the repo), the view's counts, the search answers, the
// session-start text with its markers, the drift and the connected
// agents.
type uiMemoryData struct {
	Repo          string
	Repos         []uiMemoryRepo
	Q             string
	Rules         int
	Decisions     int
	Lessons       int
	Facts         int
	Answers       []uiMemoryAnswer
	NoHits        bool
	SessionGlobal string // why the report is the global-only one ("" when it is not)
	Session       []uiSessionLine
	Drift         string
	Connect       string
}

// uiRecordData is the /record and the /fact page: the title, the
// answer rendered the way the CLI query prints it, the exact history
// lines the CLI history commands print, and the refusal on an
// unknown (or badly named) key.
type uiRecordData struct {
	Title     string
	Render    string
	DecidedBy string
	History   []string
	Error     string
}

// memoryPageData is the /memory page's data for the repo value
// ("all" or a tracked identity) and the search text: the counts over
// the view's scopes, the search (the same call memorai query makes),
// the session-start text for the view, the drift and the connected
// agents.
func (s *uiServer) memoryPageData(repo, qtext string) (*uiMemoryData, error) {
	rs, err := repos.Load(s.d)
	if err != nil {
		return nil, err
	}
	if repo == "" {
		repo = "all"
	}
	if repo != "all" {
		// A repo the store does not track is bad input: the 400
		// names it, the page does not fail halfway.
		if _, ok := rs[repo]; !ok {
			return nil, fmt.Errorf("%w: %s", errUnknownMemoryRepo, repo)
		}
	}
	// The view's scopes: "all" is global plus every tracked repo's
	// scope, a repo is global plus its own — the read scopes of
	// brief and query, one repo instead of the cwd's.
	scopes := []string{"global"}
	ids := make([]string, 0, len(rs))
	for id := range rs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if repo == "all" {
		for _, id := range ids {
			scopes = append(scopes, "repo:"+id)
		}
	} else {
		scopes = append(scopes, "repo:"+repo)
	}

	rules, err := records.Current(s.d, "rule", scopes)
	if err != nil {
		return nil, err
	}
	decisions, err := records.Current(s.d, "decision", scopes)
	if err != nil {
		return nil, err
	}
	lessons, err := records.Current(s.d, "lesson", scopes)
	if err != nil {
		return nil, err
	}
	allFacts, err := facts.List(s.d)
	if err != nil {
		return nil, err
	}
	data := &uiMemoryData{
		Repo:      repo,
		Q:         qtext,
		Rules:     len(rules),
		Decisions: len(decisions),
		Lessons:   len(lessons),
		Facts:     len(allFacts),
	}

	// The picker: "all" first, then the tracked repos by identity,
	// each by its logical name (the identity when none is stored).
	data.Repos = append(data.Repos, uiMemoryRepo{Value: "all", Label: "all", Selected: repo == "all"})
	for _, id := range ids {
		label := rs[id].Name
		if label == "" {
			label = id
		}
		data.Repos = append(data.Repos, uiMemoryRepo{Value: id, Label: label, Selected: repo == id})
	}

	if qtext != "" {
		// The same call memorai query makes: the resolver built
		// once, the passes scope-filtered before limiting, every
		// line redacted by Render.
		res, err := resolve.NewResolver(s.d, s.home)
		if err != nil {
			return nil, err
		}
		answers, err := recall.Query(s.d, qtext, scopes, queryLimit, res)
		if err != nil {
			return nil, err
		}
		if len(answers) == 0 {
			data.NoHits = true
		}
		for i := range answers {
			a := answers[i]
			ans := uiMemoryAnswer{Text: recall.Render(a)}
			v := url.Values{}
			if a.Record != nil {
				v.Set("kind", a.Kind)
				v.Set("key", a.Key)
				v.Set("scope", a.Scope)
				ans.Details = s.base + "/record?" + v.Encode()
			} else {
				v.Set("key", a.Key)
				ans.Details = s.base + "/fact?" + v.Encode()
			}
			data.Answers = append(data.Answers, ans)
		}
	}

	// The session-start text: the exact report the hook prints for
	// the view — for a repo, from its recorded path; for "all", the
	// global-only report, said so on the page.
	// A repo's report comes from its recorded folder only while that
	// folder is still this repo: a moved checkout (or another repo now
	// in its place) gets the global-only report, said so on the page,
	// never another repo's lines under this repo's name.
	var sb strings.Builder
	wd := ""
	sessionScopes := []string{"global"}
	if repo == "all" {
		data.SessionGlobal = "global only (no repo selected)"
	} else {
		var names map[string]string
		if cfg, err := store.LoadConfig(s.home); err == nil {
			names = cfg.RepoNames
		}
		if id, err := repos.Identity(rs[repo].Path, names); err == nil && id == repo {
			wd = rs[repo].Path
			sessionScopes = append(sessionScopes, "repo:"+repo)
		} else {
			data.SessionGlobal = "global only: the repo's folder was not found (moved? run memorai repos scan)"
		}
	}
	if err := SessionStartAt(s.d, s.home, wd, &sb, s.now()); err != nil {
		return nil, err
	}
	// The markers: each current rule, decision and lesson of the
	// view's scopes, by the brief's one-line form of it — a global
	// record is marked global, the repo's records repo; every other
	// line (headers, counts, picture, drift) carries none.
	// The records are those of the report's own scopes — global only
	// for "all", whose report is global-only. A line that a global and
	// a repo record both render cannot be told apart by its text: it
	// is marked global/repo, never one of them by chance.
	// The markers use the report's own scopes (sessionScopes, above).
	marks := map[string]map[string]bool{}
	for _, kind := range []string{"rule", "decision", "lesson"} {
		cur, err := records.Current(s.d, kind, sessionScopes)
		if err != nil {
			return nil, err
		}
		for i := range cur {
			m := "repo"
			if cur[i].Scope == "global" {
				m = "global"
			}
			l := recall.ShortLine(cur[i])
			if marks[l] == nil {
				marks[l] = map[string]bool{}
			}
			marks[l][m] = true
		}
	}
	marker := func(l string) string {
		switch m := marks[l]; {
		case m["global"] && m["repo"]:
			return "global/repo"
		case m["global"]:
			return "global"
		case m["repo"]:
			return "repo"
		}
		return ""
	}
	if sb.String() != "" {
		for _, l := range strings.Split(strings.TrimRight(sb.String(), "\n"), "\n") {
			data.Session = append(data.Session, uiSessionLine{Text: l, Marker: marker(l)})
		}
	}

	// The drift: the same lines memorai check prints (the shared
	// driftLines, so the two cannot diverge), or the quiet line.
	dlines, err := driftLines(s.d)
	if err != nil {
		return nil, err
	}
	if len(dlines) == 0 {
		data.Drift = "No drift."
	} else {
		data.Drift = strings.Join(dlines, "\n")
	}

	data.Connect = s.connectBox()
	return data, nil
}

// connectBox is the connected agents: the same lines connect
// --status prints for the tools detected on PATH. Building the
// environment or the status is one line in the box, not a failed
// page — the rest of the memory still shows.
func (s *uiServer) connectBox() string {
	env, err := connectBuildEnv()
	if err != nil {
		return "connect: " + err.Error()
	}
	tools, err := connectTools(nil, env)
	if err != nil {
		return "connect: " + err.Error()
	}
	if len(tools) == 0 {
		return "no supported agent tools found on PATH (claude, codex, qwen, opencode, pi or vibe)"
	}
	var b strings.Builder
	if err := writeConnectStatus(s.d, tools, env, s.now(), &b); err != nil {
		return "connect: " + err.Error()
	}
	return b.String()
}

// handleMemory is GET /memory?repo=<identity>|all&q=<text>: the
// Memory area. The locks (Host, cookie, headers) ran in the wrapper
// before the route.
func (s *uiServer) handleMemory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	data, err := s.memoryPageData(q.Get("repo"), q.Get("q"))
	if err != nil {
		if errors.Is(err, errUnknownMemoryRepo) {
			http.Error(w, "no tracked repo "+q.Get("repo")+" (the picker lists the tracked repos)", http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, "memory", data)
}

// uiAnswerOf is the answer the detail pages render from a stored
// record or fact: the same shape recall.Query builds for a hit — the
// row's fields, and for a decision or lesson its full chain, oldest
// last (the "what was it before, and why did it change" lines
// Render prints).
func uiAnswerOf(d *db.DB, res *resolve.Resolver, r *records.Record, f *facts.Fact) (recall.Answer, error) {
	a := recall.Answer{}
	if r != nil {
		a = recall.Answer{
			Kind: r.Kind, Key: r.Key, Scope: r.Scope, Text: r.Text,
			Status: r.Status, SourceClass: r.SourceClass, ValidFrom: r.ValidFrom,
			Record: r, EvidenceStatus: uiEvidenceStatuses(res, r.Evidence),
		}
		if r.Kind == "decision" || r.Kind == "lesson" {
			// The chain is the record's history, oldest last —
			// records.History is newest first, so it is reversed
			// the way recall's own chain builds it.
			h, err := records.History(d, r.Kind, r.Key, r.Scope)
			if err != nil {
				return a, err
			}
			for i, j := 0, len(h)-1; i < j; i, j = i+1, j-1 {
				h[i], h[j] = h[j], h[i]
			}
			a.Chain = h
		}
	} else {
		a = recall.Answer{
			Kind: "fact", Key: f.Key, Scope: f.Scope, Text: f.Value,
			Status: f.Status, SourceClass: f.SourceClass, ValidFrom: f.ValidFrom,
			Fact: f, EvidenceStatus: uiEvidenceStatuses(res, f.Evidence),
		}
	}
	return a, nil
}

// uiEvidenceStatuses resolves each evidence the way the search does
// (recall.Query with a resolver), so a source that changed or is gone
// is marked on the details page as it is in the search.
func uiEvidenceStatuses(res *resolve.Resolver, ev []facts.Evidence) []resolve.Status {
	if len(ev) == 0 {
		return nil
	}
	st := make([]resolve.Status, len(ev))
	for i := range ev {
		st[i] = res.Resolve(ev[i])
	}
	return st
}

// handleRecord is GET /record?kind=&key=&scope=: the current record
// rendered the way the CLI query prints an answer, then the exact
// history lines the CLI record-history command prints. The scope
// defaults to global, as the record commands do; a not-found record
// is a 404 line, a coordinate that fails the syntax a 400.
func (s *uiServer) handleRecord(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	kind, key, scope := q.Get("kind"), q.Get("key"), q.Get("scope")
	if scope == "" {
		scope = "global"
	}
	if kind == "" || key == "" {
		s.renderStatus(w, "record", &uiRecordData{Error: "the record's kind and key are missing"}, http.StatusBadRequest)
		return
	}
	rec, err := records.Get(s.d, kind, key, scope)
	if err != nil {
		status := http.StatusNotFound
		if strings.HasPrefix(err.Error(), "memorai: invalid") {
			status = http.StatusBadRequest
		}
		s.renderStatus(w, "record", &uiRecordData{Title: kind + " " + key, Error: err.Error()}, status)
		return
	}
	res, err := resolve.NewResolver(s.d, s.home)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a, err := uiAnswerOf(s.d, res, &rec, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	hist, err := recordHistoryLines(s.d, kind, key, scope)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, "record", &uiRecordData{
		Title:     kind + " " + key,
		Render:    recall.Render(a),
		DecidedBy: secrets.Redact(rec.DecidedBy),
		History:   hist,
	})
}

// handleFact is GET /fact?key=: the current fact rendered the way
// the CLI query prints an answer, then the exact history lines the
// CLI fact-history command prints.
func (s *uiServer) handleFact(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := r.URL.Query().Get("key")
	if key == "" {
		s.renderStatus(w, "record", &uiRecordData{Error: "the fact's key is missing"}, http.StatusBadRequest)
		return
	}
	f, err := facts.Get(s.d, key)
	if err != nil {
		status := http.StatusNotFound
		if strings.HasPrefix(err.Error(), "memorai: invalid") {
			status = http.StatusBadRequest
		}
		s.renderStatus(w, "record", &uiRecordData{Title: "fact " + key, Error: err.Error()}, status)
		return
	}
	res, err := resolve.NewResolver(s.d, s.home)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	a, err := uiAnswerOf(s.d, res, nil, &f)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	hist, err := factHistoryLines(s.d, key)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, "record", &uiRecordData{
		Title:   "fact " + key,
		Render:  recall.Render(a),
		History: hist,
	})
}
