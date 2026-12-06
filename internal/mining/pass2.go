// The pass-2 pre-filter, windows, prompt and strict parser
// (phase 3, task 2, design §7 pass 2): the interactive sessions' user
// turns and the agent turns that carry a marker become bounded,
// secret-cleaned windows for the local model; the model's answer is
// parsed back into a summary and items, every citation checked
// against the window's own lines. The model's output is a candidate,
// never a fact: nothing here is stored until the job (task 3)
// proposes it for review — the parser already cleaned the model's
// strings (before cutting them to the caps, so a cut cannot split a
// secret span) and returns the dropped spans for the pass2 row.
// Nothing here talks to the model or to the database: the functions
// are pure over the parsed session and the model's raw answer.
package mining

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/secrets"
)

// The turn caps: the longest user turn and agent turn a window
// carries, before the window's own cap applies (design §7 pass 2).
const (
	maxUserTurnChars  = 2000
	maxAgentTurnChars = 600
)

// The parser's caps: the summary's longest, the most lines a summary
// may cite, the most items kept, the longest item field.
const (
	maxSummaryChars = 600
	maxSummaryLines = 5
	maxItems        = 8
	maxItemChars    = 400
)

// cutMark is appended to a turn that the caps cut.
const cutMark = " [cut]"

// lineTag is the [L<n>] line tag the prompts tell the model about.
// The angle brackets are built by concatenation: the angle-bracketed
// tag literals get stripped from generated source before it reaches
// the disk (task 1 found it in the think-tag regex), which would
// silently empty the tag.
const lineTag = "[" + "L<" + "n>" + "]"

// SystemPrompt is the exact prompt one window is sent with (phase 3,
// task 2): the model replies with one JSON object and nothing else.
const SystemPrompt = "You read part of a conversation between a user and an AI coding agent. Lines are tagged " + lineTag + ".\n" +
	"Reply with ONE JSON object and nothing else:\n" +
	`{"summary": "...", "summary_lines": [n, ...], "items": [{"kind": "decision|lesson|note", "text": "...", "reason": "...", "reason_stated": true, "outcome": "...", "lines": [n, ...]}]}` + "\n" +
	"- summary: at most 600 characters: what the user wanted, what was tried, what failed and why, what was chosen. Plain sentences, no lists.\n" +
	"- summary_lines: up to 5 " + lineTag + " numbers that show the most important points of the summary.\n" +
	"- items: at most 8. Only things worth remembering in a later session: a decision taken (text = the choice), a lesson (text = what was tried, outcome = what happened and why), or a durable note (a preference or fact about the user's setup).\n" +
	"- reason: why, only if someone in the text says why; reason_stated true only then. Never guess a reason.\n" +
	"- lines: the " + lineTag + " numbers that show the item. Every item needs at least one.\n" +
	"- Ignore greetings, progress chatter, and anything the user pasted from elsewhere.\n" +
	`- If nothing is worth remembering, return {"summary": "...", "summary_lines": [n, ...], "items": []}.`

// MergePrompt is the exact prompt the consecutive windows' summaries
// are merged with (phase 3, task 2): one JSON object, a summary of at
// most 600 characters and up to 5 of the lines it was given.
const MergePrompt = "These are summaries of consecutive parts of one conversation. Reply with ONE JSON object and nothing else: " +
	`{"summary": "...", "summary_lines": [n, ...]}` +
	" — at most 600 characters, with up to 5 of the " + lineTag + " numbers given, plain sentences, keeping what was tried, what failed and why, and what was chosen."

// Window is one bounded slice of a session's turn text: the rendered
// turns and the line numbers the model may cite.
type Window struct {
	Lines []int
	Text  string
}

// Item is one candidate the model mined from a window: a decision, a
// lesson or a note, with the session lines it cites. The model's
// output is a candidate, never a fact: nothing here is stored until
// the job proposes it for review.
type Item struct {
	Kind         string
	Text         string
	Reason       string
	Outcome      string
	ReasonStated bool
	Lines        []int
}

// Result is what one window (or a merge of windows) came back with:
// the summary, its cited lines and the kept items. Cited says
// whether the model cited at least one line that is in the window:
// false means SummaryLines is the parser's fallback (the window's
// first user line, or its first line when the window carries no
// user turn) — the fallback must never read as a model citation
// (finding 12).
type Result struct {
	Summary      string
	SummaryLines []int
	Items        []Item
	Cited        bool
}

// Invalid counts the items the parser dropped, by reason: bad_kind
// (a kind that is not decision, lesson or note), empty_text, no_lines
// (no citation), bad_citation (a cited line outside the window),
// no_outcome (a lesson without an outcome).
type Invalid map[string]int

// BuildWindows turns s into the bounded windows the mining job sends
// to the model (design §7 pass 2). Only an interactive session yields
// windows: a delegated or subagent session's "user" turns were
// written by a program, not the person. Every user turn is included,
// and only the agent turns that carry one of the markers
// (case-insensitive) — never the meta, tool or summary turns. Each
// included turn's text passes secrets.Clean (the dropped spans are
// summed into the returned counts); user turns are capped at
// maxUserTurnChars and agent turns at maxAgentTurnChars, cut at a
// word boundary and marked. The turns render as [L<line>] user:
// <text> or [L<line>] agent: <text>, separated by a blank line,
// packed into windows of at most maxChars — splitting only between
// turns, a single turn longer than maxChars cut to fit. Window.Lines
// lists the line numbers present in the window: the lines the model
// may cite.
func BuildWindows(s history.Session, markers []string, maxChars int) ([]Window, secrets.Dropped) {
	if s.Origin != history.Interactive {
		return nil, secrets.Dropped{}
	}
	var (
		dropped  secrets.Dropped
		windows  []Window
		cur      strings.Builder
		curLines []int
		haveLine = map[int]bool{}
	)
	flush := func() {
		if cur.Len() > 0 {
			windows = append(windows, Window{Lines: curLines, Text: cur.String()})
		}
		cur.Reset()
		curLines = nil
		haveLine = map[int]bool{}
	}
	for _, t := range s.Turns {
		var role string
		var capN int
		switch t.Kind {
		case history.User:
			role, capN = "user", maxUserTurnChars
		case history.Assistant:
			if !hasMarker(t.Text, markers) {
				continue
			}
			role, capN = "agent", maxAgentTurnChars
		default:
			// Meta, tool and summary turns are never what the model
			// sees: agent scaffolding, tool traffic and per-session
			// summaries, not the conversation.
			continue
		}
		text, d := secrets.Clean(t.Text)
		dropped.Certain += d.Certain
		dropped.Uncertain += d.Uncertain
		line := fmt.Sprintf("%s %s: %s", tag(t.Line), role, cutTo(text, capN))
		if len(line) > maxChars {
			// A single turn that alone passes the window cap is cut
			// to fit: the window must stay bounded.
			line = cutTo(line, maxChars)
		}
		if cur.Len() != 0 && cur.Len()+2+len(line) > maxChars {
			flush()
		}
		if cur.Len() == 0 {
			cur.WriteString(line)
		} else {
			cur.WriteString("\n\n")
			cur.WriteString(line)
		}
		if !haveLine[t.Line] {
			haveLine[t.Line] = true
			curLines = append(curLines, t.Line)
		}
	}
	flush()
	return windows, dropped
}

// tag renders one turn's [L<n>] prefix.
func tag(n int) string {
	return "[" + "L" + strconv.Itoa(n) + "]"
}

// hasMarker reports whether text carries one of the markers
// (lowercase phrases), matched case-insensitively as substrings.
func hasMarker(text string, markers []string) bool {
	lower := strings.ToLower(text)
	for _, m := range markers {
		if m != "" && strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// cutTo shortens s to at most n chars: when s is longer, the cut
// backs up to the last word boundary and the cut mark is appended, so
// a cut turn reads as cut, not torn.
func cutTo(s string, n int) string {
	room := n - len(cutMark)
	if room < 0 {
		room = 0
	}
	if len(s) <= room {
		return s
	}
	cut := s[:room]
	if i := strings.LastIndexByte(cut, ' '); i > 0 {
		cut = cut[:i]
	}
	return cut + cutMark
}

// lineList is a list of line numbers the model answers with.
// Qwen3.8 instruct answered a real chat with summary_lines written
// as strings instead of numbers ("12", "L5", "[L7]"), and the typed
// decode lost the whole answer (phase 3, fixes G): every element
// that names a whole line is accepted — a whole JSON number, a string
// holding a whole number, a string in the L<n> or [L<n>] tag form
// (surrounding spaces allowed) — and every other element (a
// non-whole number, other text, null, an object) is dropped, never
// an error for the whole answer. A field that is not an array at
// all is one element; null is empty. The citation checks run as
// before on what is left.
type lineList []int

// UnmarshalJSON decodes l from the model's line list: an array of
// elements, a single element, or null. No element is an error: the
// ones that name no whole line are dropped.
func (l *lineList) UnmarshalJSON(data []byte) error {
	var elems []json.RawMessage
	if err := json.Unmarshal(data, &elems); err != nil {
		// Not an array (a single number or string): one element.
		// null decoded to nil elems above.
		elems = []json.RawMessage{data}
	}
	for _, e := range elems {
		if n, ok := lineElement(e); ok {
			*l = append(*l, n)
		}
	}
	return nil
}

// lineElement decodes one line-list element. ok is false for a
// non-whole number, other text, null, an object or a nested array.
func lineElement(raw json.RawMessage) (int, bool) {
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, false
		}
		return lineString(s)
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		if err := json.Unmarshal(raw, &n); err != nil {
			return 0, false
		}
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
		// A whole value in a non-integer literal form (12.0, 1e2);
		// the range check keeps the float64 round-trip exact.
		f, err := n.Float64()
		if err != nil || f != math.Trunc(f) || f < math.MinInt32 || f > math.MaxInt32 {
			return 0, false
		}
		return int(f), true
	default:
		// null, true, false, an object or an array: dropped.
		return 0, false
	}
}

// lineString parses a string element: a whole number, or the tag
// form L<n> or [L<n>] (surrounding spaces allowed). [12] is other
// text: the bracketed form is only the tag.
func lineString(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if s[0] == '[' {
		if len(s) < 3 || s[len(s)-1] != ']' {
			return 0, false
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
		if !strings.HasPrefix(s, "L") {
			return 0, false
		}
	}
	if strings.HasPrefix(s, "L") {
		s = s[1:]
	}
	i, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return i, true
}

// parsedResult is the shape the model is told to answer with. The
// line lists decode through lineList; the other fields keep their
// strict types, and a wrong type there still fails the decode.
type parsedResult struct {
	Summary      string       `json:"summary"`
	SummaryLines lineList     `json:"summary_lines"`
	Items        []parsedItem `json:"items"`
}

// parsedItem is one of the model's items, as answered.
type parsedItem struct {
	Kind         string   `json:"kind"`
	Text         string   `json:"text"`
	Reason       string   `json:"reason"`
	ReasonStated bool     `json:"reason_stated"`
	Outcome      string   `json:"outcome"`
	Lines        lineList `json:"lines"`
}

// ParseResult decodes one window's model answer into a Result
// (phase 3, task 2): the first balanced top-level object is taken,
// whatever text or code fence surrounds it. Every citation is checked
// against the window's own lines: a line the model cites that is not
// in the window drops the item (bad_citation), never the window; an
// item the model gives a reason for without marking it stated comes
// back with an empty reason (the job writes "reason not recorded
// (mined)"). Every model string passes secrets.Clean before it is
// cut to the caps (Codex review E.2): a cut can lose a PEM footer,
// and a header without its footer leaves the key's body lines
// behind — the cleaning must run on the complete text. The dropped
// spans are returned, counted by the job into the pass2 row. The
// result's Cited is true only when at least one of the model's own
// lines survived the check: a summary that cites no line in the
// window gets the fallback line and comes back not cited, so the
// proposal step can label the evidence accordingly (finding 12).
// The errors are unparseable model output or empty summary — never
// the model's text itself, which may carry private content.
func ParseResult(raw string, w Window) (Result, Invalid, secrets.Dropped, error) {
	inv := Invalid{}
	var drop secrets.Dropped
	obj, ok := balancedObject(raw)
	if !ok {
		return Result{}, inv, drop, errors.New("unparseable model output")
	}
	var parsed parsedResult
	if err := json.Unmarshal([]byte(obj), &parsed); err != nil {
		return Result{}, inv, drop, errors.New("unparseable model output")
	}
	summary := strings.TrimSpace(parsed.Summary)
	if summary == "" {
		return Result{}, inv, drop, errors.New("empty summary")
	}
	cleaned, sd := secrets.Clean(summary)
	drop.Certain += sd.Certain
	drop.Uncertain += sd.Uncertain
	res := Result{Summary: cutAtWord(cleaned, maxSummaryChars)}
	res.SummaryLines = keepLines(parsed.SummaryLines, w.Lines, maxSummaryLines)
	res.Cited = len(res.SummaryLines) > 0
	if !res.Cited {
		// A summary that cites no line in the window still needs a
		// line to quote: the window's first user line (the window's
		// first line when the window carries no user turn). The
		// result says it is not a model citation.
		if n := firstUserLine(w.Text); n != 0 {
			res.SummaryLines = []int{n}
		} else if len(w.Lines) > 0 {
			res.SummaryLines = []int{w.Lines[0]}
		}
	}
	for _, it := range parsed.Items {
		if len(res.Items) == maxItems {
			// The cap: the extra items are not kept.
			break
		}
		kind := strings.TrimSpace(it.Kind)
		// The model's strings are cleaned before the cut and the
		// drop checks: a span cut in half is not a span, and a text
		// that is one whole secret reads as empty after the
		// cleaning, not as a statement.
		text, td := secrets.Clean(strings.TrimSpace(it.Text))
		reason, rd := secrets.Clean(strings.TrimSpace(it.Reason))
		outcome, od := secrets.Clean(strings.TrimSpace(it.Outcome))
		drop.Certain += td.Certain + rd.Certain + od.Certain
		drop.Uncertain += td.Uncertain + rd.Uncertain + od.Uncertain
		var dropped string
		switch {
		case kind != "decision" && kind != "lesson" && kind != "note":
			dropped = "bad_kind"
		case text == "":
			dropped = "empty_text"
		case len(it.Lines) == 0:
			dropped = "no_lines"
		case !allLinesIn(it.Lines, w.Lines):
			dropped = "bad_citation"
		case kind == "lesson" && outcome == "":
			dropped = "no_outcome"
		}
		if dropped != "" {
			inv[dropped]++
			continue
		}
		if !it.ReasonStated {
			// A reason nobody stated in the window: the model must
			// not invent one, and the job writes "reason not
			// recorded (mined)" for the empty reason.
			reason = ""
		}
		res.Items = append(res.Items, Item{
			Kind:         kind,
			Text:         cutAtWord(text, maxItemChars),
			Reason:       cutAtWord(reason, maxItemChars),
			Outcome:      cutAtWord(outcome, maxItemChars),
			ReasonStated: it.ReasonStated,
			Lines:        dedupeLines(it.Lines),
		})
	}
	return res, inv, drop, nil
}

// ParseMerge decodes the merge answer (the consecutive windows'
// summaries merged into one) with the same JSON rules as
// ParseResult: the first balanced top-level object, the summary
// trimmed, cleaned and cut to maxSummaryChars, the lines kept to the
// lines the merge was given — at most maxSummaryLines. The merge
// input lists each window summary followed by its lines, so the
// merged lines can be checked against allLines; when none survives,
// the windows' first line is used and the cited flag is false (the
// fallback is not a model citation, finding 12). The dropped secret
// spans are returned, like ParseResult's.
func ParseMerge(raw string, allLines []int) (string, []int, bool, secrets.Dropped, error) {
	var drop secrets.Dropped
	obj, ok := balancedObject(raw)
	if !ok {
		return "", nil, false, drop, errors.New("unparseable model output")
	}
	var parsed parsedResult
	if err := json.Unmarshal([]byte(obj), &parsed); err != nil {
		return "", nil, false, drop, errors.New("unparseable model output")
	}
	summary := strings.TrimSpace(parsed.Summary)
	if summary == "" {
		return "", nil, false, drop, errors.New("empty summary")
	}
	cleaned, sd := secrets.Clean(summary)
	drop.Certain += sd.Certain
	drop.Uncertain += sd.Uncertain
	lines := keepLines(parsed.SummaryLines, allLines, maxSummaryLines)
	cited := len(lines) > 0
	if !cited && len(allLines) > 0 {
		lines = []int{allLines[0]}
	}
	return cutAtWord(cleaned, maxSummaryChars), lines, cited, drop, nil
}

// balancedObject returns the first balanced top-level {...} in s:
// the braces inside JSON strings do not count, and the text or code
// fence around the object is skipped (the model is told to answer
// with one object and nothing else, but a preamble happens). ok is
// false when no balanced object is found.
func balancedObject(s string) (string, bool) {
	depth := 0
	start := -1
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					return s[start : i+1], true
				}
			}
		}
	}
	return "", false
}

// firstUserLine returns the line number of the first user turn in the
// window's rendered text, or 0 when the window carries no user turn.
func firstUserLine(text string) int {
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "[") {
			continue
		}
		i := strings.Index(line, "] user: ")
		if i <= 2 {
			continue
		}
		n, err := strconv.Atoi(line[2:i])
		if err == nil {
			return n
		}
	}
	return 0
}

// lineIn reports whether lines carries n.
func lineIn(lines []int, n int) bool {
	for _, l := range lines {
		if l == n {
			return true
		}
	}
	return false
}

// allLinesIn reports whether every line of in is in allowed.
func allLinesIn(in, allowed []int) bool {
	for _, n := range in {
		if !lineIn(allowed, n) {
			return false
		}
	}
	return true
}

// dedupeLines removes duplicate line numbers, keeping the first order.
func dedupeLines(in []int) []int {
	seen := make(map[int]bool, len(in))
	var out []int
	for _, n := range in {
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// keepLines filters in to the lines in allowed, deduped, in order, at
// most max.
func keepLines(in, allowed []int, max int) []int {
	seen := make(map[int]bool, len(in))
	var out []int
	for _, n := range in {
		if len(out) == max || seen[n] || !lineIn(allowed, n) {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}
