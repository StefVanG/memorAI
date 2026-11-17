// The deterministic extractor (phase 2, task 3): a user sentence of
// an interactive session that carries a marker phrase becomes a
// candidate — a rule, a decision, a correction or a note. Only what
// the user typed in an interactive session is mined: assistant, meta,
// tool and summary turns are never attributed to the user, and a
// delegated or subagent session — its "user" turns written by a
// program — is never mined. Before any sentence is read, the material
// the user is probably quoting rather than saying — fenced code
// blocks, quoted lines, role-labelled lines, log-prefixed lines — is
// dropped and counted by kind. Nothing here touches the database or
// the world: Extract is a pure function over one parsed session.
package mining

import (
	"regexp"
	"strings"

	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/store"
)

// ExtractConfig is the extractor's settings, built from the data
// home's config (ExtractConfigFrom): the marker phrases per kind, the
// longest user turn to read, and the user-turn prefixes that are
// program-driven prompts. A zero-value store.Config yields the
// built-in defaults.
type ExtractConfig struct {
	Markers      map[string][]string
	MaxTurnChars int
	SkipPrefixes []string
}

// Candidate is one mined user sentence: its kind (the winning
// marker's), its text (the sentence, plus a following because/perché
// sentence when there is one), and for a correction the agent turn
// being corrected — its first sentence. Line and Time locate the
// turn the sentence was mined from.
type Candidate struct {
	Kind    string
	Text    string
	Context string
	Line    int
	Time    string
}

// Skips counts the user turns and lines the extractor skipped, by
// reason: long_turn (a turn over mining_max_turn_chars, probably
// pasted), skip_prefix (a program-driven prompt), and the quoted
// material kinds — fenced_code, quoted, role_label, log_line.
type Skips map[string]int

// defaultMarkers are the built-in marker phrases, lowercase (the
// config's mining_markers default): a phrase is a substring of the
// lowercased sentence, so a trailing space in a phrase is a word
// boundary.
var defaultMarkers = map[string][]string{
	"rule":       {"always ", "never ", "from now on", "don't ever", "do not ever", "must ", "sempre ", "mai ", "d'ora in poi"},
	"note":       {"remember", "keep in mind", "ricorda", "tieni presente"},
	"decision":   {"we decided", "i decided", "let's go with", "we'll use", "we use ", "decision:", "abbiamo deciso", "ho deciso", "usiamo "},
	"correction": {"that's wrong", "that is wrong", "not what i asked", "you shouldn't", "you should not", "wrong,", "no, ", "non è corretto", "sbagliato"},
}

// markerOrder is the fixed kind order: when a sentence carries
// markers of several kinds, the first kind in this order wins.
var markerOrder = []string{"rule", "decision", "correction", "note"}

// roleLabels are the line prefixes of quoted conversations: a line
// starting with one is the user quoting a speaker, not saying.
var roleLabels = []string{
	"user:", "assistant:", "claude:", "codex:", "executor:", "human:", "ai:", "system:",
}

// logPrefixes are the line prefixes of quoted logs: a level word
// (case-insensitive).
var logPrefixes = []string{"error", "warn", "info", "debug"}

// logTimestampRe matches a line starting with a date or a datetime:
// a quoted log line.
var logTimestampRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)

// defaultMaxTurnChars is the built-in mining_max_turn_chars.
const defaultMaxTurnChars = 2000

// maxCandidateChars caps a candidate's text; maxContextChars caps a
// correction's context. Both are cut at a word boundary.
const (
	maxCandidateChars = 400
	maxContextChars   = 200
)

// ExtractConfigFrom builds the extractor's settings from the data
// home's config: a kind the config does not carry keeps the built-in
// phrases, a missing cap keeps the built-in default, and the skip
// prefixes are the config's as is (default empty).
func ExtractConfigFrom(c store.Config) ExtractConfig {
	markers := make(map[string][]string, len(markerOrder))
	for _, kind := range markerOrder {
		if phrases := c.MiningMarkers[kind]; len(phrases) > 0 {
			markers[kind] = phrases
		} else {
			markers[kind] = defaultMarkers[kind]
		}
	}
	maxTurn := c.MiningMaxTurnChars
	if maxTurn <= 0 {
		maxTurn = defaultMaxTurnChars
	}
	return ExtractConfig{Markers: markers, MaxTurnChars: maxTurn, SkipPrefixes: c.MiningSkipPrefixes}
}

// Extract turns the marked user sentences of s into candidates (see
// the package doc for what is and is not mined). It is deterministic
// and side-effect free: the same session and config always give the
// same candidates and skip counts.
func Extract(s history.Session, c ExtractConfig) ([]Candidate, Skips) {
	// Only an interactive session is the user's own: a delegated or
	// subagent session's "user" turns were written by a program.
	if s.Origin != history.Interactive {
		return nil, nil
	}
	skips := Skips{}
	var out []Candidate
	// prev is the previous non-meta turn: a correction counts only
	// when it is an assistant turn — the user is correcting the
	// agent, not stating a rule.
	var prev history.Turn
	for _, t := range s.Turns {
		if t.Kind == history.User {
			// prev is the last non-meta turn before this one: the
			// user turn itself is not what a correction reacts to.
			out = append(out, extractTurn(t, prev, c, skips)...)
			prev = t
			continue
		}
		if t.Kind != history.Meta {
			prev = t
		}
	}
	return out, skips
}

// extractTurn mines one user turn: the turn-level skips first, then
// the quoted material, then the marked sentences.
func extractTurn(t history.Turn, prev history.Turn, c ExtractConfig, skips Skips) []Candidate {
	// A turn over the cap is probably pasted, not said.
	if len([]rune(t.Text)) > c.MaxTurnChars {
		skips["long_turn"]++
		return nil
	}
	// A turn starting with a configured prefix is a program-driven
	// prompt (a slash command, an automation): never the user's words.
	for _, p := range c.SkipPrefixes {
		if p != "" && strings.HasPrefix(t.Text, p) {
			skips["skip_prefix"]++
			return nil
		}
	}
	kept := dropQuoted(t.Text, skips)
	sentences := splitSentences(kept)
	var out []Candidate
	for i, sent := range sentences {
		kind := markerOf(sent, c)
		if kind == "" {
			continue
		}
		var context string
		if kind == "correction" {
			// A correction without an assistant turn to correct is
			// a plain sentence, not a candidate: the user is saying
			// something, not reacting to the agent.
			if prev.Kind != history.Assistant {
				continue
			}
			context = cutAtWord(firstSentence(prev.Text), maxContextChars)
		}
		text := sent
		// A following sentence that starts with because or perché is
		// the reason of this statement: it is joined and consumed,
		// not read again as a candidate.
		if i+1 < len(sentences) && startsWithReason(sentences[i+1]) {
			text = sent + " " + sentences[i+1]
			i++
		}
		out = append(out, Candidate{
			Kind: kind, Text: cutAtWord(text, maxCandidateChars),
			Context: context, Line: t.Line, Time: t.Time,
		})
	}
	return out
}

// dropQuoted removes the lines of text the user is probably quoting
// rather than saying, counting each kind in skips: fenced code
// blocks (the fence lines included), quoted lines, role-labelled
// lines and log-prefixed lines. The kept lines come back joined with
// newlines, so a sentence split across lines reads as one.
func dropQuoted(text string, skips Skips) string {
	var kept []string
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			// The fence lines are quoted material too: a marker on a
			// fence line is code the user pasted, not a statement.
			inFence = !inFence
			skips["fenced_code"]++
		case inFence:
			skips["fenced_code"]++
		case strings.HasPrefix(trimmed, ">"):
			skips["quoted"]++
		case startsWithAny(lower, roleLabels):
			skips["role_label"]++
		case strings.HasPrefix(trimmed, "at ") ||
			logTimestampRe.MatchString(trimmed) ||
			startsWithAny(lower, logPrefixes):
			skips["log_line"]++
		default:
			kept = append(kept, trimmed)
		}
	}
	return strings.Join(kept, "\n")
}

// startsWithAny reports whether s starts with one of prefixes.
func startsWithAny(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// splitSentences splits text into sentences on ., !, ? and newline:
// a terminator (and any run of terminators) ends the sentence only
// when it is followed by whitespace or the end of the text, so the
// dot in main.go, v1.2.3 or example.com is inside a word, not a
// terminator. The terminators are kept with their sentence
// (surrounding whitespace not; the caller trims).
func splitSentences(text string) []string {
	var out []string
	start := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\n':
			out = append(out, text[start:i+1])
			start = i + 1
		case '.', '!', '?':
			j := i
			for j+1 < len(text) && strings.ContainsRune(".!?", rune(text[j+1])) {
				j++
			}
			// A terminator followed by a non-space (the "." in
			// main.go) does not end the sentence: keep scanning.
			if j+1 < len(text) && !isSentenceSpace(text[j+1]) {
				i = j
				continue
			}
			end := j + 1
			// A terminator on its own line: the newline is the
			// sentence's boundary, not a second split of the same
			// break (which would emit an empty sentence).
			if end < len(text) && text[end] == '\n' {
				end++
			}
			out = append(out, text[start:end])
			start = end
			// Resume past what the split consumed (terminators and,
			// when it was the boundary, the newline).
			i = end - 1
		}
	}
	if start < len(text) {
		out = append(out, text[start:])
	}
	for i := range out {
		out[i] = strings.TrimSpace(out[i])
	}
	return out
}

// isSentenceSpace reports whether the byte following a terminator
// ends the sentence: ASCII whitespace only (a high byte is a UTF-8
// continuation byte, part of the next word, not a separator).
func isSentenceSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// firstSentence is the first sentence of text, or the whole text cut
// when it carries no terminator.
func firstSentence(text string) string {
	s := splitSentences(text)
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// markerOf returns the first kind in markerOrder whose phrases the
// (trimmed) sentence carries — matched case-insensitively as
// substrings — or "" when the sentence carries none.
func markerOf(sentence string, c ExtractConfig) string {
	lower := strings.ToLower(sentence)
	for _, kind := range markerOrder {
		for _, phrase := range c.Markers[kind] {
			if phrase != "" && strings.Contains(lower, phrase) {
				return kind
			}
		}
	}
	return ""
}

// startsWithReason reports whether the sentence is a reason: it
// starts with because or perché, case-insensitive.
func startsWithReason(sentence string) bool {
	lower := strings.ToLower(strings.TrimSpace(sentence))
	return strings.HasPrefix(lower, "because") || strings.HasPrefix(lower, "perché")
}

// cutAtWord shortens s to at most n characters, cut at a word
// boundary: when s is longer, the cut backs up to the last space and
// the result ends in a period, so a truncated statement reads as a
// statement, not a torn word. A sentence that fits is returned as
// is, terminator and all.
func cutAtWord(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// n-1: the truncation period the cut appends must fit the cap.
	cut := s[:n-1]
	if i := strings.LastIndexByte(cut, ' '); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:") + "."
}
