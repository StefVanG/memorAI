// ui_review.go implements the Review area of the memorai ui page
// (v1 plan C, task 3): the queue's three tabs (waiting, decided for
// you, recent), the item page with its edit, and the four actions.
// Every action is the same call the CLI makes, with the decision
// stored as the user's — the page decides nothing it cannot prove
// the user did (decidedBy "user", the plan's checked/reason texts).
// A success 303s back to the tab with a flash line in the query; a
// failure re-renders the page with the operation's own refusal (409)
// or the bad input (400), and an edit keeps the user's text in the
// textarea.
package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// uiReviewWindowDays is the window of the decided and recent tabs:
// the summary's and the brief's default of 7 days.
const uiReviewWindowDays = 7

// The tab names the links and the forms carry: waiting (the
// default), decided (what was decided for the user), recent (what
// the user decided).
const (
	uiTabWaiting = "waiting"
	uiTabDecided = "decided"
	uiTabRecent  = "recent"
)

// uiTab is one tab of the review page: its link name, its title
// with the count the tab holds, and the mark for the tab being
// shown.
type uiTab struct {
	Name   string
	Title  string
	Active bool
}

// uiCard is one item of a tab, rendered as a card: its id (the
// forms post it), its kind, its repo (the global scope or the
// repo's logical name), its proposer and its age, the one-line
// change, and the links and forms its state allows — the open
// items' approve/reject/edit, the decided ones' undo.
type uiCard struct {
	ID       string
	Kind     string
	Repo     string
	Proposer string
	Age      string
	Change   string
	Details  string
	Open     bool
	// Decision is the decided card's line: "<state> by <decider>",
	// or "replaced by your edit (<new id>)" for the user's own edit
	// (stored as a rejection checked "replaced by your edit: …").
	Decision string
	Undone   bool
	EditLink string
	CanUndo  bool
}

// uiReviewData is the /review page: the tab bar with counts, the
// mined line under the waiting tab, the tab's cards, and the flash
// and error lines the actions leave behind.
type uiReviewData struct {
	Tab       string
	Tabs      []uiTab
	MinedLine string
	Cards     []uiCard
	Flash     string
	Error     string
}

// uiItemData is the /item page: the item's line and its full detail,
// and — for an open item asked for with edit=1, or an edit the
// operation refused — the textarea (CanEdit) with its text
// (Editable): the proposal's JSON on a first view, the user's posted
// text when the edit failed, so the text is never lost.
type uiItemData struct {
	ID       string
	Line     string
	Detail   string
	Tab      string
	CanEdit  bool
	Editable string
	Error    string
}

// reviewPageData is the /review page's data for tab: the tab bar
// with its counts, the mined line, the tab's cards and the flash
// line done (empty for a fresh view). A tab that is not one of the
// three is the waiting tab.
func (s *uiServer) reviewPageData(tab, done string) (*uiReviewData, error) {
	if tab != uiTabDecided && tab != uiTabRecent {
		tab = uiTabWaiting
	}
	rs, err := repos.Load(s.d)
	if err != nil {
		return nil, err
	}
	now := s.now()
	since := now.AddDate(0, 0, -uiReviewWindowDays).UTC()

	waiting, mined, err := s.waitingItems()
	if err != nil {
		return nil, err
	}
	doneAlone, err := review.DoneAlone(s.d, since, nil)
	if err != nil {
		return nil, err
	}
	decidedByOthers, err := review.DecidedByOthers(s.d, since)
	if err != nil {
		return nil, err
	}
	recent, err := review.DecidedByUser(s.d, since)
	if err != nil {
		return nil, err
	}

	// The decided tab is what the summary lists: the changes the
	// ledger applied alone, then the reviewer agent's decisions.
	decided := append(append([]review.Item{}, doneAlone...), decidedByOthers...)

	var cards []uiCard
	switch tab {
	case uiTabDecided:
		for _, it := range decided {
			cards = append(cards, uiCardOf(it, rs, now, false, s.base))
		}
	case uiTabRecent:
		for _, it := range recent {
			cards = append(cards, uiCardOf(it, rs, now, false, s.base))
		}
	default:
		for _, it := range waiting {
			cards = append(cards, uiCardOf(it, rs, now, true, s.base))
		}
	}

	data := &uiReviewData{
		Tab: tab,
		Tabs: []uiTab{
			{Name: uiTabWaiting, Title: fmt.Sprintf("Waiting (%d)", len(waiting)), Active: tab == uiTabWaiting},
			{Name: uiTabDecided, Title: fmt.Sprintf("Decided for you (%d)", len(decided)), Active: tab == uiTabDecided},
			{Name: uiTabRecent, Title: "Recent", Active: tab == uiTabRecent},
		},
		Cards: cards,
		Flash: done,
	}
	if tab == uiTabWaiting && mined > 0 {
		data.MinedLine = fmt.Sprintf("%d mined candidates wait for the reviewer agent (memorai pending --mined)", mined)
	}
	return data, nil
}

// waitingItems is the user's queue exactly the way pending lists it:
// the open items split in the user's queue and the mined candidates
// (the reviewer agent's queue — the page shows their count with the
// hint, never the candidates themselves).
func (s *uiServer) waitingItems() ([]review.Item, int, error) {
	items, err := review.Open(s.d)
	if err != nil {
		return nil, 0, err
	}
	var waiting []review.Item
	mined := 0
	for _, it := range items {
		if review.IsMachineProposer(it.Proposer) {
			mined++
		} else {
			waiting = append(waiting, it)
		}
	}
	return waiting, mined, nil
}

// uiCardOf renders one item as a card: open items get the approve
// and reject forms and, for everything but an edge (which has no
// editable form), the edit link; decided items get their decision
// and, while the approval (or the user's edit) wrote a row that is
// not undone, the undo form.
func uiCardOf(it review.Item, rs map[string]repos.Repo, now time.Time, open bool, base string) uiCard {
	id := it.Target + "-" + strconv.FormatInt(it.ID, 10)
	c := uiCard{
		ID:   id,
		Kind: it.Kind,
		Repo: uiRepoName(it.Scope, rs),
		// The stored proposer through the redaction the CLI's lines
		// use: a hand-edited or imported store can hold anything.
		Proposer: secrets.Redact(it.Proposer),
		Age:      uiAge(it.CreatedAt, now),
		Change:   review.Line(it, rs),
		Details:  base + "/item/" + id,
		Open:     open,
		Undone:   it.Undone,
	}
	if open {
		if it.Target != "edge" {
			c.EditLink = base + "/item/" + id + "?edit=1"
		}
	} else {
		c.Decision = it.State + " by " + it.DecidedBy
		// Undo reverses an approval that wrote a row, and the
		// user's own edit (closed as replaced by it, the row it
		// wrote on the item) — what review.Undo accepts.
		wrote := it.ResultTbl != "" && it.ResultTbl != "none"
		edited := it.State == "rejected" && strings.HasPrefix(it.Checked, "replaced by your edit: ")
		if edited {
			c.Decision = "replaced by your edit (" + strings.TrimPrefix(it.Checked, "replaced by your edit: ") + ")"
		}
		c.CanUndo = !it.Undone && wrote && (it.State == "approved" || edited)
	}
	return c
}

// uiRepoName is the card's repo: the item's scope is global or
// repo:<identity> — a tracked repo is shown by its logical name,
// the others by their identity, nothing invented.
func uiRepoName(scope string, rs map[string]repos.Repo) string {
	if scope == "" || scope == "global" {
		return "global"
	}
	id := strings.TrimPrefix(scope, "repo:")
	if r, ok := rs[id]; ok && r.Name != "" {
		return r.Name
	}
	return id
}

// uiAge is the card's age: from the item's created-at to now,
// rounded — minutes under an hour, hours under a day, days after.
// A created-at the store cannot parse is no age, not an error: the
// card stands on its other fields.
func uiAge(created string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return ""
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d m", int64(d.Round(time.Minute).Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h", int64(d.Round(time.Hour).Hours()))
	default:
		return fmt.Sprintf("%d d", int64(d.Round(24*time.Hour).Hours())/24)
	}
}

// uiBadEditJSON reports whether the edit's refusal is a broken edit
// (a bad input, 400) rather than the operation's own refusal (409):
// the two unmarshal errors approveEditedTx returns for an edit that
// is not JSON of the proposal's shape.
func uiBadEditJSON(err error) bool {
	m := err.Error()
	return strings.Contains(m, "is not valid fact JSON") || strings.Contains(m, "is not valid record JSON")
}

// handleReview is GET /review?tab=waiting|decided|recent: the queue
// tab. The locks (Host, cookie, headers) ran in the wrapper before
// the route.
func (s *uiServer) handleReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	data, err := s.reviewPageData(q.Get("tab"), q.Get("done"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, "review", data)
}

// handleReviewAction is the page's four actions — POST
// /review/approve, /review/reject, /review/edit, /review/undo: the
// form posts the item's id (and the edited text or the undo's
// reason), and the operation is the same call the CLI makes with
// the decision stored as the user's. The id is resolved through
// review.GetByID before anything acts, so a forged id with the
// wrong target is refused the way the CLI refuses it. A success 303s
// back to the tab with a flash line; a failure re-renders the page
// with the refusal.
func (s *uiServer) handleReviewAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/review/")
	id := r.FormValue("id")
	tab := r.FormValue("tab")
	if tab != uiTabWaiting && tab != uiTabDecided && tab != uiTabRecent {
		tab = uiTabWaiting
	}
	if id == "" {
		s.refusal(w, action, tab, id, nil, r.FormValue("edited"), http.StatusBadRequest, "the item's id is missing")
		return
	}
	it, err := review.GetByID(s.d, id)
	if err != nil {
		// A forged or unknown id is bad input: the operation's
		// own refusal would name an item the form never had.
		s.refusal(w, action, tab, id, nil, r.FormValue("edited"), http.StatusBadRequest, err.Error())
		return
	}
	now := s.now()
	var done string
	switch action {
	case "approve":
		done = "approved " + id
		err = review.Approve(s.d, "user", "approved in memorai ui", it.ID, now)
	case "reject":
		done = "rejected " + id
		err = review.Reject(s.d, "user", "rejected in memorai ui", it.ID, now)
	case "edit":
		edited := r.FormValue("edited")
		if edited == "" {
			s.refusal(w, action, tab, id, &it, edited, http.StatusBadRequest, "the edited text is missing")
			return
		}
		done = "edited " + id
		_, err = review.ApproveEdited(s.d, it.ID, []byte(edited), now)
	case "undo":
		reason := r.FormValue("reason")
		if reason == "" {
			s.refusal(w, action, tab, id, &it, "", http.StatusBadRequest, "undo needs a reason")
			return
		}
		cfg, cerr := store.LoadConfig(s.home)
		if cerr != nil {
			http.Error(w, cerr.Error(), http.StatusInternalServerError)
			return
		}
		done = "undone " + id
		_, err = review.Undo(s.d, cfg, id, reason, now)
	default:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		status := http.StatusConflict
		if action == "edit" && uiBadEditJSON(err) {
			status = http.StatusBadRequest
		}
		s.refusal(w, action, tab, id, &it, r.FormValue("edited"), status, err.Error())
		return
	}
	q := url.Values{}
	q.Set("tab", tab)
	q.Set("done", done)
	http.Redirect(w, r, s.base+"/review?"+q.Encode(), http.StatusSeeOther)
}

// refusal re-renders the page after a refused action, with the
// operation's error text on it: an edit goes back to the item page
// with the posted text in the textarea (the user's words are never
// lost to a refusal), the other actions to the tab with its queue as
// it stands. it is nil when the id itself was the problem — nothing
// to show of it.
func (s *uiServer) refusal(w http.ResponseWriter, action, tab, id string, it *review.Item, edited string, status int, msg string) {
	if action != "edit" {
		s.tabRefusal(w, tab, status, msg)
		return
	}
	data := &uiItemData{ID: id, Tab: tab, CanEdit: true, Editable: edited, Error: msg}
	if it != nil {
		rs, err := repos.Load(s.d)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		data.Line = review.Line(*it, rs)
		if it.State == "open" && it.Target != "edge" {
			data.Detail, err = review.Detail(s.d, *it, rs)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	s.renderStatus(w, "item", data, status)
}

// tabRefusal re-renders the tab after a refused action: the queue as
// it stands now, with the operation's error line on the page.
func (s *uiServer) tabRefusal(w http.ResponseWriter, tab string, status int, msg string) {
	data, err := s.reviewPageData(tab, "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.Error = msg
	s.renderStatus(w, "review", data, status)
}

// handleItem is GET /item/<id>: the item's full detail, and — asked
// for with edit=1 on an open, non-edge item — the textarea prefilled
// with the proposal's JSON, ready for "Approve with my edit". A
// decided item shows the detail only; an edge has no editable form
// (the refusal says so); an unknown id is a 404 page with the
// refusal.
func (s *uiServer) handleItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/item/")
	if id == "" || strings.Contains(id, "/") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	tab := q.Get("tab")
	if tab != uiTabWaiting && tab != uiTabDecided && tab != uiTabRecent {
		tab = uiTabWaiting
	}
	rs, err := repos.Load(s.d)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	it, err := review.GetByID(s.d, id)
	if err != nil {
		s.renderStatus(w, "item", &uiItemData{ID: id, Tab: tab, Error: err.Error()}, http.StatusNotFound)
		return
	}
	data := &uiItemData{
		ID:   id,
		Line: review.Line(it, rs),
		Tab:  tab,
	}
	data.Detail, err = review.Detail(s.d, it, rs)
	if err != nil {
		s.renderStatus(w, "item", data, http.StatusInternalServerError)
		return
	}
	if q.Get("edit") == "1" {
		switch {
		case it.State != "open":
			// A decided item has no editable form: the detail
			// stands on its own.
		case it.Target == "edge":
			_, err := review.EditableJSON(it)
			if err != nil {
				data.Error = err.Error()
			}
		default:
			b, err := review.EditableJSON(it)
			if err != nil {
				s.renderStatus(w, "item", data, http.StatusInternalServerError)
				return
			}
			// A proposal holding a recognized secret (an imported or
			// hand-edited store; the write gate never stores one) is
			// not put into a text box on a page: the refusal names
			// the way out instead.
			if uiHoldsSecret(b) {
				data.Error = "this proposal holds a value that looks like a secret, so the page does not show it for editing: reject it, or edit it with memorai approve " + id + " --edit"
				break
			}
			data.CanEdit = true
			data.Editable = string(b)
		}
	}
	s.render(w, "item", data)
}

// uiHoldsSecret reports whether the proposal's JSON holds a
// recognized secret in any of its decoded fields: the JSON text
// itself is not enough — a pattern anchored at a line start (a
// Dockerfile ENV line) does not match once the field sits after its
// name on an indented line.
func uiHoldsSecret(b []byte) bool {
	if secrets.Contains(string(b)) {
		return true
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		// Not JSON we can walk: hold it back rather than show it.
		return true
	}
	var walk func(any) bool
	walk = func(x any) bool {
		switch t := x.(type) {
		case string:
			return secrets.Contains(t)
		case []any:
			for _, e := range t {
				if walk(e) {
					return true
				}
			}
		case map[string]any:
			for k, e := range t {
				if secrets.Contains(k) || walk(e) {
					return true
				}
			}
		}
		return false
	}
	return walk(v)
}

// renderStatus is render with the caller's status: a refused action
// re-renders the page with its own code (409 the operation refused
// it, 400 the input was bad, 404 the item is unknown), so the page
// shows the refusal and the status says it too.
func (s *uiServer) renderStatus(w http.ResponseWriter, page string, data any, status int) {
	// The headers go out with the status: the content type is set
	// before it, or the page would leave it to the browser's guess.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	s.render(w, page, data)
}
