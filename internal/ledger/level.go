package ledger

import (
	"strings"
	"time"
)

// Decision is one stored decision of a bucket (phase 4, task 2): the
// line Level counts over. State is approved or rejected, as stored
// on the review item; DecidedBy is the decider as stored (the CLI
// decides as "user", the reviewer agent as its own client name, an
// application alone as "policy"); NoOp marks an approval that
// changed nothing (result_tbl "none"); UndoneAt is the undo's time
// (zero: not undone); LeftAt is the valid_to of the row the approval
// wrote (zero: the row is still current, or there is no row).
type Decision struct {
	ItemID    int64
	State     string
	DecidedBy string
	Checked   string
	DecidedAt time.Time
	NoOp      bool
	UndoneAt  time.Time
	LeftAt    time.Time
}

// Policy is the ledger's parameters (phase 4, task 2): the
// graduation threshold N, the clean window (an approval is clean at
// least this old), the cooldown an undo starts, Since (ledger_since,
// the setting the migration writes: the count starts there, the
// spec's Q2), the reviewer agent whose approvals count with a
// checked note (the spec's Q1) and the configured floors.
type Policy struct {
	Threshold   int
	CleanWindow time.Duration
	Cooldown    time.Duration
	Since       time.Time
	Reviewer    string
	Floors      []string
}

// State is the level of one bucket at the instant Level was asked
// for it: ask, trial or auto; the clean approvals counted; the
// threshold the bucket still needs (N for ask, 2N for trial and
// auto); the cutoff after which approvals count (Since itself
// included); the last reset, a rejection or an undo (zero: none);
// the cooldown end (zero: none); and the floor that holds the bucket
// at ask ("" for none).
type State struct {
	Level       string
	Clean       int
	Need        int
	From        time.Time
	LastReset   time.Time
	CooldownEnd time.Time
	Floor       string
}

// bucketFieldValue returns the value of the bucket's field named, or
// "" for a name that is not one of the seven: a configured floor
// that names no bucket field matches nothing, it never loosens.
func bucketFieldValue(b Bucket, name string) string {
	switch name {
	case "op":
		return b.Op
	case "kind":
		return b.Kind
	case "source":
		return b.Source
	case "scope":
		return b.Scope
	case "repo_class":
		return b.RepoClass
	case "sensitivity":
		return b.Sensitivity
	case "proposer":
		return b.Proposer
	}
	return ""
}

// validRepoRole reports whether role is one of the roles the user
// sets with memorai repos role (spec §3): the repo class is the
// role, and "unknown" is the registry's own value for a repo it has
// no role for.
func validRepoRole(role string) bool {
	switch role {
	case "docs", "service", "site", "host-config", "image", "tooling", "unknown":
		return true
	}
	return false
}

// validBucketValue reports whether value is one the spec §3's table
// allows for field. Any value outside it is an unknown label, and
// the bucket stays at ask with the label named: the system does not
// count what it does not understand.
func validBucketValue(field, value string) bool {
	switch field {
	case "op":
		return value == "add" || value == "change" || value == "retract"
	case "kind":
		switch value {
		case "note", "decision", "lesson", "rule":
			return true
		}
		// fact:<kind> and edge:<relation> carry the detail after
		// the colon; an empty tail is the label, not a value.
		if rest, ok := strings.CutPrefix(value, "fact:"); ok {
			return rest != ""
		}
		if rest, ok := strings.CutPrefix(value, "edge:"); ok {
			return rest != ""
		}
		return false
	case "source":
		return value == "S1" || value == "S2" || value == "S3"
	case "scope":
		return value == "global" || value == "repo"
	case "repo_class":
		if value == "-" {
			return true
		}
		// The edge form <up role>><down role>: every side must be a
		// role.
		for _, role := range strings.Split(value, ">") {
			if !validRepoRole(role) {
				return false
			}
		}
		return true
	case "sensitivity":
		return value == "normal" || value == "machine" || value == "protected"
	case "proposer":
		return value == "mining" || value == "model" || value == "parser" ||
			value == "probe" || value == "undo" || value == "agent"
	}
	return false
}

// Floor reports the text of the floor that holds b at ask, or ""
// when no floor holds it (spec §3). The built-in floors are checked
// in the order the spec lists them — a retraction is a deletion, the
// model output, the mined and the undo lesson, a protected path, a
// repo class that carries an unknown role — then a label the spec
// does not know, in the field's key order, and the configured
// autonomy_floors after, in the order they are listed.
func Floor(b Bucket, floors []string) string {
	switch {
	case b.Op == "retract":
		return "deletion"
	case b.Proposer == "model":
		return "model output"
	case b.Proposer == "mining":
		return "mined (the reviewer agent decides it)"
	case b.Proposer == "undo":
		return "undo lesson"
	case b.Sensitivity == "protected":
		return "protected path"
	case strings.Contains(b.RepoClass, "unknown"):
		return "unknown repo role"
	}
	for _, name := range []string{"op", "kind", "source", "scope", "repo_class", "sensitivity", "proposer"} {
		if v := bucketFieldValue(b, name); !validBucketValue(name, v) {
			return "unknown label " + name + "=" + v
		}
	}
	for _, f := range floors {
		eq := strings.IndexByte(f, '=')
		if eq <= 0 {
			continue
		}
		if bucketFieldValue(b, f[:eq]) == f[eq+1:] {
			return "autonomy_floors " + f
		}
	}
	return ""
}

// Level computes the level of bucket b at now from its stored
// decisions ds under the policy p (spec §4). A floor — or a
// threshold below 1, which turns the ledger off — holds the bucket
// at ask and trains nothing: its approvals never count. Otherwise a
// decision is clean when it is an approval that is not a no-op and
// not undone, is at least the clean window old, left the row it
// wrote current past the window (or never closed it), was decided by
// the user or by the reviewer agent with a checked note (policy
// never counts), and sits after the cutoff — ledger_since itself
// included, but strictly after the last reset, a rejection or an
// undo, and the cooldown an undo starts. ask under N clean
// approvals, trial under 2N, auto from 2N. A zero cooldown is a
// value (phase 4, review round 3, F2): the undo still resets the
// bucket, but it starts no cooldown and CooldownEnd stays zero.
func Level(ds []Decision, b Bucket, p Policy, now time.Time) State {
	floor := Floor(b, p.Floors)
	if floor == "" && p.Threshold < 1 {
		floor = "ledger off"
	}
	if floor != "" {
		return State{Level: "ask", Need: p.Threshold, Floor: floor}
	}
	var lastReset, cooldownEnd time.Time
	for i := range ds {
		d := &ds[i]
		if !d.UndoneAt.IsZero() {
			if d.UndoneAt.After(lastReset) {
				lastReset = d.UndoneAt
			}
			// A zero cooldown is a value: no window is started,
			// CooldownEnd stays zero (phase 4, review round 3, F2).
			if p.Cooldown > 0 {
				if end := d.UndoneAt.Add(p.Cooldown); end.After(cooldownEnd) {
					cooldownEnd = end
				}
			}
		}
		if d.State == "rejected" && d.DecidedAt.After(lastReset) {
			lastReset = d.DecidedAt
		}
	}
	from := p.Since
	if lastReset.After(from) {
		from = lastReset
	}
	if cooldownEnd.After(from) {
		from = cooldownEnd
	}
	clean := 0
	for i := range ds {
		d := &ds[i]
		if d.State != "approved" || d.NoOp || !d.UndoneAt.IsZero() {
			continue
		}
		if d.DecidedAt.Before(p.Since) {
			continue
		}
		if !lastReset.IsZero() && !d.DecidedAt.After(lastReset) {
			continue
		}
		if !cooldownEnd.IsZero() && !d.DecidedAt.After(cooldownEnd) {
			continue
		}
		if now.Sub(d.DecidedAt) < p.CleanWindow {
			continue
		}
		if !d.LeftAt.IsZero() && d.LeftAt.Before(d.DecidedAt.Add(p.CleanWindow)) {
			continue
		}
		if d.DecidedBy != "user" && (p.Reviewer == "" || d.DecidedBy != p.Reviewer || d.Checked == "") {
			continue
		}
		clean++
	}
	level, need := "ask", p.Threshold
	switch {
	case clean >= 2*p.Threshold:
		level, need = "auto", 2*p.Threshold
	case clean >= p.Threshold:
		level, need = "trial", 2*p.Threshold
	}
	return State{
		Level: level, Clean: clean, Need: need,
		From: from, LastReset: lastReset, CooldownEnd: cooldownEnd,
	}
}
