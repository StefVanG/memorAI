// Package skill builds the SKILL.md text memorai connect installs
// into each connected agent's user skills folder (agent adoption
// design, Goal 1): the agent matches the description against its
// task and loads the body when it fits, so it learns when to call
// memorAI without the user writing instruction files.
//
// The text and recall.Preamble share one source: Text() embeds the
// preamble as one paragraph, and the table is the single list of
// tools an agent should call unprompted — a new tool must be added
// to the table (lesson-887).
package skill

import (
	"strings"

	"github.com/StefVanG/memorai/internal/recall"
)

// Marker is the HTML comment line connect writes just below the
// frontmatter: how memorAI recognises a SKILL.md it wrote itself
// (Owned), so an upgrade knows it owns the file and an undo knows
// what to restore. The frontmatter is not the marker: the tools may
// rewrite it.
const Marker = "<!-- written by memorai connect: edits are replaced on the next connect -->"

// description is the frontmatter description: it decides when the
// harness loads the skill, so it names the situations (agent
// adoption design, Goal 1).
const description = "When to use memorAI: starting a task in a git repo; the user states a preference, decision or rule; before planning a change; after working out how code works; unsure what the user already decided."

// row is one line of the table the skill body renders: when to call
// the tool and what to pass.
type row struct {
	situation string
	tool      string
	pass      string
}

// table is the fixed row set (agent adoption design, Goal 1), in
// the order Tools() reports.
var table = []row{
	{"starting a task in a repo", "memorai_brief", "nothing; then call memorai_picture with the task's files"},
	{"unsure what the user already decided", "memorai_query", "the question"},
	{"starting a task in a repo, after brief", "memorai_picture", "the files the task names"},
	{"after working out how code works", "memorai_picture_update", "sections for the code you read; read = the files you read this session"},
	{"before planning a change", "memorai_impact", "target: the file you will change (path, or path#SETTING for one setting) or repo:path"},
	{"the user states a preference", "memorai_note", "the preference, said_by: user; your own observations said_by: agent"},
	{"the user states a decision", "memorai_decision", "the decision, said_by: user"},
	{"the user states a lesson", "memorai_lesson", "the lesson, said_by: user"},
	{"the user states a rule", "memorai_rule", "the rule, said_by: user"},
	{"looking for where a literal lives across repos", "memorai_find", "the literal"},
}

// Tools returns the table's tool names in table order: the single
// list of tools an agent should call unprompted. The status's
// "never" row and TestPreambleToolsInSkill read it.
func Tools() []string {
	out := make([]string, 0, len(table))
	for _, r := range table {
		out = append(out, r.tool)
	}
	return out
}

// Text returns the full SKILL.md: frontmatter (name and description
// only — the tools refuse other keys), the marker, the preamble
// paragraph (recall.Preamble, embedded so the two cannot drift) and
// the table. The body stays under the harness limits — at most 60
// lines, the whole text at most 4096 bytes — because the skill
// loads at the start of most repo tasks and must stay cheap.
func Text() []byte {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: memorai\n")
	b.WriteString("description: \"" + description + "\"\n")
	b.WriteString("---\n")
	b.WriteString(Marker)
	b.WriteString("\n")
	b.WriteString(recall.Preamble)
	b.WriteString("\n\n")
	b.WriteString("| situation | tool | what to pass |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, r := range table {
		b.WriteString("| " + r.situation + " | " + r.tool + " | " + r.pass + " |\n")
	}
	b.WriteString("\n")
	b.WriteString("Picture sections orient you, they are never evidence: re-read the stale files they name before relying on them.\n")
	return []byte(b.String())
}

// Owned reports whether b is a SKILL.md memorAI wrote: it carries
// the marker. A SKILL.md without it belongs to the user or the tool,
// and connect refuses to touch it.
func Owned(b []byte) bool {
	return strings.Contains(string(b), Marker)
}
