// Package mcpserver is the memorAI MCP server: it exposes memorAI to
// agent sessions as six tools. It holds no lock between calls: each
// tool does its own work, and every store write goes through
// db.Write — one transaction per change, change and audit event
// together (design §3).
//
// The server has no approve, reject or edited tool: approvals are
// human-only, through the CLI (memorai approve|reject), so an agent
// can never approve its own proposal. The server never writes a
// target repo either: a stated proposal stores the fact and reports
// its stale copies, an inferred proposal is queued for the user.
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/propagate"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// Version is the build version the server reports. Override at build
// time: -ldflags "-X github.com/StefVanG/memorai/internal/mcpserver.Version=<v>"
var Version = "dev"

// reminder is what the pending report ends with: approvals are
// human-only, through the CLI.
const reminder = "Ask the user to run: memorai approve <id> or memorai reject <id>"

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
// import would cycle). The data home's database is opened once here,
// for the life of the process.
func Serve(home string) error {
	d, err := db.Open(filepath.Join(home, "memorai.db"))
	if err != nil {
		return err
	}
	defer d.Close()
	return New(d, home).Run(context.Background(), &mcp.StdioTransport{})
}

// New returns the memorAI MCP server for the data home home, with
// exactly six tools: session_start, fact_get, fact_search,
// fact_propose, find and pending. There is deliberately no approve,
// reject or edited tool: those decisions are human-only.
func New(d *db.DB, home string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "memorai", Version: Version}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_session_start",
		Description: "Report the open fact proposals and the drift. memorAI reports stale copies and never edits repos.",
	}, sessionStartHandler(d, home))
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
		Description: "Propose a fact value. Origin stated stores the fact now and reports its stale copies; origin inferred queues it for the user's approval. memorAI reports stale copies and never edits repos.",
	}, factProposeHandler(d, home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_find",
		Description: "Find lines containing a literal under the configured roots (secret-matching lines are hidden).",
	}, findHandler(home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_pending",
		Description: "List the fact proposals queued for a human, with the reminder that only the user can approve or reject them. memorAI reports stale copies and never edits repos.",
	}, pendingHandler(home))
	return s
}

// sessionStartHandler reports exactly what the CLI's session-start
// prints: no report means no output, and an error is the report — the
// tool call never fails, so a broken hook can never break a session.
func sessionStartHandler(d *db.DB, home string) mcp.ToolHandlerFor[any, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		var buf strings.Builder
		if err := cli.SessionStart(d, home, &buf, time.Now()); err != nil {
			return textResult(fmt.Sprintf("memorai: %v", err)), nil, nil
		}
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
// stated stores the fact now and reports its stale copies; origin
// inferred never stores anything: the proposed fact is queued for the
// user's approval (memorai approve fact-<id>). Neither origin writes
// a target repo: memorAI reports stale copies, it never edits them.
// Values matching a secret pattern are refused for both origins, and
// every proposal needs an evidence summary: the fact must be able to
// answer from the store alone (design §2).
func factProposeHandler(d *db.DB, home string) mcp.ToolHandlerFor[factProposeIn, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in factProposeIn) (*mcp.CallToolResult, any, error) {
		if in.ID == "" || in.Value == "" || in.Kind == "" || in.Origin == "" {
			return nil, nil, fmt.Errorf("memorai: propose: id, value, kind and origin are required")
		}
		if !factIDRe.MatchString(in.ID) {
			return nil, nil, fmt.Errorf("memorai: invalid fact id %q", in.ID)
		}
		if in.Origin != "stated" && in.Origin != "inferred" {
			return nil, nil, fmt.Errorf("memorai: origin must be stated or inferred")
		}
		if in.Evidence == "" {
			return nil, nil, fmt.Errorf("memorai: a fact needs evidence with a summary")
		}
		// Every field is checked, not just the value: the proposed
		// fact becomes agent-facing storage (stored, or queued as a
		// hand-editable proposal JSON).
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
			if err := queueProposedFact(d, home, in.ID, in.Kind, in.Value, in.Evidence); err != nil {
				return nil, nil, err
			}
			msg := fmt.Sprintf("queued for approval: %s = %s; ask the user to run: memorai approve fact-%s", in.ID, in.Value, in.ID)
			return textResult(msg), nil, nil
		}
		f := facts.Fact{
			Key:         in.ID,
			Kind:        in.Kind,
			Value:       in.Value,
			SourceClass: "S1",
			Evidence:    []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: in.Evidence}},
		}
		old, err := facts.Set(d, "mcp", f, time.Now())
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
		stale, errs := propagate.StaleCopies(d, cur)
		for _, e := range errs {
			lines = append(lines, e.Error())
		}
		lines = append(lines, stale...)
		return textResult(strings.Join(lines, "\n")), nil, nil
	}
}

// queueProposedFact writes the proposed fact to pending-facts/<id>.json
// and commits the data home (the home stays git-backed until the
// review package moves proposals into the database). A proposal that
// is already pending is refused: overwriting it would let a second
// call change the value a human is about to approve, so the proposal
// must be approved or rejected first.
func queueProposedFact(d *db.DB, home, id, kind, value, evidence string) error {
	path := filepath.Join(home, "pending-facts", id+".json")
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("a proposal for %s is already pending; ask the user to approve or reject it first", id)
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Join(home, "pending-facts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("memorai: mkdir pending-facts: %w", err)
	}
	// base_value freezes the current fact value at proposal time
	// (empty for a new fact): approving is refused when the fact has
	// moved on, so the human approves the value they were shown.
	base := ""
	if cur, gerr := facts.Get(d, id); gerr == nil {
		base = cur.Value
	} else if !facts.IsNoFact(gerr) {
		return gerr
	}
	p := propagate.FactProposal{
		Fact: facts.Fact{
			Key:         id,
			Kind:        kind,
			Value:       value,
			SourceClass: "S3",
			Evidence:    []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: evidence}},
		},
		BaseValue: base,
	}
	if err := store.WriteJSON(path, p); err != nil {
		return err
	}
	return store.Commit(home, "propose: fact-"+id, filepath.Join("pending-facts", id+".json"))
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

// pendingHandler lists the queued fact proposals with their IDs — and
// ends with the reminder: the server has no approval tool, the user
// decides through the CLI.
func pendingHandler(home string) mcp.ToolHandlerFor[any, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		fps, err := propagate.FactProposals(home)
		if err != nil {
			return nil, nil, err
		}
		var lines []string
		for _, f := range fps {
			summary := ""
			if len(f.Fact.Evidence) > 0 {
				summary = f.Fact.Evidence[0].Summary
			}
			lines = append(lines, fmt.Sprintf("fact-%s %s = %s (proposed by an agent, %s)",
				f.Fact.Key, f.Fact.Key, secrets.Redact(f.Fact.Value), secrets.Redact(summary)))
		}
		if len(lines) == 0 {
			lines = append(lines, "no pending proposals")
		}
		lines = append(lines, "", reminder)
		return textResult(strings.Join(lines, "\n")), nil, nil
	}
}
