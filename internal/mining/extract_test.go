// Package mining's extraction tests (phase 2, task 3): the
// deterministic extractor turns marked user sentences of interactive
// sessions into candidates. Only what the user typed in an interactive
// session becomes a candidate: assistant, meta, tool and summary turns
// are never attributed to the user, delegated and subagent sessions are
// never mined, and quoted material — code fences, quoted lines, role
// labels and log prefixes — is dropped and counted before any
// sentence is read.
package mining

import (
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/store"
)

// extractDefaults is the config with every mining key at its default,
// as LoadConfig and Backfill see it.
func extractDefaults() ExtractConfig { return ExtractConfigFrom(store.Config{}) }

// sessionTurns builds an interactive session out of its turns.
func sessionTurns(turns ...history.Turn) history.Session {
	return history.Session{
		Adapter: "claude-code", ID: "sess-1", CWD: "/tmp/proj",
		Origin: history.Interactive, Turns: turns,
	}
}

// userTurn is one user turn at line n with the given time and text.
func userTurn(n int, text string) history.Turn {
	return history.Turn{Line: n, Time: "2026-01-02T09:00:00.000Z", Kind: history.User, Text: text}
}

// TestExtractOnlyInteractiveUserTurns (review focus 1): assistant,
// meta, tool and summary turns carrying markers give nothing; only
// the interactive session's user turns are mined, and a delegated
// session — its "user" turns written by a program — gives nothing at
// all.
func TestExtractOnlyInteractiveUserTurns(t *testing.T) {
	c := extractDefaults()
	turns := []history.Turn{
		{Line: 1, Time: "2026-01-02T09:00:00.000Z", Kind: history.Assistant, Text: "I must always run the tests."},
		{Line: 2, Time: "2026-01-02T09:00:05.000Z", Kind: history.Meta, Text: "<system-reminder>always use tabs</system-reminder>"},
		{Line: 3, Time: "2026-01-02T09:00:10.000Z", Kind: history.ToolCall, Tool: "run_tests"},
		{Line: 4, Time: "2026-01-02T09:00:15.000Z", Kind: history.Summary, Text: "The user must never hardcode the key."},
		{Line: 5, Time: "2026-01-02T09:00:20.000Z", Kind: history.User, Text: "Remember this for later."},
	}
	cands, skips := Extract(sessionTurns(turns...), c)
	if len(cands) != 1 {
		t.Fatalf("Extract = %d candidates, want exactly the one user sentence", len(cands))
	}
	want := Candidate{Kind: "note", Text: "Remember this for later.", Line: 5, Time: "2026-01-02T09:00:20.000Z"}
	if cands[0] != want {
		t.Errorf("candidate = %+v, want %+v", cands[0], want)
	}
	if len(skips) != 0 {
		t.Errorf("Skips = %v, want none", skips)
	}

	// A delegated session with the same turns: its user turns were
	// written by a program, never mined.
	del := sessionTurns(turns...)
	del.Origin = history.Delegated
	if cands, skips := Extract(del, c); len(cands) != 0 || len(skips) != 0 {
		t.Errorf("delegated: candidates = %d, skips = %v, want nothing", len(cands), skips)
	}

	// A subagent session: never mined either.
	sub := sessionTurns(turns...)
	sub.Origin = history.Subagent
	if cands, skips := Extract(sub, c); len(cands) != 0 || len(skips) != 0 {
		t.Errorf("subagent: candidates = %d, skips = %v, want nothing", len(cands), skips)
	}
}

// TestExtractLongTurnAndPrefixSkipped: a user turn longer than
// mining_max_turn_chars is probably pasted and is skipped under
// long_turn; a turn starting with a configured prefix is a
// program-driven prompt and is skipped under skip_prefix. Neither
// yields a candidate, even when the text carries markers.
func TestExtractLongTurnAndPrefixSkipped(t *testing.T) {
	c := extractDefaults()
	c.MaxTurnChars = 50
	c.SkipPrefixes = []string{"autofix-pr"}
	s := sessionTurns(
		userTurn(1, strings.Repeat("padded ", 12)+"always run the tests."),
		userTurn(2, "autofix-pr #12 always run the tests."),
		userTurn(3, "remember the short line"),
	)
	cands, skips := Extract(s, c)
	if len(cands) != 1 || cands[0].Kind != "note" || cands[0].Line != 3 {
		t.Fatalf("candidates = %+v, want only the third turn as a note", cands)
	}
	want := Skips{"long_turn": 1, "skip_prefix": 1}
	if len(skips) != len(want) {
		t.Fatalf("Skips = %v, want %v", skips, want)
	}
	for k, n := range want {
		if skips[k] != n {
			t.Errorf("Skips[%q] = %d, want %d", k, skips[k], n)
		}
	}
}

// TestExtractCorrectionNeedsAssistantBefore (review focus 1): a
// correction counts only when the previous non-meta turn is an
// assistant turn — the user is correcting the agent, not stating a
// rule. The context is that assistant turn's first sentence.
func TestExtractCorrectionNeedsAssistantBefore(t *testing.T) {
	c := extractDefaults()
	const correction = "That's wrong, use the other flag."

	t.Run("first turn", func(t *testing.T) {
		s := sessionTurns(userTurn(1, correction))
		cands, _ := Extract(s, c)
		if len(cands) != 0 {
			t.Fatalf("candidates = %+v, want none: no assistant turn before", cands)
		}
	})

	t.Run("assistant before", func(t *testing.T) {
		s := sessionTurns(
			history.Turn{Line: 1, Time: "2026-01-02T09:00:00.000Z", Kind: history.Assistant, Text: "I used the flag --fast. It worked in my test."},
			userTurn(2, correction),
		)
		cands, _ := Extract(s, c)
		if len(cands) != 1 {
			t.Fatalf("candidates = %+v, want one correction", cands)
		}
		if cands[0].Kind != "correction" {
			t.Errorf("kind = %q, want correction", cands[0].Kind)
		}
		if cands[0].Context != "I used the flag --fast." {
			t.Errorf("Context = %q, want the assistant turn's first sentence", cands[0].Context)
		}
	})

	t.Run("meta between is not meta-free", func(t *testing.T) {
		// The previous non-meta turn is still the assistant: the
		// meta turn in between does not break the correction.
		s := sessionTurns(
			history.Turn{Line: 1, Time: "2026-01-02T09:00:00.000Z", Kind: history.Assistant, Text: "I used the flag --fast."},
			history.Turn{Line: 2, Time: "2026-01-02T09:00:05.000Z", Kind: history.Meta, Text: "<system-reminder>context</system-reminder>"},
			userTurn(3, correction),
		)
		cands, _ := Extract(s, c)
		if len(cands) != 1 || cands[0].Kind != "correction" {
			t.Fatalf("candidates = %+v, want one correction (the meta turn is skipped)", cands)
		}
	})

	t.Run("user before, no assistant", func(t *testing.T) {
		s := sessionTurns(
			userTurn(1, "First a question about the build."),
			userTurn(2, correction),
		)
		cands, _ := Extract(s, c)
		if len(cands) != 0 {
			t.Fatalf("candidates = %+v, want none: the previous non-meta turn is a user turn", cands)
		}
	})

	t.Run("long context cut at a word boundary", func(t *testing.T) {
		long := "The step that was tried: " + strings.Repeat("padding word ", 30)
		s := sessionTurns(
			history.Turn{Line: 1, Time: "2026-01-02T09:00:00.000Z", Kind: history.Assistant, Text: long + "done."},
			userTurn(2, correction),
		)
		cands, _ := Extract(s, c)
		if len(cands) != 1 {
			t.Fatalf("candidates = %+v, want one correction", cands)
		}
		ctx := cands[0].Context
		if len(ctx) > 200 {
			t.Errorf("Context is %d chars, want at most 200", len(ctx))
		}
		// A cut at a word boundary: the context is a prefix of the
		// assistant's first sentence, ending in a period after a
		// full word — never a torn word.
		if !strings.HasPrefix(long, ctx[:len(ctx)-1]) {
			t.Errorf("Context = %q is not a prefix of the assistant turn's first sentence", ctx)
		}
		if !strings.HasSuffix(ctx, ".") || strings.HasSuffix(ctx, " .") {
			t.Errorf("Context = %q, want a cut at a word boundary (a full word, no torn word)", ctx)
		}
	})
}

// TestExtractBecauseJoined: a sentence following a candidate that
// starts with because (or perché) is joined to it: one candidate
// carries the reason, and the following sentence is not read again.
func TestExtractBecauseJoined(t *testing.T) {
	c := extractDefaults()
	s := sessionTurns(
		history.Turn{Line: 1, Time: "2026-01-02T09:00:00.000Z", Kind: history.Assistant, Text: "Sure, here is the plan."},
		userTurn(2, "We decided to use zstd. Because the files are large. Next question about the deploy."),
	)
	cands, _ := Extract(s, c)
	if len(cands) != 1 {
		t.Fatalf("candidates = %+v, want one", cands)
	}
	if cands[0].Kind != "decision" {
		t.Errorf("kind = %q, want decision", cands[0].Kind)
	}
	want := "We decided to use zstd. Because the files are large."
	if cands[0].Text != want {
		t.Errorf("Text = %q, want %q (the because sentence joined, the next one not)", cands[0].Text, want)
	}

	// The Italian marker joins on perché the same way.
	it := sessionTurns(userTurn(1, "Usiamo zstd. Perché i file sono grandi."))
	cands, _ = Extract(it, c)
	if len(cands) != 1 || cands[0].Kind != "decision" {
		t.Fatalf("candidates = %+v, want one decision", cands)
	}
	if want := "Usiamo zstd. Perché i file sono grandi."; cands[0].Text != want {
		t.Errorf("Text = %q, want %q", cands[0].Text, want)
	}
}

// TestExtractSkipsQuotedMaterial (review focus 1): a marker inside a
// fenced code block, on a quoted line, on a role-labelled line or on
// a log-prefixed line gives nothing — the user is quoting, not
// saying — and each kind of dropped line is counted. The one line
// that is the user's own still yields its candidate.
func TestExtractSkipsQuotedMaterial(t *testing.T) {
	c := extractDefaults()
	text := strings.Join([]string{
		"Here is the output you asked for:",
		"```",
		"Always run the tests.",
		"```",
		"> never hardcode the key",
		"Claude: always use tabs",
		"2026-01-02 10:00:00 ERROR disk full",
		"And one real rule: always run tests.",
	}, "\n")
	s := sessionTurns(userTurn(1, text))
	cands, skips := Extract(s, c)
	if len(cands) != 1 {
		t.Fatalf("candidates = %+v, want only the last line's rule", cands)
	}
	if cands[0].Kind != "rule" || cands[0].Text != "And one real rule: always run tests." {
		t.Errorf("candidate = %+v, want the rule from the user's own line", cands[0])
	}
	want := Skips{"fenced_code": 3, "quoted": 1, "role_label": 1, "log_line": 1}
	if len(skips) != len(want) {
		t.Fatalf("Skips = %v, want %v", skips, want)
	}
	for k, n := range want {
		if skips[k] != n {
			t.Errorf("Skips[%q] = %d, want %d", k, skips[k], n)
		}
	}
}

// TestExtractMarkerOrderAndCap: when a sentence carries markers of
// several kinds, the first kind in the fixed order rule, decision,
// correction, note wins; Text is cut at a word boundary at 400 chars.
func TestExtractMarkerOrderAndCap(t *testing.T) {
	c := extractDefaults()
	// rule before decision: "always " plus "we decided".
	s := sessionTurns(userTurn(1, "Always run the tests; we decided that yesterday."))
	cands, _ := Extract(s, c)
	if len(cands) != 1 || cands[0].Kind != "rule" {
		t.Fatalf("candidates = %+v, want one rule (rule precedes decision)", cands)
	}

	// A sentence of 300 words: one candidate, Text at most 400
	// chars, cut at a word boundary, ending in a full word.
	long := "We decided to ship it now, " + strings.Repeat("and to keep the log small, ", 20)
	s = sessionTurns(userTurn(1, long))
	cands, _ = Extract(s, c)
	if len(cands) != 1 {
		t.Fatalf("candidates = %+v, want one", cands)
	}
	if len(cands[0].Text) > 400 {
		t.Fatalf("Text is %d chars, want at most 400", len(cands[0].Text))
	}
	if i := strings.LastIndexByte(cands[0].Text, ' '); i < 0 {
		t.Fatal("Text has no word boundary")
	} else if strings.Contains(cands[0].Text[i+1:], " ") {
		// The cut may leave a final partial word only if it was the
		// last one; it must not end inside a word mid-text.
		t.Errorf("Text = %q, want a cut at a word boundary", cands[0].Text)
	}
}

// TestSplitSentencesKeepsDottedWords (fix B.1): a ., ! or ? (and any
// run of them) ends a sentence only when followed by whitespace or
// the end of the text — a dot inside a word does not end the
// sentence, so file names, version numbers and domains stay whole;
// a newline still splits.
func TestSplitSentencesKeepsDottedWords(t *testing.T) {
	// The real-run finding: "… of main.go to count" must stay one
	// sentence — the dot in the file name is not a terminator.
	got := splitSentences("rename the variable on line 3 of main.go to count")
	if len(got) != 1 || got[0] != "rename the variable on line 3 of main.go to count" {
		t.Fatalf("got %v, want the whole text as one sentence", got)
	}
	for _, s := range []string{
		"keep v1.2.3 as the tag",
		"open memorai.db for the audit",
		"load example.com/path first",
		"the build is v1.2.3 must always run",
	} {
		if got := splitSentences(s); len(got) != 1 {
			t.Errorf("%q -> %v, want one sentence (dotted words stay whole)", s, got)
		}
	}
	// Terminators followed by whitespace or the end still split.
	got = splitSentences("Done. Next one!")
	if len(got) != 2 || got[0] != "Done." || got[1] != "Next one!" {
		t.Errorf("got %v, want [Done. Next one!]", got)
	}
	// A run of terminators ends the sentence the same way.
	got = splitSentences("What?! That must change.")
	if len(got) != 2 || got[0] != "What?!" || got[1] != "That must change." {
		t.Errorf("got %v, want [What?! That must change.]", got)
	}
	// A newline still splits.
	got = splitSentences("First line.\nSecond line.")
	if len(got) != 2 || got[0] != "First line." || got[1] != "Second line." {
		t.Errorf("got %v, want the two lines as two sentences", got)
	}
}
