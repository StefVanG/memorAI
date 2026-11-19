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
//   - the response is read to at most 1 MiB, and the answer is the
//     model's message with every reasoning block stripped.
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
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// ErrDisabled is returned by New when the model block is disabled, or
// carries no base_url or model. No client is built and no request can
// be made.
var ErrDisabled = errors.New("model: disabled")

// Sentinel errors Complete can return. Each carries the reason and
// nothing about the response body or the key.
var (
	errRedirect  = errors.New("model: redirect refused")
	errTimeout   = errors.New("model: timeout")
	errTooLarge  = errors.New("model: response too large")
	errNoChoices = errors.New("model: no choices")
)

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
// able to forward chat text elsewhere).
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
// one of: model: status <n> (a non-2xx answer), model: timeout,
// model: response too large, model: no choices, model: redirect
// refused — never the response body, never the key.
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
		if errors.Is(err, errRedirect) {
			return "", errRedirect
		}
		if ctx.Err() == context.DeadlineExceeded {
			return "", errTimeout
		}
		return "", fmt.Errorf("model: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The status is reported; the body (which may carry the key
		// or other private text) is not.
		return "", fmt.Errorf("model: status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", errTimeout
		}
		return "", fmt.Errorf("model: %w", err)
	}
	if len(body) > maxResponseBytes {
		return "", errTooLarge
	}

	var out chatResponse
	if err := json.Unmarshal(body, &out); err != nil {
		// The body is not an error: it may carry private text.
		return "", fmt.Errorf("model: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", errNoChoices
	}
	return stripThink(out.Choices[0].Message.Content), nil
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
