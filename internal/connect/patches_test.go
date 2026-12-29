// patches_test.go: the building blocks for the tools yet to be
// connected — the JSON entry patch (a tool's MCP registration in its
// JSON config file) and the marked TOML block (a tool's TOML config).
// Both must keep the user's own content byte-identical, be idempotent,
// and reverse exactly: unpatch(patch(x)) is x.
package connect

import (
	"strings"
	"testing"
)

// memoraiMCPValue is the entry the JSON entry patch writes under
// mcp.servers.memorai, the shape the first tool of the next task
// registers.
func memoraiMCPValue(command string) jval {
	return &jobj{pairs: []jkv{
		{key: "type", v: jstr{s: "local"}},
		{key: "command", v: &jarr{items: []jval{jstr{s: command}, jstr{s: "mcp"}}}},
	}}
}

// TestJSONEntryPatch (v1 plan D1, task 1): the entry patch sets the
// value at the path, creating missing parent objects; it keeps the
// user's other entries byte-identical, is idempotent, replaces a
// stale entry, unpatch gives back the original bytes, and a node on
// the path that is not an object is refused with the file named.
func TestJSONEntryPatch(t *testing.T) {
	const file = "opencode.json"
	path := []string{"mcp", "servers", "memorai"}
	patch, unpatch := jsonEntryPatch(file, path,
		func() jval { return memoraiMCPValue("/opt/memorai/memorai") })

	t.Run("empty file", func(t *testing.T) {
		got, err := patch(nil)
		if err != nil {
			t.Fatalf("patch(nil): %v", err)
		}
		want := `{
  "mcp": {
    "servers": {
      "memorai": {
        "type": "local",
        "command": [
          "/opt/memorai/memorai",
          "mcp"
        ]
      }
    }
  }
}
`
		if string(got) != want {
			t.Fatalf("patch(nil) =\n%s\nwant\n%s", got, want)
		}
	})

	const fixture = `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "context7": {
        "type": "remote",
        "url": "https://context7.com/mcp"
      }
    }
  },
  "theme": "dark"
}
`
	const patched = `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "context7": {
        "type": "remote",
        "url": "https://context7.com/mcp"
      },
      "memorai": {
        "type": "local",
        "command": [
          "/opt/memorai/memorai",
          "mcp"
        ]
      }
    }
  },
  "theme": "dark"
}
`

	t.Run("other servers kept byte-identical", func(t *testing.T) {
		got, err := patch([]byte(fixture))
		if err != nil {
			t.Fatalf("patch: %v", err)
		}
		if string(got) != patched {
			t.Fatalf("patch =\n%s\nwant the entry added, everything else byte-identical:\n%s", got, patched)
		}
	})

	t.Run("second patch is idempotent", func(t *testing.T) {
		first, err := patch([]byte(fixture))
		if err != nil {
			t.Fatalf("patch: %v", err)
		}
		second, err := patch(first)
		if err != nil {
			t.Fatalf("second patch: %v", err)
		}
		if string(second) != string(first) {
			t.Fatalf("second patch =\n%s\nwant the first patch's bytes unchanged:\n%s", second, first)
		}
	})

	t.Run("an existing different entry is left alone", func(t *testing.T) {
		// Codex D1 review: an entry already there — an older one, or
		// one the user configured with their own options — is never
		// replaced: the user's options would be lost and the undo
		// could not give them back. Its unpatch leaves it too.
		other := strings.Replace(patched, "/opt/memorai/memorai", "/old/memorai", 1)
		got, err := patch([]byte(other))
		if err != nil {
			t.Fatalf("patch: %v", err)
		}
		if string(got) != other {
			t.Fatalf("patch =\n%s\nwant the existing entry left alone:\n%s", got, other)
		}
		back, err := unpatch([]byte(other))
		if err != nil {
			t.Fatalf("unpatch: %v", err)
		}
		if string(back) != other {
			t.Fatalf("unpatch removed an entry the patch did not write:\n%s", back)
		}
	})

	t.Run("unpatch removes the parents it emptied", func(t *testing.T) {
		// A config without any mcp key: patch creates mcp.servers,
		// unpatch must take them away again, byte for byte.
		orig := "{\n  \"model\": \"omlx/m\"\n}\n"
		p, err := patch([]byte(orig))
		if err != nil {
			t.Fatalf("patch: %v", err)
		}
		back, err := unpatch(p)
		if err != nil {
			t.Fatalf("unpatch: %v", err)
		}
		if string(back) != orig {
			t.Fatalf("unpatch(patch(x)) =\n%s\nwant the original bytes:\n%s", back, orig)
		}
	})
	t.Run("unpatch gives back the original bytes", func(t *testing.T) {
		got, err := patch([]byte(fixture))
		if err != nil {
			t.Fatalf("patch: %v", err)
		}
		back, err := unpatch(got)
		if err != nil {
			t.Fatalf("unpatch: %v", err)
		}
		if string(back) != fixture {
			t.Fatalf("unpatch =\n%s\nwant the original bytes:\n%s", back, fixture)
		}
		// A file without the entry is left exactly as it is.
		plain, err := unpatch([]byte(fixture))
		if err != nil {
			t.Fatalf("unpatch (no entry): %v", err)
		}
		if string(plain) != fixture {
			t.Fatalf("unpatch (no entry) =\n%s\nwant the input unchanged:\n%s", plain, fixture)
		}
	})

	t.Run("a non-object on the path is refused", func(t *testing.T) {
		got, err := patch([]byte("{\n  \"mcp\": 5\n}\n"))
		if err == nil {
			t.Fatalf("patch =\n%s\nwant an error: \"mcp\" is not an object", got)
		}
		if !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), "mcp") {
			t.Fatalf("error = %q, want the file and the key named", err)
		}
	})
}

// TestTOMLBlockPatch (v1 plan D1, task 1): the marked block is
// appended (one blank line before it for a file that ends with a
// newline), replaces an existing marked block in place, keeps
// everything outside the markers byte-identical, reverses exactly —
// unpatch(patch(x)) is x — and a begin marker without an end marker
// is an error naming the file.
func TestTOMLBlockPatch(t *testing.T) {
	const file = "hooks.toml"
	const begin = "# memorai:begin (written by memorai connect; memorai connect --undo removes it)"
	const end = "# memorai:end"
	const block = `[[hooks]]
name = "memorai"
type = "session_start"
command = "/opt/memorai/memorai session-start --client mistral-vibe --format vibe"`
	patch, unpatch := tomlBlockPatch(file, block)
	marked := begin + "\n" + block + "\n" + end

	t.Run("empty file", func(t *testing.T) {
		got, err := patch(nil)
		if err != nil {
			t.Fatalf("patch(nil): %v", err)
		}
		if string(got) != marked+"\n" {
			t.Fatalf("patch(nil) =\n%s\nwant\n%s\n", got, marked)
		}
	})

	const fixture = `# my local vibe config
[other]
key = "value"

[[hooks]]
name = "mymarkdown"
type = "post_tool_use"
command = "echo hi"
`
	t.Run("user content kept byte-identical around the block", func(t *testing.T) {
		got, err := patch([]byte(fixture))
		if err != nil {
			t.Fatalf("patch: %v", err)
		}
		want := fixture + "\n" + marked + "\n"
		if string(got) != want {
			t.Fatalf("patch =\n%s\nwant the block appended after one blank line, the user's file byte-identical before it:\n%s", got, want)
		}
	})

	t.Run("a re-patch replaces the block, one block stays", func(t *testing.T) {
		first, err := patch([]byte(fixture))
		if err != nil {
			t.Fatalf("patch: %v", err)
		}
		other := "type = \"session_start\"\nname = \"memorai-v2\""
		patch2, _ := tomlBlockPatch(file, other)
		got, err := patch2(first)
		if err != nil {
			t.Fatalf("re-patch: %v", err)
		}
		if n := strings.Count(string(got), begin); n != 1 {
			t.Fatalf("re-patch has %d begin markers, want 1:\n%s", n, got)
		}
		want := fixture + "\n" + begin + "\n" + other + "\n" + end + "\n"
		if string(got) != want {
			t.Fatalf("re-patch =\n%s\nwant the block replaced in place:\n%s", got, want)
		}
	})

	t.Run("unpatch(patch(x)) is x", func(t *testing.T) {
		cases := []string{
			"",
			"no trailing newline",
			"trailing newline\n",
			fixture,
		}
		for _, x := range cases {
			p, err := patch([]byte(x))
			if err != nil {
				t.Fatalf("patch(%q): %v", x, err)
			}
			back, err := unpatch(p)
			if err != nil {
				t.Fatalf("unpatch: %v", err)
			}
			if string(back) != x {
				t.Fatalf("unpatch(patch(%q)) =\n%q\nwant the original bytes:\n%q", x, back, x)
			}
		}
	})

	t.Run("a begin marker without an end marker is an error", func(t *testing.T) {
		half := fixture + "\n" + begin + "\n" + block + "\n"
		if _, err := patch([]byte(half)); err == nil || !strings.Contains(err.Error(), file) {
			t.Fatalf("patch = %v, want an error naming the file", err)
		}
		if _, err := unpatch([]byte(half)); err == nil || !strings.Contains(err.Error(), file) {
			t.Fatalf("unpatch = %v, want an error naming the file", err)
		}
	})

	t.Run("a file without the block is unchanged", func(t *testing.T) {
		back, err := unpatch([]byte(fixture))
		if err != nil {
			t.Fatalf("unpatch: %v", err)
		}
		if string(back) != fixture {
			t.Fatalf("unpatch =\n%s\nwant the input unchanged:\n%s", back, fixture)
		}
	})
}

// TestVibeRegisteredInlineComment (Codex D1 review): a name line with
// a trailing comment is still memorai's table.
func TestVibeRegisteredInlineComment(t *testing.T) {
	data := []byte("[[mcp_servers]] # mine\nname = \"memorai\" # memory\ntransport = \"stdio\"\n")
	if !vibeMCPRegistered(data) {
		t.Errorf("a commented memorai table is not recognised")
	}
}

// TestTOMLBlockFindsLineStartMarker (Codex D1 review): a mention of
// the begin marker inside a line does not hide the real block later
// in the file — the patch replaces it instead of appending a second.
func TestTOMLBlockFindsLineStartMarker(t *testing.T) {
	const begin = "# memorai:begin (written by memorai connect; memorai connect --undo removes it)"
	patch, _ := tomlBlockPatch("hooks.toml", "new = 1")
	in := "x = \"see " + begin + "\"\n\n" + begin + "\nold = 1\n# memorai:end\n"
	out, err := patch([]byte(in))
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if strings.Count(string(out), "\n"+begin+"\n") != 1 || !strings.Contains(string(out), "new = 1") || strings.Contains(string(out), "old = 1") {
		t.Errorf("patch did not replace the real block:\n%s", out)
	}
}

// TestTOMLBasicStringControlChars (Codex D1 review): a control
// character in a path is escaped, so the TOML still parses.
func TestTOMLBasicStringControlChars(t *testing.T) {
	if got := tomlBasicString("a\nb\tc\"d\\e"); got != `a\nb\tc\"d\\e` {
		t.Errorf("tomlBasicString = %q", got)
	}
}
