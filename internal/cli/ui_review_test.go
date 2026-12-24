// ui_review_test.go: the Review area of the memorai ui page (v1
// plan C, task 3). The store is seeded through the real proposal
// functions (an agent's proposals, one reviewer-agent decision) and
// the real handler is driven with the session cookie, the page's
// Origin and the forms' csrf token: what the page does is what the
// CLI does, on the same store.
package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// uiReviewNow is the seed's clock: newTestUIServer's controllable
// clock starts at this instant, so a seeded item's age is zero and
// every decision is inside the tabs' 7-day window.
var uiReviewNow = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

// uiReviewSeed seeds the store the test UI server serves through the
// real proposal functions: an agent-proposed decision, an
// agent-proposed rule, a mined candidate (the reviewer agent's queue,
// the page counts it but never lists it) and an agent-proposed
// lesson the reviewer agent approved (the decided-for-you card the
// undo test undoes).
func uiReviewSeed(t *testing.T, s *uiServer) (decision, rule, mined, lesson review.Item) {
	t.Helper()
	evid := []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}}
	var err error
	decision, err = review.ProposeRecord(s.d, store.Config{}, "mcp:claude", records.Record{
		Kind: "decision", Key: "ui.test.driver", Scope: "global",
		Text: "modernc", Question: "which sqlite driver?", SourceClass: "S3",
		Evidence: evid,
	}, uiReviewNow)
	if err != nil {
		t.Fatalf("propose the decision: %v", err)
	}
	rule, err = review.ProposeRecord(s.d, store.Config{}, "mcp:claude", records.Record{
		Kind: "rule", Key: "ui.test.rule", Scope: "global",
		Text: "keep the replies short", SourceClass: "S3",
		Evidence: evid,
	}, uiReviewNow)
	if err != nil {
		t.Fatalf("propose the rule: %v", err)
	}
	mined, err = review.ProposeRecord(s.d, store.Config{}, review.MinerProposer, records.Record{
		Kind: "decision", Key: "ui.test.mined", Scope: "global",
		Text: "mattn", Question: "which sqlite driver?", SourceClass: "S3",
		Evidence: evid,
	}, uiReviewNow)
	if err != nil {
		t.Fatalf("propose the mined candidate: %v", err)
	}
	lesson, err = review.ProposeRecord(s.d, store.Config{}, "mcp:claude", records.Record{
		Kind: "lesson", Key: "ui.test.lesson", Scope: "global",
		Text:    "seed the store through the real proposal functions",
		Outcome: "the reviewer approved it", SourceClass: "S3",
		Evidence: evid,
	}, uiReviewNow)
	if err != nil {
		t.Fatalf("propose the lesson: %v", err)
	}
	// The reviewer agent's decision: decided by neither the user
	// nor the policy, so the decided-for-you tab lists it.
	if err := review.Approve(s.d, "mcp:codex", "checked the quote", lesson.ID, uiReviewNow); err != nil {
		t.Fatalf("approve the lesson: %v", err)
	}
	return decision, rule, mined, lesson
}

// uiItemID is the id the page shows and the forms post:
// <target>-<n>.
func uiItemID(it review.Item) string {
	return it.Target + "-" + strconv.FormatInt(it.ID, 10)
}

// uiForm is a POST body the page accepts: the csrf token and the
// named fields.
func uiForm(s *uiServer, kv ...string) url.Values {
	v := url.Values{"csrf": {s.csrf}}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

// uiPost drives s.handler() with a form POST from the page's own
// origin, carrying the session cookie: the lock's last pair.
func uiPost(t *testing.T, s *uiServer, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	hdrs := map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Origin":       uiTestOrigin,
	}
	for k, v := range uiCookie(s) {
		hdrs[k] = v
	}
	return uiRequest(t, s, http.MethodPost, target, "", hdrs, form.Encode())
}

// TestUIWaitingListsUserQueue: /review is the user's queue exactly
// the way memorai pending lists it — the agent's open items, the
// mined candidates not — with the tab bar's counts and the mined
// line's hint.
func TestUIWaitingListsUserQueue(t *testing.T) {
	s, _ := newTestUIServer(t)
	decision, rule, mined, _ := uiReviewSeed(t, s)

	rec := uiRequest(t, s, http.MethodGet, "/review", "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/review: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Waiting (2)") {
		t.Errorf("the tab bar: the title, want Waiting (2): %s", body)
	}
	for id, name := range map[string]string{
		uiItemID(decision): "the decision",
		uiItemID(rule):     "the rule",
	} {
		if !strings.Contains(body, id) {
			t.Errorf("the waiting tab: %s id %s missing", name, id)
		}
	}
	if strings.Contains(body, uiItemID(mined)) {
		t.Errorf("the waiting tab: the mined candidate %s is listed; it waits for the reviewer agent", uiItemID(mined))
	}
	if !strings.Contains(body, "1 mined candidates wait for the reviewer agent (memorai pending --mined)") {
		t.Errorf("the mined line missing: %s", body)
	}
}

// TestUIApprove: the approve form is memorai approve — the item
// closes as approved by the user and the proposed record becomes
// current.
func TestUIApprove(t *testing.T) {
	s, _ := newTestUIServer(t)
	decision, _, _, _ := uiReviewSeed(t, s)
	id := uiItemID(decision)

	rec := uiPost(t, s, "/review/approve", uiForm(s, "id", id))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d, want 303: %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, s.base+"/review?") || !strings.Contains(loc, "done=approved") {
		t.Errorf("approve: Location %q, want the tab with the flash line", loc)
	}
	it, err := review.GetByID(s.d, id)
	if err != nil {
		t.Fatalf("the item: %v", err)
	}
	if it.State != "approved" || it.DecidedBy != "user" {
		t.Errorf("the item: state %q decider %q, want approved by the user", it.State, it.DecidedBy)
	}
	r, err := records.Get(s.d, "decision", "ui.test.driver", "global")
	if err != nil {
		t.Fatalf("the record: %v", err)
	}
	if r.Text != "modernc" {
		t.Errorf("the record: text %q, want modernc", r.Text)
	}
}

// TestUIApproveTwiceIsRefused (review focus 1): an item decided
// elsewhere while the page was open — a second approve of the same
// id — is refused with the operation's own refusal, and nothing is
// written twice: the record has exactly one current row.
func TestUIApproveTwiceIsRefused(t *testing.T) {
	s, _ := newTestUIServer(t)
	decision, _, _, _ := uiReviewSeed(t, s)
	id := uiItemID(decision)

	if rec := uiPost(t, s, "/review/approve", uiForm(s, "id", id)); rec.Code != http.StatusSeeOther {
		t.Fatalf("the first approve: %d, want 303: %s", rec.Code, rec.Body.String())
	}
	rec := uiPost(t, s, "/review/approve", uiForm(s, "id", id))
	if rec.Code != http.StatusConflict {
		t.Fatalf("the second approve: %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "is not open") {
		t.Errorf("the second approve: the refusal text is missing: %s", rec.Body.String())
	}
	// A refusal page says what it is: the status goes out with the
	// page's own content type, not one left to the browser's guess.
	if ct := rec.Result().Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("the second approve: Content-Type %q, want text/html; charset=utf-8", ct)
	}
	hist, err := records.History(s.d, "decision", "ui.test.driver", "global")
	if err != nil {
		t.Fatalf("the record's history: %v", err)
	}
	current := 0
	for _, r := range hist {
		if r.Status != "superseded" && r.Status != "retracted" {
			current++
		}
	}
	if current != 1 {
		t.Errorf("the record: %d current rows, want exactly 1", current)
	}
}

// TestUIReject: the reject form is memorai reject — the item closes
// as rejected by the user and nothing is stored.
func TestUIReject(t *testing.T) {
	s, _ := newTestUIServer(t)
	decision, _, _, _ := uiReviewSeed(t, s)
	id := uiItemID(decision)

	rec := uiPost(t, s, "/review/reject", uiForm(s, "id", id))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("reject: %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "done=rejected") {
		t.Errorf("reject: Location %q, want the flash line", loc)
	}
	it, err := review.GetByID(s.d, id)
	if err != nil {
		t.Fatalf("the item: %v", err)
	}
	if it.State != "rejected" || it.DecidedBy != "user" {
		t.Errorf("the item: state %q decider %q, want rejected by the user", it.State, it.DecidedBy)
	}
	if _, err := records.Get(s.d, "decision", "ui.test.driver", "global"); err == nil {
		t.Errorf("the rejected proposal stored a record; it must store nothing")
	}
}

// TestUIEditThenApprove: the edit form is memorai approve --edit —
// the user's edited text becomes the current record (stated by the
// user), and the proposal closes as replaced by it, not approved.
func TestUIEditThenApprove(t *testing.T) {
	s, _ := newTestUIServer(t)
	decision, _, _, _ := uiReviewSeed(t, s)
	id := uiItemID(decision)

	it, err := review.GetByID(s.d, id)
	if err != nil {
		t.Fatalf("the item: %v", err)
	}
	editable, err := review.EditableJSON(it)
	if err != nil {
		t.Fatalf("the editable JSON: %v", err)
	}
	var edited records.Record
	if err := json.Unmarshal(editable, &edited); err != nil {
		t.Fatalf("the editable JSON: %v", err)
	}
	edited.Text = "modernc, pinned by the user"
	body, err := json.Marshal(edited)
	if err != nil {
		t.Fatalf("the edit: %v", err)
	}

	rec := uiPost(t, s, "/review/edit", uiForm(s, "id", id, "edited", string(body)))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("the edit: %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "done=edited") {
		t.Errorf("the edit: Location %q, want the flash line", loc)
	}
	r, err := records.Get(s.d, "decision", "ui.test.driver", "global")
	if err != nil {
		t.Fatalf("the record: %v", err)
	}
	if r.Text != "modernc, pinned by the user" {
		t.Errorf("the record: text %q, want the user's edited text", r.Text)
	}
	if r.DecidedBy != "user" || r.SourceClass != "S1" {
		t.Errorf("the record: decider %q source class %q, want the user's own statement", r.DecidedBy, r.SourceClass)
	}
	got, err := review.GetByID(s.d, id)
	if err != nil {
		t.Fatalf("the item: %v", err)
	}
	if got.State != "rejected" || !strings.HasPrefix(got.Checked, "replaced by your edit: ") {
		t.Errorf("the item: state %q checked %q, want rejected as replaced by the edit", got.State, got.Checked)
	}

	// The edit is the user's own approval: Recent offers its undo,
	// the same memorai undo <id> the CLI prints after approve --edit.
	recent := uiRequest(t, s, http.MethodGet, "/review?tab=recent", "", uiCookie(s), "").Body.String()
	if !strings.Contains(recent, `action="`+s.base+`/review/undo"`) || !strings.Contains(recent, `value="`+id+`"`) {
		t.Fatalf("recent: no undo form for the edit %s:\n%s", id, recent)
	}
	// The edit reads as what it is: the proposal was replaced by the
	// user's own record, not thrown away.
	if !strings.Contains(recent, "replaced by your edit") || strings.Contains(recent, "rejected by user") {
		t.Errorf("recent: the edit is not shown as replaced by your edit:\n%s", recent)
	}
	if rec := uiPost(t, s, "/review/undo", uiForm(s, "id", id, "tab", "recent", "reason", "wrong edit")); rec.Code != http.StatusSeeOther {
		t.Fatalf("the edit's undo: %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if got, err := review.GetByID(s.d, id); err != nil || !got.Undone {
		t.Errorf("the edit's undo: undone %v (err %v), want undone", got.Undone, err)
	}
}

// TestUIEditInvalidKeepsText (review focus 4): an edit that is not
// valid JSON is a bad input — 400 — and the user's text stays in the
// textarea: the refusal costs no keystroke.
func TestUIEditInvalidKeepsText(t *testing.T) {
	s, _ := newTestUIServer(t)
	decision, _, _, _ := uiReviewSeed(t, s)
	id := uiItemID(decision)

	posted := `{"kind": "decision", broken`
	rec := uiPost(t, s, "/review/edit", uiForm(s, "id", id, "edited", posted))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("the broken edit: %d, want 400: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "is not valid record JSON") {
		t.Errorf("the broken edit: the refusal text is missing: %s", body)
	}
	// The textarea holds the posted text: the template escapes it
	// for the page (the browser hands it back verbatim).
	if !strings.Contains(body, template.HTMLEscapeString(posted)) {
		t.Errorf("the broken edit: the posted text is not in the textarea: %s", body)
	}
	it, err := review.GetByID(s.d, id)
	if err != nil {
		t.Fatalf("the item: %v", err)
	}
	if it.State != "open" {
		t.Errorf("the item: state %q, want open (the refusal wrote nothing)", it.State)
	}
}

// TestUIDecidedForYouUndo: the reviewer agent's approval is listed
// under decided with an undo form; the undo is memorai undo — a
// reason is required (400 without it), and with it the approval is
// reversed and the item shows undone.
func TestUIDecidedForYouUndo(t *testing.T) {
	s, _ := newTestUIServer(t)
	_, _, _, lesson := uiReviewSeed(t, s)
	id := uiItemID(lesson)

	rec := uiRequest(t, s, http.MethodGet, "/review?tab=decided", "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("the decided tab: %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Decided for you (1)") {
		t.Errorf("the tab bar: the title, want Decided for you (1): %s", body)
	}
	if !strings.Contains(body, id) {
		t.Errorf("the decided tab: the lesson %s is missing", id)
	}
	if !strings.Contains(body, "/review/undo") {
		t.Errorf("the decided card: the undo form is missing: %s", body)
	}

	rec = uiPost(t, s, "/review/undo", uiForm(s, "id", id, "tab", "decided"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("the undo without a reason: %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "undo needs a reason") {
		t.Errorf("the undo without a reason: the text is missing: %s", rec.Body.String())
	}

	rec = uiPost(t, s, "/review/undo", uiForm(s, "id", id, "tab", "decided", "reason", "the quote was cut off"))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("the undo: %d, want 303: %s", rec.Code, rec.Body.String())
	}
	it, err := review.GetByID(s.d, id)
	if err != nil {
		t.Fatalf("the item: %v", err)
	}
	if !it.Undone {
		t.Errorf("the item: not marked undone after the undo")
	}
}

// TestUIEscapesAgentText (review focus 2): agent-written text is
// data, never markup — a proposal whose text holds a script tag is
// shown escaped on the queue and the item page, and the raw tag is
// in no body.
func TestUIEscapesAgentText(t *testing.T) {
	s, _ := newTestUIServer(t)
	it, err := review.ProposeRecord(s.d, store.Config{}, "mcp:claude", records.Record{
		Kind: "decision", Key: "ui.test.script", Scope: "global",
		Text: "<script>alert(1)</script>", Question: "which sqlite driver?", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, uiReviewNow)
	if err != nil {
		t.Fatalf("propose the script: %v", err)
	}

	for _, target := range []string{"/review", "/item/" + uiItemID(it)} {
		rec := uiRequest(t, s, http.MethodGet, target, "", uiCookie(s), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d, want 200", target, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Errorf("%s: the escaped text is missing: %s", target, body)
		}
		if strings.Contains(body, "<script>") {
			t.Errorf("%s: the raw tag is in the body: %s", target, body)
		}
	}
}

// TestUIRedactsStoredSecrets: a store imported or edited by hand can
// hold a secret the write gate never saw. The card shows the proposer
// through the same redaction the CLI's lines use, and the edit page
// refuses to put a proposal holding a secret into its text box.
func TestUIRedactsStoredSecrets(t *testing.T) {
	s, _ := newTestUIServer(t)
	decision, _, _, _ := uiReviewSeed(t, s)
	id := uiItemID(decision)
	// A synthetic key, built at run time so no source line holds one.
	key := "AKIA" + strings.Repeat("Q", 16)
	if err := s.d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		_, err := tx.Exec(`UPDATE review_items SET proposer = ?, proposal = replace(proposal, 'modernc', ?) WHERE id = ?`,
			"mcp:"+key, key, decision.ID)
		return []db.Event{{Actor: "test", Op: "update", Table: "review_items", RecordID: strconv.FormatInt(decision.ID, 10)}}, err
	}); err != nil {
		t.Fatalf("plant the secret: %v", err)
	}

	for what, target := range map[string]string{
		"the queue":     "/review",
		"the edit page": "/item/" + id + "?edit=1",
		"the details":   "/item/" + id,
	} {
		rec := uiRequest(t, s, http.MethodGet, target, "", uiCookie(s), "")
		if strings.Contains(rec.Body.String(), key) {
			t.Errorf("%s shows the stored secret: %s", what, rec.Body.String())
		}
	}
	rec := uiRequest(t, s, http.MethodGet, "/item/"+id+"?edit=1", "", uiCookie(s), "")
	if strings.Contains(rec.Body.String(), "<textarea") {
		t.Errorf("the edit page offers a text box for a proposal holding a secret: %s", rec.Body.String())
	}

	// A pattern anchored at a line start (a Dockerfile ENV line) is
	// found in the decoded field, though not in the indented JSON,
	// where the line starts with the field's name.
	rule2 := uiRuleSeed(t, s)
	value := "hunter2" + "hunter2"
	envLine := "ENV DB_PASSWORD " + value
	if err := s.d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		_, err := tx.Exec(`UPDATE review_items SET proposal = replace(proposal, 'keep the replies short', ?) WHERE id = ?`,
			envLine, rule2.ID)
		return []db.Event{{Actor: "test", Op: "update", Table: "review_items", RecordID: strconv.FormatInt(rule2.ID, 10)}}, err
	}); err != nil {
		t.Fatalf("plant the ENV line: %v", err)
	}
	rec = uiRequest(t, s, http.MethodGet, "/item/"+uiItemID(rule2)+"?edit=1", "", uiCookie(s), "")
	if strings.Contains(rec.Body.String(), value) || strings.Contains(rec.Body.String(), "<textarea") {
		t.Errorf("the edit page shows a field holding an ENV credential: %s", rec.Body.String())
	}
}

// uiRuleSeed proposes one more agent rule for the secret tests.
func uiRuleSeed(t *testing.T, s *uiServer) review.Item {
	t.Helper()
	it, err := review.ProposeRecord(s.d, store.Config{}, "mcp:claude", records.Record{
		Kind: "rule", Key: "ui.test.rule2", Scope: "global",
		Text: "keep the replies short", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "guessed in session"}},
	}, uiReviewNow)
	if err != nil {
		t.Fatalf("propose the rule: %v", err)
	}
	return it
}
