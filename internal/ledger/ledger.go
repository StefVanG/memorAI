// Package ledger implements the trust ledger: it records the outcome
// of every change (approved, edited, rejected, reverted or applied
// automatically) and decides, per label key, whether a new change in
// the same class may be applied automatically. A hard floor keeps the
// decision with a human no matter how long the approval streak is.
package ledger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// Labels describe one class of change. Two changes with the same five
// values share a key, and the graduation streak is counted per key.
type Labels struct {
	Kind     string `json:"kind"`
	Origin   string `json:"origin"`
	Target   string `json:"target"`
	Shape    string `json:"shape"`
	RepoRole string `json:"repo_role"`
}

// Key joins the five label values with "|"; any value changing means
// a different key.
func (l Labels) Key() string {
	return strings.Join([]string{l.Kind, l.Origin, l.Target, l.Shape, l.RepoRole}, "|")
}

// Outcome is one line of the ledger. Decision is one of approved,
// edited, rejected, reverted or auto; By is human or policy.
type Outcome struct {
	ChangeID string    `json:"change_id"`
	Labels   Labels    `json:"labels"`
	Decision string    `json:"decision"`
	By       string    `json:"by"`
	At       time.Time `json:"at"`
	Repo     string    `json:"repo"`
	Commit   string    `json:"commit"`
}

// Append adds o as one JSON line to ledger/outcomes.jsonl while
// holding the home lock. It syncs the file but does not commit: the
// calling command commits the data home. Callers that hold the lock
// already (to commit the ledger line together with other files) must
// use AppendHeld: flock is per open file, so taking the lock a second
// time from the same process would deadlock.
func Append(home string, o Outcome) error {
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	return AppendHeld(home, o)
}

// AppendHeld writes o as one JSON line to ledger/outcomes.jsonl
// without taking the home lock: the caller must already hold
// store.Lock for the duration covering the ledger line and the other
// files it is committing together. It syncs the file but does not
// commit.
func AppendHeld(home string, o Outcome) error {
	path := filepath.Join(home, "ledger", "outcomes.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("memorai: open ledger: %w", err)
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(o); err != nil {
		f.Close()
		return fmt.Errorf("memorai: encode outcome: %w", err)
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return fmt.Errorf("memorai: write ledger: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("memorai: sync ledger: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("memorai: close ledger: %w", err)
	}
	return nil
}

// Load reads every outcome in append order. A missing ledger file is
// not an error; a corrupt line is, and names its line number.
func Load(home string) ([]Outcome, error) {
	path := filepath.Join(home, "ledger", "outcomes.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return []Outcome{}, nil
		}
		return nil, fmt.Errorf("memorai: read ledger: %w", err)
	}
	out := []Outcome{}
	for i, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var o Outcome
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("memorai: ledger line %d: %w", i+1, err)
		}
		out = append(out, o)
	}
	return out, nil
}

// Decide reports whether a change with labels l, new text newText and
// path relPath may be applied automatically. A hard floor keeps it
// human: the target is live_config or ci, the origin is inferred, the
// path is a credential path, or the change deletes content (including
// whitespace-only replacements). Unknown labels never graduate either:
// the target must be one of doc, config or code and the origin one of
// stated or file, so any label the system does not understand keeps
// the decision with a human. Otherwise it is automatic iff at least
// threshold distinct clean human approvals (by ChangeID; an empty
// ChangeID never counts) for l.Key() follow the last edit, rejection
// or revert of that key; automatic outcomes never count toward the
// streak, and a threshold below 1 is never automatic. why names the
// rule that decided.
func Decide(outs []Outcome, l Labels, newText, relPath string, threshold int) (bool, string) {
	switch {
	case l.Target == "live_config":
		return false, "hard floor: target is live_config"
	case l.Target == "ci":
		return false, "hard floor: target is ci"
	case l.Origin == "inferred":
		return false, "hard floor: origin is inferred"
	case IsCredentialPath(relPath):
		return false, "hard floor: credential path"
	case strings.TrimSpace(newText) == "":
		return false, "hard floor: change has empty new text (deletion)"
	case threshold < 1:
		return false, "threshold below 1: never automatic"
	case l.Target != "doc" && l.Target != "config" && l.Target != "code":
		return false, fmt.Sprintf("unknown label target=%q", l.Target)
	case l.Origin != "stated" && l.Origin != "file":
		return false, fmt.Sprintf("unknown label origin=%q", l.Origin)
	}
	key := l.Key()
	lastReset := -1
	for i := range outs {
		if outs[i].Labels.Key() != key {
			continue
		}
		switch outs[i].Decision {
		case "edited", "rejected", "reverted":
			lastReset = i
		}
	}
	count := 0
	first := -1
	seen := map[string]bool{}
	for i := lastReset + 1; i < len(outs); i++ {
		o := outs[i]
		if o.Labels.Key() == key && o.Decision == "approved" && o.By == "human" && o.ChangeID != "" && !seen[o.ChangeID] {
			seen[o.ChangeID] = true
			if first == -1 {
				first = i
			}
			count++
		}
	}
	since := "never"
	if lastReset >= 0 {
		since = outs[lastReset].At.Format("2006-01-02")
	} else if first >= 0 {
		since = outs[first].At.Format("2006-01-02")
	}
	if count >= threshold {
		return true, fmt.Sprintf("%d clean approvals since %s", count, since)
	}
	return false, fmt.Sprintf("%d of %d clean approvals since %s", count, threshold, since)
}
