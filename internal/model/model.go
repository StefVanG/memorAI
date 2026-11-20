// Package model is the minimal OpenAI-compatible chat client the
// mining job (phase 3) sends bounded, secret-cleaned windows to. It is
// deliberately small and bounded, and it is off by default: a disabled
// or incomplete model block never builds a client, so no command makes
// a model request unless the user configured one (design test 6).
//
// The safety rules this package enforces (design §8):
//   - one request at a time — Complete is a single blocking POST;
//     there is no concurrency;
//   - the endpoint key is never stored or printed — it is read from
//     the environment variable named by KeyEnv at request time, and an
//     error carries the HTTP status, never the response body, never
//     the key;
//   - the client never follows a redirect, so a local endpoint cannot
//     forward chat text to another host;
//   - with allow_remote off, every dial checks that the endpoint
//     resolves to a loopback address: a hostname that spells loopback
//     but resolves elsewhere is refused before a connection is made;
//   - the response is read to at most 1 MiB, and the answer is the
//     model's message with every reasoning block stripped.
//
// Every failure of Complete is a fixed diagnostic (Reason), never the
// raw transport error: Go's HTTP parser can quote fragments of a
// malformed response in its text, and a stored reason must not carry
// model output.
//
// The model's output is a candidate, never a fact: the caller (the
// mining job) cleans it, cites the session lines itself, and proposes
// it for review. This package only moves text to the endpoint and back.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// ErrDisabled is returned by New when the model block is disabled, or
// carries no base_url or model. No client is built and no request can
// be made.
var ErrDisabled = errors.New("model: disabled")

// ErrTimeout is returned by Complete when the request takes longer
// than the block's timeout_seconds, or the endpoint times out
// reading. The mining job stops the whole run on it: a slow local
// model will only slow every later request too.
var ErrTimeout = errors.New("model: timeout")

// Sentinel errors Complete can return. Each carries the reason and
// nothing about the response body or the key.
var (
	errRedirect    = errors.New("model: redirect refused")
	errTooLarge    = errors.New("model: response too large")
	errNoChoices   = errors.New("model: no choices")
	errConnRefused = errors.New("model: connection refused")
	errNotLoopback = errors.New("model: endpoint not loopback")
	errTransport   = errors.New("model: request failed")
	errDecode      = errors.New("model: bad response")
)

// statusErr carries a non-2xx HTTP status and nothing of the body.
type statusErr struct{ code int }

func (e *statusErr) Error() string { return fmt.Sprintf("model: status %d", e.code) }

// Reason maps a model error to a fixed diagnostic code: timeout,
// connection refused, http <status>, bad response, too large, other.
// It never returns the raw error text (which Go's HTTP parser can
// fill with fragments of a malformed response), so a stored or
// printed reason stays a small, stable set. The parser's own invalid
// codes are not model errors and are not remapped here.
func Reason(err error) string {
	switch {
	case err == nil:
		return "other"
	case errors.Is(err, ErrTimeout):
		return "timeout"
	case errors.Is(err, errConnRefused):
		return "connection refused"
	case errors.Is(err, errTooLarge):
		return "too large"
	case errors.Is(err, errNoChoices), errors.Is(err, errDecode):
		return "bad response"
	}
	var se *statusErr
	if errors.As(err, &se) {
		return fmt.Sprintf("http %d", se.code)
	}
	return "other"
}

// maxResponseBytes caps the model response the client is willing to
// read: a longer body is refused (response too large) instead of
// buffered. 1 MiB.
const maxResponseBytes = 1 << 20

// thinkOpen and thinkClose are the angle-bracketed tags some models
// wrap their internal reasoning in, each closed with its >. They are
// built by concatenation: the angle-bracketed literals get stripped
// from generated source before they reach the disk, which would
// silently break the regex.
const (
	thinkOpen  = "<" + "think" + ">"
	thinkClose = "</" + "think" + ">"
)

// thinkRe matches one reasoning block (any content, including
// newlines, up to the nearest closing tag), so the answer can be
// stripped of it: the reasoning is not part of the candidate.
var thinkRe = regexp.MustCompile(`(?s)` + thinkOpen + `.*?` + thinkClose)

// loopbackLookup resolves a hostname to its addresses. It is a test
// hook: the loopback-at-dial test points it at a fixed answer instead
// of real DNS.
var loopbackLookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if v4 := a.IP.To4(); v4 != nil {
			var ip4 [4]byte
			copy(ip4[:], v4)
			out = append(out, netip.AddrFrom4(ip4))
		} else {
			var ip6 [16]byte
			copy(ip6[:], a.IP.To16())
			out = append(out, netip.AddrFrom16(ip6))
		}
	}
	return out, nil
}

// loopbackDialContext is the transport's dialer when allow_remote is
// off: it resolves the endpoint's host itself and dials only when
// every resolved address is loopback. A failure to resolve, or any
// non-loopback address, is a refusal (errNotLoopback) before a
// connection is made — fail closed, naming nothing from the response.
// A name that resolves to several loopback addresses (localhost:
// ::1 and 127.0.0.1) is tried in order until one connects: the
// endpoint may listen on one family only, and a refusal on the first
// address must not end the request (Codex fix F.1).
func loopbackDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := loopbackLookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, errNotLoopback
	}
	for _, ip := range ips {
		if !ip.IsLoopback() {
			return nil, errNotLoopback
		}
	}
	d := &net.Dialer{}
	var lastErr error
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// Client is a chat client bound to one configured endpoint. It is
// built by New from the config's model block; the endpoint key is read
// from the environment on every request and is not held here.
type Client struct {
	cfg      store.ModelConfig
	http     *http.Client
	requests int
}

// New builds a client for the model block c. It refuses, with
// ErrDisabled, a block that is disabled or that carries no base_url or
// model. httpc may be nil: a default client is used. Whichever client
// is used, redirects are always refused (a local endpoint must not be
// able to forward chat text elsewhere), and when allow_remote is off
// the client dials through the loopback check.
func New(c store.ModelConfig, httpc *http.Client) (*Client, error) {
	if !c.Enabled || c.BaseURL == "" || c.Model == "" {
		return nil, ErrDisabled
	}
	if httpc == nil {
		httpc = &http.Client{}
	}
	// Copy the handed-in client and override its redirect policy: the
	// no-redirect rule is the client's, not the caller's.
	cli := *httpc
	cli.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errRedirect
	}
	if !c.AllowRemote {
		// No proxy, and every dial through the loopback check: the
		// endpoint is local by resolution, not by spelling.
		cli.Transport = &http.Transport{
			Proxy:       nil,
			DialContext: loopbackDialContext,
		}
	}
	return &Client{cfg: c, http: &cli}, nil
}

// Requests reports how many requests this client has sent. The mining
// job and the tests use it to prove the request budget.
func (c *Client) Requests() int {
	return c.requests
}

// Complete sends one chat completion request — a system and a user
// message — to <base_url>/chat/completions and returns the model's
// message, stripped of every reasoning block and trimmed.
//
// The request carries temperature 0 and stream false. The context
// deadline is the block's timeout_seconds (when positive). Errors are
// the fixed set mapped by Reason — model: status <n>, model: timeout,
// model: response too large, model: connection refused, model: bad
// response, model: request failed, model: endpoint not loopback,
// model: redirect refused, model: no choices — never the response
// body, never the key.
func (c *Client) Complete(ctx context.Context, system, user string) (string, error) {
	if c.cfg.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(c.cfg.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	payload, err := json.Marshal(chatRequest{
		Model: c.cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature: 0,
		Stream:      false,
	})
	if err != nil {
		return "", fmt.Errorf("model: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.cfg.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("model: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// The key is read at request time from the environment variable
	// named by key_env; it is never stored on the client. An empty
	// key_env (or an empty variable) sends no Authorization header.
	if c.cfg.KeyEnv != "" {
		if key := os.Getenv(c.cfg.KeyEnv); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}

	c.requests++
	resp, err := c.http.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, errRedirect):
			return "", errRedirect
		case isTimeout(ctx, err):
			return "", ErrTimeout
		default:
			switch {
			case errors.Is(err, syscall.ECONNREFUSED):
				return "", errConnRefused
			case errors.Is(err, errNotLoopback):
				return "", errNotLoopback
			}
			return "", errTransport
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The status is reported; the body (which may carry the key
		// or other private text) is not.
		return "", &statusErr{resp.StatusCode}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		// The client's own timeout (http.Client.Timeout) can fire
		// while reading the body with the model's context still
		// live: the read's timeout is a timeout, mapped like the
		// request's (Codex fix F.2).
		if isTimeout(ctx, err) {
			return "", ErrTimeout
		}
		return "", errTransport
	}
	if len(body) > maxResponseBytes {
		return "", errTooLarge
	}

	var out chatResponse
	if err := json.Unmarshal(body, &out); err != nil {
		// The body is not an error: it may carry private text.
		return "", errDecode
	}
	if len(out.Choices) == 0 {
		return "", errNoChoices
	}
	return stripThink(out.Choices[0].Message.Content), nil
}

// isTimeout reports whether err is a timeout of the model request:
// the context deadline expired, or the transport timed out (the
// client's own http.Client.Timeout may fire with the context still
// live, e.g. while the body is read).
func isTimeout(ctx context.Context, err error) bool {
	if ctx.Err() == context.DeadlineExceeded {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// stripThink removes every reasoning block from s and trims the
// result.
func stripThink(s string) string {
	return strings.TrimSpace(thinkRe.ReplaceAllString(s, ""))
}

// chatMessage is one entry of the request's messages array.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatRequest is the POST body: the model, a system and a user
// message, temperature 0, non-streaming.
type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	Stream      bool          `json:"stream"`
}

// chatResponse is the part of the completion response the client
// reads: the first choice's message content.
type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}
