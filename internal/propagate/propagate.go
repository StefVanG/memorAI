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

// changeID derives the stable ID of a change: the first 12 hex chars
// of the sha256 of the fact ID, repo ID, file and new value
// concatenated.
func changeID(factID, repo, file, newValue string) string {
	sum := sha256.Sum256([]byte(factID + repo + file + newValue))
	return hex.EncodeToString(sum[:])[:12]
}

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
		if len(c.Edits) == 0 {
			if err := queueHeld(home, &c, "no edits"); err != nil {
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
		newContent, reason := rewriteFile(c)
		if reason != "" {
			if err := queueHeld(home, &c, reason); err != nil {
				return nil, nil, err
			}
			queued = append(queued, c)
			continue
		}
		sha, err := gitx.CommitFile(c.RepoPath, c.File, commitMessage(c))
		if err != nil {
			// The file was rewritten but the commit failed; restore
			// the original bytes exactly and keep the change queued.
			restore(c, newContent)
			if err := queueHeld(home, &c, "commit failed: "+err.Error()); err != nil {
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
			return nil, nil, err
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
	if err := store.Commit(home, fmt.Sprintf("propagate: %d applied, %d queued", len(applied), len(queued))); err != nil {
		return nil, nil, err
	}
	return applied, queued, nil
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
	re, tracked := rs[c.Repo]
	if !tracked || re.Path != c.RepoPath {
		return fmt.Errorf("memorai: %s: repo not tracked at the recorded path", id)
	}
	if ok, reason := gitx.CanWrite(c.RepoPath, c.File, time.Duration(cfg.QuietMinutes)*time.Minute, now); !ok {
		return fmt.Errorf("memorai: %s: %s", id, reason)
	}
	newContent, reason := rewriteFile(c)
	if reason != "" {
		return fmt.Errorf("memorai: %s: %s", id, reason)
	}
	sha, err := gitx.CommitFile(c.RepoPath, c.File, commitMessage(c))
	if err != nil {
		restore(c, newContent)
		return fmt.Errorf("memorai: %s: commit failed: %v", id, err)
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
		return err
	}
	if err := os.Remove(pendingPath(home, id)); err != nil {
		return fmt.Errorf("memorai: remove pending %s: %w", id, err)
	}
	return store.Commit(home, fmt.Sprintf("propagate: approve %s", id))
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
	return store.Commit(home, fmt.Sprintf("propagate: reject %s", id))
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
	return store.Commit(home, fmt.Sprintf("propagate: mark %s edited", id))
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
		if _, found, err := gitx.RevertedBy(re.Path, o.Commit); err != nil || !found {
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
			return added, err
		}
		seen[o.Repo+"\x00"+o.Commit] = true
		added++
	}
	if added > 0 {
		if err := store.Commit(home, "propagate: record reverts"); err != nil {
			return added, err
		}
	}
	return added, nil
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

// queueHeld sets c.Why and writes c to pending/<id>.json. The caller
// holds the home lock. The same ID always maps to the same file, so
// re-queueing a change cannot create a duplicate.
func queueHeld(home string, c *Change, why string) error {
	c.Why = why
	if err := store.WriteJSON(pendingPath(home, c.ID), c); err != nil {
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

// rewriteFile re-reads the target file, verifies every edit's Old is
// still at [Start:End) on its line and writes the new content with the
// file's existing permissions. It returns the new content (so the
// caller can restore it if a later step fails) and a non-empty reason
// when the file must not be written to.
func rewriteFile(c Change) (newContent []byte, reason string) {
	path := filepath.Join(c.RepoPath, c.File)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Sprintf("cannot read target file: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Sprintf("cannot stat target file: %v", err)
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
					return nil, "file changed"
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
	if err := os.WriteFile(path, []byte(buf.String()), info.Mode().Perm()); err != nil {
		return nil, fmt.Sprintf("cannot write target file: %v", err)
	}
	return []byte(buf.String()), ""
}

// restore writes data back to the change's target file after a failed
// commit, keeping the file's permissions when it still exists. It is
// the undo of rewriteFile; a failure here is a disk-level problem on
// top of the commit error the caller already reports, so there is
// nowhere left to surface it.
func restore(c Change, data []byte) {
	path := filepath.Join(c.RepoPath, c.File)
	perm := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	_ = os.WriteFile(path, data, perm)
}

// commitMessage is the target repo commit: "memorai: <fact> <old> ->
// <new>" plus the change ID as a trailer, so the commit can be linked
// back to the memorAI change.
func commitMessage(c Change) string {
	return fmt.Sprintf("memorai: %s %s -> %s\n\nMemorai-Change: %s",
		c.FactID, c.Edits[0].Old, c.Edits[0].New, c.ID)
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
