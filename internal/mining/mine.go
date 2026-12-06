// The mine job (phase 3, task 3, design §7 pass 2): the pass-1-parsed
// interactive sessions become bounded, secret-cleaned windows for the
// configured local model — one request at a time, pausable between
// requests, one run at a time across processes, one transaction per
// session, so a stop mid-session leaves nothing behind and the
// session is re-done. It is off by default: a nil client (a disabled
// or incomplete model block) makes no request. The model's output is
// a candidate, never a fact: it is parsed back against the window's
// own lines, every model string passes secrets.Clean before it is
// stored or proposed, and the result is turned into review
// candidates by ProposeTx inside the session's transaction
// (propose2.go). The pass-2 table stores locators, not transcripts:
// fingerprints, digests, counts and the batch — never raw turn text.
package mining

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// mineLockName is the file one whole run holds flocked: one mine run
// at a time across processes. The OS releases the lock if the process
// dies; the file stays in the data home.
const mineLockName = "mine.lock"

// pausedKey is the settings key mine pause / mine resume set. The job
// reads it from the database before every request, so pausing from
// another shell stops new requests at once.
const pausedKey = "mine_paused"

// defaultMaxSessions bounds a run with no --max: the most sessions
// the run processes (writes a pass2 row for). A session stopped at
// the cap is left un-mined and is re-done by a later run.
const defaultMaxSessions = 20

// consecutiveFailureStop is the number of failed sessions in a row
// that stops the run: the server is probably down, and sending the
// rest of the queue at it only wastes the wait.
const consecutiveFailureStop = 3

// ErrMiningOff is what Mine reports when the model block is disabled
// or incomplete: no client was built, so no request was made, by
// design. The CLI prints it verbatim and exits 1.
var ErrMiningOff = errors.New("mining is off: run memorai setup model, or set model.enabled with model.base_url and model.model, or with model.agent, in config.json")

// ErrMineBusy is what a second run gets while the first holds the
// lock: it exits at once and sends nothing.
var ErrMineBusy = errors.New("memorai: another mine run is active")

// ErrSecretModelName is what Mine reports when the configured model
// name matches a secret pattern (Codex #5): a credential pasted into
// model.model would be stored in every pass2 row the run writes and
// printed by coverage. Fixed text — the field is named, the value is
// not.
var ErrSecretModelName = errors.New("memorai: model.model matches a secret pattern; not used")

// ErrSecretAgentName is the model.agent counterpart of
// ErrSecretModelName: the agent name lands in the recorded model
// identity the same way.
var ErrSecretAgentName = errors.New("memorai: model.agent matches a secret pattern; not used")

// MineOptions bounds one Mine run.
type MineOptions struct {
	// MaxSessions is the most sessions the run processes; 0 keeps the
	// built-in default (20).
	MaxSessions int
	// Until is the run's deadline: when now passes it, no more
	// request is sent. Zero: no deadline.
	Until time.Time
}

// MineReport is what one Mine run did. The counters count the rows
// the run wrote and the requests it sent; a session that is
// unchanged since the last run (its digest stored, its state
// summarized or skipped) is left alone and counts under nothing.
// Waiting counts the grown sessions whose summary still has an open
// proposal: they are skipped without a request and without a row
// write (the session stays eligible), so the re-mine after the
// decision does not spend a request that would be thrown away.
// Batch is the batch the run's rows belong to: 1 + the highest batch
// stored (the pass2 rows and the review items' batches), for a run
// that sent at least one request (fixed at the first request; rows
// written before it carry 0), 0 for a run that sent none. Stopped
// names the early stop, when there is one: interrupted, until
// reached, paused, pause unreadable (the pause flag could not be
// read: the run fails closed), model timeout (a request timed out:
// the later requests would only time out too), the agent
// transport's fixed reason (not logged in, agent can use tools,
// agent check failed, agent failed — the run fails closed on an
// agent failure, phase 5b), max sessions reached, queue full (the
// mined queue at its cap: no more model time spent on sessions
// whose proposals would fit no slot), or model keeps failing:
// <the last reason>.
type MineReport struct {
	Batch            int
	Sessions         int // outcomes the run wrote: summarized + failed + skipped
	Summarized       int
	Failed           int
	Skipped          int
	Waiting          int // summary under review: no request, no row, stays eligible
	Requests         int
	Candidates       int
	Invalid          int
	DroppedCertain   int
	DroppedUncertain int
	Stopped          string
	// ModelFailed is true when the run stopped because of the model
	// or its transport: a failed canary, a timeout, three failed
	// sessions in a row (model keeps failing), or an agent
	// transport's fixed reason. A run that stopped on a planned
	// reason — max sessions, until, pause, queue full, a flagged
	// batch — or went on after isolated failures leaves it false
	// (those failures are Failed's to report).
	ModelFailed bool
	// PauseUnreadable is true when the run stopped because the
	// pause flag could not be read (pause unreadable): a store read
	// failure, not a planned stop — the run failed closed and the
	// CLI exits 1 (Codex #4).
	PauseUnreadable bool
}

// pass2Row is one row of the pass-2 table (migration 7): the
// locators and counts for one mined session fingerprint, never raw
// turn text. Model is the model that produced the row (migration
// 13): the configured model name for the endpoint transport,
// <agent>:<model> (or <agent>:default) for the agent transport —
// provenance, never an input to the unchanged-digest shortcut
// (finding 8). ” for rows written before the column existed.
type pass2Row struct {
	Source           string `json:"source"`
	Digest           string `json:"digest"`
	State            string `json:"state"`
	Reason           string `json:"reason"`
	Windows          int    `json:"windows"`
	Requests         int    `json:"requests"`
	Candidates       int    `json:"candidates"`
	Invalid          int    `json:"invalid"`
	DroppedCertain   int    `json:"dropped_certain"`
	DroppedUncertain int    `json:"dropped_uncertain"`
	Batch            int    `json:"batch"`
	ScannedAt        string `json:"scanned_at"`
	Model            string `json:"model"`
}

// Mine runs one bounded, pausable pass-2 over the pass-1-parsed
// sessions (design §7 pass 2).
//
//   - Eligible: a coverage row of kind session in state parsed,
//     oldest scanned_at first. The job re-discovers the sessions
//     through the shared discovery helper (the same roots and the
//     same one-winner-per-fingerprint rule as the backfill), re-reads
//     each candidate and compares the current parsed digest with the
//     pass2 row: an equal digest with state summarized or skipped
//     means no request. A session whose current digest differs from
//     its coverage digest is still mined (the turns are re-read
//     now); its coverage row is not touched — that is the
//     backfill's job. A session whose file is gone becomes skipped
//     with reason source-gone.
//   - Per session: BuildWindows (no windows is skipped with reason
//     no user turns; more windows than max_windows is skipped with
//     reason too long, counted and shown, never cut silently), one
//     Complete per window, one merge Complete when there is more
//     than one window, ParseResult / ParseMerge (which clean every
//     model string before cutting it, the dropped spans added to
//     the counts), and the result turned into review candidates by
//     ProposeTx. A grown session whose summary still has an open
//     proposal is skipped before any skip writes its row, without
//     a request and without a row write (stays eligible, counted
//     under waiting); a session the
//     re-parse does not give back under the eligible fingerprint is
//     skipped with reason changed during run.
//   - Commit per session: the pass2 row is written in the same
//     db.Write as the session's proposals, so a stop mid-session
//     leaves nothing behind and the session is re-done.
//   - Failures: an error from Complete or the parser makes the
//     session failed with the fixed diagnostic code (the model
//     errors map to a small stable set; the parser's own invalid
//     codes stay) and the job goes on — except the errors
//     model.StopsRun names (a timeout, the key command failing,
//     every agent failure): those stop the run at once, with
//     model timeout for a timeout and the fixed reason otherwise;
//     and three failed sessions in a row stop it with model keeps
//     failing: <the last reason>.
//   - Canary (agent clients, phase 5b): before the run's first
//     request the client runs its canary check (once per run,
//     after the queue-full check, so a run with nothing to send
//     makes no CLI call); a failed canary records nothing for any
//     session and stops the run with the fixed reason, and the
//     stop checks run again before the first window (the canary
//     may have waited for a pause).
//   - Stops: before each request, the job checks the context,
//     opt.Until and the settings key mine_paused (read from the
//     database each time; an unreadable key stops the run: pause
//     unreadable, fail closed); it stops after MaxSessions sessions
//     (default 20). It also stops before a session's first request
//     when the mined queue is at its cap, and a session whose
//     ProposeTx does not fit in the remaining slots rolls its whole
//     write back (no pass2 row: the session stays eligible) and
//     stops the run: queue full.
//   - One run at a time across processes: a non-blocking exclusive
//     flock on $MEMORAI_HOME/mine.lock for the whole run; a second
//     run exits at once with ErrMineBusy and sends nothing.
//   - Batch quality (task 5, design §7): the run refuses to start
//     while any batch is flagged and not cleared — a batch with at
//     least pass2_min_decided decisions and a reject rate above
//     pass2_max_reject_rate holds its open items for the user (the
//     reviewer agent is refused on them) and new work on top of it
//     would only grow the queue the user must review. The refusal
//     sends zero requests and writes zero rows.
//
// The model's output is a candidate, never a fact: nothing here
// stores it except through the proposal step and the pass2 row's
// locators and counts. The job never reads or prints chat text:
// counters and reasons only.
func Mine(ctx context.Context, d *db.DB, cfg store.Config, c *model.Client, userHome string, opt MineOptions, now func() time.Time) (rep MineReport, err error) {
	if c == nil {
		// Off by default: a disabled or incomplete model block builds
		// no client, and no client makes no request.
		return MineReport{}, ErrMiningOff
	}
	reqStart := c.Requests()
	if opt.MaxSessions <= 0 {
		opt.MaxSessions = defaultMaxSessions
	}
	// The model every row the run writes records (finding 8): the
	// client is built from this same block, so the identity is the
	// transport's. Provenance only — the unchanged-digest shortcut
	// never reads it (no re-mining on a model switch). A secret-
	// matching name refuses the run before any request or row write
	// (Codex #5).
	modelID, err := modelIdentity(cfg.Model)
	if err != nil {
		return MineReport{}, err
	}
	lock, err := lockMine()
	if err != nil {
		return MineReport{}, err
	}
	defer lock.Close()

	// The batch quality (task 5, design §7): a flagged, not-cleared
	// batch stops promotion from it — the reviewer agent no longer
	// approves its open items, and this run would only add to the
	// queue the user must review. The run refuses to start: zero
	// requests, zero rows, the exact stop message.
	batches, err := BatchQuality(d, cfg)
	if err != nil {
		return rep, err
	}
	for i := range batches {
		if batches[i].Flagged && !batches[i].Cleared {
			rep.Stopped = flagStop(batches[i])
			return rep, nil
		}
	}

	nowStr := now().UTC().Format(time.RFC3339)

	eligible, err := eligibleSessions(d)
	if err != nil {
		return rep, err
	}
	stored, err := readPass2(d)
	if err != nil {
		return rep, err
	}
	_, winners, _, err := discoverSessions(cfg)
	if err != nil {
		return rep, err
	}
	maxBatch, err := maxPass2Batch(d)
	if err != nil {
		return rep, err
	}

	// The batch this run's rows belong to: 1 + the highest batch
	// stored, fixed at the first request the run sends. A run that
	// sends none stores batch 0 on its rows (the batch quality,
	// task 5, measures runs that sent work to the model). Fixing the
	// batch also stores the run's model against it (Codex #2): a
	// re-mine moves the pass2 row to the new batch, so the row
	// alone cannot answer which model opened the old batch.
	batch := 0
	batchFixed := false
	fixBatch := func() error {
		if !batchFixed {
			batch = maxBatch + 1
			batchFixed = true
			return storeBatchModel(ctx, d, batch, modelID)
		}
		return nil
	}
	// noteStop records the early stop's reason, and with it the
	// store's failure: pause unreadable means the pause flag could
	// not be read — a failure, not a planned stop — and it is the
	// flag the CLI checks for exit 1 (Codex #4).
	noteStop := func(reason string) {
		rep.Stopped = reason
		rep.PauseUnreadable = reason == "pause unreadable"
	}
	// The mined queue's cap, resolved like the backfill resolves it:
	// the pre-request stop (a session whose first request would
	// spend model time on proposals that fit no slot is skipped)
	// and ProposeTx's in-transaction check share the same number.
	queueMax := cfg.MiningQueueMax
	if queueMax <= 0 {
		queueMax = defaultQueueMax
	}
	// The request and batch counters are set on every exit path,
	// early stops included: the report describes the run as it was
	// actually sent.
	defer func() {
		rep.Requests = c.Requests() - reqStart
		rep.Batch = batch
	}()

	failedInARow := 0
	// canaryDone: the run has paid its canary check (agent clients;
	// an endpoint client's Check is a no-op). The check runs once,
	// right before the run's first request — after the queue-full
	// check, so a run with nothing to send makes no CLI call.
	canaryDone := false

	for _, cov := range eligible {
		if rep.Sessions >= opt.MaxSessions {
			rep.Stopped = "max sessions reached"
			break
		}
		if stop, reason := stopped(ctx, opt.Until, d, now); stop {
			noteStop(reason)
			break
		}

		// A session the run skips without a request: one pass2 row,
		// counted, nothing sent.
		skip := func(digest, reason string) error {
			row := pass2Row{
				Source: cov.Source, Digest: digest, State: "skipped", Reason: reason,
				ScannedAt: nowStr, Batch: batch, Model: modelID,
			}
			if err := writePass2(ctx, d, row); err != nil {
				return err
			}
			stored[cov.Source] = row
			rep.Skipped++
			rep.Sessions++
			failedInARow = 0
			return nil
		}

		meta, found := winners[cov.Source]
		if !found {
			// The file is gone (or a root could not be read). A
			// session already recorded as skipped/source-gone is
			// left alone — no row write, no count: it must not eat
			// the run's --max budget on every run, and it is
			// eligible again when the file comes back.
			if old, ok := stored[cov.Source]; ok && old.State == "skipped" && old.Reason == "source-gone" {
				continue
			}
			// The session is skipped and counted, never cut
			// silently.
			if err := skip(lastDigest(stored, cov), "source-gone"); err != nil {
				return rep, err
			}
			continue
		}
		if meta.err != nil {
			// The file is there but does not parse now: the
			// adapter's safe error (the offending entry), skipped
			// once — a later digest change re-mines it.
			if err := skip(lastDigest(stored, cov), meta.err.Error()); err != nil {
				return rep, err
			}
			continue
		}
		if old, ok := stored[cov.Source]; ok && old.Digest == meta.digest &&
			terminalRow(old, cfg.Model.MaxWindows) {
			// Unchanged and already in a terminal state: no
			// request, no write, nothing counted.
			continue
		}
		s, err := meta.adapter.Parse(meta.path)
		if err != nil {
			// The discovery parsed this file a moment ago; a
			// re-parse failure means it changed under the run.
			// Skipped once, like an unparseable file.
			if err := skip(lastDigest(stored, cov), err.Error()); err != nil {
				return rep, err
			}
			continue
		}
		if reason := eligibleMismatch(cov.Source, s); reason != "" {
			// The re-parse did not give back the eligible
			// session: the file changed under the run, and the
			// parsed session is not what the eligibility was
			// decided for. Skipped with the reason, no request.
			if err := skip(s.Digest, reason); err != nil {
				return rep, err
			}
			continue
		}

		scope, err := sessionScope(d, s.CWD)
		if err != nil {
			return rep, err
		}

		// A grown session whose summary still has an open proposal:
		// the proposal step would no-op on it (a pending decision is
		// not swapped out), while this run would still spend a
		// request and write the new digest — the new summary lost
		// until the next growth. Skip without a request and without
		// touching the pass2 row: the session stays eligible, the
		// re-mine after the decision does the work. The check runs
		// before every skip that writes the row: a grown session
		// over max_windows skipped with the new digest while its
		// summary is open would sit marked skipped after the
		// approval (Codex fix F.3).
		var openSummary int
		if err := d.SQL().QueryRow(
			`SELECT COUNT(*) FROM review_items WHERE target=? AND fact_key=? AND scope=? AND state='open'`,
			"note", summaryKey(s), scope).Scan(&openSummary); err != nil {
			return rep, err
		}
		if openSummary > 0 {
			rep.Waiting++
			continue
		}

		ws, dropW := BuildWindows(s, cfg.Pass2AgentMarkers, cfg.Model.WindowChars)
		row := pass2Row{
			Source: s.Fingerprint(), Digest: s.Digest, Windows: len(ws),
			ScannedAt: nowStr, Batch: batch, Model: modelID,
			DroppedCertain: dropW.Certain, DroppedUncertain: dropW.Uncertain,
		}
		switch {
		case len(ws) == 0:
			if err := skip(s.Digest, "no user turns"); err != nil {
				return rep, err
			}
			continue
		case cfg.Model.MaxWindows > 0 && len(ws) > cfg.Model.MaxWindows:
			// Too long: the whole session would not fit in the
			// allowed windows. Skipped with its window count, not
			// cut.
			row.State = "skipped"
			row.Reason = fmt.Sprintf("too long (%d windows)", len(ws))
			if err := writePass2(ctx, d, row); err != nil {
				return rep, err
			}
			stored[cov.Source] = row
			rep.Skipped++
			rep.Sessions++
			rep.DroppedCertain += row.DroppedCertain
			rep.DroppedUncertain += row.DroppedUncertain
			failedInARow = 0
			continue
		}

		// The mined queue is already at its cap: spending model
		// time on this session's proposals would only end in a
		// rolled-back ErrQueueFull. Stop before the session's first
		// request: no request sent, no pass2 row written, the
		// session stays eligible and the run stops.
		if open, err := openMined(d); err != nil {
			return rep, err
		} else if open >= queueMax {
			rep.Stopped = "queue full"
			break
		}

		// The canary check (agent clients), once per run, right
		// before the first request. On failure: nothing is recorded
		// for any session, the run stops with the fixed reason —
		// an agent failure means the windows would fail the same
		// way.
		if !canaryDone {
			canaryDone = true
			if err := c.Check(ctx); err != nil {
				rep.Stopped = model.Reason(err)
				rep.ModelFailed = true
				return rep, nil
			}
			// The canary may have waited: the stop checks run
			// again before the first window.
			if stop, reason := stopped(ctx, opt.Until, d, now); stop {
				noteStop(reason)
				return rep, nil
			}
		}

		// The windows, one request each, then the merge when there
		// is more than one window. The stop checks run before every
		// request. A failure commits the session failed and goes on,
		// until three in a row.
		var (
			windowResults []Result
			sessInv       = Invalid{}
			sessReqs      int
		)
		fail := func(reason string) (bool, error) {
			row.State, row.Reason = "failed", reason
			row.Invalid = sumInvalid(sessInv)
			row.Batch = batch
			if err := writePass2(ctx, d, row); err != nil {
				return false, err
			}
			stored[row.Source] = row
			rep.Failed++
			rep.Sessions++
			rep.Invalid += row.Invalid
			rep.DroppedCertain += row.DroppedCertain
			rep.DroppedUncertain += row.DroppedUncertain
			failedInARow++
			if failedInARow >= consecutiveFailureStop {
				rep.Stopped = "model keeps failing: " + reason
				rep.ModelFailed = true
				return true, nil
			}
			return false, nil
		}

		windowFailed := false
		for _, w := range ws {
			if stop, reason := stopped(ctx, opt.Until, d, now); stop {
				noteStop(reason)
				return rep, nil
			}
			// Only a request that actually went out grows the
			// count: an endpoint whose key command fails spends
			// nothing (the agent client always spent one — its
			// count grows before the CLI runs), and a failed call
			// must not leave the row and the report disagreeing.
			before := c.Requests()
			raw, err := c.Complete(ctx, SystemPrompt, w.Text)
			if c.Requests() > before {
				sessReqs++
				row.Requests = sessReqs
				// The request was sent: the run belongs to a
				// batch from here on, whatever the answer.
				if err := fixBatch(); err != nil {
					return rep, err
				}
			}
			if err != nil {
				if model.StopsRun(err) {
					// The run must stop after this failure: a
					// timeout (a slow local model will only slow
					// the later requests too) or the agent
					// transport's fixed errors (fail closed — the
					// same failure would come back on the next
					// window). The session is failed with the
					// fixed reason, and the stop reason is model
					// timeout for a timeout, the reason otherwise
					// — whatever the failure count, the three-in-
					// a-row message must not swallow it.
					if _, werr := fail(model.Reason(err)); werr != nil {
						return rep, werr
					}
					rep.ModelFailed = true
					if errors.Is(err, model.ErrTimeout) {
						rep.Stopped = "model timeout"
					} else {
						rep.Stopped = model.Reason(err)
					}
					return rep, nil
				}
				// The stored reason is the fixed code, never the
				// raw error (model output may ride in it).
				stop, werr := fail(model.Reason(err))
				if werr != nil || stop {
					return rep, werr
				}
				windowFailed = true
				break
			}
			res, inv, drop, err := ParseResult(raw, w)
			if err != nil {
				// The parser's own invalid codes stay the reason
				// (unparseable model output, empty summary, ...).
				stop, werr := fail(err.Error())
				if werr != nil || stop {
					return rep, werr
				}
				windowFailed = true
				break
			}
			// The parser cleaned every model string before cutting
			// it (design §8): the model may echo a span, and a cut
			// must not split the cleaning.
			row.DroppedCertain += drop.Certain
			row.DroppedUncertain += drop.Uncertain
			for k, n := range inv {
				sessInv[k] += n
			}
			windowResults = append(windowResults, res)
		}
		if windowFailed {
			continue
		}

		var (
			finalSummary string
			finalLines   []int
			finalCited   bool
		)
		if len(windowResults) == 1 {
			finalSummary = windowResults[0].Summary
			finalLines = windowResults[0].SummaryLines
			finalCited = windowResults[0].Cited
		} else {
			// The consecutive windows' summaries are merged into
			// one: each window's summary followed by its lines, so
			// the merged summary's lines can be checked against the
			// windows' lines (ParseMerge gets the union).
			if stop, reason := stopped(ctx, opt.Until, d, now); stop {
				noteStop(reason)
				return rep, nil
			}
			before := c.Requests()
			raw, err := c.Complete(ctx, MergePrompt, mergeInput(windowResults, ws))
			if c.Requests() > before {
				sessReqs++
				row.Requests = sessReqs
				if err := fixBatch(); err != nil {
					return rep, err
				}
			}
			if err != nil {
				if model.StopsRun(err) {
					// Like a window failure: the run stops after
					// this one — model timeout for a timeout, the
					// reason otherwise, whatever the failure count.
					if _, werr := fail(model.Reason(err)); werr != nil {
						return rep, werr
					}
					rep.ModelFailed = true
					if errors.Is(err, model.ErrTimeout) {
						rep.Stopped = "model timeout"
					} else {
						rep.Stopped = model.Reason(err)
					}
					return rep, nil
				}
				stop, werr := fail(model.Reason(err))
				if werr != nil || stop {
					return rep, werr
				}
				continue
			}
			var (
				allLines []int
				seen     = map[int]bool{}
			)
			for _, w := range ws {
				for _, n := range w.Lines {
					if !seen[n] {
						seen[n] = true
						allLines = append(allLines, n)
					}
				}
			}
			var dropM secrets.Dropped
			finalSummary, finalLines, finalCited, dropM, err = ParseMerge(raw, allLines)
			if err != nil {
				stop, werr := fail(err.Error())
				if werr != nil || stop {
					return rep, werr
				}
				continue
			}
			row.DroppedCertain += dropM.Certain
			row.DroppedUncertain += dropM.Uncertain
		}

		res := Result{Summary: finalSummary, SummaryLines: finalLines, Cited: finalCited}
		for _, r := range windowResults {
			res.Items = append(res.Items, r.Items...)
		}
		row.State = "summarized"
		row.Invalid = sumInvalid(sessInv)
		row.Batch = batch
		var proposed int
		err = d.Write(ctx, func(tx *sql.Tx) ([]db.Event, error) {
			p, evs, err := ProposeTx(tx, cfg, s, scope, res, batch, now())
			if err != nil {
				return nil, err
			}
			row.Candidates = p
			evs2, err := upsertPass2Tx(tx, row)
			if err != nil {
				return nil, err
			}
			return append(evs, evs2...), nil
		})
		if err != nil {
			if errors.Is(err, ErrQueueFull) {
				// The session's proposals did not all fit in the
				// mined queue's remaining slots: the whole write
				// rolled back — no pass2 row, nothing half-
				// proposed, the session stays eligible — and the
				// run stops without an error.
				rep.Stopped = "queue full"
				return rep, nil
			}
			return rep, err
		}
		proposed = row.Candidates
		stored[row.Source] = row
		rep.Summarized++
		rep.Sessions++
		rep.Candidates += proposed
		rep.Invalid += row.Invalid
		rep.DroppedCertain += row.DroppedCertain
		rep.DroppedUncertain += row.DroppedUncertain
		failedInARow = 0
	}
	return rep, nil
}

// lockMine takes the run's exclusive, non-blocking flock on
// $MEMORAI_HOME/mine.lock: one mine run at a time across processes,
// refused at once with ErrMineBusy when another holds it. The OS
// releases the lock if the process dies.
func lockMine() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(store.Home(), mineLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("memorai: %s: %w", mineLockName, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrMineBusy
	}
	return f, nil
}

// SetPaused sets or clears the pause (mine pause / mine resume) in
// one audited write. The job reads the key from the database before
// every request, so the change stops — or resumes — new requests at
// once, from any shell.
func SetPaused(d *db.DB, paused bool) error {
	value := ""
	if paused {
		value = "1"
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var old string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, pausedKey).Scan(&old); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("memorai: read setting %s: %w", pausedKey, err)
			}
		}
		if old == value {
			return nil, nil
		}
		if value == "" {
			if _, err := tx.Exec(`DELETE FROM settings WHERE key=?`, pausedKey); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.Exec(
				`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
				pausedKey, value); err != nil {
				return nil, err
			}
		}
		return []db.Event{{
			Actor: auditActor, Op: "mine", Table: "settings",
			RecordID: pausedKey, Before: old, After: value,
		}}, nil
	})
}

// Batch is the quality of one mine batch (phase 3, task 5, design
// §7): the counts over the batch's review items — proposed (every
// state), approved, rejected, still open — and the flag: at least
// pass2_min_decided decisions with a reject rate above
// pass2_max_reject_rate. A flagged batch holds its open items for
// the user (review.MayDecide refuses the reviewer agent on them) and
// a new mine run (the refusal here) until the user reviews it and
// clears the flag (SetCleared, memorai mine clear).
type Batch struct {
	ID, Proposed, Approved, Rejected, Open int
	Flagged, Cleared                       bool
	// Model is the model the run that opened the batch used
	// (finding 8): read from the pass2 rows the run wrote for this
	// batch — they all carry the same one, a run sends every
	// request through one client. Empty for a batch whose pass2
	// rows predate migration 13 (model '') or wrote no row, and
	// the batch report shows it only when set.
	Model string
}

// RejectPct is the batch's rejected rate as whole percents (rounded
// to the nearest): the display form of the number the flag compares,
// so the stop message and the report show what the flag computed.
func (b Batch) RejectPct() int {
	decided := b.Approved + b.Rejected
	if decided == 0 {
		return 0
	}
	return (b.Rejected*100 + decided/2) / decided
}

// ConfirmedPct is the batch's approved rate as whole percents
// (rounded to the nearest): the "confirmed" number of mine report.
func (b Batch) ConfirmedPct() int {
	decided := b.Approved + b.Rejected
	if decided == 0 {
		return 0
	}
	return (b.Approved*100 + decided/2) / decided
}

// BatchQuality measures the quality of every stored mine batch
// (phase 3, task 5, design §7): one count row per batch id over the
// batch's review items — batch 0 is not a batch, the rows of runs
// that sent nothing stay out — the flag on the decided count and the
// reject rate against the config's thresholds, and the cleared flag
// on the settings key pass2_cleared_<id> (memorai mine clear).
func BatchQuality(d *db.DB, cfg store.Config) ([]Batch, error) {
	minDecided, maxReject := cfg.Pass2Quality()
	rows, err := d.SQL().Query(
		`SELECT batch, COUNT(*),
		        SUM(CASE WHEN state='approved' THEN 1 ELSE 0 END),
		        SUM(CASE WHEN state='rejected' THEN 1 ELSE 0 END),
		        SUM(CASE WHEN state='open' THEN 1 ELSE 0 END)
		 FROM review_items WHERE batch > 0 GROUP BY batch ORDER BY batch`)
	if err != nil {
		return nil, fmt.Errorf("memorai: read batch quality: %w", err)
	}
	defer rows.Close()
	var out []Batch
	for rows.Next() {
		var b Batch
		if err := rows.Scan(&b.ID, &b.Proposed, &b.Approved, &b.Rejected, &b.Open); err != nil {
			return nil, fmt.Errorf("memorai: read batch quality: %w", err)
		}
		decided := b.Approved + b.Rejected
		b.Flagged = decided >= minDecided && float64(b.Rejected)/float64(decided) > maxReject
		if v, err := settingOf(d.SQL(), clearedKey(b.ID)); err != nil {
			return nil, err
		} else {
			b.Cleared = v != ""
		}
		// The model of the run that opened the batch (finding 8,
		// Codex #2): the run stores it against the batch number,
		// because a re-mine moves the batch's only pass2 row to the
		// new batch and the old attribution would be lost with it.
		// The pass2 lookup stays as the fallback for batches opened
		// before this key existed — one client sent every request
		// of a run, so any of its rows with a recorded model
		// answers; '' is not a value (pre-migration-13 rows carry
		// it), and the report shows the model only when it is set.
		if v, err := settingOf(d.SQL(), batchModelKey(b.ID)); err != nil {
			return nil, err
		} else if v != "" {
			b.Model = v
		} else if err := d.SQL().QueryRow(
			`SELECT model FROM pass2 WHERE batch=? AND model != '' ORDER BY source LIMIT 1`,
			b.ID).Scan(&b.Model); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("memorai: read batch model: %w", err)
			}
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memorai: read batch quality: %w", err)
	}
	return out, nil
}

// clearedKey is the settings key memorai mine clear stores for one
// batch: while it is set, the batch's flag holds nothing.
func clearedKey(id int) string {
	return fmt.Sprintf("pass2_cleared_%d", id)
}

// batchModelKey is the settings key the run's model is stored under,
// for the batch the run opened: mine_batch_model.<n> (Codex #2). A
// re-mine with another model moves the pass2 row to the new batch,
// so the row alone can no longer answer which model opened the old
// batch; the setting stays with the batch.
func batchModelKey(n int) string {
	return fmt.Sprintf("mine_batch_model.%d", n)
}

// storeBatchModel stores the run's model against the batch the run
// took, in one audited write, once — the call site (fixBatch) runs
// it only when the batch number is fixed. A batch that never gets a
// review item never appears in the batch quality, so a key without
// items under it is simply unread, not an orphan to clean. Storing
// the value the key already holds is a no-op, like SetCleared.
func storeBatchModel(ctx context.Context, d *db.DB, batch int, modelID string) error {
	key := batchModelKey(batch)
	return d.Write(ctx, func(tx *sql.Tx) ([]db.Event, error) {
		var old string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&old); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("memorai: read setting %s: %w", key, err)
			}
		}
		if old == modelID {
			return nil, nil
		}
		if _, err := tx.Exec(
			`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			key, modelID); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: auditActor, Op: "mine", Table: "settings",
			RecordID: key, Before: old, After: modelID,
		}}, nil
	})
}

// SetCleared stores the cleared flag of one batch (memorai mine
// clear, CLI only — there is no MCP tool): the settings key
// pass2_cleared_<id>, value 1, in one audited write. The id must be
// a stored batch (a batch > 0 the review items carry); an unknown
// id is an error, so a typo cannot clear a flag that does not exist.
// Storing the value the key already holds is a no-op, like SetPaused.
func SetCleared(d *db.DB, id int) error {
	if id <= 0 {
		return fmt.Errorf("memorai: batch %d is not a stored batch", id)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM review_items WHERE batch=?`, id).Scan(&n); err != nil {
		return fmt.Errorf("memorai: read batch %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("memorai: batch %d is not a stored batch", id)
	}
	key := clearedKey(id)
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var old string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&old); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("memorai: read setting %s: %w", key, err)
			}
		}
		if old == "1" {
			return nil, nil
		}
		if _, err := tx.Exec(
			`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			key, "1"); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: auditActor, Op: "mine", Table: "settings",
			RecordID: key, Before: old, After: "1",
		}}, nil
	})
}

// flagStop is the stop reason a flagged, not-cleared batch imposes on
// a new run (design §7): the exact text the plan pins.
func flagStop(b Batch) string {
	return fmt.Sprintf("batch %d flagged (%d%% rejected); review it, then memorai mine clear %d",
		b.ID, b.RejectPct(), b.ID)
}

// stopped reports the reason the run must stop before its next
// request, when there is one: the context (the run was cancelled),
// the deadline (opt.Until passed), or the pause (the settings key,
// read from the database each time, so memorai mine pause from
// another shell stops new requests at once). The pause flag is the
// user's stop control, so an unreadable flag fails the run closed:
// it stops with pause unreadable, rather than send the next request
// while the pause cannot be checked.
func stopped(ctx context.Context, until time.Time, d *db.DB, now func() time.Time) (bool, string) {
	if ctx.Err() != nil {
		return true, "interrupted"
	}
	if !until.IsZero() && !now().Before(until) {
		return true, "until reached"
	}
	v, err := settingOf(d.SQL(), pausedKey)
	if err != nil {
		return true, "pause unreadable"
	}
	if v != "" {
		return true, "paused"
	}
	return false, ""
}

// eligibleMismatch is the reason the eligible session and the
// session the run re-parsed are not the same, when they differ: the
// re-parse read a file the eligibility was decided for in another
// form, and the parsed session must not be mined under the eligible
// row. Empty when they are the same.
func eligibleMismatch(source string, s history.Session) string {
	if s.Fingerprint() != source {
		return "changed during run"
	}
	return ""
}

// mergeInput renders the merge request's user message: each window's
// summary followed by the [L<n>] lines the window carries, the
// windows in order, so the merged summary's lines can be checked
// against the windows' lines.
func mergeInput(results []Result, ws []Window) string {
	var b strings.Builder
	for i := range results {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(results[i].Summary)
		b.WriteString("\n")
		tags := make([]string, 0, len(ws[i].Lines))
		for _, n := range ws[i].Lines {
			tags = append(tags, tag(n))
		}
		b.WriteString(strings.Join(tags, " "))
	}
	return b.String()
}

// lastDigest is the digest a skip row stores for a session the run
// could not re-read: the stored pass2 digest when there is one,
// else the coverage digest (the last one the backfill parsed).
func lastDigest(stored map[string]pass2Row, cov covRow) string {
	if r, ok := stored[cov.Source]; ok {
		return r.Digest
	}
	return cov.Digest
}

// sumInvalid is the total of the parser's drop counts.
func sumInvalid(inv Invalid) int {
	n := 0
	for _, c := range inv {
		n += c
	}
	return n
}

// terminalRow reports whether an unchanged pass2 row ends the
// session's mining: summarized, or skipped for a reason that will
// not change while the digest stays. A FAILED row is not terminal:
// the failure (a bad model answer, a 503) says nothing about the
// session's content, and the unchanged digest is re-sent on the next
// run. The two skip exceptions: a source-gone skip is not terminal
// (the file may be back: the session is eligible again), and a
// too-long skip is terminal only while the stored window count still
// exceeds the current max_windows — a raised limit re-sends the
// session with its unchanged digest.
func terminalRow(r pass2Row, maxWindows int) bool {
	switch {
	case r.State == "summarized":
		return true
	case r.State == "skipped" && r.Reason == "source-gone":
		return false
	case r.State == "skipped" && strings.HasPrefix(r.Reason, "too long"):
		return maxWindows > 0 && r.Windows > maxWindows
	case r.State == "skipped":
		return true
	default:
		// failed (and any other state): retryable.
		return false
	}
}

// eligibleSessions returns the pass-2-eligible sessions: the coverage
// rows of kind session in state parsed, oldest scanned_at first (the
// source as the deterministic tie-break). A session the backfill
// recorded parsed is interactive and fully read: the only sessions
// the model may see.
func eligibleSessions(d *db.DB) ([]covRow, error) {
	rows, err := d.SQL().Query(`SELECT source, kind, adapter, digest, state, reason, units,
		candidates, dropped_certain, dropped_uncertain, scanned_at FROM coverage
		WHERE kind = 'session' AND state = 'parsed'
		ORDER BY scanned_at, source`)
	if err != nil {
		return nil, fmt.Errorf("memorai: read eligible sessions: %w", err)
	}
	defer rows.Close()
	var out []covRow
	for rows.Next() {
		var r covRow
		if err := rows.Scan(&r.Source, &r.Kind, &r.Adapter, &r.Digest, &r.State, &r.Reason,
			&r.Units, &r.Candidates, &r.DroppedCertain, &r.DroppedUncertain, &r.ScannedAt); err != nil {
			return nil, fmt.Errorf("memorai: read eligible sessions: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memorai: read eligible sessions: %w", err)
	}
	return out, nil
}

// readPass2 reads the whole pass-2 table, keyed by source.
func readPass2(d *db.DB) (map[string]pass2Row, error) {
	rows, err := d.SQL().Query(`SELECT source, digest, state, reason, windows, requests, candidates,
		invalid, dropped_certain, dropped_uncertain, batch, scanned_at, model FROM pass2`)
	if err != nil {
		return nil, fmt.Errorf("memorai: read pass2: %w", err)
	}
	defer rows.Close()
	out := map[string]pass2Row{}
	for rows.Next() {
		var r pass2Row
		if err := rows.Scan(&r.Source, &r.Digest, &r.State, &r.Reason, &r.Windows, &r.Requests,
			&r.Candidates, &r.Invalid, &r.DroppedCertain, &r.DroppedUncertain, &r.Batch, &r.ScannedAt,
			&r.Model); err != nil {
			return nil, fmt.Errorf("memorai: read pass2: %w", err)
		}
		out[r.Source] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memorai: read pass2: %w", err)
	}
	return out, nil
}

// maxPass2Batch is the highest stored batch id, 0 for none: the
// maximum over the pass-2 table and the review items' batches. A
// pass2 row rewritten by a no-request run carries batch 0, so the
// pass2 table alone can under-report the ids in use — a batch id is
// owned by the items it proposed as much as by the run's rows, and
// reusing one would mix two runs' quality.
func maxPass2Batch(d *db.DB) (int, error) {
	var n int
	if err := d.SQL().QueryRow(`SELECT COALESCE(MAX(batch), 0) FROM pass2`).Scan(&n); err != nil {
		return 0, fmt.Errorf("memorai: read pass2 batches: %w", err)
	}
	var m int
	if err := d.SQL().QueryRow(`SELECT COALESCE(MAX(batch), 0) FROM review_items`).Scan(&m); err != nil {
		return 0, fmt.Errorf("memorai: read the review items' batches: %w", err)
	}
	if m > n {
		return m, nil
	}
	return n, nil
}

// openMined is the mined queue's current occupancy (its state-open
// rows): the pre-request stop reads it, so the run does not spend
// model time on a session whose proposals would fit no slot.
func openMined(d *db.DB) (int, error) {
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM mined WHERE state='open'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("memorai: read the mined queue: %w", err)
	}
	return n, nil
}

// modelIdentity is the model one run records in every pass2 row it
// writes (finding 8): the configured model name for the endpoint
// transport, the agent name plus the configured model for the agent
// transport, or the agent name plus default when the agent block
// names no model — the CLI's own default is not a model identity,
// so it is marked unknown. The client is built from this same
// config block (model.Open / model.New), so the block says which
// transport carried the windows. An input that matches a secret
// pattern is not an identity at all (Codex #5): the error names the
// field, never the value, and the run refuses before any request or
// row write.
func modelIdentity(m store.ModelConfig) (string, error) {
	if secrets.Contains(m.Model) {
		return "", ErrSecretModelName
	}
	if secrets.Contains(m.Agent) {
		return "", ErrSecretAgentName
	}
	if m.Agent != "" {
		if m.Model != "" {
			return m.Agent + ":" + m.Model, nil
		}
		return m.Agent + ":default", nil
	}
	return m.Model, nil
}

// writePass2 writes r in its own db.Write, with one audit event
// carrying the row before and after.
func writePass2(ctx context.Context, d *db.DB, r pass2Row) error {
	return d.Write(ctx, func(tx *sql.Tx) ([]db.Event, error) {
		return upsertPass2Tx(tx, r)
	})
}

// upsertPass2Tx writes r inside an existing transaction — the
// per-session commit, where the session's proposals (ProposeTx)
// land in the same db.Write — and returns the audit event with the
// row before and after.
func upsertPass2Tx(tx *sql.Tx, r pass2Row) ([]db.Event, error) {
	old, err := pass2In(tx, r.Source)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(
		`INSERT INTO pass2(source, digest, state, reason, windows, requests, candidates,
			invalid, dropped_certain, dropped_uncertain, batch, scanned_at, model)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(source) DO UPDATE SET
			digest=excluded.digest, state=excluded.state, reason=excluded.reason,
			windows=excluded.windows, requests=excluded.requests, candidates=excluded.candidates,
			invalid=excluded.invalid, dropped_certain=excluded.dropped_certain,
			dropped_uncertain=excluded.dropped_uncertain, batch=excluded.batch,
			scanned_at=excluded.scanned_at, model=excluded.model`,
		r.Source, r.Digest, r.State, r.Reason, r.Windows, r.Requests, r.Candidates,
		r.Invalid, r.DroppedCertain, r.DroppedUncertain, r.Batch, r.ScannedAt, r.Model); err != nil {
		return nil, err
	}
	return []db.Event{{
		Actor: auditActor, Op: "mine", Table: "pass2",
		RecordID: r.Source, Before: pass2JSON(old), After: pass2JSON(&r),
	}}, nil
}

// pass2In reads the pass2 row for source from tx, or nil when absent.
func pass2In(tx *sql.Tx, source string) (*pass2Row, error) {
	row := tx.QueryRow(`SELECT source, digest, state, reason, windows, requests, candidates,
		invalid, dropped_certain, dropped_uncertain, batch, scanned_at, model FROM pass2 WHERE source=?`, source)
	var r pass2Row
	if err := row.Scan(&r.Source, &r.Digest, &r.State, &r.Reason, &r.Windows, &r.Requests,
		&r.Candidates, &r.Invalid, &r.DroppedCertain, &r.DroppedUncertain, &r.Batch, &r.ScannedAt,
		&r.Model); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("memorai: read pass2 row %s: %w", source, err)
	}
	return &r, nil
}

// pass2JSON renders a row for the audit event's before/after, empty
// for a missing row.
func pass2JSON(r *pass2Row) string {
	if r == nil {
		return ""
	}
	b, _ := json.Marshal(r)
	return string(b)
}
