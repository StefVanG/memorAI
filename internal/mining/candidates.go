// The mined candidates (phase 2, task 3): every extracted user
// sentence becomes one of four outcomes, and each outcome is
// remembered so a later run does not act on it twice.
//
//   - proposed: the sentence is proposed as a review item for the
//     reviewer agent (proposer memorai-mining), its mined row is
//     open, and the item, the audit events and the mined row land in
//     one transaction;
//   - no-op: the candidate's hash is already stored in any state —
//     re-runs stay idempotent and a rejection is remembered;
//   - duplicate: the candidate's normalized text equals a current
//     record in its scope, or its key — even the full-digest one —
//     is occupied: memory holds it, so the mined row is stored as
//     duplicate and nothing is proposed;
//   - dropped: the secret cleaning left the sentence empty or more
//     than half of its words dropped — a secret, not a statement: it
//     is counted and never stored.
//
// Every source text passes secrets.Clean before it is stored or
// queued (design §8): certain and uncertain spans are dropped and
// counted, never redacted-and-kept. The mined queue is capped by
// mining_queue_max open items: at the cap the run stops proposing
// and the remaining sources stay pending (reason queue full).
package mining

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// defaultQueueMax is the built-in mining_queue_max: the most mined
// items open at once before the backfill stops proposing.
const defaultQueueMax = 200

// candOutcome is what one candidate's write produced.
type candOutcome int

const (
	candNoop      candOutcome = iota // the hash is already stored: nothing to do
	candProposed                     // review item + mined row open
	candDuplicate                    // memory holds it: mined row duplicate
	candDropped                      // the secret cleaning left nothing worth keeping
	candQueueFull                    // the mined queue hit its cap: the run stops
)

// processSession mines the parsed session s: it extracts the marked
// user sentences and turns each into an outcome, folding the
// turn-and-line skip counts into rep. It returns how many
// candidates the session carried, the certain and uncertain secret
// spans dropped from its text, and whether the mined queue hit its
// cap (the caller then leaves this source and the sources after it
// pending, reason queue full).
func processSession(d *db.DB, cfg store.Config, s history.Session, now time.Time, rep *Report) (int, int, int, bool, error) {
	cands, skips := Extract(s, ExtractConfigFrom(cfg))
	for reason, n := range skips {
		if rep.TurnSkips == nil {
			rep.TurnSkips = map[string]int{}
		}
		rep.TurnSkips[reason] += n
	}
	scope, err := sessionScope(d, s.CWD)
	if err != nil {
		return 0, 0, 0, false, err
	}
	queueMax := cfg.MiningQueueMax
	if queueMax <= 0 {
		queueMax = defaultQueueMax
	}
	droppedC, droppedU := 0, 0
	for i, cand := range cands {
		outcome, dc, du, err := oneCandidate(d, cfg, scope, s, cand, queueMax, now)
		droppedC += dc
		droppedU += du
		if err != nil {
			return i, droppedC, droppedU, false, err
		}
		switch outcome {
		case candProposed:
			rep.Proposed++
		case candDropped:
			rep.DroppedCandidates++
		case candQueueFull:
			return i + 1, droppedC, droppedU, true, nil
		}
	}
	return len(cands), droppedC, droppedU, false, nil
}

// oneCandidate turns one candidate into its outcome. The known hash,
// the duplicate and the queue-full checks run inside the same
// transaction as the write they guard (minedProposalTx), and a
// proposed candidate's review item, audit events and mined row land
// in one db.Write.
func oneCandidate(d *db.DB, cfg store.Config, scope string, s history.Session, cand Candidate, queueMax int, now time.Time) (candOutcome, int, int, error) {
	text, dt := secrets.Clean(cand.Text)
	ctx, dc := secrets.Clean(cand.Context)
	certain := dt.Certain + dc.Certain
	uncertain := dt.Uncertain + dc.Uncertain
	// A sentence the cleaning emptied, or of which more than half
	// the words were dropped, is a secret rather than a statement:
	// dropped and counted, never stored.
	if text == "" || (certain+uncertain)*2 > wordCount(text) {
		return candDropped, certain, uncertain, nil
	}
	rec := recordOf(cand, text, ctx)
	hash := minedHash(rec.Kind, scope, text)
	rec.Key = minedKey(minedSlug(text, rec.Kind), hash)
	rec.Scope = scope
	rec.SourceClass = "S1"
	rec.Evidence = []facts.Evidence{{
		SourceClass: "S1", Kind: "session",
		Adapter: s.Adapter, SessionFP: s.Fingerprint(),
		LineStart: cand.Line, ObservedAt: cand.Time,
		Summary: evidenceSummary(s.Adapter, cand.Time),
		Quote:   text,
	}}
	outcome, err := minedProposalTx(d, cfg, rec, hash, queueMax, now)
	if err != nil {
		return candNoop, certain, uncertain, err
	}
	return outcome, certain, uncertain, nil
}

// minedProposalTx is the mined write path shared by the session
// sentences (oneCandidate) and the instruction and memory file units
// (mineFile, phase 2, task 4): a known hash is never
// proposed again, whatever its state — re-runs stay idempotent and a
// rejection is remembered — a duplicate of a current record in the
// scope is stored as duplicate, not proposed, an open item for the
// same key guards the 6-hex hash and slug collisions, the queue cap
// stops the run, and a proposed candidate's review item, audit
// events and mined row land in the one transaction this write is.
// rec must already be cleaned, keyed and scoped; hash is the mined
// row's identity (the retraction proposals of task 4 use their own
// hash through the same path). The checks and the write run in the
// one transaction: minedCheckIn classifies against the state the
// write will see, and the queue cap counts that same state's open
// mined rows.
func minedProposalTx(d *db.DB, cfg store.Config, rec records.Record, hash string, queueMax int, now time.Time) (candOutcome, error) {
	outcome := candNoop
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		oc, err := minedCheckIn(tx, &rec, hash, false)
		if err != nil {
			return nil, err
		}
		switch oc {
		case candNoop:
			// A legal no-op write: no row change, no event.
			return nil, nil
		case candDuplicate:
			return minedDuplicate(tx, hash, rec.Kind, rec.Scope, now.UTC().Format(time.RFC3339))
		}
		// The mined queue is at its cap: not proposed; the source
		// stays pending and the run stops.
		var open int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM mined WHERE state='open'`).Scan(&open); err != nil {
			return nil, err
		}
		if open >= queueMax {
			outcome = candQueueFull
			return nil, nil
		}
		_, evs, err := minedWriteIn(tx, cfg, rec, hash, review.MinerProposer, now)
		if err != nil {
			return nil, err
		}
		outcome = candProposed
		return evs, nil
	})
	return outcome, err
}

// minedCheckIn is the read-only half of the mined write path, run
// inside the open write transaction — the same state the write will
// see: a hash the table already holds, in any state, is a no-op
// (re-runs stay idempotent, a rejection is remembered); a duplicate
// of a current record in the scope is stored, not proposed (mining
// never re-asks what memory holds); the occupied key — an open
// proposal (a six-hex hash or slug collision with a different
// statement) or a current record of the same kind and scope (its
// text necessarily differs: the same text was the duplicate case
// above) — moves the candidate to the key carrying the full digest,
// the collision only ever living in the six-hex suffix and the
// digest being unique per candidate, and a fallback key occupied
// too is a duplicate (Codex fix A.8). skipKeyGuard is the summary's
// exception (phase 3, task 4): a grown session's new summary
// supersedes the current record of its key, so the guard would only
// stand in the way. rec must be keyed and scoped; on candProposed
// rec.Key carries the key the proposal lands on. It writes nothing.
func minedCheckIn(tx *sql.Tx, rec *records.Record, hash string, skipKeyGuard bool) (candOutcome, error) {
	var known int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM mined WHERE hash=?`, hash).Scan(&known); err != nil {
		return candNoop, fmt.Errorf("mining: read the mined row for %s: %w", hash, err)
	}
	if known > 0 {
		return candNoop, nil
	}
	dup, err := duplicateTextIn(tx, rec.Scope, rec.Text)
	if err != nil {
		return candNoop, err
	}
	if dup {
		return candDuplicate, nil
	}
	if skipKeyGuard {
		return candProposed, nil
	}
	occ, err := keyOccupiedIn(tx, rec.Kind, rec.Key, rec.Scope)
	if err != nil {
		return candNoop, err
	}
	if occ {
		fallback := minedKeyFull(rec.Key, hash)
		occ, err = keyOccupiedIn(tx, rec.Kind, fallback, rec.Scope)
		if err != nil {
			return candNoop, err
		}
		if occ {
			return candDuplicate, nil
		}
		rec.Key = fallback
	}
	return candProposed, nil
}

// keyOccupiedIn reports whether key is taken in scope for kind: an
// open review item on it, or a current record (not superseded or
// retracted) of the same kind. The mined write path (minedCheckIn's
// six-hex key guard) and the model candidates' in-run key
// reservation (ProposeTx) share it: a key two candidates would both
// want must be told occupied whether the collision lives in the
// database or in the run itself.
func keyOccupiedIn(tx *sql.Tx, kind, key, scope string) (bool, error) {
	var n int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM review_items WHERE target=? AND fact_key=? AND scope=? AND state='open'`,
		kind, key, scope).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM records WHERE kind=? AND key=? AND scope=?
		 AND status NOT IN ('superseded','retracted')`,
		kind, key, scope).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// duplicateTextIn reports whether a current record of scope carries
// a text equal to text normalized: the duplicate check shared by the
// session sentences, the file units and the model's candidates.
func duplicateTextIn(tx *sql.Tx, scope, text string) (bool, error) {
	norm := normalizeText(text)
	rows, err := tx.Query(
		`SELECT text FROM records WHERE scope=? AND status NOT IN ('superseded','retracted')`, scope)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return false, err
		}
		if normalizeText(t) == norm {
			return true, nil
		}
	}
	return false, rows.Err()
}

// minedWriteIn is the write half of the mined path, inside the
// caller's open transaction: the candidate's review item (the
// proposer's), its audit events, and the mined row (open, the item's
// id) with its event. The queue cap is not here: the caller checked
// it — per candidate for the backfill, for the whole session for
// the job's ProposeTx — against the state the transaction sees.
func minedWriteIn(tx *sql.Tx, cfg store.Config, rec records.Record, hash, proposer string, now time.Time) (review.Item, []db.Event, error) {
	it, evs, err := review.ProposeRecordTx(tx, cfg, proposer, rec, now)
	if err != nil {
		return review.Item{}, nil, err
	}
	if err := insertMinedRowTx(tx, hash, rec.Kind, rec.Scope, it.ID, "open", now.UTC().Format(time.RFC3339)); err != nil {
		return review.Item{}, nil, err
	}
	evs = append(evs, minedEvent("mine", "open", hash, it.ID))
	return it, evs, nil
}

// minedDuplicate stores the mined row as duplicate and returns its
// audit event.
func minedDuplicate(tx *sql.Tx, hash, kind, scope, nowStr string) ([]db.Event, error) {
	if err := insertMinedRowTx(tx, hash, kind, scope, 0, "duplicate", nowStr); err != nil {
		return nil, err
	}
	return []db.Event{minedEvent("duplicate", "duplicate", hash, 0)}, nil
}

// insertMinedRowTx stores one mined row; the hash is its primary key
// and the row is never updated in place but closed (state approved
// or rejected) by the decision's write.
func insertMinedRowTx(tx *sql.Tx, hash, kind, scope string, itemID int64, state, firstSeen string) error {
	_, err := tx.Exec(
		`INSERT INTO mined(hash, kind, scope, item_id, state, first_seen) VALUES(?,?,?,?,?,?)`,
		hash, kind, scope, itemID, state, firstSeen)
	return err
}

// minedEvent is the audit event of a mined-row change: the hash
// identifies the row; the audit never carries source text.
func minedEvent(op, state, hash string, itemID int64) db.Event {
	return db.Event{
		Actor: review.MinerProposer, Op: op, Table: "mined",
		RecordID: hash,
		After:    fmt.Sprintf(`{"state":"%s","item_id":%d}`, state, itemID),
	}
}

// recordOf turns a cleaned candidate into the record its proposal
// carries: a rule and a note keep the sentence; a decision is split
// into the choice and the because reason that was joined to it; a
// correction becomes a lesson — what was tried (the agent step being
// corrected) and what happened (the user's correction).
func recordOf(cand Candidate, text, context string) records.Record {
	switch cand.Kind {
	case "decision":
		sents := splitSentences(text)
		rec := records.Record{
			Kind: "decision", Text: sents[0],
			Question: "not recorded (mined)",
		}
		if len(sents) > 1 && startsWithReason(sents[1]) {
			rec.Reason = sents[1]
		}
		return rec
	case "correction":
		tried := context
		if tried == "" {
			tried = "the agent's previous step (no text)"
		}
		return records.Record{Kind: "lesson", Text: tried, Outcome: text}
	default: // rule, note
		return records.Record{Kind: cand.Kind, Text: text}
	}
}

// slugWordRe is one word of a mined key's slug.
var slugWordRe = regexp.MustCompile(`[a-z0-9]+`)

// minedSlug is the key's slug: the first five [a-z0-9] words of the
// lowercased text joined by '-', at most 40 characters (a word torn
// at the cut is dropped whole). A text without such words falls back
// to the record's kind.
func minedSlug(text, fallback string) string {
	words := slugWordRe.FindAllString(strings.ToLower(text), 5)
	if len(words) == 0 {
		return fallback
	}
	slug := strings.Join(words, "-")
	if len(slug) > 40 {
		if i := strings.LastIndexByte(slug[:40], '-'); i > 0 {
			slug = slug[:i]
		} else {
			slug = slug[:40]
		}
	}
	return slug
}

// minedHashFn computes one mined identity: the full SHA-256 hex of
// the input. The full digest is the mined row's identity (Codex fix
// A.7): the key only shows its first six hex chars, and a short-hash
// collision is a coincidence of the display, not of the identity.
// The unexported variable lets the tests force a collision; no
// migration is needed for the digest-length change because nobody
// ran a backfill on a real store yet.
var minedHashFn = func(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// minedHash is the key's hash: the full SHA-256 of kind|scope|
// normalized text. The same statement, in the same scope, as the
// same kind always mines the same key: idempotency across runs and
// the memory of a rejection.
func minedHash(kind, scope, text string) string {
	return minedHashFn(kind + "|" + scope + "|" + normalizeText(text))
}

// minedKey is the candidate's key: mined.<slug>-<hash6>, where
// hash6 is the first six hex of the candidate's full digest — the
// digest is the identity, the key shows a prefix (Codex fix A.7).
// The key is built from the user's own words and is checked for
// secret patterns at the proposal — so it must never match one: a
// slug that happens to form one (the word "sk" followed by
// dash-joined words reads as an openai-style key) would refuse the
// proposal and abort the run. Such a key falls back to
// mined-<hash6>: the same words give the same fallback (idempotency
// kept), and no rule matches that shape — a rule needs more
// characters after its marker than the key carries, or a character
// the key has not.
func minedKey(slug, hash string) string {
	hash6 := hash[:6]
	key := "mined." + slug + "-" + hash6
	if secrets.Contains(key) {
		return "mined-" + hash6
	}
	return key
}

// minedKeyFull is the key of a candidate whose short-hash key is
// occupied: the six-hex suffix of the key — the same shape in both
// key forms, so the splice is one rule — becomes the full 64-hex
// digest (Codex fix A.8). The collision can only ever live in the
// six-hex suffix; the full digest is unique per candidate.
func minedKeyFull(key, hash string) string {
	return key[:len(key)-6] + hash
}

// normalizeText is the text the key hash and the duplicate check run
// on: lowercased, whitespace collapsed to single spaces, punctuation
// trimmed from the edges.
func normalizeText(s string) string {
	s = strings.ToLower(s)
	return strings.Trim(strings.Join(strings.Fields(s), " "), " \t.,;:!?\"'`()[]{}<>/-_&")
}

// sessionScope is the scope a session's candidates get: repo:<id> of
// the tracked repo whose path is the longest whole-component prefix
// of the session's working directory (the directory itself counts),
// or global when the session ran outside every tracked repo.
func sessionScope(d *db.DB, cwd string) (string, error) {
	all, err := repos.Load(d)
	if err != nil {
		return "", err
	}
	c := filepath.Clean(cwd)
	// The matching repos, longest path first: the most specific
	// checkout owns the session. A tie on length is broken by the
	// id so the choice is deterministic.
	matched := make([][2]string, 0, len(all))
	for id, r := range all {
		p := filepath.Clean(r.Path)
		if c == p || strings.HasPrefix(c, p+"/") {
			matched = append(matched, [2]string{id, p})
		}
	}
	if len(matched) == 0 {
		return "global", nil
	}
	sort.Slice(matched, func(i, j int) bool {
		if len(matched[i][1]) != len(matched[j][1]) {
			return len(matched[i][1]) > len(matched[j][1])
		}
		return matched[i][0] < matched[j][0]
	})
	return "repo:" + matched[0][0], nil
}

// evidenceSummary is the mined evidence's summary: the adapter, the
// date of the turn and that the user said it — no turn text, which
// stays out of the store's index fields.
func evidenceSummary(adapter, t string) string {
	if time0, err := time.Parse(time.RFC3339, t); err == nil {
		return fmt.Sprintf("%s session, %s: the user said", adapter, time0.UTC().Format("2006-01-02"))
	}
	return fmt.Sprintf("%s session: the user said", adapter)
}

// wordCount is the number of whitespace-separated words.
func wordCount(s string) int { return len(strings.Fields(s)) }
