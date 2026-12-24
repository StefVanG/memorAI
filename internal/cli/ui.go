// ui.go implements the memorai ui command: a local web page with
// the Review and Memory areas (v1 plan C, tasks 3–4), on the same
// data and Go operations as the CLI. The page listens on 127.0.0.1
// on a random port, is entered through a one-time link, and stops on
// Ctrl-C, on the page's Quit button, or after 15 minutes without a
// request. It has no JavaScript, no file of its own and no network
// asset: the templates and the stylesheet are embedded, and every
// request the page makes stays on the loopback.
package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/store"
)

// uiIdle is the page's idle window: after this long without a
// request the server stops (runUI's ticker checks it).
const uiIdle = 15 * time.Minute

// uiIdleCheck is the ticker period for the idle check: short enough
// that a stop is felt, long enough that it never spins.
const uiIdleCheck = 30 * time.Second

// uiPostMax is the largest form body the page reads: a form past it
// is refused by the lock, never parsed.
const uiPostMax = 1 << 20 // 1 MiB

// uiShutdown is the grace a stopping server gets to finish its
// in-flight requests: longer than the store's 5 s busy timeout, so a
// decision being written when Quit is pressed still commits and
// answers.
const uiShutdown = 10 * time.Second

// assets holds the page's templates and the stylesheet: embedded, so
// the binary is the page's only file and its only transport is the
// loopback (spec: no CDN asset, nothing of its own stored).
//
//go:embed uiassets
var assets embed.FS

// The page's templates parse into a set per render (the layout plus
// the page being served: a page defines the layout's content
// block). A syntax error in any of them is a build error, not a
// runtime one: they are all parsed once at start, so the failure is
// loud before the first request, not a 500 on the first page view.
func init() { parseUITemplates() }

func parseUITemplates() *template.Template {
	t, err := template.ParseFS(assets, "uiassets/*.tmpl")
	if err != nil {
		panic("memorai: parse the ui templates: " + err.Error())
	}
	return t
}

// uiOpen opens target — a file path, never the link — in the
// system's browser: macOS's open, Linux's xdg-open, nothing on the
// other platforms (the link is already printed there). The opener
// is reaped in the background and a failure it reports is ignored
// past its start: the printed link stays the way in. Tests replace
// it.
var uiOpen = func(target string) error {
	var name string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "linux":
		name = "xdg-open"
	}
	if name == "" {
		return nil
	}
	cmd := exec.Command(name, target)
	// The opener's own output is not the user's: a failure is
	// reported by the caller as one line, not a browser error.
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reaped, so it does not linger as a zombie while the page runs.
	go func() { _ = cmd.Wait() }()
	return nil
}

// uiOpenBrowser opens the one-time link in the browser without ever
// putting it in a process's arguments — every account on the machine
// can read those (ps, /proc) and could redeem the key first. The link
// goes into a private file of the data home (0600, in the 0700 home)
// that redirects to it, and the opener is handed the file's path. The
// returned cleanup removes the file; a failure is one line on out,
// never an error: the printed link stays the way in.
func uiOpenBrowser(home, link string, out io.Writer) (cleanup func()) {
	f, err := os.CreateTemp(home, "ui-open-*.html")
	if err != nil {
		fmt.Fprintf(out, "could not open the browser: %v\n", err)
		return func() {}
	}
	path := f.Name()
	cleanup = func() { _ = os.Remove(path) }
	esc := template.HTMLEscapeString(link)
	page := `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=` + esc +
		`"><title>memorAI</title><p><a href="` + esc + `">Open memorAI</a></p>` + "\n"
	if _, err := f.WriteString(page); err != nil {
		f.Close()
		cleanup()
		fmt.Fprintf(out, "could not open the browser: %v\n", err)
		return func() {}
	}
	if err := f.Close(); err != nil {
		cleanup()
		fmt.Fprintf(out, "could not open the browser: %v\n", err)
		return func() {}
	}
	if err := uiOpen(path); err != nil {
		cleanup()
		fmt.Fprintf(out, "could not open the browser: %v\n", err)
		return func() {}
	}
	return cleanup
}

// uiServer is the page's state: the store it serves, the origin it
// locks to, and the three values that keep strangers out. The key
// opens the door once, the session is the door held open — a secret
// path segment, not a cookie: a browser sends a 127.0.0.1 cookie to
// every port of 127.0.0.1, so another loopback service the user
// visits would receive it (and a second memorai ui would overwrite
// it), while a path goes only where its links point — and the csrf
// stamp proves a form is the page's own.
type uiServer struct {
	d      *db.DB
	home   string
	origin string // the address the page answers for, with the scheme
	host   string // the origin without the scheme: the only Host the locks accept

	key     string // the one-time link's k: 32 random bytes, hex
	session string // the secret path segment: 32 random bytes, hex
	base    string // "/s/<session>": every page and link lives under it
	csrf    string // the forms' token: 32 random bytes, hex

	mu      sync.Mutex
	keyUsed bool
	last    time.Time // the last request: the idle window's zero
	conns   map[net.Conn]http.ConnState

	now  func() time.Time
	quit chan struct{} // the /quit POST fires it; runUI stops on it
}

// newUIServer builds the page's server for origin: it draws the
// one-time key, the session value and the csrf token, each 32 bytes
// from crypto/rand in hex, so no one can guess a door the page has
// not printed.
func newUIServer(d *db.DB, home, origin string, now func() time.Time) (*uiServer, error) {
	key, err := uiToken()
	if err != nil {
		return nil, err
	}
	session, err := uiToken()
	if err != nil {
		return nil, err
	}
	csrf, err := uiToken()
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	return &uiServer{
		d:       d,
		home:    home,
		origin:  origin,
		host:    strings.TrimPrefix(origin, "http://"),
		key:     key,
		session: session,
		base:    "/s/" + session,
		csrf:    csrf,
		last:    now(),
		now:     now,
		quit:    make(chan struct{}, 1),
		conns:   map[net.Conn]http.ConnState{},
	}, nil
}

// uiToken is a value the page never reuses: 32 bytes from
// crypto/rand, hex.
func uiToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("memorai: draw the ui token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// handler is the page's routes behind one wrapper: the locks run in
// their order on every request, so a route added by a later task
// cannot skip them. Any refusal is a one-line 403 — nothing past
// the refused lock runs.
func (s *uiServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/static/style.css", s.handleStatic)
	mux.HandleFunc("/quit", s.handleQuit)
	// The Review area's routes (v1 plan C, task 3): the queue tab,
	// the item page and the four actions — all through the wrapper
	// above, so the locks hold for them as for every route.
	mux.HandleFunc("/review", s.handleReview)
	mux.HandleFunc("/review/approve", s.handleReviewAction)
	mux.HandleFunc("/review/reject", s.handleReviewAction)
	mux.HandleFunc("/review/edit", s.handleReviewAction)
	mux.HandleFunc("/review/undo", s.handleReviewAction)
	mux.HandleFunc("/item/", s.handleItem)
	// The Memory area's routes (v1 plan C, task 4): the memory page
	// and the record and fact detail pages — all through the wrapper
	// above, so the locks hold for them as for every route.
	mux.HandleFunc("/memory", s.handleMemory)
	mux.HandleFunc("/record", s.handleRecord)
	mux.HandleFunc("/fact", s.handleFact)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every response carries the security headers, the
		// refused ones as much as the rendered ones: the page
		// must not leak, be embedded, be sniffed or cache
		// anything, from anywhere but itself.
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin: the page's own forms post with their real Origin
		// (the origin lock needs it; no-referrer makes a browser send
		// Origin: null), and no referrer ever leaves for another site.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")

		// Lock 1: a Host that is not the page's own loopback
		// name is a DNS-rebinding page — a foreign domain that
		// resolves to 127.0.0.1 — or another machine entirely.
		if r.Host != s.host {
			s.forbid(w, "this page answers only for its loopback name: run memorai ui again")
			return
		}

		// Lock 2: the one-time link: the only door, and it
		// closes behind its opener (a second local user cannot
		// reuse it).
		if r.URL.Path == "/open" {
			s.handleOpen(w, r)
			return
		}

		// Lock 3: the session's secret path: without it the request
		// is another local user's browser, or a page that guessed a
		// route. The route is what follows the session segment.
		rest, ok := s.sessionPath(r.URL.Path)
		if !ok {
			s.forbid(w, "this page needs its session: open the link memorai ui printed")
			return
		}
		r.URL.Path, r.URL.RawPath = rest, ""

		// Only an admitted request is activity: a refused one must
		// not keep the page — and the store it holds open — alive.
		s.touch()

		// Lock 4: a POST proves same-origin (a cross-site page
		// cannot set the Origin) and carries the form's csrf
		// token (a stale or forged form cannot). The body is
		// capped before it is read.
		if r.Method == http.MethodPost {
			if r.Header.Get("Origin") != s.origin {
				s.forbid(w, "this form comes from another origin: reload the page")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, uiPostMax)
			if err := r.ParseForm(); err != nil {
				s.forbid(w, "this form could not be read: reload the page")
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(s.csrf)) != 1 {
				s.forbid(w, "this form's stamp is stale: reload the page")
				return
			}
		}

		mux.ServeHTTP(w, r)
	})
}

// handleOpen is lock 2: the one-time link. A GET with the key while
// it is unused marks it used, sets the session cookie and 303s to
// the page; anything else — a used or a wrong key, a form — is the
// same one-line 403, so the link never says which guess missed.
func (s *uiServer) handleOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	k := r.URL.Query().Get("k")
	s.mu.Lock()
	fresh := !s.keyUsed && subtle.ConstantTimeCompare([]byte(k), []byte(s.key)) == 1
	if fresh {
		s.keyUsed = true
	}
	s.mu.Unlock()
	if !fresh {
		s.forbid(w, "this link was already used or is wrong: run memorai ui again")
		return
	}
	s.touch()
	http.Redirect(w, r, s.base+"/", http.StatusSeeOther)
}

// sessionPath is lock 3: path is "/s/<session>" or "/s/<session>/…"
// with the server's session, compared in constant time; rest is the
// route after it ("/" for the bare session path).
func (s *uiServer) sessionPath(path string) (rest string, ok bool) {
	after, found := strings.CutPrefix(path, "/s/")
	if !found {
		return "", false
	}
	seg, tail, _ := strings.Cut(after, "/")
	if subtle.ConstantTimeCompare([]byte(seg), []byte(s.session)) != 1 {
		return "", false
	}
	return "/" + tail, true
}

// trackConn is the server's ConnState hook: it keeps each open
// connection's state, so a stop can close the ones carrying no
// request.
func (s *uiServer) trackConn(c net.Conn, st http.ConnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st == http.StateClosed || st == http.StateHijacked {
		delete(s.conns, c)
		return
	}
	s.conns[c] = st
}

// closeSpareConns closes the connections that carry no request: a
// browser keeps one open in reserve, and Shutdown would count it idle
// only after about 5 s (seen in a real browser run after Quit,
// 2026-12-24). The connections serving a request are left to finish.
func (s *uiServer) closeSpareConns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c, st := range s.conns {
		if st == http.StateNew || st == http.StateIdle {
			_ = c.Close()
		}
	}
}

// touch records the request's time: the idle window's zero moves.
func (s *uiServer) touch() {
	s.mu.Lock()
	s.last = s.now()
	s.mu.Unlock()
}

// idle is runUI's ticker's check (every uiIdleCheck): true when the
// whole idle window has passed since the last request, so the stop
// is testable without a sleep.
func (s *uiServer) idle() bool {
	s.mu.Lock()
	last := s.last
	s.mu.Unlock()
	return s.now().Sub(last) >= uiIdle
}

// handleRoot is the page's home: the layout with the two area links
// (Review, Memory — the later tasks) and the Quit form.
func (s *uiServer) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path != "/" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s.render(w, "root", nil)
}

// handleStatic serves the embedded stylesheet: the page's only
// asset, from the binary, so it loads nothing from the network.
func (s *uiServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	b, err := assets.ReadFile("uiassets/style.css")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write(b)
}

// handleQuit is the page's stop button: a short "stopped" page and
// the quit channel fired (non-blocking: a second Quit while
// stopping is a no-op).
func (s *uiServer) handleQuit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	select {
	case s.quit <- struct{}{}:
	default:
	}
	// A short page, not a redirect: a redirect back to the page lands
	// on a server that is already shutting down, and the browser shows
	// its own error page. The shutdown waits for this response.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "memorAI stopped. You can close this tab; run memorai ui to open it again.")
}

// render executes the named page inside the layout: it parses the
// layout and the page's template into one set (the page defines the
// layout's content block), so every page shares the header, the
// footer and the Quit form. The context always carries CSRF — every
// form's token — and Data, the caller's page data, so no template
// renders a form without its stamp.
func (s *uiServer) render(w http.ResponseWriter, page string, data any) {
	t, err := template.ParseFS(assets, "uiassets/layout.tmpl", "uiassets/"+page+".tmpl")
	if err != nil {
		// A page we name ourselves cannot be missing: a parse
		// failure is our bug, not the user's.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "render: %v\n", err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	ctx := map[string]any{"CSRF": s.csrf, "Base": s.base, "Data": data}
	if err := t.ExecuteTemplate(w, "layout", ctx); err != nil {
		// The headers went out; say so in the body, once.
		fmt.Fprintf(w, "\nrender error: %v", err)
	}
}

// forbid is a lock's refusal: a one-line text 403. Nothing past the
// lock runs.
func (s *uiServer) forbid(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	fmt.Fprintln(w, msg)
}

// runUI is memorai ui: it opens the store, listens on 127.0.0.1 on
// a random port, prints the one-time link, opens a browser on it
// (unless --no-open), and serves until SIGINT/SIGTERM, the page's
// Quit button, or the idle window has fully passed (checked every
// 30 s). Then it shuts the server down and exits 0.
func runUI(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("ui", stderr)
	noOpen := fs.Bool("no-open", false, "print the link but do not open a browser")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai ui [--no-open]")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		// The same error the other commands give: the home
		// must be initialized.
		return fail(err, stderr)
	}
	defer d.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fail(err, stderr)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	origin := fmt.Sprintf("http://127.0.0.1:%d", port)
	s, err := newUIServer(d, home, origin, time.Now)
	if err != nil {
		ln.Close()
		return fail(err, stderr)
	}
	link := origin + "/open?k=" + s.key
	fmt.Fprintf(stdout, "memorai ui: %s\n", link)
	fmt.Fprintln(stdout, "(this link works once; Ctrl-C or Quit stops the page)")
	if !*noOpen {
		// A failed open is a line, not an error: the link is
		// already printed and the page is reachable by hand. The
		// redirect file lives until the page stops (the browser may
		// read it a moment after the opener returns).
		defer uiOpenBrowser(home, link, stdout)()
	}
	srv := &http.Server{Handler: s.handler(), ConnState: s.trackConn}
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	ticker := time.NewTicker(uiIdleCheck)
	defer ticker.Stop()
	reason := ""
loop:
	for {
		select {
		case sig := <-sigCh:
			// The only signals runUI watches: named the way the
			// user sees them.
			if sig == os.Interrupt {
				reason = "stopped by Ctrl-C"
			} else if sig == syscall.SIGTERM {
				reason = "stopped by SIGTERM"
			}
		case <-s.quit:
			reason = "stopped by the page's Quit button"
		case err := <-serveErr:
			if err != nil {
				fmt.Fprintf(stderr, "memorai: serve: %v\n", unprefixed(err))
				return 1
			}
			reason = "stopped: the server closed"
		case <-ticker.C:
			if s.idle() {
				reason = "stopped after 15 minutes without a request"
			}
		}
		if reason != "" {
			break loop
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), uiShutdown)
	defer cancel()
	// Shutdown stops new connections and waits for the requests in
	// flight; the browser's spare connections are closed at once.
	shutdown := make(chan error, 1)
	go func() { shutdown <- srv.Shutdown(ctx) }()
	// The sweep repeats until Shutdown returns: a spare connection
	// opened while the listener was closing is caught on the next
	// pass instead of holding the stop for 5 s.
	sweep := time.NewTicker(100 * time.Millisecond)
	defer sweep.Stop()
	s.closeSpareConns()
	var stopErr error
wait:
	for {
		select {
		case stopErr = <-shutdown:
			break wait
		case <-sweep.C:
			s.closeSpareConns()
		}
	}
	if stopErr != nil {
		// Past the grace (a request stuck longer than the store's
		// own timeout) the connections still open are closed.
		if !errors.Is(stopErr, context.DeadlineExceeded) {
			fmt.Fprintf(stderr, "memorai: shutdown: %v\n", unprefixed(stopErr))
			return 1
		}
		if err := srv.Close(); err != nil {
			fmt.Fprintf(stderr, "memorai: shutdown: %v\n", unprefixed(err))
			return 1
		}
	}
	fmt.Fprintf(stdout, "memorai ui: %s\n", reason)
	return 0
}
