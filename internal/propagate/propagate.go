// Package propagate manages the fact proposals queued by the MCP
// server and reports the stale copies of a fact. memorAI no longer
// writes or commits in target repos (docs/design.md §2): a changed
// fact is stored in the data home and its out-of-date copies are
// reported, one line per copy, instead of being edited.
package propagate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// factProposalID matches a queued fact proposal ID: "fact-" plus a
// valid fact ID.
var factProposalIDRe = regexp.MustCompile(`^fact-[a-z0-9][a-z0-9._-]*$`)

// factProposalPath is where the MCP server queues a proposed fact:
// pending-facts/<id>.json in the data home. The proposals live in a
// separate directory, not in pending/: a fact JSON in pending/ would
// show up as a corrupt entry in the human's queue.
func factProposalPath(home, id string) string {
	return filepath.Join(home, "pending-facts", id+".json")
}

// FactProposal is a queued fact proposal: the fact the agent wants
// stored, plus the fact's value at proposal time (base_value, empty
// for a new fact). Approving is refused when the current fact differs
// from base_value: the human must approve the value they can see, not
// a base the fact has already moved on from.
type FactProposal struct {
	Fact      facts.Fact `json:"fact"`
	BaseValue string     `json:"base_value"`
}

// GetFactProposal reads the queued fact proposal for factID. The ID is
// validated: it is a path component, and the file can be edited by
// hand.
func GetFactProposal(home, factID string) (FactProposal, error) {
	if !factProposalIDRe.MatchString("fact-" + factID) {
		return FactProposal{}, fmt.Errorf("memorai: invalid fact id %q", factID)
	}
	var p FactProposal
	data, err := os.ReadFile(factProposalPath(home, factID))
	if err != nil {
		return p, fmt.Errorf("memorai: no pending fact proposal fact-%s: %w", factID, err)
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("memorai: parse pending fact proposal fact-%s: %w", factID, err)
	}
	return p, nil
}

// FactProposals lists the queued fact proposals (pending-facts/*.json),
// sorted by fact ID. A missing directory is not an error.
func FactProposals(home string) ([]FactProposal, error) {
	dir := filepath.Join(home, "pending-facts")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []FactProposal{}, nil
		}
		return nil, fmt.Errorf("memorai: read pending-facts: %w", err)
	}
	out := []FactProposal{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("memorai: read pending fact %s: %w", e.Name(), err)
		}
		var p FactProposal
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, fmt.Errorf("memorai: parse pending fact %s: %w", e.Name(), err)
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Fact.ID < out[j].Fact.ID })
	return out, nil
}

// ApproveFact applies the queued fact proposal fact-<id>, as the human
// decided: it stores the proposed fact with origin inferred and removes
// the proposal — nothing in a target repo is touched, because memorAI
// reports stale copies instead of editing them. The stale check
// refuses an approval when the fact has moved on since the proposal:
// the human must approve the value they can see. It is SetHeld under
// ONE store.Lock, so a concurrent proposal or removal cannot swap the
// value mid-approval.
func ApproveFact(home, id string, now time.Time) error {
	if !factProposalIDRe.MatchString(id) {
		return fmt.Errorf("memorai: invalid fact proposal id %q", id)
	}
	factID := strings.TrimPrefix(id, "fact-")
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	p, err := GetFactProposal(home, factID)
	if err != nil {
		return err
	}
	// Stale check: the proposal froze the fact's value at proposal
	// time; if the fact moved on since, the human is approving
	// something different from what they were shown.
	var current facts.Fact
	if cur, gerr := facts.Get(home, factID); gerr == nil {
		current = cur
	} else if !os.IsNotExist(gerr) {
		return gerr
	}
	if current.Value != p.BaseValue {
		return fmt.Errorf("memorai: stale: %s changed from %s to %s since the proposal; reject it and propose again", id, p.BaseValue, current.Value)
	}
	p.Fact.Origin = "inferred"
	if _, err := facts.SetHeld(home, p.Fact, now); err != nil {
		return err
	}
	if err := os.Remove(factProposalPath(home, factID)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return store.Commit(home, "propagate: approve "+id, filepath.Join("pending-facts", factID+".json"))
}

// RejectFact removes the queued fact proposal fact-<id> and commits
// the data home, under the home lock. Nothing in a target repo is
// touched, and no ledger outcome is recorded: a fact proposal is not
// a change, so there is no change ID to record against.
func RejectFact(home, id string) error {
	if !factProposalIDRe.MatchString(id) {
		return fmt.Errorf("memorai: invalid fact proposal id %q", id)
	}
	factID := strings.TrimPrefix(id, "fact-")
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := GetFactProposal(home, factID); err != nil {
		return err
	}
	if err := os.Remove(factProposalPath(home, factID)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return store.Commit(home, "propagate: reject "+id, filepath.Join("pending-facts", factID+".json"))
}

// StaleCopies reports every copy of f whose value on disk differs from
// f.Value: one line per copy,
// "stale: <repo-name>:<rel-path>:<line>: <old> -> <new>", the repo
// name being the base name of the tracked repo's path (the repo ID
// when the path is unknown) and the path the repo-relative file. old
// and new go through secrets.Redact: the report is agent-facing.
// Errors (lost patterns, untracked repos) are returned alongside the
// lines, never hidden.
func StaleCopies(home string, f facts.Fact) ([]string, []error) {
	rs, err := repos.Load(home)
	if err != nil {
		return nil, []error{err}
	}
	copies, errs := facts.Copies(home, f)
	var lines []string
	for _, c := range copies {
		if c.Value == f.Value {
			continue // in sync; nothing to report
		}
		name := c.Use.Repo
		if re, ok := rs[c.Use.Repo]; ok && re.Path != "" {
			if b := filepath.Base(re.Path); b != "." && b != string(filepath.Separator) {
				name = b
			}
		}
		lines = append(lines, fmt.Sprintf("stale: %s:%s:%d: %s -> %s",
			name, c.Use.Path, c.Line, secrets.Redact(c.Value), secrets.Redact(f.Value)))
	}
	return lines, errs
}
