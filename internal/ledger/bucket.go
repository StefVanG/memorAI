package ledger

import (
	"fmt"
	"strings"
)

// Bucket is one class of change the autonomy ledger counts (phase 4,
// task 1): the seven fields every proposal is classified into at
// proposal time. Two proposals with the same seven values belong to
// the same bucket, and the clean-approval count, the floors and the
// levels are all per bucket. The fields are:
//
//	Op           add | change | retract — what the proposal does to
//	             the base (a base is a current fact value or a current
//	             record/edge row).
//	Kind         fact:<kind> | note | decision | lesson | rule |
//	             edge:<relation> — what is proposed (design: spec §3).
//	Source       S1 | S2 | S3 — the proposal's source class.
//	Scope        global | repo.
//	RepoClass    the scope repo's role (an edge: <up role>><down role>),
//	             "-" for global, "unknown" when the registry has no
//	             role for the scope repo.
//	Sensitivity  normal | machine | protected — the target's trust:
//	             machine facts demote on a new machine, protected
//	             targets never auto (credentials, live config, ci).
//	Proposer     the proposer's class (ProposerClass), never its name.
type Bucket struct {
	Op          string
	Kind        string
	Source      string
	Scope       string
	RepoClass   string
	Sensitivity string
	Proposer    string
}

// Key joins the seven bucket fields with "|", in the struct's order:
// the key is the bucket's identity in the ledger (an entry that
// changes one field changes the key, and so the count).
func (b Bucket) Key() string {
	return strings.Join([]string{
		b.Op, b.Kind, b.Source, b.Scope, b.RepoClass, b.Sensitivity, b.Proposer,
	}, "|")
}

// ParseBucket returns the key's seven fields. A key with any other
// field count is an error: the bucket key is the ledger's identity,
// and a different count is a different layout, never a missing field
// to default.
func ParseBucket(key string) (Bucket, error) {
	parts := strings.Split(key, "|")
	if len(parts) != 7 {
		return Bucket{}, fmt.Errorf("memorai: ledger: bucket key %q has %d fields, want 7", key, len(parts))
	}
	return Bucket{
		Op:          parts[0],
		Kind:        parts[1],
		Source:      parts[2],
		Scope:       parts[3],
		RepoClass:   parts[4],
		Sensitivity: parts[5],
		Proposer:    parts[6],
	}, nil
}

// ProposerClass maps a proposer to the class the bucket records
// (phase 4, task 1): the names memorAI gives its own proposers join
// their class — mining, model, parser, probe and undo are the
// machine proposers — and every other proposer, including the
// reserved MCP names (mcp:<name>), is agent. The bucket records the
// class, not the name: the count is per class of change, and the
// proposer's trust lives in the source class and the decision rules.
func ProposerClass(proposer string) string {
	switch proposer {
	case "memorai-mining":
		return "mining"
	case "memorai-model":
		return "model"
	case "memorai-parser":
		return "parser"
	case "memorai-probe":
		return "probe"
	case "memorai-undo":
		return "undo"
	default:
		return "agent"
	}
}
