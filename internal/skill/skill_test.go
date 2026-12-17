// Package skill_test pins the SKILL.md text memorai connect installs
// (agent adoption design, Goal 1): the frontmatter holds only name
// and description (the tools refuse other keys), the body stays
// inside the harness limits, the table names every tool it tells
// the agent to call, and the preamble is embedded from
// recall.Preamble so the two cannot drift.
package skill_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/skill"
)

// frontmatter parses the block between the two --- lines of text
// into key: value pairs, stripping one pair of surrounding quotes
// from each value. It fails the test on a malformed block.
func frontmatter(t *testing.T, text string) map[string]string {
	t.Helper()
	if !strings.HasPrefix(text, "---\n") {
		t.Fatalf("text does not start with ---\\n: %q", text[:min(40, len(text))])
	}
	rest := text[len("---\n"):]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		t.Fatalf("no closing --- line")
	}
	keys := map[string]string{}
	for _, line := range strings.Split(rest[:end], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("frontmatter line %q is not key: value", line)
		}
		keys[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	return keys
}

// TestTextFrontmatterOnlyNameAndDescription: the frontmatter carries
// exactly the two keys the tools accept — name memorai and a
// description that names the situations the skill is for.
func TestTextFrontmatterOnlyNameAndDescription(t *testing.T) {
	keys := frontmatter(t, string(skill.Text()))
	if len(keys) != 2 {
		t.Fatalf("frontmatter has %d keys (%v), want exactly name and description", len(keys), keys)
	}
	if keys["name"] != "memorai" {
		t.Errorf("name = %q, want memorai", keys["name"])
	}
	desc := keys["description"]
	if desc == "" {
		t.Fatal("description is empty")
	}
	for _, want := range []string{"repo", "decision"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description has no %q: %s", want, desc)
		}
	}
}

// TestTextSize: the skill loads at the start of most repo tasks, so
// the body stays at most 60 lines and the whole text at most 4096
// bytes (agent adoption design, decided calls).
func TestTextSize(t *testing.T) {
	text := string(skill.Text())
	rest := text[len("---\n"):]
	body := rest[strings.Index(rest, "\n---\n")+len("\n---\n"):]
	if lines := strings.Split(strings.TrimRight(body, "\n"), "\n"); len(lines) > 60 {
		t.Errorf("body has %d lines, want at most 60", len(lines))
	}
	if len(text) > 4096 {
		t.Errorf("text is %d bytes, want at most 4096", len(text))
	}
}

// TestTextNamesEveryTool: every tool the table names must appear in
// the text — a tool that Tools() reports but the text never shows
// would be invisible to the reading agent.
func TestTextNamesEveryTool(t *testing.T) {
	text := string(skill.Text())
	for _, name := range skill.Tools() {
		if !strings.Contains(text, name) {
			t.Errorf("text has no %s", name)
		}
	}
}

// TestTextCarriesPreambleAndMarker: the text embeds recall.Preamble
// (the single source, so the two cannot drift) and the marker that
// lets connect recognise its own file; a foreign SKILL.md without
// the marker is not owned.
func TestTextCarriesPreambleAndMarker(t *testing.T) {
	text := string(skill.Text())
	if !strings.Contains(text, recall.Preamble) {
		t.Error("text does not carry recall.Preamble")
	}
	if !strings.Contains(text, skill.Marker) {
		t.Error("text does not carry the marker")
	}
	if !skill.Owned(skill.Text()) {
		t.Error("Owned(Text()) = false, want true")
	}
	if skill.Owned([]byte("---\nname: memorai\n---\nmine")) {
		t.Error("Owned of a foreign skill = true, want false")
	}
}

// TestPreambleToolsInSkill: every memorai_* name the preamble tells
// the agent to call must be in Tools() — a tool added to the
// preamble without the skill table fails here (lesson-887).
func TestPreambleToolsInSkill(t *testing.T) {
	tools := map[string]bool{}
	for _, n := range skill.Tools() {
		tools[n] = true
	}
	for _, name := range regexp.MustCompile(`memorai_[a-z_]+`).FindAllString(recall.Preamble, -1) {
		if !tools[name] {
			t.Errorf("preamble names %s, which Tools() does not report — add it to the skill table", name)
		}
	}
}
