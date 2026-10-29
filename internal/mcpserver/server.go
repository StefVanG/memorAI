// Package mcpserver is the memorAI MCP server: it exposes memorAI to
// agent sessions as six tools. It holds no lock between calls: each
// tool does its own work, and the functions that write the data home
// lock themselves.
//
// The server has no approve, reject or edited tool: approvals are
// human-only, through the CLI (memorai approve|reject), so an agent
// can never approve its own proposal. Writes to target repos happen
// only through facts.Set + propagate.Plan + propagate.Apply for origin
// stated, where the trust ledger and its hard floors decide each copy.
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
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/propagate"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// Version is the build version the server reports. Override at build
// time: -ldflags "-X github.com/StefVanG/memorai/internal/mcpserver.Version=<v>"
var Version = "dev"

// hidden replaces a fact field that matches a secret pattern. Set
// refuses such values, so this should never trigger; it guards against
// a hand-edited facts/<id>.json.
const hidden = "[hidden]"

// reminder is what the pending report ends with: approvals are
// human-only, through the CLI.
const reminder = "Ask the user to run: memorai approve <id> or memorai reject <id>"

// factIDRe is the shape of a valid fact ID (also a path component).
var factIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// textResult is a successful tool result carrying text. The content is
// set explicitly: when it is unset the SDK populates it with the JSON
// encoding of the string output (quoted and escaped), which is not the
// report itself. An empty report is an empty result.
func textResult(text string) *mcp.CallToolResult {
	if text == "" {
		return nil
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// Serve runs the server for the data home home on stdin/stdout. The
// CLI's mcp command reaches it through cli.RunMCP: this package calls
// cli.SessionStart, so cli cannot import this package directly (the
// import would cycle).
func Serve(home string) error {
	return New(home).Run(context.Background(), &mcp.StdioTransport{})
}

// New returns the memorAI MCP server for the data home home, with
// exactly six tools: session_start, fact_get, fact_search,
// fact_propose, find and pending. There is deliberately no approve,
// reject or edited tool: those decisions are human-only.
func New(home string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "memorai", Version: Version}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_session_start",
		Description: "Report auto-applied changes, pending changes and drift since the last session start.",
	}, sessionStartHandler(home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_fact_get",
		Description: "Return one memorAI fact as JSON (fields matching a secret pattern are hidden).",
	}, factGetHandler(home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_fact_search",
		Description: "Return the facts whose ID, value or evidence contains the query (case-insensitive), as a JSON array.",
	}, factSearchHandler(home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_fact_propose",
		Description: "Propose a fact value. Origin stated stores and propagates it now (the trust ledger decides each copy); origin inferred only queues it for the user's approval.",
	}, factProposeHandler(home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_find",
		Description: "Find lines containing a literal under the configured roots (secret-matching lines are hidden).",
	}, findHandler(home))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "memorai_pending",
		Description: "List the changes queued for a human, with the reminder that only the user can approve or reject them.",
	}, pendingHandler(home))
	return s
}

// sessionStartHandler reports exactly what the CLI's session-start
// prints: no report means no output, and an error is the report — the
// tool call never fails, so a broken hook can never break a session.
func sessionStartHandler(home string) mcp.ToolHandlerFor[any, string] {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, string, error) {
		var buf strings.Builder
		if err := cli.SessionStart(home, &buf, time.Now()); err != nil {
			return nil, fmt.Sprintf("memorai: %v", err), nil
		}
		return textResult(buf.String()), buf.String(), nil
	}
}

type factGetIn struct {
	ID string `json:"id"`
}

func factGetHandler(home string) mcp.ToolHandlerFor[factGetIn, string] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in factGetIn) (*mcp.CallToolResult, string, error) {
		f, err := facts.Get(home, in.ID)
		if err != nil {
			return nil, "", err
		}
		b, err := json.Marshal(redact(f))
		if err != nil {
			return nil, "", err
		}
		return textResult(string(b)), string(b), nil
	}
}

type factSearchIn struct {
	Query string `json:"query"`
}

func factSearchHandler(home string) mcp.ToolHandlerFor[factSearchIn, string] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in factSearchIn) (*mcp.CallToolResult, string, error) {
		all, err := facts.List(home)
		if err != nil {
			return nil, "", err
		}
		// The match runs on the stored values, so a fact whose value
		// is hidden still finds; the reply carries only the redacted
		// fields.
		q := strings.ToLower(in.Query)
		out := make([]facts.Fact, 0)
		for _, f := range all {
			if strings.Contains(strings.ToLower(f.ID), q) ||
				strings.Contains(strings.ToLower(f.Value), q) ||
				strings.Contains(strings.ToLower(f.Evidence), q) {
				out = append(out, redact(f))
			}
		}
		b, err := json.Marshal(out)
		if err != nil {
			return nil, "", err
		}
		return textResult(string(b)), string(b), nil
	}
}

// redact hides every string field of f that matches a secret pattern.
func redact(f facts.Fact) facts.Fact {
	f.ID = hide(f.ID)
	f.Kind = hide(f.Kind)
	f.Value = hide(f.Value)
	f.Owner = hide(f.Owner)
	f.Origin = hide(f.Origin)
	f.ValidFrom = hide(f.ValidFrom)
	f.Evidence = hide(f.Evidence)
	for i := range f.History {
		f.History[i].Value = hide(f.History[i].Value)
	}
	for i := range f.WhereUsed {
		f.WhereUsed[i].Repo = hide(f.WhereUsed[i].Repo)
		f.WhereUsed[i].Path = hide(f.WhereUsed[i].Path)
		f.WhereUsed[i].Pattern = hide(f.WhereUsed[i].Pattern)
	}
	return f
}

// hide returns hidden when s matches a secret pattern, else s.
func hide(s string) string {
	if secrets.Contains(s) {
		return hidden
	}
	return s
}

type factProposeIn struct {
	ID       string `json:"id"`
	Value    string `json:"value"`
	Kind     string `json:"kind"`
	Origin   string `json:"origin"`
	Evidence string `json:"evidence,omitempty"`
}

// factProposeHandler is the only tool that can change a fact. Origin
// stated runs the same flow as the CLI's fact set — Set + Plan +
// Apply, the trust ledger and its hard floors decide each copy. Origin
// inferred never writes a target: the proposed fact is queued for the
// user's approval (memorai approve fact-<id>). Values matching a
// secret pattern are refused for both origins.
func factProposeHandler(home string) mcp.ToolHandlerFor[factProposeIn, string] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in factProposeIn) (*mcp.CallToolResult, string, error) {
		if in.ID == "" || in.Value == "" || in.Kind == "" || in.Origin == "" {
			return nil, "", fmt.Errorf("memorai: propose: id, value, kind and origin are required")
		}
		if !factIDRe.MatchString(in.ID) {
			return nil, "", fmt.Errorf("memorai: invalid fact id %q", in.ID)
		}
		if in.Origin != "stated" && in.Origin != "inferred" {
			return nil, "", fmt.Errorf("memorai: origin must be stated or inferred")
		}
		if secrets.Contains(in.Value) {
			return nil, "", fmt.Errorf("memorai: value for fact %s matches a secret pattern", in.ID)
		}
		now := time.Now()
		if in.Origin == "inferred" {
			if err := queueProposedFact(home, in.ID, in.Kind, in.Value, in.Evidence); err != nil {
				return nil, "", err
			}
			msg := fmt.Sprintf("queued for approval: ask the user to run: memorai approve fact-%s", in.ID)
			return textResult(msg), msg, nil
		}
		f := facts.Fact{ID: in.ID, Kind: in.Kind, Value: in.Value, Origin: "stated", Evidence: in.Evidence}
		old, err := facts.Set(home, f, now)
		if err != nil {
			return nil, "", err
		}
		var lines []string
		if old.Value == "" {
			lines = append(lines, fmt.Sprintf("set: %s = %s", in.ID, in.Value))
		} else {
			lines = append(lines, fmt.Sprintf("changed: %s %s -> %s", in.ID, old.Value, in.Value))
		}
		cs, perr := propagate.Plan(home, in.ID)
		if perr != nil {
			lines = append(lines, "plan: "+perr.Error())
		}
		applied, queued, aerr := propagate.Apply(home, cs, now)
		if aerr != nil {
			return nil, "", aerr
		}
		for _, c := range applied {
			lines = append(lines, fmt.Sprintf("applied: %s %s", c.ID, changeTarget(c)))
		}
		for _, c := range queued {
			lines = append(lines, fmt.Sprintf("queued: %s %s (%s)", c.ID, changeTarget(c), c.Why))
		}
		return textResult(strings.Join(lines, "\n")), strings.Join(lines, "\n"), nil
	}
}

// queueProposedFact writes the proposed fact to pending-facts/<id>.json
// and commits the data home, under the home lock. The proposals live
// in a separate directory, not in pending/: propagate.Pending reads
// every pending/*.json as a queued change, and a fact JSON there would
// show up as a corrupt change in the human's queue.
func queueProposedFact(home, id, kind, value, evidence string) error {
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	dir := filepath.Join(home, "pending-facts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("memorai: mkdir pending-facts: %w", err)
	}
	f := facts.Fact{ID: id, Kind: kind, Value: value, Origin: "inferred", Evidence: evidence}
	path := filepath.Join(dir, id+".json")
	if err := store.WriteJSON(path, f); err != nil {
		return err
	}
	return store.Commit(home, "propose: fact-"+id, filepath.Join("pending-facts", id+".json"))
}

type findIn struct {
	Literal string `json:"literal"`
}

func findHandler(home string) mcp.ToolHandlerFor[findIn, string] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in findIn) (*mcp.CallToolResult, string, error) {
		cfg, err := store.LoadConfig(home)
		if err != nil {
			return nil, "", err
		}
		// FindLiteral already hides secret-matching lines.
		hits, err := facts.FindLiteral(cfg.Roots, in.Literal)
		var lines []string
		for _, h := range hits {
			lines = append(lines, fmt.Sprintf("%s:%d: %s", h.File, h.Line, h.Text))
		}
		if err != nil {
			return nil, "", err
		}
		if len(lines) == 0 {
			return textResult("no hits"), "no hits", nil
		}
		return textResult(strings.Join(lines, "\n")), strings.Join(lines, "\n"), nil
	}
}

// pendingHandler lists the queued changes with their IDs — and ends
// with the reminder: the server has no approval tool, the user
// decides through the CLI.
func pendingHandler(home string) mcp.ToolHandlerFor[any, string] {
	return func(ctx context.Context, req *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, string, error) {
		ps, err := propagate.Pending(home)
		if err != nil {
			return nil, "", err
		}
		var lines []string
		for _, p := range ps {
			old, fresh := "", ""
			if len(p.Edits) > 0 {
				old, fresh = hide(p.Edits[0].Old), hide(p.Edits[0].New)
			}
			lines = append(lines, fmt.Sprintf("%s %s %s -> %s in %s (%s)",
				p.ID, p.FactID, old, fresh, changeTarget(p), p.Why))
		}
		if len(lines) == 0 {
			lines = append(lines, "no pending changes")
		}
		lines = append(lines, "", reminder)
		return textResult(strings.Join(lines, "\n")), strings.Join(lines, "\n"), nil
	}
}

// changeTarget is where a change writes: <repo base>/<file> for a repo
// file, the file itself for a global rule file.
func changeTarget(c propagate.Change) string {
	if c.RepoPath != "" {
		return filepath.Base(c.RepoPath) + "/" + c.File
	}
	return c.File
}
