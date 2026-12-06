// The pass-2 pre-filter, windows, prompt and strict parser
// (phase 3, task 2): the interactive sessions' user turns and the
// agent turns that carry a marker become bounded, secret-cleaned
// windows; the model's answer is parsed back into a summary and
// items, every citation checked against the window's own lines.
// Everything here is pure: no model call, no database, no world read.
package mining

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/secrets"
)

// preFilterSession is the session the pre-filter tests run over: one
// user turn, one agent turn without a marker, one with, one meta, one
// tool call, one tool result, one summary and a second user turn,
// then a third agent turn that carries a marker in upper case.
func preFilterSession() history.Session {
	return history.Session{
		Adapter: "claude-code", ID: "pass2", Origin: history.Interactive,
		Turns: []history.Turn{
			{Line: 1, Kind: history.User, Text: "please refactor the parser"},
			{Line: 2, Kind: history.Assistant, Text: "I looked at it; it is fine as it is."},
			{Line: 3, Kind: history.Assistant, Text: "we decided to keep it as is."},
			{Line: 4, Kind: history.Meta, Text: "<system-reminder>we decided earlier</system-reminder>"},
			{Line: 5, Kind: history.ToolCall, Tool: "Read"},
			{Line: 6, Kind: history.ToolResult, IsError: true},
			{Line: 7, Kind: history.Summary, Text: "The user decided to keep the parser."},
			{Line: 8, Kind: history.User, Text: "ok, good"},
			{Line: 9, Kind: history.Assistant, Text: "IT WAS FIXED BY a config flag."},
		},
	}
}

// TestBuildWindowsPreFilter: every user turn is in; an agent turn is
// in only when it carries a marker (case-insensitive); meta, tool and
// summary turns are never in; a delegated session gives no windows at
// all.
func TestBuildWindowsPreFilter(t *testing.T) {
	s := preFilterSession()
	markers := []string{"decided", "fixed by"}

	ws, dropped := BuildWindows(s, markers, 24000)
	if len(ws) != 1 {
		t.Fatalf("windows = %d, want 1: %+v", len(ws), ws)
	}
	if want := []int{1, 3, 8, 9}; !reflect.DeepEqual(ws[0].Lines, want) {
		t.Errorf("Lines = %v, want %v", ws[0].Lines, want)
	}
	text := ws[0].Text
	for _, want := range []string{
		"[L1] user: please refactor the parser",
		"[L3] agent: we decided to keep it as is.",
		"[L8] user: ok, good",
		"[L9] agent: IT WAS FIXED BY a config flag.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("window text does not carry %q:\n%s", want, text)
		}
	}
	for _, absent := range []string{
		"it is fine as it is", // agent turn without a marker
		"earlier",             // meta turn with a marker
		"keep the parser",     // summary turn with a marker
		"Read",                // tool call
	} {
		if strings.Contains(text, absent) {
			t.Errorf("window text carries %q, want it absent:\n%s", absent, text)
		}
	}
	if dropped != (secrets.Dropped{}) {
		t.Errorf("Dropped = %+v, want zero (the session carries no secret)", dropped)
	}

	// A delegated session's "user" turns were written by a program:
	// no windows, no cleaning counts.
	d := s
	d.Origin = history.Delegated
	ws, dropped = BuildWindows(d, markers, 24000)
	if len(ws) != 0 {
		t.Errorf("delegated windows = %d, want 0: %+v", len(ws), ws)
	}
	if dropped != (secrets.Dropped{}) {
		t.Errorf("delegated Dropped = %+v, want zero", dropped)
	}
}

// TestBuildWindowsSplitAndCap: three turns over a small maxChars give
// two windows split between turns, with Lines correct; a 3000-char
// user turn is capped at 2000 and ends in " [cut]".
func TestBuildWindowsSplitAndCap(t *testing.T) {
	s := history.Session{
		Adapter: "claude-code", ID: "pass2", Origin: history.Interactive,
		Turns: []history.Turn{
			{Line: 1, Kind: history.User, Text: "please fix the login bug"},
			{Line: 2, Kind: history.Assistant, Text: "we decided to use sqlite"},
			{Line: 3, Kind: history.User, Text: "thanks, do it"},
		},
	}
	ws, _ := BuildWindows(s, []string{"decided"}, 70)
	if len(ws) != 2 {
		t.Fatalf("windows = %d, want 2 (a split between turns): %+v", len(ws), ws)
	}
	if want := "[L1] user: please fix the login bug"; ws[0].Text != want {
		t.Errorf("window 1 text = %q, want %q", ws[0].Text, want)
	}
	if want := []int{1}; !reflect.DeepEqual(ws[0].Lines, want) {
		t.Errorf("window 1 Lines = %v, want %v", ws[0].Lines, want)
	}
	if want := "[L2] agent: we decided to use sqlite\n\n[L3] user: thanks, do it"; ws[1].Text != want {
		t.Errorf("window 2 text = %q, want %q", ws[1].Text, want)
	}
	if want := []int{2, 3}; !reflect.DeepEqual(ws[1].Lines, want) {
		t.Errorf("window 2 Lines = %v, want %v", ws[1].Lines, want)
	}

	// A 3000-char user turn is capped at 2000 at a word boundary and
	// marked; the rendered line stays inside the window cap.
	long := history.Session{
		Adapter: "claude-code", ID: "pass2", Origin: history.Interactive,
		Turns: []history.Turn{
			{Line: 1, Kind: history.User, Text: strings.Repeat("word ", 600)},
		},
	}
	ws, _ = BuildWindows(long, nil, 24000)
	if len(ws) != 1 {
		t.Fatalf("long-turn windows = %d, want 1: %+v", len(ws), ws)
	}
	if len(ws[0].Text) > 5+6+2000 {
		t.Errorf("long-turn window is %d chars, want at most 2011", len(ws[0].Text))
	}
	if !strings.HasSuffix(ws[0].Text, " [cut]") {
		t.Errorf("long turn does not end in %q: %q...", " [cut]", ws[0].Text[:40])
	}
}

// TestBuildWindowsCleansSecrets (design §8): a canary built at
// runtime in a user turn is absent from every window, replaced by the
// dropped marker, and counted.
func TestBuildWindowsCleansSecrets(t *testing.T) {
	// The canary is built at runtime (the repo goes public): an
	// OpenAI-style key the certain patterns catch.
	const scheme = "sk-"
	canary := scheme + strings.Repeat("aB3x", 7)
	if !secrets.Contains(canary) {
		t.Fatalf("test canary is not caught by the secret patterns")
	}
	s := history.Session{
		Adapter: "claude-code", ID: "pass2", Origin: history.Interactive,
		Turns: []history.Turn{
			{Line: 1, Kind: history.User, Text: "the key is " + canary + " and the rest is fine"},
			{Line: 2, Kind: history.User, Text: "thanks, ship it"},
		},
	}
	ws, dropped := BuildWindows(s, nil, 24000)
	if len(ws) != 1 {
		t.Fatalf("windows = %d, want 1: %+v", len(ws), ws)
	}
	for _, w := range ws {
		if strings.Contains(w.Text, canary) {
			t.Errorf("window carries the canary:\n%s", w.Text)
		}
	}
	if !strings.Contains(ws[0].Text, "[dropped]") {
		t.Errorf("window does not carry the dropped marker:\n%s", ws[0].Text)
	}
	if want := (secrets.Dropped{Certain: 1}); dropped != want {
		t.Errorf("Dropped = %+v, want %+v", dropped, want)
	}
}

// promptWindow is the window the parser tests run over: four lines,
// two of them user lines.
func promptWindow() Window {
	return Window{
		Lines: []int{1, 2, 3, 4},
		Text:  "[L1] user: alpha\n\n[L2] agent: beta\n\n[L3] user: gamma\n\n[L4] agent: delta",
	}
}

// TestParseResultStrict: a fenced object with leading prose is
// decoded; a citation outside the window drops the item as
// bad_citation; an unknown kind is dropped; reason_stated:false
// blanks the reason; 9 valid items are cut to 8; non-JSON and an
// empty summary give an error naming nothing from the model.
func TestParseResultStrict(t *testing.T) {
	w := promptWindow()

	longText := strings.Repeat("lorem ", 100) // 600 chars: over the 400 cap
	var extra strings.Builder
	for i := 1; i <= 9; i++ {
		if i > 1 {
			extra.WriteString(",\n    ")
		}
		extra.WriteString(`{"kind":"decision","text":"item ` + strconv.Itoa(i) + `","lines":[4]}`)
	}
	obj := `{"summary": "The user wanted a parser fix and chose sqlite",
 "summary_lines": [1, 9, 2],
 "items": [
    {"kind": "decision", "text": "` + longText + `", "reason": "it is local", "reason_stated": true, "lines": [1]},
    {"kind": "lesson", "text": "tried the cache first", "outcome": "it failed because of the key format", "lines": [2]},
    {"kind": "note", "text": "prefers quiet reports", "reason": "because it was faster", "reason_stated": false, "lines": [3]},
    {"kind": "todo", "text": "misc", "lines": [1]},
    {"kind": "lesson", "text": "tried the fork", "outcome": "it failed", "lines": [5]},
    ` + extra.String() + `
  ]}`
	raw := "Here is what I found:\n```json\n" + obj + "\n```\ndone\n"

	res, inv, _, err := ParseResult(raw, w)
	if err != nil {
		t.Fatalf("ParseResult: %v", err)
	}
	if want := "The user wanted a parser fix and chose sqlite"; res.Summary != want {
		t.Errorf("Summary = %q, want %q", res.Summary, want)
	}
	if want := []int{1, 2}; !reflect.DeepEqual(res.SummaryLines, want) {
		t.Errorf("SummaryLines = %v, want %v (9 is outside the window)", res.SummaryLines, want)
	}
	if !res.Cited {
		t.Errorf("Cited = false, want true (the model cited lines 1 and 2)")
	}
	if len(res.Items) != 8 {
		t.Errorf("Items = %d, want 8 (at most)", len(res.Items))
	}
	if want := (Invalid{"bad_kind": 1, "bad_citation": 1}); !reflect.DeepEqual(inv, want) {
		t.Errorf("Invalid = %v, want %v", inv, want)
	}
	if len(res.Items) >= 3 {
		if got := res.Items[0]; got.Kind != "decision" || got.Reason != "it is local" ||
			!got.ReasonStated || !reflect.DeepEqual(got.Lines, []int{1}) || len(got.Text) > 400 {
			t.Errorf("item 0 = %+v, want the decision with its stated reason, lines [1] and text cut to 400", got)
		}
		if got := res.Items[2]; got.Kind != "note" || got.Reason != "" {
			t.Errorf("item 2 = %+v, want the note with an empty reason (reason_stated false)", got)
		}
	}
	if len(res.Items) == 8 && res.Items[7].Text != "item 5" {
		t.Errorf("item 8 = %q, want item 5 (the 9 valid items cut to 8)", res.Items[7].Text)
	}

	// A summary that cites no line in the window falls back to the
	// window's first user line, and the result says it is not cited.
	raw2 := `{"summary": "They chose sqlite", "summary_lines": [9, 8], "items": []}`
	res, _, _, err = ParseResult(raw2, w)
	if err != nil {
		t.Fatalf("ParseResult (fallback): %v", err)
	}
	if want := []int{1}; !reflect.DeepEqual(res.SummaryLines, want) {
		t.Errorf("SummaryLines = %v, want %v (the window's first user line)", res.SummaryLines, want)
	}
	if res.Cited {
		t.Errorf("Cited = true, want false (the fallback is not a model citation)")
	}

	// A 800-char summary is cut to 600.
	longSummary := `{"summary": "` + strings.Repeat("word ", 160) + `", "summary_lines": [1], "items": []}`
	res, _, _, err = ParseResult(longSummary, w)
	if err != nil {
		t.Fatalf("ParseResult (long summary): %v", err)
	}
	if len(res.Summary) > 600 {
		t.Errorf("Summary is %d chars, want at most 600", len(res.Summary))
	}

	for name, raw := range map[string]string{
		"non-JSON": "no json here at all",
		"unclosed": `{"summary": "x"`,
	} {
		_, _, _, err := ParseResult(raw, w)
		if err == nil || err.Error() != "unparseable model output" {
			t.Errorf("ParseResult(%s) err = %v, want unparseable model output", name, err)
		}
	}
	for name, raw := range map[string]string{
		// A balanced object with no summary: parseable, but empty.
		"blank summary": `{"summary": "   ", "summary_lines": [1], "items": []}`,
		"empty object":  `{}`,
	} {
		_, _, _, err := ParseResult(raw, w)
		if err == nil || err.Error() != "empty summary" {
			t.Errorf("ParseResult(%s) err = %v, want empty summary", name, err)
		}
	}
}

// TestParseMerge: the merge answer follows the same JSON rules, and
// the merged lines are checked against the windows' lines.
func TestParseMerge(t *testing.T) {
	allLines := []int{1, 2, 3}
	raw := "Summary:\n```json\n{\"summary\": \"They tried the cache and chose sqlite\", \"summary_lines\": [1, 9]}\n```\n"
	s, sl, cited, _, err := ParseMerge(raw, allLines)
	if err != nil {
		t.Fatalf("ParseMerge: %v", err)
	}
	if want := "They tried the cache and chose sqlite"; s != want {
		t.Errorf("summary = %q, want %q", s, want)
	}
	if want := []int{1}; !reflect.DeepEqual(sl, want) {
		t.Errorf("lines = %v, want %v (9 is outside the windows)", sl, want)
	}
	if !cited {
		t.Errorf("cited = false, want true (the model cited line 1)")
	}

	// No usable line: the windows' first line, not cited.
	s, sl, cited, _, err = ParseMerge(`{"summary": "x", "summary_lines": [9]}`, allLines)
	if err != nil {
		t.Fatalf("ParseMerge (fallback): %v", err)
	}
	if want := []int{1}; !reflect.DeepEqual(sl, want) {
		t.Errorf("lines = %v, want %v (the windows' first line)", sl, want)
	}
	if cited {
		t.Errorf("cited = true, want false (the fallback line is not a citation)")
	}

	_, _, _, _, err = ParseMerge("no json here", allLines)
	if err == nil || err.Error() != "unparseable model output" {
		t.Errorf("ParseMerge (non-JSON) err = %v, want unparseable model output", err)
	}
	for name, raw := range map[string]string{
		"blank summary": `{"summary": "  ", "summary_lines": [1]}`,
		"empty object":  `{}`,
	} {
		_, _, _, _, err := ParseMerge(raw, allLines)
		if err == nil || err.Error() != "empty summary" {
			t.Errorf("ParseMerge(%s) err = %v, want empty summary", name, err)
		}
	}
}

// TestParseResultNoCitation (finding 12): a summary with no usable
// line from the model still gets the fallback line (the window's
// first user line), but the result says it is not cited; a line the
// model actually gave and that is in the window is cited.
func TestParseResultNoCitation(t *testing.T) {
	w := promptWindow()

	raw := `{"summary": "They chose sqlite", "summary_lines": [9, 8], "items": []}`
	res, _, _, err := ParseResult(raw, w)
	if err != nil {
		t.Fatalf("ParseResult: %v", err)
	}
	if want := []int{1}; !reflect.DeepEqual(res.SummaryLines, want) {
		t.Errorf("SummaryLines = %v, want %v (the fallback, the first user line)", res.SummaryLines, want)
	}
	if res.Cited {
		t.Errorf("Cited = true, want false (no line the model gave is in the window)")
	}

	// An empty line list is the same case: fallback, not cited.
	res, _, _, err = ParseResult(`{"summary": "They chose sqlite", "summary_lines": [], "items": []}`, w)
	if err != nil {
		t.Fatalf("ParseResult (empty lines): %v", err)
	}
	if want := []int{1}; !reflect.DeepEqual(res.SummaryLines, want) {
		t.Errorf("SummaryLines = %v, want %v (the fallback)", res.SummaryLines, want)
	}
	if res.Cited {
		t.Errorf("Cited = true, want false (no line list at all)")
	}

	// A line the model gave that is in the window: cited.
	res, _, _, err = ParseResult(`{"summary": "They chose sqlite", "summary_lines": [3], "items": []}`, w)
	if err != nil {
		t.Fatalf("ParseResult (cited): %v", err)
	}
	if want := []int{3}; !reflect.DeepEqual(res.SummaryLines, want) {
		t.Errorf("SummaryLines = %v, want %v", res.SummaryLines, want)
	}
	if !res.Cited {
		t.Errorf("Cited = false, want true (the model cited line 3)")
	}
}

// TestParseMergeNoCitation (finding 12): the merge answer follows
// the same rule — no usable line keeps the fallback (the windows'
// first line) and says not cited; a usable line is cited.
func TestParseMergeNoCitation(t *testing.T) {
	allLines := []int{1, 2, 3}

	s, sl, cited, _, err := ParseMerge(`{"summary": "They chose sqlite", "summary_lines": [9]}`, allLines)
	if err != nil {
		t.Fatalf("ParseMerge: %v", err)
	}
	if s == "" {
		t.Errorf("summary is empty, want the model's summary")
	}
	if want := []int{1}; !reflect.DeepEqual(sl, want) {
		t.Errorf("lines = %v, want %v (the fallback, the windows' first line)", sl, want)
	}
	if cited {
		t.Errorf("cited = true, want false (no line the model gave is in the windows)")
	}

	s, sl, cited, _, err = ParseMerge(`{"summary": "They chose sqlite", "summary_lines": [2]}`, allLines)
	if err != nil {
		t.Fatalf("ParseMerge (cited): %v", err)
	}
	if want := []int{2}; !reflect.DeepEqual(sl, want) {
		t.Errorf("lines = %v, want %v", sl, want)
	}
	if !cited {
		t.Errorf("cited = false, want true (the model cited line 2)")
	}
}

// TestFirstUserLineMultiDigit: the first user turn's line number
// survives with any digit count — [L5], [L12] and [L123] give 5, 12
// and 123 (the old slice dropped the last digit: 0, 1, 12).
func TestFirstUserLineMultiDigit(t *testing.T) {
	for text, want := range map[string]int{
		"[L5] user: a turn":                      5,
		"[L12] user: a turn":                     12,
		"[L123] user: a turn":                    123,
		"[L1] agent: beta\n\n[L12] user: a turn": 12,
	} {
		if got := firstUserLine(text); got != want {
			t.Errorf("firstUserLine(%q) = %d, want %d", text, got, want)
		}
	}
	if got := firstUserLine("[L1] agent: beta\n\n[L2] agent: gamma"); got != 0 {
		t.Errorf("firstUserLine(agent-only window) = %d, want 0", got)
	}
}

// TestParseResultStringLineNumbers (phase 3, fixes G): Qwen3.8
// instruct answered a real chat with summary_lines written as
// strings instead of numbers, and the typed decode lost the whole
// answer. Every element that names a whole line is accepted — a
// whole JSON number, a string holding a whole number, a string in
// the L<n> or [L<n>] tag form — the rest is dropped, never an error;
// a field that is not an array is one element.
func TestParseResultStringLineNumbers(t *testing.T) {
	w := Window{
		Lines: []int{1, 3, 5, 7},
		Text:  "[L1] user: alpha\n\n[L3] user: beta\n\n[L5] agent: gamma\n\n[L7] user: delta",
	}
	raw := `{"summary": "They chose sqlite", "summary_lines": ["3", "L5", "[L7]"],
 "items": [{"kind": "decision", "text": "keep sqlite", "lines": ["5"]}]}`
	res, inv, _, err := ParseResult(raw, w)
	if err != nil {
		t.Fatalf("ParseResult: %v", err)
	}
	if want := []int{3, 5, 7}; !reflect.DeepEqual(res.SummaryLines, want) {
		t.Errorf("SummaryLines = %v, want %v (strings and tags resolved)", res.SummaryLines, want)
	}
	if len(res.Items) != 1 {
		t.Fatalf("Items = %d, want 1: %+v", len(res.Items), res.Items)
	}
	if want := []int{5}; !reflect.DeepEqual(res.Items[0].Lines, want) {
		t.Errorf("item lines = %v, want %v (a string element kept)", res.Items[0].Lines, want)
	}
	if len(inv) != 0 {
		t.Errorf("Invalid = %v, want empty (every line resolved)", inv)
	}

	// Mixed elements: the ones that name no whole line are dropped,
	// never an error — the answer survives.
	pw := promptWindow()
	res, inv, _, err = ParseResult(
		`{"summary": "They chose sqlite", "summary_lines": [3, "x", 4.5, null, "L4"], "items": []}`, pw)
	if err != nil {
		t.Fatalf("ParseResult (mixed): %v", err)
	}
	if want := []int{3, 4}; !reflect.DeepEqual(res.SummaryLines, want) {
		t.Errorf("SummaryLines = %v, want %v (x, 4.5 and null dropped)", res.SummaryLines, want)
	}
	if len(inv) != 0 {
		t.Errorf("Invalid = %v, want empty", inv)
	}

	// A field that is not an array is one element.
	res, inv, _, err = ParseResult(
		`{"summary": "They chose sqlite", "summary_lines": [1], "items": [{"kind": "note", "text": "prefers sqlite", "lines": "L5"}]}`, w)
	if err != nil {
		t.Fatalf("ParseResult (non-array): %v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("Items = %d, want 1: %+v", len(res.Items), res.Items)
	}
	if want := []int{5}; !reflect.DeepEqual(res.Items[0].Lines, want) {
		t.Errorf("item lines = %v, want %v (a bare tag is one element)", res.Items[0].Lines, want)
	}
	if len(inv) != 0 {
		t.Errorf("Invalid = %v, want empty", inv)
	}

	// Nothing else is loosened: the other fields keep their types,
	// and a wrong type there still fails the decode.
	for name, raw := range map[string]string{
		"number kind":   `{"summary": "x", "summary_lines": [1], "items": [{"kind": 3, "text": "t", "lines": [1]}]}`,
		"string stated": `{"summary": "x", "summary_lines": [1], "items": [{"kind": "note", "text": "t", "reason_stated": "yes", "lines": [1]}]}`,
	} {
		_, _, _, err := ParseResult(raw, pw)
		if err == nil || err.Error() != "unparseable model output" {
			t.Errorf("ParseResult(%s) err = %v, want unparseable model output", name, err)
		}
	}
}

// TestParseMergeStringLineNumbers (phase 3, fixes G): the merge
// answer resolves string line numbers with the same rules.
func TestParseMergeStringLineNumbers(t *testing.T) {
	allLines := []int{1, 2, 3}
	raw := `{"summary": "They chose sqlite", "summary_lines": ["1", "L2", "x", 2.5]}`
	s, sl, cited, _, err := ParseMerge(raw, allLines)
	if err != nil {
		t.Fatalf("ParseMerge: %v", err)
	}
	if want := "They chose sqlite"; s != want {
		t.Errorf("summary = %q, want %q", s, want)
	}
	if want := []int{1, 2}; !reflect.DeepEqual(sl, want) {
		t.Errorf("lines = %v, want %v (x and 2.5 dropped)", sl, want)
	}
	if !cited {
		t.Errorf("cited = false, want true (lines 1 and 2 are model citations)")
	}
}

// TestPromptsExact (phase 3, task 1 note): the prompts are the brief's
// exact text, with the [L<n>] tags intact. The expected strings are
// built independently of the constants, the angle brackets by
// concatenation, so a pipeline that strips angle-bracketed literals
// from the source cannot silently empty the tags on both sides.
func TestPromptsExact(t *testing.T) {
	tag := "[" + "L" + "<n" + ">" + "]"
	wantSystem := "You read part of a conversation between a user and an AI coding agent. Lines are tagged " + tag + ".\n" +
		"Reply with ONE JSON object and nothing else:\n" +
		`{"summary": "...", "summary_lines": [n, ...], "items": [{"kind": "decision|lesson|note", "text": "...", "reason": "...", "reason_stated": true, "outcome": "...", "lines": [n, ...]}]}` + "\n" +
		"- summary: at most 600 characters: what the user wanted, what was tried, what failed and why, what was chosen. Plain sentences, no lists.\n" +
		"- summary_lines: up to 5 " + tag + " numbers that show the most important points of the summary.\n" +
		"- items: at most 8. Only things worth remembering in a later session: a decision taken (text = the choice), a lesson (text = what was tried, outcome = what happened and why), or a durable note (a preference or fact about the user's setup).\n" +
		"- reason: why, only if someone in the text says why; reason_stated true only then. Never guess a reason.\n" +
		"- lines: the " + tag + " numbers that show the item. Every item needs at least one.\n" +
		"- Ignore greetings, progress chatter, and anything the user pasted from elsewhere.\n" +
		`- If nothing is worth remembering, return {"summary": "...", "summary_lines": [n, ...], "items": []}.`
	if SystemPrompt != wantSystem {
		t.Errorf("SystemPrompt is not the brief's text.\ngot:\n%q\nwant:\n%q", SystemPrompt, wantSystem)
	}
	for _, want := range []string{
		tag,
		`"kind": "decision|lesson|note"`,
		"at most 600 characters",
		"up to 5 " + tag,
		"at most 8.",
	} {
		if !strings.Contains(SystemPrompt, want) {
			t.Errorf("SystemPrompt is missing %q", want)
		}
	}
	wantMerge := "These are summaries of consecutive parts of one conversation. Reply with ONE JSON object and nothing else: " +
		`{"summary": "...", "summary_lines": [n, ...]}` +
		" — at most 600 characters, with up to 5 of the " + tag + " numbers given, plain sentences, keeping what was tried, what failed and why, and what was chosen."
	if MergePrompt != wantMerge {
		t.Errorf("MergePrompt is not the brief's text.\ngot:\n%q\nwant:\n%q", MergePrompt, wantMerge)
	}
	if !strings.Contains(MergePrompt, tag) {
		t.Errorf("MergePrompt is missing %q", tag)
	}
}
