package ledger

import "testing"

// TestBucketKeyRoundTrip: Key joins the seven bucket fields with "|",
// in the order op|kind|source|scope|repo_class|sensitivity|proposer,
// and ParseBucket returns the key's fields; a key with any other
// field count is an error (the bucket key is the ledger's identity,
// a different count is a different layout, never a missing field).
// ProposerClass maps memorAI's own proposers to their classes — the
// names that join the proposer's trust, nothing else — and every
// other proposer, including a reserved MCP name, is agent.
func TestBucketKeyRoundTrip(t *testing.T) {
	b := Bucket{
		Op: "add", Kind: "note", Source: "S3", Scope: "repo",
		RepoClass: "docs", Sensitivity: "normal", Proposer: "agent",
	}
	key := b.Key()
	if key != "add|note|S3|repo|docs|normal|agent" {
		t.Fatalf("Key() = %q, want the seven fields joined by |", key)
	}
	rt, err := ParseBucket(key)
	if err != nil {
		t.Fatalf("ParseBucket(%q): %v", key, err)
	}
	if rt != b {
		t.Fatalf("ParseBucket round trip = %+v, want %+v", rt, b)
	}
	if _, err := ParseBucket("add|note|S3|repo|docs|normal"); err == nil {
		t.Fatal("ParseBucket of a six-field key succeeded, want an error")
	}
	for in, want := range map[string]string{
		"memorai-mining": "mining",
		"memorai-model":  "model",
		"memorai-parser": "parser",
		"memorai-probe":  "probe",
		"memorai-undo":   "undo",
		"claude-code":    "agent",
		"mcp":            "agent",
		"user":           "agent",
		"policy":         "agent",
		"mcp:policy":     "agent",
	} {
		if got := ProposerClass(in); got != want {
			t.Errorf("ProposerClass(%q) = %q, want %q", in, got, want)
		}
	}
}
