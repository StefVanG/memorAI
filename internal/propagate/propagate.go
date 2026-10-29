// Package propagate applies fact changes to the tracked target
// repositories. It plans the edits from the drifting copies of a fact,
// applies the changes the trust ledger says may run automatically
// (rewriting and committing the single target file), and queues the
// rest in the data home for a human to approve, reject or mark
// edited. It never pushes: the target repos keep their remotes
// untouched, and the data home has no remote at all. Every doubt
// resolves to queue, don't write.
package propagate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/gitx"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// Edit is one replacement inside a target file: the byte span
// [Start:End) of line Line (1-based) that held Old is replaced with
// New. Start and End are offsets within the line's text, as reported
// by facts.Copies.
type Edit struct {
	Line  int    `json:"line"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	Old   string `json:"old"`
	New   string `json:"new"`
}

// Change is one planned update of one file in one repo; a change never
// spans repos or files. ID is the first 12 hex chars of the sha256 of
// the fact ID, repo ID, file and new value concatenated, so the same
// change always maps to the same pending file.
type Change struct {
	ID       string        `json:"id"`
	FactID   string        `json:"fact_id"`
	Repo     string        `json:"repo"`
	RepoPath string        `json:"repo_path"`
	File     string        `json:"file"`
	Edits    []Edit        `json:"edits"`
	Labels   ledger.Labels `json:"labels"`
	Created  time.Time     `json:"created"`
	Why      string        `json:"why"`
}

var changeIDRe = regexp.MustCompile(`^[a-f0-9]{12}$`)

// ChangeID derives the stable ID of a change: the first 12 hex chars
// of the sha256 of the fact ID, repo ID, file and new value
// concatenated. It is exported so internal/rules derives rule change
// IDs with this exact function; the same change must map to the same
// ID whether it was planned for facts or for rules.
func ChangeID(factID, repo, file, newValue string) string {
	sum := sha256.Sum256([]byte(factID + repo + file + newValue))
	return hex.EncodeToString(sum[:])[:12]
}

// changeID is the unexported spelling used inside this package.
func changeID(factID, repo, file, newValue string) string {
	return ChangeID(factID, repo, file, newValue)
}

// RulePlan is the hook internal/rules sets (from its init) to the
// function that plans rule changes: rules returns []Change, so this
// package must not import rules directly (the import would cycle).
// Apply and Approve use it for the fresh-plan check of changes whose
// Labels.Kind is "rule"; while it is nil, such changes are refused
// with the reason "rules not available".
var RulePlan func(home string) ([]Change, error)

// pendingPath is the queue file of change id in the data home.
func pendingPath(home, id string) string {
	return filepath.Join(home, "pending", id+".json")
}

// Plan computes the changes that bring every drifting copy of factID
// back to the fact's current value: one Change per (repo, file) with
// one Edit per drifting copy. A copy in a repo that is not tracked is
// skipped and reported in the returned error.
func Plan(home, factID string) ([]Change, error) {
	f, err := facts.Get(home, factID)
	if err != nil {
		return nil, err
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return nil, err
	}
	rs, err := repos.Load(home)
	if err != nil {
		return nil, err
	}
	copies, cerrs := facts.Copies(home, f)
	groups := map[string]*Change{}
	for _, c := range copies {
		if c.Value == f.Value {
			continue // in sync; nothing to plan
		}
		re, ok := rs[c.Use.Repo]
		if !ok {
			cerrs = append(cerrs, fmt.Errorf("memorai: repo %s is not tracked", c.Use.Repo))
			continue
		}
		key := c.Use.Repo + "\x00" + c.Use.Path
		ch, ok := groups[key]
		if !ok {
			ch = &Change{
				ID:       changeID(f.ID, c.Use.Repo, c.Use.Path, f.Value),
				FactID:   f.ID,
				Repo:     c.Use.Repo,
				RepoPath: re.Path,
				File:     c.Use.Path,
				Labels: ledger.Labels{
					Kind:     f.Kind,
					Origin:   f.Origin,
					Target:   ledger.ClassifyTarget(re.Path, c.Use.Path, cfg.LiveConfigDirs),
					Shape:    "exact",
					RepoRole: re.Role,
				},
				Created: time.Now().UTC(),
			}
			groups[key] = ch
		}
		ch.Edits = append(ch.Edits, Edit{Line: c.Line, Start: c.Start, End: c.End, Old: c.Value, New: f.Value})
	}
	out := make([]Change, 0, len(groups))
	for _, ch := range groups {
		// Two registrations can match the exact same span (e.g. two
		// patterns for the same copy): applying the replacement twice
		// would corrupt the file, so the duplicate is dropped.
		ch.Edits = dedupeSpans(ch.Edits)
		if editsOverlap(ch.Edits) {
			// Two remaining spans on one line overlap: no order can
			// apply both, so the change goes to a human without
			// edits.
			ch.Edits = nil
			ch.Why = "overlapping registrations"
		}
		out = append(out, *ch)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].File < out[j].File
	})
	return out, errors.Join(cerrs...)
}

// Apply applies the changes the ledger says may run automatically and
// commits them in their target repos; every other change is queued as
// pending/<id>.json for a human. It holds the home lock for the whole
// run and commits the data home at the end. A change whose target
// refuses the write is queued with the reason, not returned as an
// error: every doubt resolves to queue, don't write.
func Apply(home string, cs []Change, now time.Time) (applied, queued []Change, err error) {
	unlock, err := store.Lock(home)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()

	cfg, err := store.LoadConfig(home)
	if err != nil {
		return nil, nil, err
	}
	rs, err := repos.Load(home)
	if err != nil {
		return nil, nil, err
	}
	outs, err := ledger.Load(home)
	if err != nil {
		return nil, nil, err
	}
	quiet := time.Duration(cfg.QuietMinutes) * time.Minute
	applied, queued = []Change{}, []Change{}
	for i := range cs {
		c := cs[i]
		if c.Labels.Kind == "rule" {
			// Rule changes carry the whole file content in one edit,
			// so they have their own path: the fresh plan comes from
			// the RulePlan hook (this package cannot import rules),
			// global files are written without a repo and without a
			// commit, and the trust ledger decides as usual. Every
			// doubt still queues instead of writing.
			queuedRule, sha, rerr := ruleStep(home, &c, rs, outs, cfg, quiet, now)
			if rerr != nil {
				return nil, nil, rerr
			}
			if queuedRule {
				if err := queueHeld(home, &c, c.Why); err != nil {
					return nil, nil, err
				}
				queued = append(queued, c)
				continue
			}
			o := ledger.Outcome{
				ChangeID: c.ID,
				Labels:   c.Labels,
				Decision: "auto",
				By:       "policy",
				At:       now,
				Repo:     c.Repo,
				Commit:   sha,
			}
			if err := ledger.AppendHeld(home, o); err != nil {
				// The global file (or repo file) already changed;
				// name the change so a human can record the outcome
				// by hand.
				return nil, nil, fmt.Errorf("memorai: change %s: rule file %s was written but the ledger record failed: %v; record the outcome by hand",
					c.ID, c.File, err)
			}
			// Later changes in this run see the fresh streak.
			outs = append(outs, o)
			if err := os.Remove(pendingPath(home, c.ID)); err != nil && !os.IsNotExist(err) {
				return nil, nil, err
			}
			applied = append(applied, c)
			continue
		}
		// A pending file can be edited by hand; a change whose repo
		// is no longer tracked (or moved) is a doubt, so it queues.
		re, tracked := rs[c.Repo]
		if !tracked || re.Path != c.RepoPath {
			if err := queueHeld(home, &c, "repo not tracked at the recorded path"); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		// Re-plan under the lock and act only on what a fresh plan
		// still produces for this change: a fact or file that
		// changed since the caller planned is a doubt, so the change
		// queues instead of writing stale content. From here on the
		// fresh change is the change: writes come from it, never
		// from the caller's copy.
		fresh, _ := Plan(home, c.FactID)
		fc, ok := findChange(fresh, c.ID)
		if !ok || fc.RepoPath != c.RepoPath || fc.File != c.File || !editsEqual(fc.Edits, c.Edits) {
			if err := queueHeld(home, &c, "stale: plan changed"); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		c = fc
		// The repo directory must still be the registered repo (same
		// root commit): a swapped or symlinked directory is a doubt.
		if reason := checkRepoIdentity(c.Repo, c.RepoPath); reason != "" {
			if err := queueHeld(home, &c, reason); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		if len(c.Edits) == 0 {
			// Plan marks overlapping registrations with no edits and
			// its own reason; anything else that reaches here simply
			// has nothing to do.
			reason := c.Why
			if reason == "" {
				reason = "no edits"
			}
			if err := queueHeld(home, &c, reason); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		// A credential target never graduates: it is checked before
		// the ledger, on the path and its resolved target, so a clean
		// streak can never write credential material.
		if ledger.IsCredentialTarget(c.RepoPath, c.File) {
			if err := queueHeld(home, &c, "hard floor: credential path"); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		auto, why := ledger.Decide(outs, c.Labels, c.Edits[0].New, c.File, cfg.GraduationThreshold)
		if !auto {
			if err := queueHeld(home, &c, why); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		if ok, reason := gitx.CanWrite(c.RepoPath, c.File, quiet, now); !ok {
			if err := queueHeld(home, &c, reason); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		orig, _, reason := rewriteFile(c)
		if reason != "" {
			if err := queueHeld(home, &c, reason); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		sha, err := gitx.CommitFile(c.RepoPath, c.File, commitMessage(c))
		if err != nil {
			// The file was rewritten but the commit failed: restore
			// the ORIGINAL bytes exactly, unstage what CommitFile
			// staged, and keep the change queued. A failure of the
			// restore or the unstage goes into the reason; it is
			// never ignored.
			reason := "commit failed: " + err.Error()
			if werr := restore(c, orig); werr != nil {
				reason += "; restoring the original bytes failed: " + werr.Error()
			}
			if uerr := gitx.Unstage(c.RepoPath, c.File); uerr != nil {
				reason += "; unstaging the file failed: " + uerr.Error()
			}
			if err := queueHeld(home, &c, reason); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		o := ledger.Outcome{
			ChangeID: c.ID,
			Labels:   c.Labels,
			Decision: "auto",
			By:       "policy",
			At:       now,
			Repo:     c.Repo,
			Commit:   sha,
		}
		if err := ledger.AppendHeld(home, o); err != nil {
			// The target repo already changed; name the change, the
			// repo and the commit so a human can record the outcome
			// by hand.
			return nil, nil, fmt.Errorf("memorai: change %s: commit %s in repo %s succeeded but the ledger record failed: %v; record the outcome by hand",
				c.ID, sha, c.RepoPath, err)
		}
		// Later changes in this run see the fresh streak.
		outs = append(outs, o)
		// A stale pending file for this ID (queued before the key
		// graduated) is superseded by the commit.
		if err := os.Remove(pendingPath(home, c.ID)); err != nil && !os.IsNotExist(err) {
			return nil, nil, err
		}
		applied = append(applied, c)
	}
	commitPaths := append(pendingPaths(home, append(append([]Change{}, applied...), queued...)), ledgerPath)
	if err := store.Commit(home, fmt.Sprintf("propagate: %d applied, %d queued", len(applied), len(queued)), commitPaths...); err != nil {
		return nil, nil, err
	}
	return applied, queued, nil
}

// pendingPaths returns the home-relative path of the pending file of
// each change: the set of home files an operation's final commit owns.
func pendingPaths(home string, cs []Change) []string {
	out := make([]string, 0, len(cs))
	for i := range cs {
		out = append(out, filepath.Join("pending", cs[i].ID+".json"))
	}
	return out
}

// ledgerPath is the home-relative path of the trust-ledger log. Every
// operation that appends an outcome must list it in its commit, or the
// line waits uncommitted for the next pathless commit.
const ledgerPath = "ledger/outcomes.jsonl"

// QueueAll queues every planned change as pending/<id>.json for a
// human decision, under the home lock, and commits the data home. It
// is the agent-facing path: an agent's proposed fact stores its value,
// but its copies NEVER run through the automatic path — however clean
// the approval streak, a human approves or rejects each copy. It
// makes no ledger, write or identity checks: those run when the human
// approves. A pending file that already exists is kept untouched (it
// may carry a human's decision-in-progress), and the returned changes
// carry the effective reason read from the queue.
func QueueAll(home string, cs []Change) ([]Change, error) {
	unlock, err := store.Lock(home)
	if err != nil {
		return nil, err
	}
	defer unlock()
	for i := range cs {
		c := &cs[i]
		p := pendingPath(home, c.ID)
		if data, rerr := os.ReadFile(p); rerr == nil {
			var stored Change
			if json.Unmarshal(data, &stored) == nil {
				c.Why = stored.Why
			}
			continue
		} else if !os.IsNotExist(rerr) {
			return nil, fmt.Errorf("memorai: queue %s: %w", c.ID, rerr)
		}
		c.Why = "proposed by an agent: needs approval"
		if err := store.WriteJSON(p, c); err != nil {
			return nil, fmt.Errorf("memorai: queue %s: %w", c.ID, err)
		}
	}
	if err := store.Commit(home, "propagate: queue agent changes", pendingPaths(home, cs)...); err != nil {
		return nil, err
	}
	return cs, nil
}

// Approve applies the queued change id, as the human decided: it
// re-checks that the target still allows a write, re-verifies the old
// text is in place, commits the file in the target repo, records an
// approved/human outcome and removes the pending file. When the
// target refuses the write it returns the reason and the change stays
// pending. Approvals are human-only: this is reached from the CLI, and
// the MCP server has no approve tool, so an agent cannot approve its
// own changes.
func Approve(home, id string, now time.Time) error {
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	c, err := readPending(home, id)
	if err != nil {
		return err
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return err
	}
	rs, err := repos.Load(home)
	if err != nil {
		return err
	}
	if c.Labels.Kind == "rule" {
		// A human-approved rule change: the fresh plan comes from
		// the RulePlan hook, and the write skips the repo machinery
		// entirely for global files (no CanWrite, no commit, the
		// outcome records an empty commit).
		if RulePlan == nil {
			return fmt.Errorf("memorai: %s: rules not available", id)
		}
		fresh, perr := RulePlan(home)
		if perr != nil {
			return fmt.Errorf("memorai: %s: %v", id, perr)
		}
		fc, ok := findChange(fresh, id)
		if !ok || fc.RepoPath != c.RepoPath || fc.File != c.File || !editsEqual(fc.Edits, c.Edits) {
			return fmt.Errorf("memorai: %s: stale: the rule sources changed since this was queued; run the plan again", id)
		}
		c = fc
		if c.RepoPath != "" {
			re, tracked := rs[c.Repo]
			if !tracked || re.Path != c.RepoPath {
				return fmt.Errorf("memorai: %s: repo not tracked at the recorded path", id)
			}
			if reason := checkRepoIdentity(c.Repo, c.RepoPath); reason != "" {
				return fmt.Errorf("memorai: %s: %s", id, reason)
			}
			if ok, reason := gitx.CanWrite(c.RepoPath, c.File, time.Duration(cfg.QuietMinutes)*time.Minute, now); !ok {
				return fmt.Errorf("memorai: %s: %s", id, reason)
			}
		}
		orig, reason := writeRuleFile(c)
		if reason != "" {
			return fmt.Errorf("memorai: %s: %s", id, reason)
		}
		sha := ""
		if c.RepoPath != "" {
			var cerr error
			sha, cerr = gitx.CommitFile(c.RepoPath, c.File, commitMessage(c))
			if cerr != nil {
				// The file was rewritten but the commit failed:
				// restore the ORIGINAL bytes and unstage what
				// CommitFile staged. A failure of either is joined
				// into the returned error, never ignored.
				fails := []error{cerr}
				if werr := restore(c, orig); werr != nil {
					fails = append(fails, werr)
				}
				if uerr := gitx.Unstage(c.RepoPath, c.File); uerr != nil {
					fails = append(fails, uerr)
				}
				return fmt.Errorf("memorai: %s: commit failed: %w", id, errors.Join(fails...))
			}
		}
		if err := ledger.AppendHeld(home, ledger.Outcome{
			ChangeID: c.ID,
			Labels:   c.Labels,
			Decision: "approved",
			By:       "human",
			At:       now,
			Repo:     c.Repo,
			Commit:   sha,
		}); err != nil {
			if c.RepoPath != "" {
				return fmt.Errorf("memorai: %s: commit %s in repo %s succeeded but the ledger record failed: %v; record the outcome by hand",
					id, sha, c.RepoPath, err)
			}
			return fmt.Errorf("memorai: %s: rule file %s was written but the ledger record failed: %v; record the outcome by hand",
				id, c.File, err)
		}
		if err := os.Remove(pendingPath(home, id)); err != nil {
			return fmt.Errorf("memorai: remove pending %s: %w", id, err)
		}
		return store.Commit(home, fmt.Sprintf("propagate: approve %s", id),
			filepath.Join("pending", id+".json"), ledgerPath)
	}
	re, tracked := rs[c.Repo]
	if !tracked || re.Path != c.RepoPath {
		return fmt.Errorf("memorai: %s: repo not tracked at the recorded path", id)
	}
	// The pending JSON can be edited by hand; only write what a fresh
	// plan still produces for this change id, and write from the
	// fresh change, never from the JSON.
	fresh, err := Plan(home, c.FactID)
	if err != nil {
		return fmt.Errorf("memorai: %s: %v", id, err)
	}
	fc, ok := findChange(fresh, id)
	if !ok || fc.RepoPath != c.RepoPath || fc.File != c.File || !editsEqual(fc.Edits, c.Edits) {
		return fmt.Errorf("memorai: %s: stale: the fact or file changed since this was queued; run the plan again", id)
	}
	c = fc
	// The repo directory must still be the registered repo (same
	// root commit): a swapped or symlinked directory is a refusal.
	if reason := checkRepoIdentity(c.Repo, c.RepoPath); reason != "" {
		return fmt.Errorf("memorai: %s: %s", id, reason)
	}
	if ok, reason := gitx.CanWrite(c.RepoPath, c.File, time.Duration(cfg.QuietMinutes)*time.Minute, now); !ok {
		return fmt.Errorf("memorai: %s: %s", id, reason)
	}
	orig, _, reason := rewriteFile(c)
	if reason != "" {
		return fmt.Errorf("memorai: %s: %s", id, reason)
	}
	sha, err := gitx.CommitFile(c.RepoPath, c.File, commitMessage(c))
	if err != nil {
		// The file was rewritten but the commit failed: restore the
		// ORIGINAL bytes exactly and unstage what CommitFile staged.
		// A failure of either is joined into the returned error; it
		// is never ignored.
		fails := []error{err}
		if werr := restore(c, orig); werr != nil {
			fails = append(fails, werr)
		}
		if uerr := gitx.Unstage(c.RepoPath, c.File); uerr != nil {
			fails = append(fails, uerr)
		}
		return fmt.Errorf("memorai: %s: commit failed: %w", id, errors.Join(fails...))
	}
	if err := ledger.AppendHeld(home, ledger.Outcome{
		ChangeID: c.ID,
		Labels:   c.Labels,
		Decision: "approved",
		By:       "human",
		At:       now,
		Repo:     c.Repo,
		Commit:   sha,
	}); err != nil {
		// The target repo already changed; name the change, the
		// repo and the commit so a human can record the outcome by
		// hand.
		return fmt.Errorf("memorai: %s: commit %s in repo %s succeeded but the ledger record failed: %v; record the outcome by hand",
			id, sha, c.RepoPath, err)
	}
	if err := os.Remove(pendingPath(home, id)); err != nil {
		return fmt.Errorf("memorai: remove pending %s: %w", id, err)
	}
	return store.Commit(home, fmt.Sprintf("propagate: approve %s", id),
		filepath.Join("pending", id+".json"), ledgerPath)
}

// factProposalID matches a queued fact proposal ID: "fact-" plus a
// valid fact ID.
var factProposalIDRe = regexp.MustCompile(`^fact-[a-z0-9][a-z0-9._-]*$`)

// factProposalPath is where the MCP server queues a proposed fact:
// pending-facts/<id>.json in the data home. The proposals live in a
// separate directory, not in pending/: Pending reads every
// pending/*.json as a queued change, and a fact JSON there would show
// up as a corrupt change in the human's queue.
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
// decided: it reads the proposal, stores it with origin inferred (the
// value is inferred regardless of who approved it), removes the
// proposal and commits the home — all under ONE store.Lock, so a
// concurrent proposal or removal cannot swap the value mid-approval —
// and then, after unlocking, plans and applies the copies. The trust
// ledger and its hard floors still decide each copy, so an inferred
// fact's copies always land in the pending queue for a per-change
// human approval. The fact is stored before the plan, so an approval
// never re-reads a proposal that could have been replaced.
func ApproveFact(home, id string, now time.Time) (applied, queued []Change, err error) {
	if !factProposalIDRe.MatchString(id) {
		return nil, nil, fmt.Errorf("memorai: invalid fact proposal id %q", id)
	}
	factID := strings.TrimPrefix(id, "fact-")
	unlock, err := store.Lock(home)
	if err != nil {
		return nil, nil, err
	}
	f, err := GetFactProposal(home, factID)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	// Stale check: the proposal froze the fact's value at proposal
	// time; if the fact moved on since, the human is approving
	// something different from what they were shown.
	var current facts.Fact
	if cur, gerr := facts.Get(home, factID); gerr == nil {
		current = cur
	} else if !os.IsNotExist(gerr) {
		unlock()
		return nil, nil, gerr
	}
	if current.Value != f.BaseValue {
		unlock()
		return nil, nil, fmt.Errorf("memorai: stale: %s changed from %s to %s since the proposal; reject it and propose again", id, f.BaseValue, current.Value)
	}
	f.Fact.Origin = "inferred"
	if _, err := facts.SetHeld(home, f.Fact, now); err != nil {
		unlock()
		return nil, nil, err
	}
	if err := os.Remove(factProposalPath(home, factID)); err != nil && !os.IsNotExist(err) {
		unlock()
		return nil, nil, err
	}
	if err := store.Commit(home, "propagate: approve "+id, filepath.Join("pending-facts", factID+".json")); err != nil {
		unlock()
		return nil, nil, err
	}
	unlock()
	cs, perr := Plan(home, factID)
	applied, queued, aerr := Apply(home, cs, now)
	if perr != nil || aerr != nil {
		return applied, queued, errors.Join(perr, aerr)
	}
	return applied, queued, nil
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

// Reject records a rejected/human outcome for the queued change id and
// removes the pending file. Nothing in a target repo is touched.
func Reject(home, id string) error {
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	c, err := readPending(home, id)
	if err != nil {
		return err
	}
	if err := ledger.AppendHeld(home, ledger.Outcome{
		ChangeID: c.ID,
		Labels:   c.Labels,
		Decision: "rejected",
		By:       "human",
		At:       time.Now().UTC(),
		Repo:     c.Repo,
	}); err != nil {
		return err
	}
	if err := os.Remove(pendingPath(home, id)); err != nil {
		return fmt.Errorf("memorai: remove pending %s: %w", id, err)
	}
	return store.Commit(home, fmt.Sprintf("propagate: reject %s", id),
		filepath.Join("pending", id+".json"), ledgerPath)
}

// MarkEdited records an edited/human outcome for the queued change id:
// the human applied the change by hand, differently from the plan. It
// removes the pending file and touches no target repo.
func MarkEdited(home, id string) error {
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	c, err := readPending(home, id)
	if err != nil {
		return err
	}
	if err := ledger.AppendHeld(home, ledger.Outcome{
		ChangeID: c.ID,
		Labels:   c.Labels,
		Decision: "edited",
		By:       "human",
		At:       time.Now().UTC(),
		Repo:     c.Repo,
	}); err != nil {
		return err
	}
	if err := os.Remove(pendingPath(home, id)); err != nil {
		return fmt.Errorf("memorai: remove pending %s: %w", id, err)
	}
	return store.Commit(home, fmt.Sprintf("propagate: mark %s edited", id),
		filepath.Join("pending", id+".json"), ledgerPath)
}

// SyncReverts finds, for every auto or approved outcome that records a
// commit, whether the target repo has since reverted that commit, and
// appends one reverted/human outcome per newly found revert. It is
// idempotent: a revert that is already recorded adds nothing.
func SyncReverts(home string) (int, error) {
	unlock, err := store.Lock(home)
	if err != nil {
		return 0, err
	}
	defer unlock()
	outs, err := ledger.Load(home)
	if err != nil {
		return 0, err
	}
	rs, err := repos.Load(home)
	if err != nil {
		return 0, err
	}
	// repo+commit already recorded as reverted.
	seen := map[string]bool{}
	for _, o := range outs {
		if o.Decision == "reverted" && o.Commit != "" {
			seen[o.Repo+"\x00"+o.Commit] = true
		}
	}
	added := 0
	var scanErrs []error
	for _, o := range outs {
		if (o.Decision != "auto" && o.Decision != "approved") || o.Commit == "" {
			continue
		}
		if !isFullSHA(o.Commit) {
			continue // not a usable commit hash; nothing to check
		}
		if seen[o.Repo+"\x00"+o.Commit] {
			continue
		}
		re, ok := rs[o.Repo]
		if !ok {
			continue // the repo vanished; the outcome stays as recorded
		}
		_, found, gerr := gitx.RevertedBy(re.Path, o.Commit)
		if gerr != nil {
			// Keep scanning the other outcomes; the failure is joined
			// into the returned error, never hidden.
			scanErrs = append(scanErrs, gerr)
			continue
		}
		if !found {
			continue
		}
		if err := ledger.AppendHeld(home, ledger.Outcome{
			ChangeID: o.ChangeID,
			Labels:   o.Labels,
			Decision: "reverted",
			By:       "human",
			At:       time.Now().UTC(),
			Repo:     o.Repo,
			Commit:   o.Commit,
		}); err != nil {
			return added, errors.Join(append(scanErrs, err)...)
		}
		seen[o.Repo+"\x00"+o.Commit] = true
		added++
	}
	if added > 0 {
		if err := store.Commit(home, "propagate: record reverts", ledgerPath); err != nil {
			return added, errors.Join(append(scanErrs, err)...)
		}
	}
	return added, errors.Join(scanErrs...)
}

// Pending lists every queued change, sorted by ID. A missing pending
// directory is not an error.
func Pending(home string) ([]Change, error) {
	dir := filepath.Join(home, "pending")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []Change{}, nil
		}
		return nil, fmt.Errorf("memorai: read pending: %w", err)
	}
	out := []Change{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("memorai: read pending %s: %w", e.Name(), err)
		}
		var c Change
		if err := json.Unmarshal(data, &c); err != nil {
			return nil, fmt.Errorf("memorai: parse pending %s: %w", e.Name(), err)
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ruleStep processes one rule change under the home lock: the
// fresh-plan check through the RulePlan hook (this package cannot
// import rules), the repo identity and write checks for per-repo
// files, the trust-ledger decision, and the whole-file rewrite
// (with an original backup for global files, which are not
// committed). On a doubt it sets c.Why and returns queued=true: like
// the fact path, every doubt queues instead of erroring. On success
// it returns the new commit SHA, or "" for a global file. outs is the
// ledger as loaded before the loop, so a streak earned earlier in
// this run counts.
func ruleStep(home string, c *Change, rs map[string]repos.Repo, outs []ledger.Outcome, cfg store.Config, quiet time.Duration, now time.Time) (queued bool, sha string, err error) {
	if RulePlan == nil {
		c.Why = "rules not available"
		return true, "", nil
	}
	fresh, perr := RulePlan(home)
	fc, ok := findChange(fresh, c.ID)
	if !ok || fc.RepoPath != c.RepoPath || fc.File != c.File || !editsEqual(fc.Edits, c.Edits) {
		c.Why = "stale: plan changed"
		if perr != nil {
			c.Why = perr.Error()
		}
		return true, "", nil
	}
	*c = fc
	if len(c.Edits) != 1 {
		c.Why = "no edits"
		return true, "", nil
	}
	if c.RepoPath != "" {
		// Per-repo rule file: the repo must still be the registered
		// one and the target must allow a write, exactly like a fact
		// change.
		re, tracked := rs[c.Repo]
		if !tracked || re.Path != c.RepoPath {
			c.Why = "repo not tracked at the recorded path"
			return true, "", nil
		}
		if reason := checkRepoIdentity(c.Repo, c.RepoPath); reason != "" {
			c.Why = reason
			return true, "", nil
		}
		if ok, reason := gitx.CanWrite(c.RepoPath, c.File, quiet, now); !ok {
			c.Why = reason
			return true, "", nil
		}
	}
	// Global files are live_config, so the hard floor queues them
	// before any streak counts; per-repo rule files graduate like any
	// other change of their target class.
	auto, why := ledger.Decide(outs, c.Labels, c.Edits[0].New, c.File, cfg.GraduationThreshold)
	if !auto {
		c.Why = why
		return true, "", nil
	}
	orig, reason := writeRuleFile(*c)
	if reason != "" {
		c.Why = reason
		return true, "", nil
	}
	if c.RepoPath != "" {
		newSHA, cerr := gitx.CommitFile(c.RepoPath, c.File, commitMessage(*c))
		if cerr != nil {
			// The file was rewritten but the commit failed: restore
			// the ORIGINAL bytes and unstage what CommitFile staged;
			// a failure of either is joined into the reason.
			fails := []error{cerr}
			if werr := restore(*c, orig); werr != nil {
				fails = append(fails, werr)
			}
			if uerr := gitx.Unstage(c.RepoPath, c.File); uerr != nil {
				fails = append(fails, uerr)
			}
			c.Why = "commit failed: " + fails[0].Error()
			for _, f := range fails[1:] {
				c.Why += "; " + f.Error()
			}
			return true, "", nil
		}
		return false, newSHA, nil
	}
	// Global file: written, no commit.
	return false, "", nil
}

// writeRuleFile verifies the whole target file still holds exactly
// c.Edits[0].Old and, when it does, writes c.Edits[0].New: for a
// global file (RepoPath == "") the original bytes are first copied to
// <file>.memorai-bak (overwriting an older backup), and the new
// content is written with the file's existing permissions (0644 when
// the file did not exist). It returns the original bytes and a
// non-empty reason on refusal; on a reason the target is left
// untouched.
func writeRuleFile(c Change) (orig []byte, reason string) {
	// The rule write path is the one place memorAI writes user content
	// verbatim into agent instructions: a new body matching a secret
	// pattern is refused before anything is read, backed up or written.
	if secrets.Contains(c.Edits[0].New) {
		return nil, "new rule content matches a secret pattern"
	}
	path := c.File
	if c.RepoPath != "" {
		path = filepath.Join(c.RepoPath, c.File)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && c.Edits[0].Old == "" {
			data = nil // creating the file is the change
		} else {
			return nil, fmt.Sprintf("cannot read target file: %v", err)
		}
	}
	if !bytes.Equal(data, []byte(c.Edits[0].Old)) {
		return data, "file changed"
	}
	perm := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	if c.RepoPath == "" {
		if err := os.WriteFile(path+".memorai-bak", data, 0o644); err != nil {
			return data, fmt.Sprintf("cannot write backup: %v", err)
		}
	}
	if err := atomicWrite(path, []byte(c.Edits[0].New), perm); err != nil {
		return data, fmt.Sprintf("cannot write target file: %v", err)
	}
	return data, ""
}

// queueHeld sets c.Why and writes c to pending/<id>.json, unless that
// file already exists: the same ID is the same change, and an existing
// file may carry a human's decision-in-progress, so it is kept
// untouched. It only creates new pending files. The caller holds the
// home lock.
func queueHeld(home string, c *Change, why string) error {
	c.Why = why
	p := pendingPath(home, c.ID)
	if _, err := os.Stat(p); err == nil {
		return nil // keep the existing pending file
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("memorai: queue %s: %w", c.ID, err)
	}
	if err := store.WriteJSON(p, c); err != nil {
		return fmt.Errorf("memorai: queue %s: %w", c.ID, err)
	}
	return nil
}

// readPending reads pending/<id>.json. The ID is validated: it is a
// path component, and the file can be edited by hand.
func readPending(home, id string) (Change, error) {
	if !changeIDRe.MatchString(id) {
		return Change{}, fmt.Errorf("memorai: invalid change id %q", id)
	}
	var c Change
	data, err := os.ReadFile(pendingPath(home, id))
	if err != nil {
		return c, fmt.Errorf("memorai: no pending change %s: %w", id, err)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("memorai: parse pending %s: %w", id, err)
	}
	return c, nil
}

// rewriteFile re-reads the target file, verifies the bytes it read are
// exactly the committed version, verifies every edit's Old is still at
// [Start:End) on its line, and atomically writes the new content (temp
// file in the same directory, synced and chmodded, then renamed over
// the target) with the file's existing permissions. It returns the
// original bytes (so the caller can restore them if a later step
// fails), the new content, and a non-empty reason when the file must
// not be written to; on a reason the target is left untouched and no
// temp file remains.
func rewriteFile(c Change) (orig, newContent []byte, reason string) {
	path := filepath.Join(c.RepoPath, c.File)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Sprintf("cannot read target file: %v", err)
	}
	// Verify the bytes just read against the committed version: a
	// concurrent edit that landed after CanWrite must not be folded
	// into the memorAI commit.
	head, err := gitx.HeadContent(c.RepoPath, c.File)
	if err != nil {
		return data, nil, fmt.Sprintf("cannot read the committed version of %s: %v", c.File, err)
	}
	if !bytes.Equal(data, head) {
		return data, nil, "file changed"
	}
	info, err := os.Stat(path)
	if err != nil {
		return data, nil, fmt.Sprintf("cannot stat target file: %v", err)
	}
	lines := strings.Split(string(data), "\n")
	editsByLine := map[int][]Edit{}
	for _, e := range c.Edits {
		editsByLine[e.Line] = append(editsByLine[e.Line], e)
	}
	var buf strings.Builder
	for i, line := range lines {
		if i > 0 {
			buf.WriteByte('\n')
		}
		if es := editsByLine[i+1]; len(es) > 0 {
			for _, e := range es {
				if e.Start < 0 || e.End > len(line) || line[e.Start:e.End] != e.Old {
					return data, nil, "file changed"
				}
			}
			// Apply back-to-front so earlier offsets stay valid.
			sort.Slice(es, func(a, b int) bool { return es[a].Start > es[b].Start })
			for _, e := range es {
				line = line[:e.Start] + e.New + line[e.End:]
			}
		}
		buf.WriteString(line)
	}
	newContent = []byte(buf.String())
	if err := atomicWrite(path, newContent, info.Mode().Perm()); err != nil {
		return data, nil, fmt.Sprintf("cannot write target file: %v", err)
	}
	return data, newContent, ""
}

// atomicWrite writes data to path without ever truncating the existing
// file: it writes a temp file in the same directory, syncs it, chmods
// it to perm and renames it over path. On any failure the temp file is
// removed and path is left intact.
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op once the rename succeeded
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := os.Chmod(name, perm); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("rename into place: %w", err)
	}
	return nil
}

// restore writes the original bytes back to the change's target file
// after a failed commit, keeping the file's permissions when it still
// exists. It is the undo of rewriteFile; its failure is returned so
// the caller can report it, never ignored.
func restore(c Change, orig []byte) error {
	path := filepath.Join(c.RepoPath, c.File)
	perm := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	if err := os.WriteFile(path, orig, perm); err != nil {
		return fmt.Errorf("memorai: restore %s: %w", c.File, err)
	}
	return nil
}

// commitMessage is the target repo commit: "memorai: <fact> <old> ->
// <new>" plus the change ID as a trailer, so the commit can be linked
// back to the memorAI change. A rule change carries the whole file in
// its single edit, so quoting old and new would flood the log; the
// message names the file instead. Old and new go through secrets.
// Redact: the message becomes pushed history, and an old text that
// held a credential must not be committed into it.
func commitMessage(c Change) string {
	if c.Labels.Kind == "rule" {
		return fmt.Sprintf("memorai: rules %s\n\nMemorai-Change: %s", c.File, c.ID)
	}
	return fmt.Sprintf("memorai: %s %s -> %s\n\nMemorai-Change: %s",
		c.FactID, secrets.Redact(c.Edits[0].Old), secrets.Redact(c.Edits[0].New), c.ID)
}

// isFullSHA reports whether s is a 40-character hex string, i.e. a
// full commit hash that gitx.RevertedBy can search for.
func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// dedupeSpans drops edits that claim the exact same span (same line,
// start and end): different registrations of the same copy, e.g. two
// patterns matching the same text. Applying the same replacement twice
// would corrupt the file, so only the first is kept.
func dedupeSpans(edits []Edit) []Edit {
	seen := map[[3]int]bool{}
	out := make([]Edit, 0, len(edits))
	for _, e := range edits {
		k := [3]int{e.Line, e.Start, e.End}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, e)
	}
	return out
}

// editsOverlap reports whether two edits on the same line claim
// overlapping byte spans: neither order can apply both, so the file is
// queued for a human instead of being rewritten.
func editsOverlap(edits []Edit) bool {
	byLine := map[int][]Edit{}
	for _, e := range edits {
		byLine[e.Line] = append(byLine[e.Line], e)
	}
	for _, es := range byLine {
		for i := 0; i < len(es); i++ {
			for j := i + 1; j < len(es); j++ {
				if es[i].Start < es[j].End && es[j].Start < es[i].End {
					return true
				}
			}
		}
	}
	return false
}

// findChange returns the change with the given ID from cs.
func findChange(cs []Change, id string) (Change, bool) {
	for _, c := range cs {
		if c.ID == id {
			return c, true
		}
	}
	return Change{}, false
}

// editsEqual reports whether two edit lists are identical, element by
// element: same lines, spans, old and new text, in the same order.
func editsEqual(a, b []Edit) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// checkRepoIdentity verifies that the repo at path still has root
// commit id, catching a repo directory that was swapped for another
// repo (or a symlink to one) even though the recorded path string is
// unchanged. It returns a non-empty reason on any failure: when in
// doubt, memorAI does not write.
func checkRepoIdentity(id, path string) string {
	root, err := repos.RootID(path)
	if err != nil {
		return fmt.Sprintf("cannot identify the repo at %s: %v", path, err)
	}
	if root != id {
		return fmt.Sprintf("repo at %s is not %s", path, id)
	}
	return ""
}
