// The internal/model package (phase 3, task 1): a minimal
// OpenAI-compatible chat client for the local model endpoint, plus the
// `model` config block it reads. The client is off by default (New
// refuses a disabled or incomplete block), reads the key from the
// environment at request time and never stores or prints it, refuses
// every redirect, caps the response at 1 MiB, strips the reasoning
// blocks, and returns an error that carries the HTTP status — never
// the body, never the key. The config block is validated (URL
// scheme, ranges, the loopback rule) only when enabled; a disabled
// block is never an error, so a config without it loads exactly as
// before.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// The wire shapes the client speaks (a subset of the OpenAI chat
// API). Kept in the test so the assertions can name every field.
type (
	tMsg struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	tReq struct {
		Model       string  `json:"model"`
		Messages    []tMsg  `json:"messages"`
		Temperature float64 `json:"temperature"`
		Stream      bool    `json:"stream"`
	}
	tChoice struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	tResp struct {
		Choices []tChoice `json:"choices"`
	}
)

// respond writes a chat-completion response whose first choice carries
// content. The body is built by hand so the reasoning tag and the JSON
// braces stay literal in the returned string.
func respond(t *testing.T, w http.ResponseWriter, content string) {
	t.Helper()
	body := `{"choices":[{"message":{"content":` + jsonString(content) + `}}]}`
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write response: %v", err)
	}
}

// jsonString quotes s as a JSON string literal.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func newClient(t *testing.T, cfg store.ModelConfig) *Client {
	t.Helper()
	c, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// TestCompleteSendsOneRequestAndStripsThink: one Complete sends exactly
// one POST to <base_url>/chat/completions carrying the model and both
// messages, and a reasoning-block preamble around the answer is
// stripped (the result is trimmed).
func TestCompleteSendsOneRequestAndStripsThink(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotModel string
	var gotMsgs []tMsg
	var gotTemp float64
	var gotStream bool
	var gotCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		gotCount++
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		var req tReq
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotModel = req.Model
		gotMsgs = req.Messages
		gotTemp = req.Temperature
		gotStream = req.Stream
		// The tag literals are built independently of the
		// thinkOpen/thinkClose constants (with \x3c escapes, so no
		// angle-bracketed tag literal reaches the source): a block
		// built from the constants cannot see a constant that lost
		// its closing ">" (Codex fix C.8).
		respond(t, w, "\x3cthink\x3ex\x3c/think\x3e{\"a\":1}")
	}))
	defer srv.Close()

	c := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "test-model", TimeoutSeconds: 30,
	})
	out, err := c.Complete(context.Background(), "you are a test", "hello user")
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if out != `{"a":1}` {
		t.Errorf("Complete = %q, want %q (think block stripped, trimmed)", out, `{"a":1}`)
	}
	if c.Requests() != 1 {
		t.Errorf("Requests() = %d, want 1", c.Requests())
	}
	mu.Lock()
	defer mu.Unlock()
	if gotCount != 1 {
		t.Errorf("server saw %d request(s), want 1", gotCount)
	}
	if gotPath != "/chat/completions" {
		t.Errorf("path = %q, want /chat/completions", gotPath)
	}
	if gotModel != "test-model" {
		t.Errorf("model = %q, want test-model", gotModel)
	}
	if len(gotMsgs) != 2 {
		t.Fatalf("messages = %d, want 2", len(gotMsgs))
	}
	if gotMsgs[0].Role != "system" || gotMsgs[0].Content != "you are a test" {
		t.Errorf("messages[0] = %+v, want system/you are a test", gotMsgs[0])
	}
	if gotMsgs[1].Role != "user" || gotMsgs[1].Content != "hello user" {
		t.Errorf("messages[1] = %+v, want user/hello user", gotMsgs[1])
	}
	if gotTemp != 0 {
		t.Errorf("temperature = %v, want 0", gotTemp)
	}
	if gotStream {
		t.Errorf("stream = true, want false")
	}
}

// TestCompleteKeyFromEnvNeverInError: the key comes from the
// environment variable named by key_env at request time (sent as
// Bearer), and an error from a failed call carries the HTTP status —
// never the response body, never the key.
func TestCompleteKeyFromEnvNeverInError(t *testing.T) {
	const keyVar = "MEMORAI_TEST_MODEL_KEY"
	canary := "synthetic" + "-canary-" + "kv"
	t.Setenv(keyVar, canary)

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		// The body carries the key: it must never leak into the
		// error string.
		fmt.Fprintf(w, `{"error":"internal: %s"}`, canary)
	}))
	defer srv.Close()

	c := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "m", KeyEnv: keyVar, TimeoutSeconds: 30,
	})
	_, err := c.Complete(context.Background(), "sys", "user")
	if err == nil {
		t.Fatal("Complete succeeded on a 500; want an error")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Errorf("error %q does not carry the status", err)
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("error %q leaks the key", err)
	}
	if strings.Contains(err.Error(), "internal:") {
		t.Errorf("error %q leaks the response body", err)
	}
	if gotAuth != "Bearer "+canary {
		t.Errorf("Authorization = %q, want Bearer <key from env>", gotAuth)
	}
}

// TestCompleteCapsAndTimeouts: a response over 1 MiB is refused as
// `response too large` (it is not read to the end), and a server that
// is slow past the configured timeout yields `timeout`.
func TestCompleteCapsAndTimeouts(t *testing.T) {
	// Over the 1 MiB cap: the client stops reading and refuses.
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The client stops reading at the 1 MiB cap and closes, so
		// this write is expected to fail: its outcome is not a test
		// failure.
		_, _ = w.Write(bytes.Repeat([]byte("x"), 2<<20))
	}))
	defer big.Close()
	cBig := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: big.URL, Model: "m",
	})
	if _, err := cBig.Complete(context.Background(), "s", "u"); err == nil ||
		!strings.Contains(err.Error(), "response too large") {
		t.Errorf("big body: error = %v, want response too large", err)
	}

	// Slow past a 1 s timeout: the context deadline fires first.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
		// The client timed out long before this: the write is
		// expected to fail, and its outcome is irrelevant.
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer slow.Close()
	cSlow := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: slow.URL, Model: "m", TimeoutSeconds: 1,
	})
	start := time.Now()
	_, err := cSlow.Complete(context.Background(), "s", "u")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("slow server: error = %v, want timeout", err)
	}
	if elapsed >= 2*time.Second {
		t.Errorf("elapsed %v; the 1 s deadline should have fired before the server finished", elapsed)
	}
}

// TestCompleteBodyReadTimeoutIsTimeout (Codex fix F.2): the endpoint
// sends the headers, then the body stalls past the client's own
// timeout while the model's context is still live: the body read's
// timeout is a timeout, mapped like the request's — never other, so
// the mining job stops the run on it.
func TestCompleteBodyReadTimeoutIsTimeout(t *testing.T) {
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.(http.Flusher).Flush()
		time.Sleep(2 * time.Second)
		// The client has timed out long before this: the write is
		// expected to fail, and its outcome is irrelevant.
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer stall.Close()
	c, err := New(store.ModelConfig{
		Enabled: true, BaseURL: stall.URL, Model: "m", TimeoutSeconds: 30,
	}, &http.Client{Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Complete(context.Background(), "s", "u")
	if err == nil {
		t.Fatal("Complete succeeded on a stalled body; want a timeout")
	}
	if code := Reason(err); code != "timeout" {
		t.Errorf("Reason = %q, want timeout (error %v)", code, err)
	}
}

// TestCompleteRefusesRedirect: a redirect from the endpoint is refused
// (never followed), so a local endpoint cannot forward chat text to
// another host; the redirect target sees zero requests.
func TestCompleteRefusesRedirect(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	c := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "m", TimeoutSeconds: 30,
	})
	_, err := c.Complete(context.Background(), "s", "u")
	if err == nil || !strings.Contains(err.Error(), "redirect refused") {
		t.Fatalf("error = %v, want redirect refused", err)
	}
	if targetHits != 0 {
		t.Errorf("redirect target saw %d request(s), want 0", targetHits)
	}
}

// TestNewDisabled: New refuses a disabled block, a block without a
// base_url, and a block without a model, each with ErrDisabled — no
// client, no request.
func TestNewDisabled(t *testing.T) {
	cases := map[string]store.ModelConfig{
		"disabled":    {Enabled: false, BaseURL: "http://127.0.0.1:1/v1", Model: "m"},
		"no base_url": {Enabled: true, Model: "m"},
		"no model":    {Enabled: true, BaseURL: "http://127.0.0.1:1/v1"},
	}
	for name, cfg := range cases {
		c, err := New(cfg, nil)
		if !errors.Is(err, ErrDisabled) {
			t.Errorf("%s: New error = %v, want ErrDisabled", name, err)
		}
		if c != nil {
			t.Errorf("%s: New returned a client despite the refusal", name)
		}
	}
}

// TestLoadConfigModelRemoteRefused: an enabled model block with a
// remote base_url is refused, naming the loopback rule; the same URL
// loads with allow_remote set, and a disabled block loads regardless.
func TestLoadConfigModelRemoteRefused(t *testing.T) {
	write := func(home, body string) {
		if err := os.WriteFile(filepath.Join(home, "config.json"),
			[]byte(body), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
	}

	// Enabled, remote, no opt-in: refused, naming the loopback rule.
	home := t.TempDir()
	write(home, `{"model":{"enabled":true,"base_url":"http://example.com/v1","model":"m"}}`)
	_, err := store.LoadConfig(home)
	if err == nil {
		t.Fatal("LoadConfig accepted a remote base_url without allow_remote; want refusal")
	}
	if !strings.Contains(err.Error(), "loopback") {
		t.Errorf("error %q does not name the loopback rule", err)
	}

	// The same URL with allow_remote: loads.
	write(home, `{"model":{"enabled":true,"allow_remote":true,"base_url":"http://example.com/v1","model":"m"}}`)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (allow_remote): %v", err)
	}
	if !cfg.Model.AllowRemote || cfg.Model.BaseURL != "http://example.com/v1" {
		t.Errorf("Model = %+v, want the remote URL kept with allow_remote", cfg.Model)
	}

	// Disabled: anything loads, no validation.
	write(home, `{"model":{"enabled":false,"base_url":"http://example.com/v1","model":"m"}}`)
	cfg, err = store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (disabled): %v", err)
	}
	if cfg.Model.Enabled {
		t.Errorf("Model.Enabled = true, want false")
	}
}

// TestLoadConfigModelDefaultsAndRanges: a config without the model
// block loads exactly as before (disabled); an enabled block with
// zero numerics keeps the built-in defaults (300 / 24000 / 12); an
// out-of-range value or a non-http(s) URL is a config error naming
// the key; and a disabled block with bogus values still loads.
func TestLoadConfigModelDefaultsAndRanges(t *testing.T) {
	write := func(home, body string) {
		if err := os.WriteFile(filepath.Join(home, "config.json"),
			[]byte(body), 0o600); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
	}
	home := t.TempDir()

	// No model block: loads exactly as before, disabled.
	write(home, `{}`)
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (no model key): %v", err)
	}
	if cfg.Model.Enabled {
		t.Errorf("Model.Enabled = true, want false (off by default)")
	}

	// Enabled, zero numerics: the built-in defaults apply.
	write(home, `{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m"}}`)
	cfg, err = store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (defaults): %v", err)
	}
	if cfg.Model.TimeoutSeconds != 300 || cfg.Model.WindowChars != 24000 ||
		cfg.Model.MaxWindows != 12 {
		t.Errorf("defaults = %d/%d/%d, want 300/24000/12",
			cfg.Model.TimeoutSeconds, cfg.Model.WindowChars, cfg.Model.MaxWindows)
	}

	// Out of range, or a non-http(s) scheme: a config error naming
	// the key.
	for name, body := range map[string]string{
		"timeout":   `{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m","timeout_seconds":5}}`,
		"window":    `{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m","window_chars":1000}}`,
		"maxwin":    `{"model":{"enabled":true,"base_url":"http://127.0.0.1:8080/v1","model":"m","max_windows":101}}`,
		"scheme":    `{"model":{"enabled":true,"base_url":"ftp://127.0.0.1/x","model":"m"}}`,
		"no scheme": `{"model":{"enabled":true,"base_url":"127.0.0.1:8080/v1","model":"m"}}`,
	} {
		write(home, body)
		_, err := store.LoadConfig(home)
		if err == nil {
			t.Errorf("%s: LoadConfig accepted a bad model block", name)
			continue
		}
		if !strings.Contains(err.Error(), "model.") {
			t.Errorf("%s: error %q does not name the model block", name, err)
		}
	}

	// Disabled with bogus values: never an error.
	write(home, `{"model":{"enabled":false,"base_url":"nope","timeout_seconds":5}}`)
	if _, err := store.LoadConfig(home); err != nil {
		t.Errorf("LoadConfig (disabled, bogus values): %v, want it to load", err)
	}
}

// TestCompleteReasonCodes (Codex review E.8): every failure of
// Complete maps to a fixed diagnostic code — the raw error text,
// which Go's HTTP parser can fill with fragments of a malformed
// response, never reaches a stored or printed reason.
func TestCompleteReasonCodes(t *testing.T) {
	canary := "synthetic" + "-canary-" + "rc"

	// A malformed status line: Go's error quotes it.
	malformed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprintf(buf, "HTTP/1.1 %s\r\n\r\n", canary)
		buf.Flush()
	}))
	defer malformed.Close()
	c := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: malformed.URL, Model: "m", TimeoutSeconds: 30,
	})
	_, err := c.Complete(context.Background(), "s", "u")
	if err == nil {
		t.Fatal("Complete succeeded on a malformed status line; want an error")
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("the error %q carries the response text", err.Error())
	}
	if code := Reason(err); code != "other" {
		t.Errorf("Reason = %q, want other", code)
	}

	// A closed port: connection refused.
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	c = newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: closedURL, Model: "m", TimeoutSeconds: 30,
	})
	_, err = c.Complete(context.Background(), "s", "u")
	if err == nil {
		t.Fatal("Complete succeeded on a closed port; want an error")
	}
	if code := Reason(err); code != "connection refused" {
		t.Errorf("Reason = %q, want connection refused (error %v)", code, err)
	}

	// Slow past the timeout.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
	}))
	defer slow.Close()
	c = newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: slow.URL, Model: "m", TimeoutSeconds: 1,
	})
	_, err = c.Complete(context.Background(), "s", "u")
	if code := Reason(err); code != "timeout" {
		t.Errorf("Reason = %q, want timeout (error %v)", code, err)
	}

	// A 500 keeps its status as the code.
	s500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer s500.Close()
	c = newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: s500.URL, Model: "m", TimeoutSeconds: 30,
	})
	_, err = c.Complete(context.Background(), "s", "u")
	if code := Reason(err); code != "http 500" {
		t.Errorf("Reason = %q, want http 500 (error %v)", code, err)
	}

	// A 2xx answer that is not usable JSON: bad response.
	weird := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "not json at all")
	}))
	defer weird.Close()
	c = newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: weird.URL, Model: "m", TimeoutSeconds: 30,
	})
	_, err = c.Complete(context.Background(), "s", "u")
	if code := Reason(err); code != "bad response" {
		t.Errorf("Reason = %q, want bad response (error %v)", code, err)
	}

	// A body over the cap: too large.
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.CopyN(w, bytes.NewReader(make([]byte, 2*1024*1024)), 2*1024*1024)
	}))
	defer big.Close()
	c = newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: big.URL, Model: "m", TimeoutSeconds: 30,
	})
	_, err = c.Complete(context.Background(), "s", "u")
	if code := Reason(err); code != "too large" {
		t.Errorf("Reason = %q, want too large (error %v)", code, err)
	}
}

// TestCompleteLoopbackTriesEveryAddress (Codex fix F.1): the dialer
// validates every resolved address, then dials the first one that
// connects: a resolution that puts ::1 first must not stop there
// when the endpoint listens on IPv4 only.
func TestCompleteLoopbackTriesEveryAddress(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		respond(t, w, `{"a":1}`)
	}))
	defer srv.Close()
	old := loopbackLookup
	loopbackLookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("127.0.0.1")}, nil
	}
	t.Cleanup(func() { loopbackLookup = old })

	c := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "m", TimeoutSeconds: 30,
	})
	out, err := c.Complete(context.Background(), "s", "u")
	if err != nil {
		t.Fatalf("Complete: %v, want success (the second loopback address connects)", err)
	}
	if out != `{"a":1}` {
		t.Errorf("Complete = %q, want the answer", out)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Errorf("the endpoint saw %d request(s), want 1", hits)
	}
}

// TestCompleteLoopbackAtDial (Codex review E.7): with allow_remote
// off, the check happens at dial time on where the hostname
// resolves, not on how it is spelled: a resolution to a non-loopback
// address is refused before any connection is made; a loopback
// resolution goes through. The resolver is a test hook, not real DNS.
func TestCompleteLoopbackAtDial(t *testing.T) {
	cases := []struct {
		name     string
		resolved netip.Addr
		wantOK   bool
	}{
		{"non-loopback resolution refused", netip.MustParseAddr("93.184.216.34"), false},
		{"loopback resolution accepted", netip.MustParseAddr("127.0.0.1"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&hits, 1)
				respond(t, w, `{"a":1}`)
			}))
			defer srv.Close()
			old := loopbackLookup
			loopbackLookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return []netip.Addr{tc.resolved}, nil
			}
			t.Cleanup(func() { loopbackLookup = old })

			c := newClient(t, store.ModelConfig{
				Enabled: true, BaseURL: srv.URL, Model: "m", TimeoutSeconds: 30,
			})
			out, err := c.Complete(context.Background(), "s", "u")
			switch {
			case tc.wantOK:
				if err != nil {
					t.Fatalf("Complete: %v, want success", err)
				}
				if out != `{"a":1}` {
					t.Errorf("Complete = %q, want the answer", out)
				}
				if atomic.LoadInt32(&hits) != 1 {
					t.Errorf("the endpoint saw %d request(s), want 1", hits)
				}
			default:
				if err == nil {
					t.Fatal("Complete succeeded to a non-loopback resolution; want a refusal at dial time")
				}
				if atomic.LoadInt32(&hits) != 0 {
					t.Errorf("the endpoint saw %d request(s), want 0 (no connection was made)", hits)
				}
				if code := Reason(err); code != "other" {
					t.Errorf("Reason = %q, want other", code)
				}
			}
		})
	}
}

// TestKeyCommandOncePerClient (phase 5b, task 1): the key command
// runs once per client — its first stdout line becomes the
// Authorization header of every request the client sends, and the
// command itself sees exactly one run over the client's lifetime.
func TestKeyCommandOncePerClient(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "counter")
	script := filepath.Join(dir, "keycmd")
	if err := os.WriteFile(script,
		[]byte("#!/bin/sh\necho x >> "+counter+"\nprintf 'k-123\\n'\n"), 0o755); err != nil {
		t.Fatalf("write keycmd: %v", err)
	}
	t.Setenv("PATH", dir)

	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		respond(t, w, "ok")
	}))
	defer srv.Close()

	c := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "m",
		KeyCommand: []string{"keycmd"}, TimeoutSeconds: 30,
	})
	for i := 0; i < 2; i++ {
		if _, err := c.Complete(context.Background(), "s", "u"); err != nil {
			t.Fatalf("Complete %d: %v", i, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auths) != 2 || auths[0] != "Bearer k-123" || auths[1] != "Bearer k-123" {
		t.Errorf("Authorization headers = %v, want Bearer k-123 twice", auths)
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if n := strings.Count(string(data), "\n"); n != 1 {
		t.Errorf("the key command ran %d time(s), want 1 (once per client)", n)
	}
}

// TestKeyCommandFailureFixed (phase 5b, task 1): a key command that
// fails, or whose first stdout line is empty, is the fixed error
// ErrKeyCommand (Reason "key command failed") — its output appears
// in no error, and the endpoint sees no request.
func TestKeyCommandFailureFixed(t *testing.T) {
	const canary = "SECRETCANARY-77"
	dir := t.TempDir()
	script := filepath.Join(dir, "keycmd")
	t.Setenv("PATH", dir)

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		respond(t, w, "ok")
	}))
	defer srv.Close()

	for name, body := range map[string]string{
		"non-zero exit with output": "#!/bin/sh\necho " + canary + "\necho " + canary + " >&2\nexit 1\n",
		"empty first line":          "#!/bin/sh\nprintf '\\n'\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatalf("write keycmd: %v", err)
			}
			c := newClient(t, store.ModelConfig{
				Enabled: true, BaseURL: srv.URL, Model: "m",
				KeyCommand: []string{"keycmd"}, TimeoutSeconds: 30,
			})
			_, err := c.Complete(context.Background(), "s", "u")
			if !errors.Is(err, ErrKeyCommand) {
				t.Fatalf("Complete error = %v, want ErrKeyCommand", err)
			}
			if code := Reason(err); code != "key command failed" {
				t.Errorf("Reason = %q, want key command failed (error %v)", code, err)
			}
			if strings.Contains(err.Error(), canary) {
				t.Errorf("error %q carries the command output", err)
			}
		})
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Errorf("the endpoint saw %d request(s), want 0", got)
	}
}

// TestKeyCommandGroupKill (Codex review round 1): the key command
// runs in its own process group, its cancel kills the group, and
// WaitDelay bounds the wait: a child that holds stdout open (a
// sleep waited on) cannot keep Run past the deadline — ErrKeyCommand
// within the deadline, and the child dead after.
func TestKeyCommandGroupKill(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "child.pid")
	t.Setenv("PATH", dir)
	old := keyCommandTimeout
	keyCommandTimeout = time.Second
	t.Cleanup(func() { keyCommandTimeout = old })

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		respond(t, w, "ok")
	}))
	defer srv.Close()

	c := newClient(t, store.ModelConfig{
		Enabled: true, BaseURL: srv.URL, Model: "m",
		// A command whose child holds stdout open and waits on it:
		// only a group kill (plus WaitDelay) gets Run back.
		KeyCommand:     []string{"/bin/sh", "-c", "/bin/sleep 300 & echo $! > " + pidfile + "; wait"},
		TimeoutSeconds: 30,
	})
	start := time.Now()
	_, err := c.Complete(context.Background(), "s", "u")
	elapsed := time.Since(start)
	if !errors.Is(err, ErrKeyCommand) {
		t.Fatalf("Complete = %v, want ErrKeyCommand", err)
	}
	if elapsed >= 4*time.Second {
		t.Errorf("the key command took %v, want the 1 s deadline plus slack", elapsed)
	}
	data, rerr := os.ReadFile(pidfile)
	if rerr != nil {
		t.Fatalf("read the child pid: %v", rerr)
	}
	pid, aerr := strconv.Atoi(strings.TrimSpace(string(data)))
	if aerr != nil {
		t.Fatalf("parse the child pid: %v", aerr)
	}
	if kerr := syscall.Kill(pid, 0); kerr == nil {
		t.Errorf("the child (pid %d) is still alive after the group kill", pid)
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Errorf("the endpoint saw %d request(s), want 0", got)
	}
}
