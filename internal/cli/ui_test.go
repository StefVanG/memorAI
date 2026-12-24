// ui_test.go: the memorai ui server and its locks (v1 plan C,
// task 2). The tests drive s.handler() directly with
// httptest.NewRequest / httptest.NewRecorder and set the Host and
// Origin themselves: an httptest server is not the exact loopback
// address and port the page locks to, so the server is built with a
// fixed origin and the requests carry the matching Host.
package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
)

// uiTestHost is the address the test server answers for.
const uiTestHost = "127.0.0.1:8123"

// uiTestOrigin is the origin the test server expects on POSTs.
const uiTestOrigin = "http://" + uiTestHost

// newTestUIServer builds an initialized home and store and a
// uiServer for them, on a controllable clock: advance moves the
// clock, so the idle window is testable without a sleep.
func newTestUIServer(t *testing.T) (*uiServer, func(time.Duration)) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	now0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now0); rc != 0 {
		t.Fatalf("init exited %d: %s%s", rc, out.String(), errOut.String())
	}
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	var mu sync.Mutex
	cur := now0
	s, err := newUIServer(d, home, uiTestOrigin, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	})
	if err != nil {
		t.Fatalf("newUIServer: %v", err)
	}
	return s, func(dur time.Duration) {
		mu.Lock()
		cur = cur.Add(dur)
		mu.Unlock()
	}
}

// uiRequest drives s.handler() with one request: host overrides the
// default, hdrs sets extra headers, body is the request body.
func uiRequest(t *testing.T, s *uiServer, method, target, host string, hdrs map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	if host == "" {
		host = uiTestHost
	}
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Host = host
	for k, v := range hdrs {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, r)
	return rec
}

// uiCookie is the header carrying the server's session.
func uiCookie(s *uiServer) map[string]string {
	return map[string]string{"Cookie": uiCookieName + "=" + s.session}
}

// TestUIKeyIsOneTime: the printed link is the only door, and it
// works once: a second /open with the same key is a 403, as is a
// wrong key; the first one sets the session cookie and 303s to /.
func TestUIKeyIsOneTime(t *testing.T) {
	s, _ := newTestUIServer(t)

	rec := uiRequest(t, s, http.MethodGet, "/open?k="+s.key, "", nil, "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("the key: %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("the key: Location %q, want /", got)
	}
	sc := rec.Header().Get("Set-Cookie")
	for _, want := range []string{uiCookieName + "=" + s.session, "HttpOnly", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(sc, want) {
			t.Errorf("the key: the cookie lacks %q: %s", want, sc)
		}
	}

	rec = uiRequest(t, s, http.MethodGet, "/open?k="+s.key, "", nil, "")
	if rec.Code != http.StatusForbidden {
		t.Errorf("the used key: %d, want 403: %s", rec.Code, rec.Body.String())
	}

	rec = uiRequest(t, s, http.MethodGet, "/open?k=wrong", "", nil, "")
	if rec.Code != http.StatusForbidden {
		t.Errorf("the wrong key: %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

// TestUINeedsCookie: without the session cookie the page is a 403
// (another local user's browser); with it, a 200.
func TestUINeedsCookie(t *testing.T) {
	s, _ := newTestUIServer(t)

	rec := uiRequest(t, s, http.MethodGet, "/", "", nil, "")
	if rec.Code != http.StatusForbidden {
		t.Errorf("no cookie: %d, want 403: %s", rec.Code, rec.Body.String())
	}

	rec = uiRequest(t, s, http.MethodGet, "/", "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Errorf("the cookie: %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// TestUIRejectsForeignHost: a request whose Host is not the page's
// loopback name (a DNS-rebinding page) is a 403, even with the right
// cookie.
func TestUIRejectsForeignHost(t *testing.T) {
	s, _ := newTestUIServer(t)

	rec := uiRequest(t, s, http.MethodGet, "/", "evil.example:80", uiCookie(s), "")
	if rec.Code != http.StatusForbidden {
		t.Errorf("a foreign Host: %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

// TestUIPostNeedsOriginAndCSRF: a POST without the page's Origin is a
// 403 (a cross-site form), with the Origin but a wrong csrf field a
// 403 (a stale form), and with both a 200 page that says the page
// stopped (a redirect would land on a server already shutting down:
// the browser showed its own error page) with the quit channel fired.
func TestUIPostNeedsOriginAndCSRF(t *testing.T) {
	s, _ := newTestUIServer(t)
	// A real browser form sends this Content-Type: without it,
	// ParseForm reads only the URL query, not the body.
	formType := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	hdrs := uiCookie(s)
	for k, v := range formType {
		hdrs[k] = v
	}
	hdrs["Origin"] = uiTestOrigin

	noOrigin := uiCookie(s)
	for k, v := range formType {
		noOrigin[k] = v
	}
	rec := uiRequest(t, s, http.MethodPost, "/quit", "", noOrigin, "csrf="+s.csrf)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no Origin: %d, want 403: %s", rec.Code, rec.Body.String())
	}

	rec = uiRequest(t, s, http.MethodPost, "/quit", "", hdrs, "csrf=wrong")
	if rec.Code != http.StatusForbidden {
		t.Errorf("the wrong csrf: %d, want 403: %s", rec.Code, rec.Body.String())
	}

	rec = uiRequest(t, s, http.MethodPost, "/quit", "", hdrs, "csrf="+s.csrf)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "close this tab") {
		t.Fatalf("the right Origin and csrf: %d, want 200 and the stopped page: %s", rec.Code, rec.Body.String())
	}
	select {
	case <-s.quit:
	case <-time.After(time.Second):
		t.Errorf("the quit channel did not fire")
	}
}

// TestUISecurityHeaders: every response — a 200 as much as a refusal
// — carries the CSP and the nosniff headers, the page's answer to
// a page that is not its own.
func TestUISecurityHeaders(t *testing.T) {
	s, _ := newTestUIServer(t)
	want := map[string]string{
		"Content-Security-Policy": "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
		"X-Content-Type-Options":  "nosniff",
		// same-origin, never no-referrer: under no-referrer a
		// browser posts the page's own forms with Origin: null, and
		// the origin lock refuses every real click (seen in a real
		// browser run, 2026-12-24).
		"Referrer-Policy": "same-origin",
		"Cache-Control":   "no-store",
	}

	rec := uiRequest(t, s, http.MethodGet, "/", "", uiCookie(s), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("the page: %d, want 200", rec.Code)
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s: %q, want %q", k, got, v)
		}
	}

	// A refused one carries them too.
	rec = uiRequest(t, s, http.MethodGet, "/", "evil.example:80", nil, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("the foreign Host: %d, want 403", rec.Code)
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("the refusal: %s: %q, want %q", k, got, v)
		}
	}
}

// TestUIIdleStops: the idle check is the ticker's job without a
// sleep: 16 minutes past the last request it says stop, 14 it does
// not, and a request moves the last-request time.
func TestUIIdleStops(t *testing.T) {
	s, advance := newTestUIServer(t)

	if s.idle() {
		t.Errorf("a fresh server reports idle")
	}
	advance(14 * time.Minute)
	if s.idle() {
		t.Errorf("14 minutes past the last request: idle, want not")
	}
	// A request restarts the window: 15 minutes after the start,
	// 1 after the request, is not idle.
	uiRequest(t, s, http.MethodGet, "/", "", uiCookie(s), "")
	advance(1 * time.Minute)
	if s.idle() {
		t.Errorf("1 minute after a request: idle, want not")
	}
	advance(15 * time.Minute)
	if !s.idle() {
		t.Errorf("16 minutes past the last request: not idle, want idle")
	}
}
