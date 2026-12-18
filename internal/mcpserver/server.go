// Package mcpserver is the memorAI MCP server: it exposes memorAI to
// agent sessions as twenty tools. It holds no lock between calls:
// each tool does its own work, and every store write goes through
// db.Write — one transaction per change, change and audit event
// together (design §3).
//
// The server's agent identity is the client's initialize
// clientInfo.name (empty → "mcp"): it is recorded, not authenticated
// (design §6). A record the agent came up with itself (said_by agent)
// is never stored: it is queued for review, and the review tools
// memorai_review_approve / memorai_review_reject apply the decision
// rule — the user decides every item at any time through the CLI; a
// client may decide only when it is the configured reviewer agent and
// the user is away (unattended mode on, or the item open at least
// review_fallback_minutes), and the proposer of a change can never
// approve it. A rule the user stated (said_by user) is also queued —
// never stored over MCP — and waits for the user's own confirmation:
// the reviewer agent never decides it (design §6). An item proposed
// by a machine proposer (the mining backfill's candidates, the probe)
// is decided by the reviewer agent at once, no age or unattended
// mode — a mined rule included, its quote being the user's own
// history: memorai_review_next is that batch entry point, the oldest
// open items the client may decide now, each in full. memorai_review_show is read-only and open to every
// client: it returns the item's full detail, so a decider sees
// everything they approve (design §6). The server never writes a
// target repo: a stated fact stores the value and reports its stale
// copies, a queued change is decided by the user or, while the user
// is away, by the reviewer agent.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/picture"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/sightings"
	"github.com/StefVanG/memorai/internal/store"
	"github.com/StefVanG/memorai/internal/usage"
)

// Version is the build version the server reports. Override at build
// time: -ldflags "-X github.com/StefVanG/memorai/internal/mcpserver.Version=<v>"
var Version = "dev"

// reminder is what the pending report ends with: the user decides
// every item at the CLI at any time; the reviewer agent may take an
// item over only while the user is away; the proposer is refused
// always.
const reminder = "Ask the user (memorai approve <id> or memorai reject <id> — the user may decide at any time); the configured reviewer agent may decide it with memorai_review_approve or memorai_review_reject after the fallback minutes or while the user is away; the proposer of a change cannot decide it"

// factIDRe is the shape of a valid fact ID (also a path component).
var factIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// textResult is a successful tool result carrying text. The content is
// set explicitly and the handlers return a nil output, so the SDK adds
// no structured content of its own: this TextContent is the result's
// only content item. An empty report is an empty result.
func textResult(text string) *mcp.CallToolResult {
	if text == "" {
		return nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// Serve runs the server for the data home home on stdin/stdout. The
// CLI's mcp command reaches it through cli.RunMCP: this package calls
// cli.SessionStart, so cli cannot import this package directly (the
// import would cycle). The home must be initialized like every other
// command: the server refuses to create memorai.db in a folder that
// never ran init. The data home's database is opened once here, for
// the life of the process, and the server's working directory — the
// repo it runs in — is resolved from the process working directory.
func Serve(home string) error {
	if err := store.RequireInitialized(home); err != nil {
		return err
	}
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("memorai: working directory: %w", err)
	}
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		return err
	}
	defer d.Close()
	return New(d, home, wd).Run(context.Background(), &mcp.StdioTransport{})
}

// New returns the memorAI MCP server for the data home home and the
// working directory workdir, with exactly twenty tools:
// session_start, fact_get, fact_search, fact_propose, find, pending,
// the four record tools (note, decision, lesson, rule), the four
// review tools (approve, reject, show, review_next), the two recall
// tools (query, brief), the two picture tools (picture,
// picture_update), the edge tool (memorai_edge) and the impact tool
// (memorai_impact). workdir is
// used once, at start-up, to find the repo the server runs in
// (repos.Identity, with the home's config repo_names): scope repo
// resolves against that repo's identity,
// the read scope of the recall tools and of the initialize
// instructions is global plus that repo, and the picture tools read
// and write that repo's picture from the checkout at workdir (a call
// may name another checkout by its absolute path, pictureTarget). A
// workdir outside every repo makes scope repo unavailable, makes the
// recall scope global-only and makes the picture tools refuse (the
// picture is per repo). The decision rule does not look at the repo:
// the user decides every item at any time through the CLI, and a
// client may decide only when it is the configured reviewer agent
// and the user is away (review.MayDecide).
//
// The server's initialize response carries the recall instructions:
// the preamble plus the current in-scope rules with their citation
// (design §3), so the rules are in the agent's context from the
// first message.
func New(d *db.DB, home, workdir string) *mcp.Server {
	// The repo_names of the home's config join the identity of the
	// repo the server runs in; a config that cannot be read (the
	// home is refused as uninitialized before New is reached) means
	// no names, the plain root commit identity.
	var names map[string]string
	if cfg, err := store.LoadConfig(home); err == nil {
		names = cfg.RepoNames
	}
	serverRepo := ""
	if id, err := repos.Identity(workdir, names); err == nil {
		serverRepo = id
	}
	// The read scope: global plus the repo the server runs in, when
	// it does. The recall tools and the instructions share it.
	scopes := []string{"global"}
	if serverRepo != "" {
		scopes = append(scopes, "repo:"+serverRepo)
	}
	options := &mcp.ServerOptions{}
	// The instructions are read once, at start-up: a read error
	// (a corrupted store) must not stop the server from serving —
	// the tools report the error on their own calls.
	if text, err := recall.Instructions(d, scopes); err == nil {
		options.Instructions = text
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "memorai", Version: Version}, options)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_session_start",
		Description: "Report the brief (the current rules, decisions and lessons, the pending count) and the drift. memorAI reports stale copies and never edits repos.",
	}, sessionStartHandler(d, home, serverRepo))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_fact_get",
		Description: "Return one memorAI fact as JSON (fields matching a secret pattern are hidden).",
	}, factGetHandler(d))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_fact_search",
		Description: "Return the facts whose ID, value or evidence contains the query (case-insensitive), as a JSON array.",
	}, factSearchHandler(d))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_fact_propose",
		Description: "Propose a fact value. Origin stated stores the fact now and reports its stale copies or possible conflicts; origin inferred queues it for the user's approval. memorAI reports stale copies or possible conflicts and never edits repos.",
	}, factProposeHandler(d, home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_find",
		Description: "Find lines containing a literal under the configured roots (secret-matching lines are hidden).",
	}, findHandler(home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_pending",
		Description: "List the fact and record proposals queued for a decision, with the reminder that the proposer of a change cannot decide it.",
	}, pendingHandler(d))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_note",
		Description: "Store a note. said_by user stores it directly (S1, your account flagged on the evidence); said_by agent queues it for review (S3) — an agent's own idea never becomes memory without a decision.",
		InputSchema: saidBySchema[recordInput](),
	}, recordToolHandler(d, home, serverRepo, "note"))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_decision",
		Description: "Store a decision (question, choice, optional reason). said_by user stores it directly (S1); said_by agent queues it for review (S3), which the user decides — or the reviewer agent while the user is away.",
		InputSchema: saidBySchema[recordInput](),
	}, recordToolHandler(d, home, serverRepo, "decision"))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_lesson",
		Description: "Store a lesson (what was tried, the outcome, optional reason and conditions). subjects names the files and settings the lesson is about, <repo>:<path>[:<line>][#SETTING] or <repo>: (the whole repo); each is stored canonical — the repo by its full identity, the line dropped — and an unknown repo or an untracked file is refused. said_by user stores it directly (S1); said_by agent queues it for review (S3), which the user decides — or the reviewer agent while the user is away.",
		InputSchema: saidBySchema[recordInput](),
	}, recordToolHandler(d, home, serverRepo, "lesson"))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_rule",
		Description: "Store a rule. said_by user queues it for the user's own confirmation — only the user decides it, never the reviewer agent; said_by agent queues it for review (S3), which the user decides — or the reviewer agent while the user is away.",
		InputSchema: saidBySchema[recordInput](),
	}, recordToolHandler(d, home, serverRepo, "rule"))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_review_approve",
		Description: "Approve a queued change (id like decision-12, plus what you checked). Decidable now only by the configured reviewer agent (without one, the item waits for the user): mined candidates (items proposed by memorAI's machine proposers — the mining backfill, the model, the probe, the image parser, the undo) and items in a bucket that has earned trial or auto, both at once; other items while the user is away (unattended mode on) or the item open at least review_fallback_minutes. Never: the reviewer agent's own proposals, a rule the user stated over MCP (it waits for the user's own confirmation), or an item of a flagged, not-cleared mining batch. How to judge an item whose evidence is a session excerpt (a mined candidate): its quotes are excerpts memorAI cut from your own session history (marked [cut]) — approve when they support the proposal's core claim (what was decided, learned or done), saying what you checked; do not reject only because a reason or detail is beyond the excerpt. Other items are judged against their own evidence. Reject when the claim is unsupported or contradicted, when it is a transient status with no lasting value, or when it names a secret — the same criteria memorai_review_reject applies.",
	}, reviewApproveHandler(d, home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_review_reject",
		Description: "Reject a queued change (id like decision-12, plus the reason). Same decision rule as memorai_review_approve.",
	}, reviewRejectHandler(d, home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_review_show",
		Description: "Show a queued change in full: every field of the proposal, its evidence, and the current version it would replace. Read-only, open to any client; the text is redacted.",
	}, reviewShowHandler(d))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_review_next",
		Description: "Return the oldest open review items this client may decide now, each in full detail, capped at limit (default 20) — an item the client may not decide now is not in the batch. What the configured reviewer agent may decide: mined candidates (items proposed by memorAI's machine proposers — the mining backfill, the model, the probe, the image parser, the undo) and items in a bucket that has earned trial or auto, both at once; other items while the user is away (unattended mode on) or the item open at least review_fallback_minutes. Never: the reviewer agent's own proposals, a rule the user stated over MCP (it waits for the user's own confirmation), or an item of a flagged, not-cleared mining batch. How to decide an item whose evidence is a session excerpt (a mined candidate): its quotes are excerpts memorAI cut from your own session history (marked [cut]) — judge the proposal's core claim (what was decided, learned or done); approve when the quotes support it, saying what you checked; do not reject only because a reason or detail is beyond the excerpt. Other items are judged against their own evidence. Reject when the claim is unsupported or contradicted, when it is a transient status with no lasting value, or when it names a secret — the same criteria for every item.",
	}, reviewNextHandler(d, home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_query",
		Description: "Answer from the stored memory: an exact key match first, then the full-text records search and the fact keys and values, scoped to global and the repo this session runs in. Decisions and lessons carry their full chain of earlier versions.",
	}, queryHandler(d, scopes, home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_brief",
		Description: "Report the standing memory of the session's scopes: the current rules, decisions and lessons with their citations, and the pending review count.",
	}, briefHandler(d, scopes, serverRepo))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_picture",
		Description: "Return the shared picture of this repo: the map of tracked files (filtered to the paths you name and their packages), then each current understanding section with its fresh/stale state, who wrote it and when, and its text. Call it at the start of a task with the files the task names: trust the fresh sections, re-read the stale files (listed) and every file you will edit. Sections are the agent's account of the code — they orient you, they are never evidence. Paths are relative to the repo the session started in; to read another repo's picture (a nested repo inside the start folder, say), give repo: that checkout's absolute path.",
	}, pictureHandler(d, workdir, serverRepo, names))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_picture_update",
		Description: "Write, update or retire this repo's understanding sections by title, for the code you read or changed in the task you just finished. Call it at the end of a task, in the same session, while the code is still in your context. Each section gives its title, the bound files, its text, and read — the bound files you actually read in this session (only those get a fresh hash). To retire a section, set retire and give a reason. The text passes the secret filter before storage; dropped spans and unknown Go identifiers are reported back. Bound paths are relative to the repo the session started in; when the files belong to another repo (a nested repo inside the start folder, say), give repo: that checkout's absolute path.",
	}, pictureUpdateHandler(d, workdir, serverRepo, names))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_edge",
		Description: "State an edge between two repo files: up and down are <repo>:<path>[:<line>][#SETTING] (a whole-repo end <repo>: is a template edge only, needs a note, and is stated by the user only), relation is image, template or setting. said_by user stores the edge verified now (S1); said_by agent queues it for review (S3), approved only while the lines memorAI quoted at proposal time still hold — and never by the proposer.",
		InputSchema: saidBySchema[edgeIn](),
	}, edgeHandler(d, home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_impact",
		Description: "Call before planning a change: what it affects downstream, what it inherits upstream, unknown boundaries, lessons.",
	}, impactHandler(d, home, workdir, names))
	// The SDK's schema validation runs before the handlers and
	// copies the rejected value into the tool response (Codex #6):
	// a secret a client sends in a bad field would be echoed back
	// in the error and retained again in the transcript. A
	// receiving middleware passes the error text of every failed
	// tools/call through the secret gate — span by span, so the
	// rest of the message (what was wrong, what is allowed) stays
	// readable. The handlers' own errors are already redacted; this
	// is the second pass over the same text, and redaction is
	// idempotent on it.
	// The connected sighting, once per session: the first incoming
	// message that identifies the client. Legacy-protocol clients
	// identify in the initialize request, which the session state
	// stores by the time the initialized notification arrives; the
	// 2026-07-28 protocol has no initialized notification and
	// identifies per request — its server/discover carries the
	// clientInfo in _meta before the session state stores it, so
	// the middleware reads it from there. The resolved name is
	// kept per session (a stored name means the session is seen),
	// so the tool call count uses the same name as the connected
	// sighting under both protocols — clientName(req) would give
	// "mcp" under the newer protocol, where the session state has
	// no initialize params.
	var (
		connectedMu   sync.Mutex
		connectedName = make(map[*mcp.ServerSession]string)
	)
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			var (
				ss   *mcp.ServerSession
				tool string
			)
			if s, ok := req.GetSession().(*mcp.ServerSession); ok {
				ss = s
				connectedMu.Lock()
				if _, seen := connectedName[ss]; !seen {
					var name string
					if p := ss.InitializeParams(); p != nil {
						name = initializeClientName(p)
					} else if n := discoverClientName(req.GetParams()); n != "" {
						name = reservedName(n)
					}
					if name != "" {
						connectedName[ss] = name
						// The recording error is dropped: a
						// sighting must never fail the session.
						_ = sightings.Record(d, name, sightings.Connected,
							sightingRepo(serverRepo), time.Now())
					}
				}
				connectedMu.Unlock()
			}
			if method == "tools/call" {
				tool = req.GetParams().(*mcp.CallToolParamsRaw).Name
			}
			res, err := next(ctx, method, req)
			if method != "tools/call" {
				return res, err
			}
			// The tool call count (agent adoption, task 3): one
			// per call of a tool the server has, whatever its
			// result — a call that fails on its arguments is still
			// a use, and comes back as an error result — under the
			// session's resolved name, "mcp" when the client never
			// identified itself. A protocol error (err) means the
			// SDK refused the call, an unknown tool among them: it
			// is not counted, or any client could store tool names
			// of its choosing. The recording error is dropped:
			// counting must never fail or change a tool call.
			if err == nil {
				name := "mcp"
				if ss != nil {
					connectedMu.Lock()
					if n := connectedName[ss]; n != "" {
						name = n
					}
					connectedMu.Unlock()
				}
				_ = usage.Record(d, name, sightingRepo(serverRepo), tool, time.Now())
			}
			if err != nil {
				return res, errors.New(redactErrorText(err.Error()))
			}
			if r, ok := res.(*mcp.CallToolResult); ok && r.IsError {
				for _, c := range r.Content {
					if t, ok := c.(*mcp.TextContent); ok {
						t.Text = redactErrorText(t.Text)
					}
				}
			}
			return res, err
		}
	})
	return s
}

// redactErrorText passes an agent-facing error text through the
// secret gate span by span, with the same [hidden] marker
// secrets.Redact uses: secrets.Redact is all-or-nothing (the whole
// message becomes [hidden]), which would also hide what was wrong
// and what is allowed — the SDK's enum error names both, and the
// client still needs them. A value is hidden wherever it occurs;
// the rest of the message stays readable. The dropped count is not
// reported here: an error line is not a cleaned source span.
func redactErrorText(text string) string {
	out, _ := secrets.CleanWith(text, "[hidden]")
	return out
}

// sessionStartHandler reports exactly what the CLI's session-start
// prints: no report means no output, and an error is the report — the
// tool call never fails, so a broken hook can never break a session.
// Once the report is built the session received the repo's rules: a
// receiving sighting is recorded for the client, and its error is
// dropped for the same reason.
func sessionStartHandler(d *db.DB, home, serverRepo string) mcp.ToolHandlerFor[any, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		var buf strings.Builder
		if err := cli.SessionStart(d, home, &buf, time.Now()); err != nil {
			return textResult(fmt.Sprintf("memorai: %v", err)), nil, nil
		}
		// Recorded only once the report is built: a failed one
		// delivered no rules.
		_ = sightings.Record(d, clientName(req), sightings.Receiving, sightingRepo(serverRepo), time.Now())
		return textResult(buf.String()), nil, nil
	}
}

type factGetIn struct {
	ID string `json:"id"`
}

func factGetHandler(d *db.DB) mcp.ToolHandlerFor[factGetIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in factGetIn) (*mcp.CallToolResult, any, error) {
		f, err := facts.Get(d, in.ID)
		if err != nil {
			return nil, nil, err
		}
		b, err := json.Marshal(redact(f))
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(b)), nil, nil
	}
}

type factSearchIn struct {
	Query string `json:"query"`
}

func factSearchHandler(d *db.DB) mcp.ToolHandlerFor[factSearchIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in factSearchIn) (*mcp.CallToolResult, any, error) {
		all, err := facts.List(d)
		if err != nil {
			return nil, nil, err
		}
		// The match runs on the stored values, so a fact whose value
		// is hidden could be found by a query built from part of
		// that value: the search is a filter, not an oracle, so a
		// fact with any secret field is skipped entirely. The reply
		// carries only the redacted fields.
		q := strings.ToLower(in.Query)
		out := make([]facts.Fact, 0)
		for _, f := range all {
			if factCarriesSecret(f) {
				continue
			}
			if strings.Contains(strings.ToLower(f.Key), q) ||
				strings.Contains(strings.ToLower(f.Value), q) {
				out = append(out, redact(f))
				continue
			}
			for i := range f.Evidence {
				if strings.Contains(strings.ToLower(f.Evidence[i].Summary), q) ||
					strings.Contains(strings.ToLower(f.Evidence[i].Quote), q) {
					out = append(out, redact(f))
					break
				}
			}
		}
		b, err := json.Marshal(out)
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(b)), nil, nil
	}
}

// factCarriesSecret reports whether any string field of f matches a
// secret pattern, over exactly the fields redact hides.
func factCarriesSecret(f facts.Fact) bool {
	for _, s := range []string{
		f.Key, f.Kind, f.Value, f.Scope, f.SourceClass,
		f.Status, f.ValidFrom, f.ValidTo, f.LastChecked,
	} {
		if secrets.Contains(s) {
			return true
		}
	}
	for i := range f.Evidence {
		if secrets.Contains(f.Evidence[i].Summary) || secrets.Contains(f.Evidence[i].Quote) {
			return true
		}
	}
	return false
}

// redact hides every string field of f that matches a secret pattern.
// secrets.Redact is the single helper every agent-facing and session
// surface uses; Set refuses secrets, so this guards against a
// hand-edited store.
func redact(f facts.Fact) facts.Fact {
	f.Key = secrets.Redact(f.Key)
	f.Kind = secrets.Redact(f.Kind)
	f.Value = secrets.Redact(f.Value)
	f.Scope = secrets.Redact(f.Scope)
	f.SourceClass = secrets.Redact(f.SourceClass)
	f.Status = secrets.Redact(f.Status)
	f.ValidFrom = secrets.Redact(f.ValidFrom)
	f.ValidTo = secrets.Redact(f.ValidTo)
	f.LastChecked = secrets.Redact(f.LastChecked)
	for i := range f.Evidence {
		f.Evidence[i].Summary = secrets.Redact(f.Evidence[i].Summary)
		f.Evidence[i].Quote = secrets.Redact(f.Evidence[i].Quote)
	}
	return f
}

type factProposeIn struct {
	ID       string `json:"id"`
	Value    string `json:"value"`
	Kind     string `json:"kind"`
	Origin   string `json:"origin"`
	Evidence string `json:"evidence"`
}

// factProposeHandler is the only tool that can change a fact. Origin
// stated stores the fact now and reports its stale copies or, while
// the value is unverified, the possible conflicts with them (design
// §5); origin inferred never stores the fact: it becomes an open
// review item the user decides through the CLI (memorai approve
// fact-<n>). Neither origin writes a target repo: memorAI reports
// stale copies or possible conflicts, it never edits them. Values
// matching a secret pattern are refused for both origins, and every
// proposal needs an evidence summary: the fact must be able to answer
// from the store alone (design §2).
func factProposeHandler(d *db.DB, home string) mcp.ToolHandlerFor[factProposeIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in factProposeIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" || in.Value == "" || in.Kind == "" || in.Origin == "" {
			return nil, nil, fmt.Errorf("memorai: propose: id, value, kind and origin are required")
		}
		if !factIDRe.MatchString(in.ID) {
			// Caller input that failed the check: redact it in the
			// error, never echo the value.
			return nil, nil, fmt.Errorf("memorai: invalid fact id %q", secrets.Redact(in.ID))
		}
		if in.Origin != "stated" && in.Origin != "inferred" {
			return nil, nil, fmt.Errorf("memorai: origin must be stated or inferred")
		}
		if in.Evidence == "" {
			return nil, nil, fmt.Errorf("memorai: a fact needs evidence with a summary")
		}
		// Every field is checked, not just the value: the proposed
		// fact becomes agent-facing storage (stored, or queued as a
		// review item).
		for field, s := range map[string]string{
			"evidence": in.Evidence,
			"kind":     in.Kind,
			"value":    in.Value,
		} {
			if secrets.Contains(s) {
				return nil, nil, fmt.Errorf("memorai: %s for fact %s matches a secret pattern", field, in.ID)
			}
		}
		if in.Origin == "inferred" {
			// The proposal classifies its bucket from the config
			// (phase 4, task 1): a config that cannot be read
			// fails the proposal, it does not guess the bucket.
			cfg, err := store.LoadConfig(home)
			if err != nil {
				return nil, nil, err
			}
			f := facts.Fact{
				Key:         in.ID,
				Kind:        in.Kind,
				Value:       in.Value,
				SourceClass: "S3",
				Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: in.Evidence}},
			}
			it, err := review.Propose(d, cfg, clientName(req), f, time.Now())
			if err != nil {
				return nil, nil, err
			}
			if text, ok := appliedAloneReply(it); ok {
				return textResult(text), nil, nil
			}
			msg := fmt.Sprintf("queued for approval: %s = %s; ask the user to run: memorai approve fact-%d", in.ID, in.Value, it.ID)
			return textResult(msg), nil, nil
		}
		f := facts.Fact{
			Key:         in.ID,
			Kind:        in.Kind,
			Value:       in.Value,
			SourceClass: "S1",
			Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: in.Evidence}},
		}
		old, err := facts.Set(d, clientName(req), f, time.Now())
		if err != nil {
			return nil, nil, err
		}
		var lines []string
		if old.Value == "" {
			lines = append(lines, fmt.Sprintf("set: %s = %s", in.ID, in.Value))
		} else {
			// The reply goes straight into agent context: a
			// hand-edited secret old value must be hidden there.
			lines = append(lines, fmt.Sprintf("changed: %s %s -> %s", in.ID, secrets.Redact(old.Value), in.Value))
		}
		// Report the copies that drifted from the new value; a copy
		// error (lost pattern, untracked repo) goes into the reply,
		// never hidden.
		cur, err := facts.Get(d, in.ID)
		if err != nil {
			return nil, nil, err
		}
		stale, errs := facts.StaleCopies(d, cur)
		for _, e := range errs {
			lines = append(lines, e.Error())
		}
		lines = append(lines, stale...)
		return textResult(strings.Join(lines, "\n")), nil, nil
	}
}

type findIn struct {
	Literal string `json:"literal"`
}

func findHandler(home string) mcp.ToolHandlerFor[findIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in findIn) (*mcp.CallToolResult, any, error) {
		cfg, err := store.LoadConfig(home)
		if err != nil {
			return nil, nil, err
		}
		// FindLiteral already hides secret-matching lines.
		hits, err := facts.FindLiteral(cfg.Roots, in.Literal)
		var lines []string
		for _, h := range hits {
			lines = append(lines, fmt.Sprintf("%s:%d: %s", h.File, h.Line, h.Text))
		}
		if err != nil {
			return nil, nil, err
		}
		if len(lines) == 0 {
			return textResult("no hits"), nil, nil
		}
		return textResult(strings.Join(lines, "\n")), nil, nil
	}
}

// pendingHandler lists the open review items with their IDs — and
// ends with the reminder: the server has no approval tool, the user
// decides through the CLI.
func pendingHandler(d *db.DB) mcp.ToolHandlerFor[any, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		// The ends of an edge item render with the repos' logical
		// names: the human reviewing the queue reads names.
		rs, err := repos.Load(d)
		if err != nil {
			return nil, nil, err
		}
		items, err := review.Open(d)
		if err != nil {
			return nil, nil, err
		}
		var lines []string
		for _, it := range items {
			lines = append(lines, review.Line(it, rs))
		}
		if len(lines) == 0 {
			lines = append(lines, "no pending proposals")
		}
		lines = append(lines, "", reminder)
		return textResult(strings.Join(lines, "\n")), nil, nil
	}
}

// clientName is the agent identity recorded for this request: the
// client name the client sent in its initialize params
// (clientInfo.name), "mcp" when the client sent none. The name is
// recorded, not authenticated (design §6): the review rules apply to
// it (proposer, reviewer agent) exactly as they read it.
func clientName(req *mcp.CallToolRequest) string {
	if req.Session == nil {
		return "mcp"
	}
	return initializeClientName(req.Session.InitializeParams())
}

// initializeClientName is the agent identity of the initialize
// params: the clientInfo.name, "mcp" when the client sent none. The
// connected sighting uses the same identity, so a client is
// readable the same way on every surface.
func initializeClientName(params *mcp.InitializeParams) string {
	if params == nil || params.ClientInfo == nil || params.ClientInfo.Name == "" {
		return "mcp"
	}
	return reservedName(params.ClientInfo.Name)
}

// discoverClientName is the client name of a server/discover request
// (the 2026-07-28 protocol, which identifies per request): the
// clientInfo that rides the request's _meta. "" when the request is
// not a discover or carries no name.
func discoverClientName(params mcp.Params) string {
	dp, ok := params.(*mcp.DiscoverParams)
	if !ok || dp == nil {
		return ""
	}
	v, ok := dp.Meta[mcp.MetaKeyClientInfo]
	if !ok {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	var impl mcp.Implementation
	if err := json.Unmarshal(b, &impl); err != nil {
		return ""
	}
	return impl.Name
}

// reservedName prefixes the names memorAI itself uses — the machine
// proposers, user, policy — with mcp: (phase 4, task 1), so a client
// connecting under one of them can never be read as the user, the
// policy decider or one of the internal proposers.
func reservedName(name string) string {
	if strings.HasPrefix(name, "memorai-") || name == "user" || name == "policy" {
		return "mcp:" + name
	}
	return name
}

// sightingRepo is the sightings table's repo for the server's
// resolved repo id: the id itself, or "global" when the server runs
// outside every repo.
func sightingRepo(serverRepo string) string {
	if serverRepo == "" {
		return "global"
	}
	return serverRepo
}

// appliedAloneReply renders the reply to a proposal the policy
// applied alone in the proposal's own transaction (phase 4, task
// 3): the applied-alone line with the rule that allowed it (the
// item's checked note) and the undo route, the item addressed by
// its target so memorai undo finds it. A no-op approval — the
// change matched the current value and wrote no row — gets its own
// line. ok is false for an item that is still queued: the caller
// renders the queued wording.
func appliedAloneReply(it review.Item) (string, bool) {
	if it.State != "approved" {
		return "", false
	}
	if it.ResultTbl == "none" {
		return "already current; nothing changed", true
	}
	return fmt.Sprintf("applied alone (%s); the user can undo it with memorai undo %s-%d",
		it.Checked, it.Target, it.ID), true
}

// saidBySchema is the input schema of the attribution tools (the
// four record tools and the edge tool) with the said_by constraint
// the server enforces, published in tools/list (phase rf, task 1,
// finding 13): required, an enum of the two values, and a field
// description, so the client's model sees the constraint before it
// calls; the server's own check stays behind it.
func saidBySchema[T any]() *jsonschema.Schema {
	sch, err := jsonschema.For[T](nil)
	if err != nil {
		// The schemas derive from fixed structs: a failure here is
		// a build-time defect, not a caller input.
		panic(fmt.Sprintf("memorai: %T input schema: %v", (*T)(nil), err))
	}
	p := sch.Properties["said_by"]
	p.Enum = []any{"user", "agent"}
	p.Description = "user: the user stated it in this conversation; agent: your own observation or idea"
	return sch
}

// recordInput is the input of the four record tools; fields the
// tool's kind does not use are ignored. scope is global or repo —
// repo resolves to the repo the server runs in (once, at start-up);
// the CLI's --repo <path> covers any repo. said_by is user or agent
// (required), evidence is the evidence summary (required): a record
// must be able to answer from the store alone (design §2). The kind's
// text field (text, choice or tried) is checked by records.Validate.
// Fields marked omitempty are optional in the schema: one shared
// struct serves four kinds, and a field one kind does not use must
// not be required for the other kinds.
type recordInput struct {
	Key        string   `json:"key"`
	Scope      string   `json:"scope,omitempty"`
	SaidBy     string   `json:"said_by"`
	Evidence   string   `json:"evidence"`
	Text       string   `json:"text,omitempty"`
	Question   string   `json:"question,omitempty"`
	Choice     string   `json:"choice,omitempty"`
	Tried      string   `json:"tried,omitempty"`
	Outcome    string   `json:"outcome,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Conditions string   `json:"conditions,omitempty"`
	WhyChanged string   `json:"why_changed,omitempty"`
	Subjects   []string `json:"subjects,omitempty"`
}

// resolveScope resolves the record tools' scope input against the
// repo the server runs in (New): empty or global → global, repo →
// the server repo, refused when the server runs outside every repo.
func resolveScope(serverRepo, scope string) (string, error) {
	switch scope {
	case "", "global":
		return "global", nil
	case "repo":
		if serverRepo == "" {
			return "", fmt.Errorf("memorai: this session is not inside a git repo; use scope global")
		}
		return "repo:" + serverRepo, nil
	default:
		// Caller input that failed the check: redact it in the
		// error, never echo the value.
		return "", fmt.Errorf("memorai: scope must be global or repo, got %q", secrets.Redact(scope))
	}
}

// recordToolHandler stores one record of kind. said_by user — the
// user speaking through the client — stores the record directly with
// source class S1 and decided-by user; said_by agent — the client's
// own idea — is never stored (Review Focus 2): it is queued as an
// open review item with source class S3, proposed by the client's
// name, and a second party decides it (memorai_review_approve or the
// CLI). A rule stated by the user is the exception (phase rf, task
// 1, finding 1): it is never stored over MCP either — the user's
// standing instruction waits for the user's own confirmation at the
// CLI, and the reviewer agent never decides it. The statement
// evidence is always flagged as the agent's account: the agent wrote
// it down, whichever party spoke.
func recordToolHandler(d *db.DB, home, serverRepo, kind string) mcp.ToolHandlerFor[recordInput, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in recordInput) (*mcp.CallToolResult, any, error) {
		if in.SaidBy != "user" && in.SaidBy != "agent" {
			return nil, nil, fmt.Errorf("memorai: said_by must be user or agent, got %q", secrets.Redact(in.SaidBy))
		}
		if in.Evidence == "" {
			return nil, nil, fmt.Errorf("memorai: a %s needs evidence with a summary", kind)
		}
		scope, err := resolveScope(serverRepo, in.Scope)
		if err != nil {
			return nil, nil, err
		}
		text := in.Text
		if kind == "decision" {
			text = in.Choice
		}
		if kind == "lesson" {
			text = in.Tried
		}
		sc := "S1"
		if in.SaidBy == "agent" {
			sc = "S3"
		}
		// Subjects are the lesson's files (phase 5, task 5): stored
		// canonical — the repo by its full identity, the line dropped —
		// and a subject that names an unknown repo or an untracked
		// file is refused, nothing stored.
		var subjects []string
		if kind == "lesson" && len(in.Subjects) > 0 {
			rs, err := repos.Load(d)
			if err != nil {
				return nil, nil, err
			}
			for _, s := range in.Subjects {
				c, err := edges.CanonicalSubject(s, rs)
				if err != nil {
					return nil, nil, err
				}
				subjects = append(subjects, c)
			}
		}
		r := records.Record{
			Kind: kind, Key: in.Key, Scope: scope, Text: text,
			Question: in.Question, Reason: in.Reason, Outcome: in.Outcome,
			Conditions: in.Conditions, WhyChanged: in.WhyChanged, SourceClass: sc,
			Subjects: subjects,
			Evidence: []facts.Evidence{{SourceClass: sc, Kind: "statement", Summary: in.Evidence, AgentsAccount: true}},
		}
		// A rule the user stated over MCP is queued, not stored
		// (phase rf, task 1, finding 1): only the user decides it.
		userRule := kind == "rule" && in.SaidBy == "user"
		if in.SaidBy == "agent" || userRule {
			// The proposal classifies its bucket from the config
			// (phase 4, task 1): a config that cannot be read
			// fails the proposal, it does not guess the bucket.
			cfg, err := store.LoadConfig(home)
			if err != nil {
				return nil, nil, err
			}
			it, err := review.ProposeRecord(d, cfg, clientName(req), r, time.Now())
			if err != nil {
				return nil, nil, err
			}
			if userRule {
				// Queued with the S1 source class the user's
				// statement earns; the reply says it waits for
				// the user's own confirmation.
				return textResult(fmt.Sprintf("queued: rule-%d waits for your confirmation (memorai pending)", it.ID)), nil, nil
			}
			if text, ok := appliedAloneReply(it); ok {
				return textResult(text), nil, nil
			}
			return textResult(fmt.Sprintf("queued for review: %s-%d", kind, it.ID)), nil, nil
		}
		r.DecidedBy = "user"
		_, changed, err := records.Add(d, clientName(req), r, time.Now())
		if err != nil {
			return nil, nil, err
		}
		if changed {
			return textResult(fmt.Sprintf("stored: %s %s", kind, in.Key)), nil, nil
		}
		return textResult(fmt.Sprintf("unchanged: %s %s", kind, in.Key)), nil, nil
	}
}

type reviewApproveIn struct {
	ID      string `json:"id"`
	Checked string `json:"checked"`
}

type reviewRejectIn struct {
	ID     string `json:"id"`
	Reason string `json:"reason,omitempty"`
}

// reviewApproveHandler approves a queued change as the client of this
// session: the decision rule must allow it (review.MayDecide — the
// configured reviewer agent while the user is away), the decider must
// say what was checked (checked required), and the proposer can never
// approve (review.Approve enforces that).
func reviewApproveHandler(d *db.DB, home string) mcp.ToolHandlerFor[reviewApproveIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in reviewApproveIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" {
			return nil, nil, fmt.Errorf("memorai: approve: id is required")
		}
		if in.Checked == "" {
			return nil, nil, fmt.Errorf("memorai: say what you checked before approving")
		}
		it, err := review.GetByID(d, in.ID)
		if err != nil {
			return nil, nil, err
		}
		cfg, err := store.LoadConfig(home)
		if err != nil {
			return nil, nil, err
		}
		decider := clientName(req)
		if err := review.MayDecide(d, cfg, it, decider, time.Now()); err != nil {
			return nil, nil, err
		}
		if err := review.Approve(d, decider, in.Checked, it.ID, time.Now()); err != nil {
			return nil, nil, err
		}
		return textResult("approved: " + in.ID), nil, nil
	}
}

// reviewRejectHandler rejects a queued change as the client of this
// session, if the decision rule allows it (review.MayDecide). The
// reason is recorded on the item, kept forever (design §4).
func reviewRejectHandler(d *db.DB, home string) mcp.ToolHandlerFor[reviewRejectIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in reviewRejectIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" {
			return nil, nil, fmt.Errorf("memorai: reject: id is required")
		}
		it, err := review.GetByID(d, in.ID)
		if err != nil {
			return nil, nil, err
		}
		cfg, err := store.LoadConfig(home)
		if err != nil {
			return nil, nil, err
		}
		decider := clientName(req)
		if err := review.MayDecide(d, cfg, it, decider, time.Now()); err != nil {
			return nil, nil, err
		}
		if err := review.Reject(d, decider, in.Reason, it.ID, time.Now()); err != nil {
			return nil, nil, err
		}
		return textResult("rejected: " + in.ID), nil, nil
	}
}

type reviewShowIn struct {
	ID string `json:"id"`
}

// reviewShowHandler returns the item's full detail (review.Detail):
// read-only and open to any client — no scope rule, no decider:
// seeing a proposal is not deciding it (design §6).
func reviewShowHandler(d *db.DB) mcp.ToolHandlerFor[reviewShowIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in reviewShowIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" {
			return nil, nil, errors.New("memorai: show: id is required")
		}
		rs, err := repos.Load(d)
		if err != nil {
			return nil, nil, err
		}
		it, err := review.GetByID(d, in.ID)
		if err != nil {
			return nil, nil, err
		}
		text, err := review.Detail(d, it, rs)
		if err != nil {
			return nil, nil, err
		}
		return textResult(text), nil, nil
	}
}

// reviewNextCap is the most items memorai_review_next returns: a
// batch the reviewer agent can work through in one pass, not a flood
// of the agent's context.
const reviewNextCap = 20

type reviewNextIn struct {
	Limit int `json:"limit,omitempty"`
}

// reviewNextHandler is the reviewer agent's batch entry point (phase
// 2, task 3): the oldest open items the client may decide now
// (review.MayDecide — a mined candidate for the reviewer agent, the
// aged or unattended items otherwise, nothing for any other client),
// each rendered in full (review.Detail), capped at the limit. Read-
// only: deciding is memorai_review_approve / memorai_review_reject's
// job.
func reviewNextHandler(d *db.DB, home string) mcp.ToolHandlerFor[reviewNextIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in reviewNextIn) (*mcp.CallToolResult, any, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = reviewNextCap
		}
		if limit > reviewNextCap {
			limit = reviewNextCap
		}
		cfg, err := store.LoadConfig(home)
		if err != nil {
			return nil, nil, err
		}
		// The ends of an edge item render with the repos' logical
		// names: the reviewer reads names, not identities.
		rs, err := repos.Load(d)
		if err != nil {
			return nil, nil, err
		}
		decider := clientName(req)
		items, err := review.Open(d)
		if err != nil {
			return nil, nil, err
		}
		now := time.Now()
		var out []string
		for _, it := range items {
			if len(out) >= limit {
				break
			}
			// The decision rule filters the batch: an item the
			// client may not decide now is not in it.
			if err := review.MayDecide(d, cfg, it, decider, now); err != nil {
				continue
			}
			text, err := review.Detail(d, it, rs)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, text)
		}
		if len(out) == 0 {
			return textResult("no open items you may decide now"), nil, nil
		}
		return textResult(strings.Join(out, "\n")), nil, nil
	}
}

// queryLimit bounds the recall tools' answers, like the CLI's
// memorai query: enough to see the picture, not a flood.
const queryLimit = 10

type queryIn struct {
	Text string `json:"text"`
}

// queryHandler answers a query from the store (design §4) in the
// server's read scope: the rendered answers, one block each, redacted
// by recall.Render — every line the store can be hand-edited through
// secrets.Redact on the way out. The resolver is built per call
// (phase 1, task 5): it reads file names and a few files' hashes,
// never history contents, so a query resolves every evidence it
// returns.
func queryHandler(d *db.DB, scopes []string, home string) mcp.ToolHandlerFor[queryIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in queryIn) (*mcp.CallToolResult, any, error) {
		if in.Text == "" {
			return nil, nil, fmt.Errorf("memorai: query: text is required")
		}
		res, err := resolve.NewResolver(d, home)
		if err != nil {
			return nil, nil, err
		}
		answers, err := recall.Query(d, in.Text, scopes, queryLimit, res)
		if err != nil {
			return nil, nil, err
		}
		var lines []string
		for i := range answers {
			lines = append(lines, strings.TrimRight(recall.Render(answers[i]), "\n"))
		}
		if len(lines) == 0 {
			return textResult("no hits"), nil, nil
		}
		return textResult(strings.Join(lines, "\n\n")), nil, nil
	}
}

// briefHandler reports the brief for the server's read scope
// (design §3): the current rules, decisions and lessons with their
// citations and the pending count, bounded in bytes. Once the brief
// is built the session received the repo's rules: a receiving
// sighting is recorded for the client, and its error is dropped — a
// sighting must never fail the tool.
func briefHandler(d *db.DB, scopes []string, serverRepo string) mcp.ToolHandlerFor[any, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		b, err := recall.Brief(d, scopes, recall.DefaultBriefBytes, time.Now())
		if err != nil {
			return nil, nil, err
		}
		// Recorded only once the brief is built: a failed one
		// delivered no rules.
		_ = sightings.Record(d, clientName(req), sightings.Receiving, sightingRepo(serverRepo), time.Now())
		if b == "" {
			return textResult("no stored memory yet"), nil, nil
		}
		return textResult(b), nil, nil
	}
}

// pictureReadIn is the input of memorai_picture: the repo-relative
// paths to filter the map and the sections to (nil = the whole repo).
type pictureReadIn struct {
	Paths []string `json:"paths,omitempty"`
	Repo  string   `json:"repo,omitempty"`
}

// pictureHandler is the memorai_picture tool (spec §6): it renders
// the shared picture of the repo the session runs in — the map
// (filtered to paths when given), then each current section with its
// fresh/stale state, provenance and text. Outside a repo it refuses:
// the picture is per repo.
func pictureHandler(d *db.DB, workdir, serverRepo string, names map[string]string) mcp.ToolHandlerFor[pictureReadIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in pictureReadIn) (*mcp.CallToolResult, any, error) {
		dir, repo, err := pictureTarget(workdir, serverRepo, in.Repo, names)
		if err != nil {
			return nil, nil, err
		}
		text, err := picture.RenderPicture(d, dir, repo, in.Paths)
		if err != nil {
			return nil, nil, err
		}
		return textResult(text), nil, nil
	}
}

// pictureUpdateIn is the input of memorai_picture_update: the
// sections to write, update or retire, the same JSON shape the CLI's
// picture update reads from stdin.
type pictureUpdateIn struct {
	Sections []picture.SectionInput `json:"sections"`
	Repo     string                 `json:"repo,omitempty"`
}

// pictureUpdateHandler is the memorai_picture_update tool (spec §4,
// §6): it writes, updates or retires the repo's sections in one
// all-or-nothing write, with the client's name as the writer, and
// reports what it did, the secret spans dropped, and the identifier
// warnings. Outside a repo it refuses: the picture is per repo.
func pictureUpdateHandler(d *db.DB, workdir, serverRepo string, names map[string]string) mcp.ToolHandlerFor[pictureUpdateIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in pictureUpdateIn) (*mcp.CallToolResult, any, error) {
		dir, repo, err := pictureTarget(workdir, serverRepo, in.Repo, names)
		if err != nil {
			return nil, nil, err
		}
		rep, err := picture.Update(d, dir, repo, clientName(req), in.Sections, time.Now())
		if err != nil {
			return nil, nil, err
		}
		return textResult(picture.RenderUpdateReport(rep)), nil, nil
	}
}

// pictureTarget returns the checkout and the repo identity the
// picture tools work on. Without repo it is the session's own: the
// checkout at workdir and the identity resolved at start-up. repo is
// for the rare files of another repo: the server's workdir is fixed
// when the session starts, so an agent that cd's into a nested repo
// (its own .git inside the start folder, ignored by the parent) still
// reaches the parent, whose tracked files do not hold the nested
// one's. repo must be absolute — a relative one would resolve against
// the server's workdir, not the agent's shell — and inside a checkout
// with a commit; its identity uses the same repo_names as the
// session's.
func pictureTarget(workdir, serverRepo, repo string, names map[string]string) (dir, id string, err error) {
	if repo == "" {
		if !picture.InRepo(workdir) {
			return "", "", picture.ErrNotInRepo
		}
		if serverRepo == "" {
			return "", "", picture.ErrNoCommit
		}
		return workdir, serverRepo, nil
	}
	if !filepath.IsAbs(repo) {
		return "", "", fmt.Errorf("memorai: repo must be an absolute path, got %q", secrets.Redact(repo))
	}
	if !picture.InRepo(repo) {
		return "", "", fmt.Errorf("memorai: repo %s is not a git checkout", secrets.Redact(repo))
	}
	id, err = repos.Identity(repo, names)
	if err != nil {
		return "", "", fmt.Errorf("%w: %s", picture.ErrNoCommit, secrets.Redact(repo))
	}
	return repo, id, nil
}

// edgeIn is the input of memorai_edge: two ends in the CLI's form
// (<repo>:<path>[:<line>][#SETTING] or the whole-repo <repo>:), one
// of the fixed relations, an optional note (required when an end is
// a whole repo) and who stated it.
type edgeIn struct {
	Up       string `json:"up"`
	Down     string `json:"down"`
	Relation string `json:"relation"`
	Note     string `json:"note,omitempty"`
	SaidBy   string `json:"said_by"`
}

// edgeHandler is the memorai_edge tool: the user's stated edge is
// stored verified now (edges.Add, S1 — the same path as the CLI's
// edge add); the agent's is never stored, it is queued as an open
// review item proposed by the client's name (review.ProposeEdge,
// S3), with the quotes memorAI took from both ends at proposal time,
// and a second party approves it only while those quotes still hold.
// Whole-repo ends are refused for agents (they take the user's
// statement as evidence). Neither path writes a target repo.
func edgeHandler(d *db.DB, home string) mcp.ToolHandlerFor[edgeIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in edgeIn) (*mcp.CallToolResult, any, error) {
		if in.Up == "" || in.Down == "" || in.Relation == "" {
			return nil, nil, errors.New("memorai: edge: up, down and relation are required")
		}
		if in.SaidBy != "user" && in.SaidBy != "agent" {
			return nil, nil, fmt.Errorf("memorai: said_by must be user or agent, got %q", secrets.Redact(in.SaidBy))
		}
		rs, err := repos.Load(d)
		if err != nil {
			return nil, nil, err
		}
		up, err := edges.ParseEnd(in.Up, rs)
		if err != nil {
			return nil, nil, err
		}
		down, err := edges.ParseEnd(in.Down, rs)
		if err != nil {
			return nil, nil, err
		}
		if in.SaidBy == "agent" {
			// The proposal classifies its bucket from the config
			// (phase 4, task 1): a config that cannot be read
			// fails the proposal, it does not guess the bucket.
			cfg, err := store.LoadConfig(home)
			if err != nil {
				return nil, nil, err
			}
			it, err := review.ProposeEdge(d, rs, cfg, clientName(req), edges.Edge{
				Up: up, Down: down, Relation: in.Relation, Note: in.Note, SourceClass: "S3",
			}, time.Now())
			if err != nil {
				return nil, nil, err
			}
			if text, ok := appliedAloneReply(it); ok {
				return textResult(text), nil, nil
			}
			return textResult(fmt.Sprintf("queued for review: edge-%d", it.ID)), nil, nil
		}
		e, err := edges.Add(d, rs, "user", edges.Edge{
			Up: up, Down: down, Relation: in.Relation, Note: in.Note, SourceClass: "S1",
		}, time.Now())
		if err != nil {
			return nil, nil, err
		}
		return textResult(fmt.Sprintf("stored: edge %s -> %s (%s)", e.Up.String(rs), e.Down.String(rs), e.Relation)), nil, nil
	}
}

// impactIn is the input of memorai_impact: the target in one of the
// forms the CLI accepts — a path, optionally with #SETTING, in the
// server's checkout, an end in the <repo>: form, or a tracked repo
// name.
type impactIn struct {
	Target string `json:"target"`
}

// impactHandler is the memorai_impact tool (design §5, phase 5
// task 4): it walks the verified edges both ways from the target and
// returns the rendered impact — the text the CLI's impact prints for
// the same target: the hops with their files and lines, the
// inherited settings, each end's state when it is not ok, and the
// unknown boundaries. The path form resolves against the server's
// checkout (workdir); the end and repo forms need no checkout. Only
// verified edges are followed: an open proposal touching a reached
// node is listed, never walked.
func impactHandler(d *db.DB, home, workdir string, names map[string]string) mcp.ToolHandlerFor[impactIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in impactIn) (*mcp.CallToolResult, any, error) {
		if in.Target == "" {
			return nil, nil, errors.New("memorai: impact: target is required")
		}
		rs, err := repos.Load(d)
		if err != nil {
			return nil, nil, err
		}
		target, err := edges.ParseImpactTarget(in.Target, workdir, names, rs)
		if err != nil {
			return nil, nil, err
		}
		res, err := resolve.NewResolver(d, home)
		if err != nil {
			return nil, nil, err
		}
		open, err := review.OpenEdges(d)
		if err != nil {
			return nil, nil, err
		}
		im, err := edges.ImpactOf(d, rs, *res, target, open)
		if err != nil {
			return nil, nil, err
		}
		return textResult(im.Render(rs)), nil, nil
	}
}
