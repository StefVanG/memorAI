// IDFromPath tests (phase 1, task 5): the session id encoded in a
// session file name must agree with the id the file's contents carry
// — the evidence resolver indexes every history by file name (a full
// parse takes ~15 s), so the name rule and the parser must not drift
// apart. The checked-in fixtures do not follow the real file naming
// (s1.jsonl holds a c8f1… session, rollout-a.jsonl has no UUID in
// its name), so TestIDFromPathMatchesParse copies each parseable
// fixture into a temp dir under the real naming pattern for its
// adapter, built from its parsed id, and compares both sides from
// the copy. A codex name carries the session as a UUID, so a
// fixture whose parsed id is not a UUID has no real name: its round
// trip is the synthetic two-UUID case instead.
package history

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestIDFromPathMatchesParse: over every fixture of the three
// adapters that parses, IDFromPath(copy) == Parse(copy).ID, where
// the copy sits at the adapter's real file name built from the
// parsed id.
func TestIDFromPathMatchesParse(t *testing.T) {
	cases := []struct {
		adapter string
		root    string
		// minHits bounds the coverage: the loop skips the negative
		// fixtures (they do not parse) and the codex fixtures whose
		// non-UUID id has no real name, so the test must still see
		// at least this many round trips per adapter.
		minHits int
	}{
		{claudeAdapterName, filepath.Join("testdata", "claude", "proj"), 4},
		{codexAdapterName, filepath.Join("testdata", "codex"), 0},
		{qwenAdapterName, filepath.Join("testdata", "qwen", "proj"), 1},
	}
	for _, tc := range cases {
		t.Run(tc.adapter, func(t *testing.T) {
			a, ok := ByName(tc.adapter)
			if !ok {
				t.Fatalf("no adapter %q", tc.adapter)
			}
			found, err := Discover(a, tc.root)
			if err != nil {
				t.Fatalf("Discover: %v", err)
			}
			if len(found.Sessions) == 0 {
				t.Fatalf("no session fixtures under %s", tc.root)
			}
			hits := 0
			for _, src := range found.Sessions {
				sess, err := a.Parse(src)
				if err != nil {
					continue // a negative fixture: it does not parse
				}
				dst, named := realName(t, tc.adapter, sess.ID, t.TempDir())
				if !named {
					t.Logf("skipping %s: the real naming cannot encode the parsed id %q", filepath.Base(src), sess.ID)
					continue
				}
				data, err := os.ReadFile(src)
				if err != nil {
					t.Fatalf("read %s: %v", src, err)
				}
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatalf("mkdir for %s: %v", dst, err)
				}
				if err := os.WriteFile(dst, data, 0o644); err != nil {
					t.Fatalf("write %s: %v", dst, err)
				}
				id, ok := IDFromPath(tc.adapter, dst)
				if !ok {
					t.Errorf("IDFromPath(%q) = false, want the parsed id %q", dst, sess.ID)
					continue
				}
				if id != sess.ID {
					t.Errorf("IDFromPath(%q) = %q, Parse().ID = %q", dst, id, sess.ID)
				}
				hits++
			}
			if hits < tc.minHits {
				t.Errorf("round-tripped %d fixtures, want at least %d", hits, tc.minHits)
			}
		})
	}
}

// realName is the temp path for the session with parsed id id under
// the adapter's real file naming (docs/history-formats.md), inside
// dir. It reports false when the naming cannot encode the id: a
// codex name carries the session as a UUID, so a non-UUID id has no
// real codex name (the synthetic two-UUID case covers that round
// trip).
func realName(t *testing.T, adapter, id, dir string) (string, bool) {
	t.Helper()
	switch adapter {
	case claudeAdapterName:
		if i := strings.Index(id, "/"); i >= 0 {
			// A subagent: <parent>/subagents/agent-<a>.jsonl.
			return filepath.Join(dir, id[:i], "subagents", "agent-"+id[i+1:]+".jsonl"), true
		}
		return filepath.Join(dir, id+".jsonl"), true
	case codexAdapterName:
		if !fileUUID.MatchString(id) {
			return "", false
		}
		return filepath.Join(dir, "rollout-2026-01-02T08:00:00.000Z-"+id+".jsonl"), true
	case qwenAdapterName:
		return filepath.Join(dir, "chats", id+".jsonl"), true
	}
	t.Fatalf("unknown adapter %q", adapter)
	return "", false
}

// TestIDFromPathCodexTwoUUIDs: the real codex naming also covers
// rollout-<ts>-<session-uuid>_<other-uuid>.jsonl.zst, and there the
// session is the first UUID in the name (checked against every codex
// file on this machine, phase 1 task 5). IDFromPath works on the
// name alone — both extensions — and agrees with the parser on a
// file whose contents carry the first UUID as the session id.
func TestIDFromPathCodexTwoUUIDs(t *testing.T) {
	u1 := "9f6a1b2c-3d4e-4f50-8162-738495a6b7c8" // the session
	u2 := "0e1d2c3b-4a59-4867-95f4-e3d2c1b0a9f8" // the other UUID
	dir := t.TempDir()
	for _, name := range []string{
		"rollout-2026-01-02T08:00:00.000Z-" + u1 + "_" + u2 + ".jsonl",
		"rollout-2026-01-02T08:00:00.000Z-" + u1 + "_" + u2 + ".jsonl.zst",
	} {
		p := filepath.Join(dir, name)
		id, ok := IDFromPath(codexAdapterName, p)
		if !ok || id != u1 {
			t.Errorf("IDFromPath(%q) = %q, %v; want %q (the first UUID)", name, id, ok, u1)
		}
	}
	// Against the parser: the contents carry u1 as the session id,
	// so the name rule and the parser agree on the same file.
	p := filepath.Join(dir, "rollout-2026-01-02T08:00:00.000Z-"+u1+"_"+u2+".jsonl")
	content := `{"timestamp":"2026-01-02T08:00:00.000Z","type":"session_meta","payload":{"id":"` + u1 +
		`","timestamp":"2026-01-02T08:00:00.000Z","cwd":"/tmp/proj","originator":"codex_cli","cli_version":"0.169.0","git":{"branch":"main"}}}` + "\n" +
		`{"timestamp":"2026-01-02T08:00:02.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}` + "\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	sess, err := Codex().Parse(p)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if sess.ID != u1 {
		t.Fatalf("Parse().ID = %q, want %q", sess.ID, u1)
	}
	id, ok := IDFromPath(codexAdapterName, p)
	if !ok || id != sess.ID {
		t.Errorf("IDFromPath = %q, %v; Parse().ID = %q", id, ok, sess.ID)
	}
}

// TestIDFromPathFalse: a name the adapter does not write, or that
// carries no id, gives no id.
func TestIDFromPathFalse(t *testing.T) {
	cases := []struct{ adapter, path string }{
		{codexAdapterName, "/r/rollout-a.jsonl"},          // no UUID in the name
		{codexAdapterName, "/r/rollout-a.jsonl.zst"},      // no UUID in the name
		{codexAdapterName, "/r/session.jsonl"},            // not a rollout name
		{qwenAdapterName, "/r/proj/q1.jsonl"},             // not under chats/
		{qwenAdapterName, "/r/chats/q1.json"},             // not a .jsonl name
		{claudeAdapterName, "/r/proj/x.json"},             // not a .jsonl name
		{claudeAdapterName, "/r/proj/.jsonl"},             // empty id
		{claudeAdapterName, "/r/proj/subagents/a1.jsonl"}, // not an agent-<a> file
		{"no-such-adapter", "/r/proj/x.jsonl"},            // unknown adapter
	}
	for _, tc := range cases {
		if id, ok := IDFromPath(tc.adapter, tc.path); ok {
			t.Errorf("IDFromPath(%q, %q) = %q, want no id", tc.adapter, tc.path, id)
		}
	}
}
