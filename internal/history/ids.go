package history

import (
	"path/filepath"
	"regexp"
	"strings"
)

// fileUUID matches one UUID as written in a session file name:
// eight-four-four-four-twelve hex digits separated by dashes. The
// codex timestamp in a rollout name cannot match it, so the first
// match in the base name is the session (checked against every codex
// file on this machine, phase 1 task 5).
var fileUUID = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// IDFromPath gives the session id encoded in the file name at path
// for the named adapter, from the name alone — no content is read:
// the evidence resolver indexes every history by file name, because
// parsing them all takes ~15 s (phase 1, task 5). The patterns are
// the adapters' on-disk layouts (docs/history-formats.md):
//
//	claude-code: <id>.jsonl -> <id>; a subagent file
//	              <parent>/subagents/agent-<a>.jsonl -> <parent>/<a>,
//	              where <parent> is the directory above subagents —
//	              the same identity Parse derives from the contents
//	codex:       rollout-<ts>-<uuid>.jsonl[.zst] -> <uuid>; the
//	              session is the first UUID in the base name, so
//	              rollout-<ts>-<uuid>_<uuid>.jsonl.zst gives the
//	              first
//	qwen-code:   chats/<id>.jsonl -> <id>
//
// A name the adapter does not write, or that carries no id, gives
// ("", false); an unknown adapter name does too.
func IDFromPath(adapter, path string) (string, bool) {
	base := filepath.Base(path)
	dir := filepath.Base(filepath.Dir(path))
	switch adapter {
	case claudeAdapterName:
		if !strings.HasSuffix(base, ".jsonl") {
			return "", false
		}
		id := strings.TrimSuffix(base, ".jsonl")
		if id == "" {
			return "", false
		}
		if dir == "subagents" {
			// <parent>/subagents/agent-<a>.jsonl: the session is the
			// parent (the directory above subagents) and the file's
			// agent-<a> stem, as Parse composes them.
			if !strings.HasPrefix(id, "agent-") || id == "agent-" {
				return "", false
			}
			parent := filepath.Base(filepath.Dir(filepath.Dir(path)))
			if parent == "" || parent == "." {
				return "", false
			}
			return parent + "/" + id[len("agent-"):], true
		}
		return id, true
	case codexAdapterName:
		if !strings.HasPrefix(base, "rollout-") {
			return "", false
		}
		if !strings.HasSuffix(base, ".jsonl") && !strings.HasSuffix(base, ".jsonl.zst") {
			return "", false
		}
		m := fileUUID.FindString(base)
		if m == "" {
			return "", false
		}
		return m, true
	case qwenAdapterName:
		if dir != "chats" || !strings.HasSuffix(base, ".jsonl") {
			return "", false
		}
		id := strings.TrimSuffix(base, ".jsonl")
		if id == "" {
			return "", false
		}
		return id, true
	}
	return "", false
}
