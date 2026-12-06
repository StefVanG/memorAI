// The proposal step for model results (phase 3, task 4, design §7
// pass 2): the parsed window answer — one summary per session and
// its mined items — becomes review candidates through the phase-2
// mined write path, inside the job's per-session transaction, so the
// session's pass2 row and its proposals commit together and a stop
// mid-session leaves nothing behind.
//
// The model's output is a candidate, never a fact: source class S3,
// stated-unverified until the reviewer approves. The quotes in the
// evidence are never taken from the model's text: memorAI takes them
// from the cited session lines of the parsed session, secret-cleaned
// and cut to 500 chars — the reviewer checks the candidate against
// memorAI's own quotes.
//
// Dedupe is the phase-2 mined table: a hash the table already holds,
// in any state, is never proposed again — a rejection is remembered,
// even after the session grows (the summary's hash is the
// fingerprint plus the text; the digest is tracked in pass2, not in
// the hash). A normalized text that equals a current record in the
// scope is stored as duplicate. The summary is the only mined
// proposal allowed to supersede: a grown session gets a new summary
// for the same key, and the approval supersedes the old record
// through the record's own supersede path.
//
// The mined queue cap (mining_queue_max) applies to the whole
// session inside the transaction: when the session's proposals do
// not all fit in the remaining slots, ProposeTx returns ErrQueueFull
// and not one row is written by the call; the caller rolls the
// session's transaction back (no pass2 row: the session stays
// eligible) and stops the run.
package mining

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// ErrQueueFull is what ProposeTx returns when the session's
// proposals do not all fit in the mined queue's remaining slots: the
// caller rolls the session's transaction back (no pass2 row: the
// session stays eligible, nothing half-proposed is committed) and
// stops the run with the queue-full reason.
var ErrQueueFull = errors.New("queue full")

// The evidence caps of a model candidate (phase 3, task 4): the most
// cited lines a summary quotes (the parser's own cap on
// summary_lines) and an item quotes, and the longest one quote — a
// 500-char quote covers most of a cited turn (the turns sent are
// capped at 2000), and the reviewer can open the session for the
// rest.
const (
	maxSummaryEvidence = 5
	maxItemEvidence    = 3
	maxQuoteChars      = 500
)

// ProposeTx turns one session's parsed model answer into review
// candidates, inside the job's per-session write transaction (the
// session's pass2 row is written with the same db.Write, so a stop
// mid-session leaves nothing behind):
//
//   - the summary: a note under the stable key
//     summary.<adapter>.<session id>, the model's summary in the
//     text, one evidence per cited line (at most 5) with the quote
//     the session's own turn text at that line. When a current
//     record with that key exists, the proposal supersedes it — the
//     only mined proposal allowed to supersede: a grown session gets
//     a new summary.
//   - each item: the decision's choice (the question reads
//     "not recorded (mined)", the reason the stated one or
//     "reason not recorded (mined)" — the parser blanks a reason
//     nobody stated), the lesson's tried and outcome, the note's
//     text; the key mined.<slug>-<hash6> as in phase 2; one
//     evidence per cited line, at most 3, the quotes the session's
//     own turn text.
//
// Every candidate is source class S3 — a candidate, never a fact —
// and its hash goes through the mined table: a known hash, in any
// state, is never proposed again; a normalized text equal to a
// current record in the scope is stored as duplicate. The queue cap
// is checked for the whole session against the state the
// transaction sees: when the candidates do not all fit, ErrQueueFull
// is returned and no row was written by this call. It returns how
// many candidates were proposed and the audit events the caller's
// write commits.
func ProposeTx(tx *sql.Tx, cfg store.Config, s history.Session, scope string, res Result, batch int, now time.Time) (int, []db.Event, error) {
	queueMax := cfg.MiningQueueMax
	if queueMax <= 0 {
		queueMax = defaultQueueMax
	}
	turns := turnAtLine(s)

	// Every candidate is classified read-only, against the state
	// the write will see (the same transaction): a known hash, in
	// any state, is a no-op; a duplicate of a current record in the
	// scope is stored, not proposed; the rest need a queue slot.
	type cand struct {
		rec  records.Record
		hash string
		oc   candOutcome
	}
	sumRec := summaryRecord(s, scope, res.Summary, res.SummaryLines, turns, res.Cited)
	sumHash := summaryHash(s, res.Summary)
	oc, err := summaryCheckIn(tx, &sumRec, sumHash)
	if err != nil {
		return 0, nil, err
	}
	cands := []cand{{sumRec, sumHash, oc}}
	for _, it := range res.Items {
		rec, hash := itemRecord(it, s, scope, turns)
		oc, err := minedCheckIn(tx, &rec, hash, false)
		if err != nil {
			return 0, nil, err
		}
		cands = append(cands, cand{rec, hash, oc})
	}

	// In-run dedupe: every candidate was classified before any
	// insert, so a collision the database checks only see against
	// the stored state must be resolved here or the second write
	// hits a unique constraint and aborts the whole session (Codex
	// review E.11). Two windows that answer with the same item give
	// the same hash — the first is kept, the later ones are dropped
	// entirely (the kept one's mined row already covers the hash).
	// Two different items that land on the same short key (a
	// six-hex suffix or slug collision) are handled like the
	// database check in minedCheckIn: the first to the key keeps it,
	// the next moves to the full-digest key — and a key occupied in
	// the database, or already taken in this run, is a duplicate.
	seenHash := map[string]bool{}
	claimedKey := map[string]bool{}
	kept := cands[:0]
	for _, c := range cands {
		if seenHash[c.hash] {
			continue
		}
		seenHash[c.hash] = true
		if c.oc == candProposed && claimedKey[c.rec.Key] {
			fallback := minedKeyFull(c.rec.Key, c.hash)
			occ, err := keyOccupiedIn(tx, c.rec.Kind, fallback, c.rec.Scope)
			if err != nil {
				return 0, nil, err
			}
			if occ || claimedKey[fallback] {
				c.oc = candDuplicate
			} else {
				c.rec.Key = fallback
			}
		}
		if c.oc == candProposed {
			claimedKey[c.rec.Key] = true
		}
		kept = append(kept, c)
	}
	cands = kept

	// The queue cap, for the whole session: when the candidates do
	// not all fit in the remaining slots, the caller rolls the
	// session's transaction back and stops the run. The check runs
	// on the state the transaction sees, so the inserts it guards
	// cannot race it — and it counts the deduped candidates, the
	// repeated item needs one slot, not one per window that said it.
	var open int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM mined WHERE state='open'`).Scan(&open); err != nil {
		return 0, nil, fmt.Errorf("mining: read the mined queue: %w", err)
	}
	proposed := 0
	for _, c := range cands {
		if c.oc == candProposed {
			proposed++
		}
	}
	if proposed > queueMax-open {
		return 0, nil, ErrQueueFull
	}

	nowStr := now.UTC().Format(time.RFC3339)
	var events []db.Event
	for _, c := range cands {
		switch c.oc {
		case candNoop:
			// A hash the table already holds, in any state: never
			// proposed again, whatever the session did since. No
			// row, no event.
		case candDuplicate:
			evs, err := minedDuplicate(tx, c.hash, c.rec.Kind, c.rec.Scope, nowStr)
			if err != nil {
				return 0, nil, err
			}
			events = append(events, evs...)
		case candProposed:
			it, evs, err := minedWriteIn(tx, cfg, c.rec, c.hash, review.ModelProposer, now)
			if err != nil {
				return 0, nil, err
			}
			events = append(events, evs...)
			if batch > 0 {
				// The batch on the model's items only (migration
				// 8): the batch quality (task 5) decides what the
				// reviewer agent may approve from a flagged batch.
				if _, err := tx.Exec(`UPDATE review_items SET batch=? WHERE id=?`, batch, it.ID); err != nil {
					return 0, nil, err
				}
			}
		}
	}
	return proposed, events, nil
}

// summaryCheckIn classifies one session's summary candidate — the
// read-only half of its write, inside the open transaction: a known
// hash, in any state, is never proposed again (a rejected summary
// stays rejected even after the session grows); an open proposal for
// the same key is left alone — a pending decision is not swapped out
// from under the decider, and the new text is re-proposed on a later
// re-mine; a normalized text equal to a current record in the scope
// is a duplicate. The summary is the only mined proposal allowed to
// supersede the current record of its key, so the occupied-key guard
// the items get is skipped: a grown session's new summary targets
// the same key on purpose.
func summaryCheckIn(tx *sql.Tx, rec *records.Record, hash string) (candOutcome, error) {
	var known int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM mined WHERE hash=?`, hash).Scan(&known); err != nil {
		return candNoop, fmt.Errorf("mining: read the mined row for %s: %w", hash, err)
	}
	if known > 0 {
		return candNoop, nil
	}
	var openItem int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM review_items WHERE target=? AND fact_key=? AND scope=? AND state='open'`,
		rec.Kind, rec.Key, rec.Scope).Scan(&openItem); err != nil {
		return candNoop, err
	}
	if openItem > 0 {
		return candNoop, nil
	}
	dup, err := duplicateTextIn(tx, rec.Scope, rec.Text)
	if err != nil {
		return candNoop, err
	}
	if dup {
		return candDuplicate, nil
	}
	return candProposed, nil
}

// summaryKey is the stable key of a session's summary: a grown
// session gets a new summary for the same key, and the approval
// supersedes the current one — the only mined supersede.
func summaryKey(s history.Session) string {
	return "summary." + s.Adapter + "." + s.ID
}

// summaryHash is the mined identity of a session's summary: the
// fingerprint plus the normalized summary text. The session digest is
// deliberately out of the hash — a rejected summary is never
// re-proposed even after the session grows, and the digest is
// tracked in pass2.
func summaryHash(s history.Session, summary string) string {
	return minedHashFn("summary|" + s.Fingerprint() + "|" + normalizeText(summary))
}

// summaryRecord is the session's summary as a review record: a note
// under the stable key, the model's summary in the text with the
// session's adapter and start date, source class S3 — a candidate,
// never a fact — and one evidence per cited line (at most 5) with
// the quote the session's own turn text at that line, never the
// model's words. cited names what the lines are: the model's own
// citation, or the parser's fallback line — an uncited summary must
// not read as a cited one (finding 12).
func summaryRecord(s history.Session, scope, summary string, lines []int, turns map[int]history.Turn, cited bool) records.Record {
	date := sessionDateOf(s.Started)
	text := "Session summary (" + s.Adapter
	if date != "" {
		text += ", " + date
	}
	text += "): " + summary
	rec := records.Record{
		Kind: "note", Key: summaryKey(s), Scope: scope,
		Text: text, SourceClass: "S3",
	}
	label := "model summary, no citation (first line)"
	if cited {
		label = "model summary, cited line"
	}
	if len(lines) > maxSummaryEvidence {
		lines = lines[:maxSummaryEvidence]
	}
	evs := make([]facts.Evidence, 0, len(lines))
	for _, n := range lines {
		if t, ok := turns[n]; ok {
			evs = append(evs, citedEvidence(s, t, label))
		}
	}
	rec.Evidence = evs
	return rec
}

// itemRecord is one of the model's items as a review record: the
// decision's choice (the question reads "not recorded (mined)", the
// reason the stated one or "reason not recorded (mined)" — the
// parser blanks a reason nobody stated), the lesson's tried and
// outcome, the note's text. The hash is the item's identity in the
// mined table and the key mined.<slug>-<hash6> is built from it, as
// in phase 2; source class S3; one evidence per cited line, at most
// 3, the quotes the session's own turn text.
func itemRecord(it Item, s history.Session, scope string, turns map[int]history.Turn) (records.Record, string) {
	var rec records.Record
	switch it.Kind {
	case "decision":
		reason := it.Reason
		if reason == "" {
			reason = "reason not recorded (mined)"
		}
		rec = records.Record{
			Kind: "decision", Text: it.Text,
			Question: "not recorded (mined)", Reason: reason,
		}
	case "lesson":
		rec = records.Record{Kind: "lesson", Text: it.Text, Outcome: it.Outcome}
	default: // note
		rec = records.Record{Kind: "note", Text: it.Text}
	}
	hash := minedHash(it.Kind, scope, it.Text)
	rec.Key = minedKey(minedSlug(it.Text, it.Kind), hash)
	rec.Scope = scope
	rec.SourceClass = "S3"
	lines := it.Lines
	if len(lines) > maxItemEvidence {
		lines = lines[:maxItemEvidence]
	}
	evs := make([]facts.Evidence, 0, len(lines))
	for _, n := range lines {
		if t, ok := turns[n]; ok {
			evs = append(evs, citedEvidence(s, t, "model-mined, cited line"))
		}
	}
	rec.Evidence = evs
	return rec, hash
}

// turnAtLine is the parsed session's turns keyed by line: the first
// turn of a line is the line's say turn (the user's or the agent's
// text), the one the evidence quotes.
func turnAtLine(s history.Session) map[int]history.Turn {
	turns := make(map[int]history.Turn, len(s.Turns))
	for _, t := range s.Turns {
		if _, ok := turns[t.Line]; !ok {
			turns[t.Line] = t
		}
	}
	return turns
}

// citedEvidence is one evidence entry for a cited session line: the
// session locator (adapter, fingerprint, the line, the turn's time
// as observed_at), the summary naming the adapter, the turn's date
// and the line's role in the candidate — no turn text, which stays
// out of the store's index fields, as phase 2's evidence summary
// does — and the quote the turn's own text: secret-cleaned and cut
// to 500 chars, never taken from the model's words.
func citedEvidence(s history.Session, t history.Turn, what string) facts.Evidence {
	quote, _ := secrets.Clean(t.Text)
	return facts.Evidence{
		SourceClass: "S3", Kind: "session",
		Adapter: s.Adapter, SessionFP: s.Fingerprint(),
		LineStart: t.Line, ObservedAt: t.Time,
		Summary: turnLineSummary(s.Adapter, t.Time, what),
		Quote:   cutTo(quote, maxQuoteChars),
	}
}

// sessionDateOf is the date the summary record names: the session's
// start time as a date, empty when it does not parse (the text then
// drops the date part, as phase 2's evidence summary drops it).
func sessionDateOf(ts string) string {
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.UTC().Format("2006-01-02")
	}
	return ""
}

// turnLineSummary is one cited-line evidence's summary: the
// adapter, the cited turn's date and the line's role in the
// candidate — no turn text.
func turnLineSummary(adapter, ts, what string) string {
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return fmt.Sprintf("%s session, %s: %s", adapter, t.UTC().Format("2006-01-02"), what)
	}
	return fmt.Sprintf("%s session: %s", adapter, what)
}
