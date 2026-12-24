// Package recall answers from the store (design §4). Query runs
// three passes — an exact key match over facts and records, the
// records' scoped FTS5 search, and a case-insensitive substring
// match over fact keys and values — and every pass filters by
// scope before limiting, so an out-of-scope row can never take a
// slot. A decision or lesson answer carries its full chain of
// earlier versions, oldest last: supersede, never delete, so "what
// was it before, and why did it change" stays answerable. A
// decision without a reason renders as "reason: not recorded" —
// never invented (Review Focus 1). Brief is the session-start
// report (rules, current decisions and lessons, the pending
// count) bounded in bytes; Instructions is the preamble plus the
// current in-scope rules with their citation for the MCP
// initialize response (Review Focus 4). Every line that is
// printed goes through secrets.Redact: the store can be edited by
// hand, and these texts go into terminals and agent context.
package recall

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
)

// DefaultBriefBytes caps the brief the CLI and the MCP server
// print: a session-start report must not flood the agent's
// context, and a store with thousands of records must not either.
const DefaultBriefBytes = 8192

// instructionsMaxBytes caps the MCP instructions (design §3): the
// rules are short and cited, and the text is sent in every
// session's first message.
const instructionsMaxBytes = 4096

// moreLine is the final line of a capped brief: it points at the
// command that reaches what the cap cut.
const moreLine = "… more: run memorai query"

// decidedWindowDays is how far back the brief's "Decided for you by
// the reviewer agent:" section and its "Done alone" section reach
// (phase 1, task 8; phase 4, task 5): the same 7 days as the
// summary's default window.
const decidedWindowDays = 7

// briefDoneCap caps the brief's "Done alone (memorai summary):"
// section: a session-start report must not flood the agent's
// context, and memorai summary reaches the rest.
const briefDoneCap = 20

// PreambleV1 is the preamble before the impact call was named (phase
// 5, task 4): instruction files that still hold the old startup
// snippet must be skipped by mining like the current one, not mined
// as a statement.
const PreambleV1 = "memorAI is this user's shared memory. Call memorai_brief at the start of a session and memorai_query before answering from memory. Record what the user tells you with memorai_note, memorai_decision, memorai_lesson or memorai_rule (said_by: user)."

// Preamble is the fixed first paragraph of the MCP instructions and
// of the setup snippet (task 4): it tells an agent what to do with
// memorAI even when it ignores the server instructions (design §3
// keeps it as the fallback for such agents), names the impact call —
// what a change touches — before a plan is made (design §5), and
// names the two picture calls: agents call the tools this text names
// and few others (in clients that load tool descriptions on demand,
// a description is not read until the tool is chosen), and the
// picture went unused in every repo whose briefs did not ask for it
// (2026-12-15). Every version starts with PreambleV1, so mining's
// check for PreambleV1 skips every pasted version.
const Preamble = PreambleV1 + " Call memorai_impact before planning a change." +
	" At the start of a task call memorai_picture with the files it names, and at the end memorai_picture_update for the code you read."

// Answer is one hit of a query: either a current record (any
// kind) or a current fact. Chain holds the full history of the
// decision or lesson, oldest last — the earlier choices and, for
// each, the reason the row that replaced it recorded; empty for
// notes, rules and facts.
type Answer struct {
	Kind        string
	Key         string
	Scope       string
	Text        string
	Status      string
	SourceClass string
	ValidFrom   string
	Record      *records.Record
	Fact        *facts.Fact
	Chain       []records.Record
	// EvidenceStatus is the resolved state of each evidence, in the
	// evidence's own order (phase 1, task 5): filled by Query when
	// it is given a resolver, nil when the resolver is nil (the
	// tests and the brief). Render appends " [<status>]" to each
	// evidence line whose status is not ok.
	EvidenceStatus []resolve.Status
}

// Query answers text against the store, in three passes:
//
//  1. an exact key match — a record (any kind) or a fact whose key
//     is exactly text, current, in scopes;
//  2. records.Search — every word of text in a current record's
//     indexed columns, scope-filtered in SQL before ranking and
//     limiting;
//  3. current facts in scopes whose key or value contains text
//     (case-insensitive).
//
// The passes are de-duplicated — a record by (kind, key, scope), a
// fact by key — and the result is at most limit. Every pass
// filters by scope before limiting.
//
// When res is non-nil, each answer's evidence is resolved against
// it (Answer.EvidenceStatus, in the evidence's own order) and Render
// marks the non-ok lines; nil resolves nothing (the tests and the
// brief) (phase 1, task 5).
func Query(d *db.DB, text string, scopes []string, limit int, res *resolve.Resolver) ([]Answer, error) {
	if limit <= 0 || len(scopes) == 0 {
		return nil, nil
	}
	var out []Answer
	seen := map[string]bool{}
	// evidenceStatuses resolves the answer's evidence in the
	// evidence's own order when a resolver was given; nil = do not
	// resolve (the tests and the brief).
	evidenceStatuses := func(ev []facts.Evidence) []resolve.Status {
		if res == nil || len(ev) == 0 {
			return nil
		}
		st := make([]resolve.Status, len(ev))
		for i := range ev {
			st[i] = res.Resolve(ev[i])
		}
		return st
	}
	addRecord := func(r records.Record) error {
		id := r.Kind + "\x00" + r.Key + "\x00" + r.Scope
		if seen[id] {
			return nil
		}
		seen[id] = true
		a := Answer{Kind: r.Kind, Key: r.Key, Scope: r.Scope, Text: r.Text,
			Status: r.Status, SourceClass: r.SourceClass, ValidFrom: r.ValidFrom,
			Record: &r, EvidenceStatus: evidenceStatuses(r.Evidence)}
		var err error
		a.Chain, err = chain(d, r)
		if err != nil {
			return err
		}
		out = append(out, a)
		return nil
	}
	addFact := func(f facts.Fact) {
		if seen["fact\x00"+f.Key] {
			return
		}
		seen["fact\x00"+f.Key] = true
		out = append(out, Answer{Kind: "fact", Key: f.Key, Scope: f.Scope,
			Text: f.Value, Status: f.Status, SourceClass: f.SourceClass,
			ValidFrom: f.ValidFrom, Fact: &f,
			EvidenceStatus: evidenceStatuses(f.Evidence)})
	}

	// Pass 1: the exact key. Current (kind, key, scope) rows only,
	// in the store's deterministic kind, key, scope order; the scope
	// filter runs in SQL, before anything is limited.
	var allFacts []facts.Fact
	if text != "" {
		all, err := records.Current(d, "", scopes)
		if err != nil {
			return nil, err
		}
		for i := range all {
			if all[i].Key == text {
				if err := addRecord(all[i]); err != nil {
					return nil, err
				}
			}
		}
		// All current facts, loaded once for this pass and for the
		// substring pass below.
		allFacts, err = facts.List(d)
		if err != nil {
			return nil, err
		}
		for i := range allFacts {
			if allFacts[i].Key == text && inScopes(allFacts[i].Scope, scopes) {
				addFact(allFacts[i])
			}
		}
	}

	// Pass 2: full-text search over the current records.
	hits, err := records.Search(d, text, scopes, limit)
	if err != nil {
		return nil, err
	}
	for i := range hits {
		if err := addRecord(hits[i]); err != nil {
			return nil, err
		}
	}

	// Pass 3: fact keys and values, case-insensitive. The match runs
	// on the stored values in Go (like the MCP fact search), so the
	// scope filter is explicit; the reply is redacted by Render.
	if text != "" {
		q := strings.ToLower(text)
		for i := range allFacts {
			if len(out) >= limit {
				break
			}
			if !inScopes(allFacts[i].Scope, scopes) {
				continue
			}
			if strings.Contains(strings.ToLower(allFacts[i].Key), q) ||
				strings.Contains(strings.ToLower(allFacts[i].Value), q) {
				addFact(allFacts[i])
			}
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// inScopes reports whether scope is one of scopes.
func inScopes(scope string, scopes []string) bool {
	for _, s := range scopes {
		if scope == s {
			return true
		}
	}
	return false
}

// chain returns the full history of a decision or lesson, oldest
// last (records.History is newest first), or nil for the other
// kinds: a note or rule that changed keeps its superseded rows in
// the store, but only decisions and lessons answer "what was it
// before, and why did it change" (design §4).
func chain(d *db.DB, r records.Record) ([]records.Record, error) {
	if r.Kind != "decision" && r.Kind != "lesson" {
		return nil, nil
	}
	h, err := records.History(d, r.Kind, r.Key, r.Scope)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(h)-1; i < j; i, j = i+1, j-1 {
		h[i], h[j] = h[j], h[i]
	}
	return h, nil
}

// Render renders a as the multi-line answer the CLI and the MCP
// query tool print: the first line carries the kind, key, scope,
// status, source class and validity; then the kind's fields, each
// evidence (flagged as the agent's account when it is one), and for
// a decision or lesson each earlier row of the chain with the
// reason the row that replaced it recorded. Every field goes
// through secrets.Redact (design §8).
func Render(a Answer) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s [%s] (%s, %s, since %s)\n",
		secrets.Redact(a.Kind), secrets.Redact(a.Key), secrets.Redact(a.Scope),
		secrets.Redact(a.Status), secrets.Redact(a.SourceClass), secrets.Redact(a.ValidFrom))
	if r := a.Record; r != nil {
		switch r.Kind {
		case "decision":
			field(&b, "question", r.Question)
			field(&b, "choice", r.Text)
			if r.Reason == "" {
				b.WriteString("reason: not recorded\n")
			} else {
				field(&b, "reason", r.Reason)
			}
		case "lesson":
			field(&b, "tried", r.Text)
			field(&b, "outcome", r.Outcome)
			if r.Reason == "" {
				b.WriteString("why: not recorded\n")
			} else {
				field(&b, "why", r.Reason)
			}
			if r.Conditions != "" {
				field(&b, "conditions", r.Conditions)
			}
		default: // note, rule
			field(&b, "text", r.Text)
		}
		for i := range r.Evidence {
			evidenceLine(&b, r.Evidence[i], a.EvidenceStatus, i)
		}
		// Each earlier row of the chain (the current row is the
		// last one and was rendered above): when it left the
		// current view, what it said, and why the row that
		// replaced it changed.
		for i := 0; i+1 < len(a.Chain); i++ {
			because := a.Chain[i+1].WhyChanged
			if because == "" {
				because = "not recorded"
			}
			fmt.Fprintf(&b, "before %s: %s — changed because: %s\n",
				a.Chain[i].ValidTo, secrets.Redact(a.Chain[i].Text), secrets.Redact(because))
		}
	}
	if f := a.Fact; f != nil {
		field(&b, "value", f.Value)
		for i := range f.Evidence {
			evidenceLine(&b, f.Evidence[i], a.EvidenceStatus, i)
		}
	}
	return b.String()
}

// field appends one "label: value" line, redacted.
func field(b *strings.Builder, label, value string) {
	b.WriteString(label + ": " + secrets.Redact(value) + "\n")
}

// evidenceLine appends one "evidence: <summary>" line, flagged as
// the agent's account when the evidence is one, and carries the
// resolved status in brackets when it was resolved and is not ok
// (phase 1, task 5): a non-ok status is information the reader
// needs, an ok one is the normal case.
func evidenceLine(b *strings.Builder, e facts.Evidence, statuses []resolve.Status, i int) {
	b.WriteString("evidence: " + secrets.Redact(e.Summary))
	if e.AgentsAccount {
		b.WriteString(" (agent's account)")
	}
	if i < len(statuses) && statuses[i] != "" && statuses[i] != resolve.OK {
		b.WriteString(" [" + string(statuses[i]) + "]")
	}
	b.WriteString("\n")
}

// Brief is the session-start report (design §3): the rules first,
// then the current decisions (newest first, at most 20) and
// lessons (newest first, at most 10), then, under "Done alone
// (memorai summary):", the changes the ledger applied alone by
// policy in the last 7 days, scoped to the brief's own scopes — a
// record or fact in its scope, an edge when one of its ends' repos
// is in the scopes (a global-only brief sees no edge), at most 20
// lines (phase 4, task 5) — then
// what the reviewer agent decided for the user in the last 7 days
// (DecidedByOthers — the session-start brief says what happened
// while the agent was away, the policy's own changes are the Done
// alone section, the mined ones reduced to count lines — scoped to
// the brief's own scopes, the same rule as Done alone; the
// store-wide list stays memorai summary's (phase 4, review round 1,
// C3) — then the two pending counts: the user's queue ("Pending
// review") and the mined candidates that wait for the reviewer
// agent. Each line is
// the short form "- <key>: <text> [<first evidence summary>]" — the
// citation on the same line (design §4: only current, scoped rules
// go into the brief, with citations). The output — headers, lines
// and the overflow pointer — never exceeds maxBytes: the longest
// prefix of lines that leaves room for the pointer is printed, and
// the pointer is appended when the cap or the byte budget cut
// anything.
func Brief(d *db.DB, scopes []string, maxBytes int, now time.Time) (string, error) {
	if len(scopes) == 0 {
		return "", nil
	}
	rules, err := records.Current(d, "rule", scopes)
	if err != nil {
		return "", err
	}
	decisions, err := records.Current(d, "decision", scopes)
	if err != nil {
		return "", err
	}
	decisions = newestFirst(decisions)
	if len(decisions) > 20 {
		decisions = decisions[:20]
	}
	lessons, err := records.Current(d, "lesson", scopes)
	if err != nil {
		return "", err
	}
	lessons = newestFirst(lessons)
	if len(lessons) > 10 {
		lessons = lessons[:10]
	}
	var all []string
	addSection := func(header string, rs []records.Record) {
		if len(rs) == 0 {
			return
		}
		all = append(all, header)
		for i := range rs {
			all = append(all, ShortLine(rs[i]))
		}
	}
	addSection("Rules", rules)
	addSection("Decisions", decisions)
	addSection("Lessons", lessons)
	// The changes the ledger applied alone by policy in the last 7
	// days, scoped to this brief's own scopes (phase 4, task 5): the
	// session-start report says what was done without the user, in
	// the repos the brief is for. Capped at 20 lines, the rest
	// reached through memorai summary --all (its own pointer is the
	// overflow pointer, computed at the cut); quiet when there are
	// none. The content lines' position in all is remembered: the
	// cut needs to know how many of them the final output kept.
	done, err := review.DoneAlone(d, now.Add(-decidedWindowDays*24*time.Hour), scopes)
	if err != nil {
		return "", err
	}
	doneContentStart, doneContentEnd := -1, -1
	if len(done) > 0 {
		rs, err := repos.Load(d)
		if err != nil {
			return "", err
		}
		all = append(all, "Done alone (memorai summary):")
		doneContentStart = len(all)
		shown := done
		if len(shown) > briefDoneCap {
			shown = shown[:briefDoneCap]
		}
		for i := range shown {
			line, err := review.DoneAloneLine(d.SQL(), shown[i], rs)
			if err != nil {
				return "", err
			}
			all = append(all, line)
		}
		doneContentEnd = len(all)
	}
	decided, err := review.DecidedByOthers(d, now.Add(-decidedWindowDays*24*time.Hour))
	if err != nil {
		return "", err
	}
	// Only the decisions the brief's scopes can see (phase 4, review
	// round 1, C3): a record or fact in its scope, an edge when one
	// of its ends' repos is in the scopes — the same rule the Done
	// alone section filters with. The store-wide list still feeds
	// memorai summary.
	{
		in := decided[:0]
		for _, it := range decided {
			if review.VisibleInScopes(it, scopes) {
				in = append(in, it)
			}
		}
		decided = in
	}
	if len(decided) > 0 {
		// The mined items do not list out here: the user's brief
		// carries what the agent decided about the user's own
		// proposals line by line, and the mined queue is reduced to
		// one count line per decider.
		var listed []review.Item
		for _, it := range decided {
			if !review.IsMachineProposer(it.Proposer) {
				listed = append(listed, it)
			}
		}
		minedLines := review.MinedDecisionLines(decided)
		if len(listed) > 0 || len(minedLines) > 0 {
			// The ends of a decided edge item render with the
			// repos' logical names, like every other review line.
			rs, err := repos.Load(d)
			if err != nil {
				return "", err
			}
			all = append(all, "Decided for you by the reviewer agent:")
			for i := range listed {
				all = append(all, review.DecidedLine(listed[i], rs))
			}
			all = append(all, minedLines...)
		}
	}
	// The pending queue in two counts (phase 2, task 3): the user's
	// own queue waits for the user, the mined candidates wait for
	// the configured reviewer agent — each line prints only when
	// its count is non-zero.
	forUser, mined, err := review.Counts(d)
	if err != nil {
		return "", err
	}
	if forUser > 0 {
		all = append(all, fmt.Sprintf("Pending review: %d", forUser))
	}
	if mined > 0 {
		all = append(all, fmt.Sprintf("Mined candidates with the reviewer agent: %d", mined))
	}
	// How many leading lines fit the budget, before the pointer.
	written, used := 0, 0
	for written < len(all) && used+len(all[written])+1 <= maxBytes {
		used += len(all[written]) + 1
		written++
	}
	// The overflow pointer (phase 4, review round 2, D3): when the
	// Done-alone cap or the byte budget dropped Done-alone entries,
	// it names memorai summary --all with their count — plain
	// memorai summary caps its Done alone section at 20 lines
	// itself, and memorai query cannot reach the alone history or an
	// edge; any other cut points at the query. Its space is
	// reserved: lines are dropped from the end until it fits, so
	// the output never exceeds maxBytes.
	doneShown := func(written int) int {
		if doneContentStart < 0 {
			return 0
		}
		n := written - doneContentStart
		if n < 0 {
			n = 0
		}
		if max := doneContentEnd - doneContentStart; n > max {
			n = max
		}
		return n
	}
	pointer := ""
	for {
		dropped := len(done) - doneShown(written)
		pointer = ""
		if written < len(all) || dropped > 0 {
			pointer = moreLine
			if dropped > 0 {
				pointer = fmt.Sprintf("… %d more (memorai summary --all)", dropped)
			}
		}
		if pointer == "" || used+len(pointer)+1 <= maxBytes {
			break
		}
		if written == 0 {
			break // even the pointer alone does not fit
		}
		written--
		used -= len(all[written]) + 1
	}
	var b strings.Builder
	for i := 0; i < written; i++ {
		b.WriteString(all[i])
		b.WriteString("\n")
	}
	if pointer != "" && used+len(pointer)+1 <= maxBytes {
		b.WriteString(pointer)
		b.WriteString("\n")
	}
	return b.String(), nil
}

// ShortLine is the brief's one-line form: "- <key>: <text>" plus the
// record's first evidence summary in brackets — the citation, kept
// on one line. A lesson's text is "<tried> → <outcome>": the brief
// keeps what was tried and what happened, not just the attempt. The
// page marks the brief's lines by it.
func ShortLine(r records.Record) string {
	text := r.Text
	if r.Kind == "lesson" && r.Outcome != "" {
		text = r.Text + " → " + r.Outcome
	}
	l := "- " + secrets.Redact(r.Key) + ": " + secrets.Redact(text)
	if len(r.Evidence) > 0 {
		l += " [" + secrets.Redact(r.Evidence[0].Summary) + "]"
	}
	return l
}

// newestFirst sorts rs by valid_from (then row) descending: the
// most recent versions lead a capped list.
func newestFirst(rs []records.Record) []records.Record {
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].ValidFrom != rs[j].ValidFrom {
			return rs[i].ValidFrom > rs[j].ValidFrom
		}
		return rs[i].Row > rs[j].Row
	})
	return rs
}

// Instructions is the text the MCP server puts in its initialize
// response (design §3, Review Focus 4): the preamble, then the
// current in-scope rules with their citation, capped at 4096 bytes
// total. A rule that does not fit is left out, never truncated: a
// half-printed rule is worse than none, and memorai_brief carries
// the rest.
func Instructions(d *db.DB, scopes []string) (string, error) {
	rules, err := records.Current(d, "rule", scopes)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(Preamble)
	b.WriteString("\n")
	if len(rules) > 0 {
		b.WriteString("Rules:\n")
		for i := range rules {
			l := ShortLine(rules[i])
			if b.Len()+len(l)+1 > instructionsMaxBytes {
				break
			}
			b.WriteString(l)
			b.WriteString("\n")
		}
	}
	return b.String(), nil
}
