// Package mining is pass 1 over the world's sources (design §7):
// this file covers the agent session history; from task 4 on the
// instruction and memory files are sources too (files.go); from task
// 5 on the tracked repos' mistake signals are mined as well
// (signals.go): reverts, superseded decisions with a reason, and
// rejected review items with a reason. It is read-only over the
// world: sources are only read, and everything it writes — the
// coverage state, and from task 3 on the mined review proposals —
// goes to the data home through db.Write. When the extractors land,
// every text from a source passes secrets.Clean before it is stored
// or queued: certain and uncertain secret spans are dropped and
// counted, never kept (design §8).
package mining

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/store"
)

// auditActor names the job as the actor of its own audited writes.
const auditActor = "memorai"

// settings keys of the last backfill run (the settings table,
// migration 3).
const (
	lastRunKey    = "backfill_last_run"
	discoveredKey = "backfill_discovered"
	rootErrorsKey = "backfill_root_errors"
	duplicatesKey = "backfill_duplicates"
	// storePendingKey is the comma-separated list of the store-level
	// lesson scans that did not finish in the last run (Codex fix
	// A.2): a scan that stopped at the queue cap, or never ran
	// because the queue was already full, is a hole in the coverage
	// the verdict must name. Empty when both finished.
	storePendingKey = "backfill_store_pending"
)

// The names of the two store-level lesson scans (phase 2, task 5),
// in the order storePendingKey lists them.
const (
	scanSupersededDecisions = "superseded-decisions"
	scanRejectedItems       = "rejected-items"
)

// covRow is one row of the coverage table (migration 4). Source is
// the session's fingerprint for parsed, skipped and pending sessions,
// and the session file's path for failed ones: a session that cannot
// be parsed yields no id, so its path is the only identity it has.
// When a failed session later parses, its row moves from the path key
// to the fingerprint key in one write. For the file sources (task 4)
// the source is file:<path relative to the user's home> for a file
// (or the pattern, as written, for a no-match pattern), and the
// digest is the file's SHA-256 (empty when the file was never read).
type covRow struct {
	Source           string `json:"source"`
	Kind             string `json:"kind"`
	Adapter          string `json:"adapter"`
	Digest           string `json:"digest"`
	State            string `json:"state"`
	Reason           string `json:"reason"`
	Units            int    `json:"units"`
	Candidates       int    `json:"candidates"`
	DroppedCertain   int    `json:"dropped_certain"`
	DroppedUncertain int    `json:"dropped_uncertain"`
	ScannedAt        string `json:"scanned_at"`
}

// sessionMeta is one discovered session's light metadata: the
// fingerprint and parsed digest (empty when the parse failed), the
// origin and turn counts — no turn text, so a run over many sessions
// holds at most one full Session in memory at a time.
type sessionMeta struct {
	adapter   history.Adapter
	path      string
	fp        string // fingerprint; empty when the parse failed
	digest    string
	origin    history.Origin
	userTurns int
	turns     int
	err       error // parse error; nil on success
}

// discoverSessions walks the configured history roots once (phase 3,
// task 3): every session file is parsed for its light metadata, the
// same file found under two roots is one source (first root wins), and
// per session fingerprint the winner is selected — the source with
// the most turns, the path that sorts last on a tie. It returns every
// discovered meta in discovery order, the winners keyed by
// fingerprint, and the roots that failed to read (a missing root is
// conclusively empty and not an error: the agent may not be
// installed). Pass 1 (Backfill) and pass 2 (Mine) must agree on what
// a session is, so both discover through this one helper — a second
// discovery would be a second chance to diverge.
func discoverSessions(cfg store.Config) ([]sessionMeta, map[string]sessionMeta, []string, error) {
	var (
		metas      []sessionMeta
		seenPath   = map[string]bool{}
		rootErrors []string
	)
	for _, h := range cfg.History {
		a, ok := history.ByName(h.Adapter)
		if !ok {
			// LoadConfig rejects unknown adapters; unreachable
			// unless the config was bypassed.
			return nil, nil, nil, fmt.Errorf("memorai: config.json: unknown history adapter %q", h.Adapter)
		}
		// A symlinked root is a root error, like an unreadable one
		// (Codex fix A.3): the sessions it points at are read through
		// a path the user did not configure, and a root that swaps
		// from a directory to a symlink would silently change what
		// is covered. The verdict says so.
		if fi, err := os.Lstat(h.Path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			rootErrors = append(rootErrors, h.Path+": symlink root")
			continue
		}
		found, err := history.Discover(a, h.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// A missing root is conclusively empty: the
				// agent may not be installed.
				continue
			}
			// An unreadable root is a hole in the coverage: the
			// run continues, but the verdict says so.
			rootErrors = append(rootErrors, err.Error())
			continue
		}
		for _, p := range found.Sessions {
			if seenPath[p] {
				// The same file under two roots (a root nested
				// in another): one source, first root wins.
				continue
			}
			seenPath[p] = true
			m := sessionMeta{adapter: a, path: p}
			if s, perr := a.Parse(p); perr != nil {
				// A failed parse carries no id: it is not part of
				// a fingerprint collision and is processed under
				// its path (pass 1) or left to the file's next
				// shape (pass 2).
				m.err = perr
			} else {
				m.fp = s.Fingerprint()
				m.digest = s.Digest
				m.origin = s.Origin
				m.turns = len(s.Turns)
				for _, tr := range s.Turns {
					if tr.Kind == history.User {
						m.userTurns++
					}
				}
			}
			metas = append(metas, m)
		}
	}
	// One winner per fingerprint: the source with the most turns,
	// the path that sorts last on a tie. The winner carries the
	// other sources' content, so a resumed session (two files, one
	// id) does not flap its row between the two digests on every
	// run.
	winners := map[string]sessionMeta{}
	byFP := map[string][]int{}
	for i, m := range metas {
		if m.err == nil {
			byFP[m.fp] = append(byFP[m.fp], i)
		}
	}
	for _, idxs := range byFP {
		best := idxs[0]
		for _, i := range idxs[1:] {
			if metas[i].turns > metas[best].turns ||
				(metas[i].turns == metas[best].turns && metas[i].path > metas[best].path) {
				best = i
			}
		}
		winners[metas[best].fp] = metas[best]
	}
	return metas, winners, rootErrors, nil
}

// Options bounds one Backfill run.
type Options struct {
	// MaxSources is the most sources this run processes — writes a
	// coverage row for; 0 means no limit. A source stopped at the
	// limit stays pending and is re-read in full by a later run.
	MaxSources int
	// Extract switches on the extractors: with it on, the marked
	// user sentences of interactive sessions are mined into review
	// candidates as the sessions are read (task 3). False is
	// coverage only.
	Extract bool
	// AgentRunDir is memorAI's own agent run folder (the agent
	// transport's working directory, phase 5b): sessions recorded
	// in it or under it are skipped with reason memorai run —
	// memorai never mines its own runs. Empty: no session matches.
	AgentRunDir string
}

// Report is what one Backfill run did. The counters count the rows
// written by the run: a source that is unchanged since the last run
// is skipped without a write and counts under nothing. Duplicates
// counts the sources that share a session id with a longer file (or a
// file whose path sorts last on a tie): they are not processed and
// not written, because the winner already carries their content.
// Sources also counts the file sources discovered in the file phase
// (task 4): the matched instruction and memory files, the patterns
// that matched no file and the files that vanished since the last
// run. With extraction on, Candidates counts the marked user
// sentences the extractor produced and the file units, Proposed the
// ones proposed as mined review items (retractions included),
// DroppedCandidates the ones the secret cleaning dropped, and
// TurnSkips the user turns and lines the extractor skipped, by
// reason, plus the file lines and files skipped by the opening
// rules and the unit extraction.
type Report struct {
	Sources           int            // sources discovered
	Parsed            int            // rows written as parsed
	Skipped           int            // rows written as skipped
	Failed            int            // rows written as failed
	Pending           int            // rows written as pending at the cap
	Duplicates        int            // sources that share a session id with a longer file
	Candidates        int            // candidates the extractors produced
	Proposed          int            // candidates proposed as mined review items
	DroppedCandidates int            // candidates the secret cleaning dropped
	TurnSkips         map[string]int // turns and lines skipped, by reason
	DroppedCertain    int            // certain secret spans dropped
	DroppedUncertain  int            // uncertain secret spans dropped
	RootErrors        []string       // roots that failed to read
}

// Pass2Summary is the pass-2 (mine) state for the coverage report
// (phase 3, task 3): the rows' states, their reasons, how many
// pass-1-parsed sessions the job has not reached a terminal state
// for (no row yet, or failed and due a retry), and whether the job
// is paused. Models is the rows per recorded model (finding 8):
// the models that produced the stored rows, ” rows (a store from
// before migration 13) left out.
type Pass2Summary struct {
	Summarized int
	Failed     int
	Skipped    int
	Reasons    map[string]int
	Models     map[string]int
	NotDone    int
	Paused     bool
}

// Summary is the coverage table's state plus the completeness
// verdict (design §7): an explicit "cannot prove complete" state,
// with the reasons. Duplicates is the last run's count of sources
// that share a session id with a longer file; they do not make the
// coverage incomplete, because the winner carries their content.
type Summary struct {
	ByKind           map[string]int
	ByAdapter        map[string]int
	ByState          map[string]int
	Reasons          map[string]int
	DroppedCertain   int
	DroppedUncertain int
	Duplicates       int
	Complete         bool
	Why              []string
	// Pass2 is the pass-2 (mine) state; nil when the pass-2 table
	// is empty and nothing is eligible for it.
	Pass2 *Pass2Summary
}

// Backfill runs one bounded, resumable pass over the configured
// history roots (design §7, pass 1), in two phases:
//
//   - Phase A discovers the sessions (history.Discover) and parses
//     each one (history.Parse) once, keeping only the light metadata
//     that winner selection and the unchanged check need (fingerprint,
//     digest, origin, turn counts) — no turn text;
//   - Phase B records one coverage row per source in its own db.Write,
//     so a stop mid-run loses nothing:
//   - per session fingerprint only the winner is processed: the
//     source with the most turns, the path that sorts last on a
//     tie. The other sources of the same fingerprint are duplicates:
//     counted, not processed, not written — the winner carries their
//     content, so re-reading them every run is pure waste. This is
//     what stops a resumed session (two files, one id) from flapping
//     its row between the two digests on every run;
//   - a source whose stored digest equals the current one and whose
//     state is parsed or skipped is unchanged: no write, nothing
//     counted, nothing proposed twice;
//   - a session parses to skipped (reason memorai run when its
//     recorded working folder is the agent run dir or under it —
//     memorai never mines its own runs — else delegated or
//     subagent, by origin), to failed (the adapter's safe error,
//     recorded under its file path), or to parsed with units = its
//     user turns;
//   - a source the run stops at because of MaxSources is recorded as
//     pending (reason max reached) and re-read in full next time.
//
// With extraction on (Options.Extract), the marked user sentences of
// the parsed interactive sessions are mined as the sessions are read:
// each candidate is proposed as a review item for the reviewer agent
// or stored as a mined row (a known hash is a no-op, a duplicate of
// a current record is stored as duplicate). When the open mined
// items reach mining_queue_max, the run stops proposing and the
// sources left to process are recorded as pending (reason queue
// full), resumed by a later run.
//
// The file phase (phase 2, task 4) runs after the sessions, when
// userHome is given: the configured instruction files (source class
// S2, user-written) and memory files (source class S3, model-written)
// are read as sources through the same coverage table (kind file),
// the same mined path and the same run caps — the file sources
// continue the sessions' processed count and queue-full state. A
// pattern that matches no file is recorded skipped with reason no
// match; a file the opening check refuses (a symlink, never a
// credential path, over the size cap) is skipped and counted, never
// read; an unchanged file (same SHA-256 digest) is left alone. When
// a file changes or is removed, the current records backed only by
// it whose quoted line is gone are sent back to review as
// retractions through the mined path (see files.go).
//
// The repo phase (phase 2, task 5) runs after the sessions and the
// files (see signals.go): each tracked repo is a source in the same
// coverage table (kind repo, adapter git), its digest the SHA-256
// of its sorted branch tips, and its reverts — the commits whose
// body carries git's pointer line — are mined as lesson candidates
// on the same mined path and under the same queue cap. The history
// is read incrementally (the previous tips as --not), in full again
// when a previous tip is no longer reachable (a rewrite), and
// bounded (60 s, 32 MiB): a repo that hits a bound stays pending
// (reason git limit). After every repo, once per run and only while
// the queue is not full, the superseded decisions whose replacement
// carries a why_changed and the rejected, non-mined review items
// with a reason become lessons through the same path.
//
// Every row and the last-run settings (time, discovered count,
// duplicates count, root errors) are audited. The function never
// returns a partial error from a source: a read failure becomes the
// source's failed state, and a root it cannot read is a root error,
// not a stop.
func Backfill(d *db.DB, cfg store.Config, userHome string, opt Options, now time.Time) (Report, error) {
	stored, err := readCoverage(d)
	if err != nil {
		return Report{}, err
	}
	nowStr := now.UTC().Format(time.RFC3339)

	// Phase A: discover and parse every source once through the
	// shared discovery helper — pass 2 (mine) discovers through the
	// same one, so the two passes agree on what a session is.
	var rep Report
	metas, winners, rootErrors, err := discoverSessions(cfg)
	if err != nil {
		return rep, err
	}
	rep.Sources = len(metas)
	rep.RootErrors = rootErrors

	// The other sources of a fingerprint are duplicates: counted,
	// not processed, not written — the winner carries their content.
	isDup := map[int]bool{}
	for i, m := range metas {
		if m.err == nil && winners[m.fp].path != m.path {
			isDup[i] = true
		}
	}
	rep.Duplicates = len(isDup)

	// Phase B: process the winners and the failed parses, one
	// coverage row per source in its own db.Write. A winner unchanged
	// since the last run is skipped without a write and without a
	// re-parse; a winner that changed is re-parsed so the extractors
	// (task 3) read its turn text.
	var processed int
	queueFull := false
	for i, m := range metas {
		if isDup[i] {
			// A duplicate of a longer file: its content is in the
			// winner. Not processed, not written.
			continue
		}
		if m.err != nil {
			// Failed sessions carry no id: the row is keyed by
			// the file path, with the adapter's safe error.
			r := covRow{
				Source: m.path, Kind: "session", Adapter: m.adapter.Name(),
				State: "failed", Reason: m.err.Error(), ScannedAt: nowStr,
			}
			if changed, err := upsertCoverage(d, r, ""); err != nil {
				return rep, err
			} else if changed {
				stored[r.Source] = r
				rep.Failed++
				processed++
			}
			continue
		}
		row, have := stored[m.fp]
		if have && row.Digest == m.digest && (row.State == "parsed" || row.State == "skipped") {
			// Unchanged and already covered: no write, nothing
			// counted, nothing re-proposed, no re-parse.
			continue
		}
		if queueFull {
			// The mined queue reached its cap at an earlier source:
			// this one was read but not processed; it stays pending
			// (reason queue full) and is re-read in full next time,
			// which resumes the proposals.
			r := covRow{
				Source: m.fp, Kind: "session", Adapter: m.adapter.Name(),
				Digest: m.digest, State: "pending", Reason: "queue full", ScannedAt: nowStr,
			}
			supersede := ""
			if _, ok := stored[m.path]; ok {
				// This session failed before its file was fixed:
				// drop the stale path-keyed row with the new one.
				supersede = m.path
			}
			if changed, err := upsertCoverage(d, r, supersede); err != nil {
				return rep, err
			} else if changed {
				stored[m.fp] = r
				if supersede != "" {
					delete(stored, supersede)
				}
				rep.Pending++
			}
			continue
		}
		if opt.MaxSources > 0 && processed >= opt.MaxSources {
			// Stopped at the cap: the source was read but not
			// processed; it stays pending and is re-read in
			// full next time.
			r := covRow{
				Source: m.fp, Kind: "session", Adapter: m.adapter.Name(),
				Digest: m.digest, State: "pending", Reason: "max reached", ScannedAt: nowStr,
			}
			supersede := ""
			if _, ok := stored[m.path]; ok {
				// This session failed before its file was fixed:
				// drop the stale path-keyed row with the new one.
				supersede = m.path
			}
			if changed, err := upsertCoverage(d, r, supersede); err != nil {
				return rep, err
			} else if changed {
				stored[m.fp] = r
				if supersede != "" {
					delete(stored, supersede)
				}
				rep.Pending++
			}
			continue
		}
		s, err := parseForProcessing(m.adapter, m.path)
		if err != nil {
			// Phase A parsed this file a moment ago; a re-parse
			// failure means it changed under the run. Record it as
			// failed under its path, like any unreadable source.
			r := covRow{
				Source: m.path, Kind: "session", Adapter: m.adapter.Name(),
				State: "failed", Reason: err.Error(), ScannedAt: nowStr,
			}
			if changed, err := upsertCoverage(d, r, ""); err != nil {
				return rep, err
			} else if changed {
				stored[r.Source] = r
				rep.Failed++
				processed++
			}
			continue
		}
		state, reason := "parsed", ""
		switch {
		case memoraiRunCWD(s.CWD, opt.AgentRunDir):
			// The session was recorded in memorAI's own agent run
			// folder: a memorai run through the agent CLI. Checked
			// first — before the origin switch — so a run's own
			// sessions are never mined, whatever their origin.
			// New sessions only: a row parsed before this phase
			// cannot come from a memorai run.
			state, reason = "skipped", "memorai run"
		case s.Origin == history.Delegated:
			// Its "user" turns were written by a program, not by
			// the person: never mined.
			state, reason = "skipped", "delegated"
		case s.Origin == history.Subagent:
			state, reason = "skipped", "subagent"
		}
		units := 0
		candidates := 0
		droppedC, droppedU := 0, 0
		if state == "parsed" {
			for _, tr := range s.Turns {
				if tr.Kind == history.User {
					units++
				}
			}
			if opt.Extract {
				n, dc, du, full, err := processSession(d, cfg, s, now, &rep)
				if err != nil {
					return rep, err
				}
				candidates, droppedC, droppedU = n, dc, du
				rep.Candidates += candidates
				rep.DroppedCertain += droppedC
				rep.DroppedUncertain += droppedU
				if full {
					queueFull = true
					// The mined queue hit its cap with this
					// source: it is left pending (reason queue
					// full); the sources after it are handled by
					// the queueFull check above. None of them is
					// proposed; a later run resumes.
					r := covRow{
						Source: m.fp, Kind: "session", Adapter: m.adapter.Name(),
						Digest: s.Digest, State: "pending", Reason: "queue full", ScannedAt: nowStr,
					}
					supersede := ""
					if _, ok := stored[m.path]; ok {
						supersede = m.path
					}
					if changed, err := upsertCoverage(d, r, supersede); err != nil {
						return rep, err
					} else if changed {
						stored[m.fp] = r
						if supersede != "" {
							delete(stored, supersede)
						}
						rep.Pending++
					}
					continue
				}
			}
		}
		r := covRow{
			Source: m.fp, Kind: "session", Adapter: m.adapter.Name(),
			Digest: s.Digest, State: state, Reason: reason, Units: units,
			Candidates: candidates, DroppedCertain: droppedC, DroppedUncertain: droppedU,
			ScannedAt: nowStr,
		}
		supersede := ""
		if _, ok := stored[m.path]; ok {
			supersede = m.path
		}
		if changed, err := upsertCoverage(d, r, supersede); err != nil {
			return rep, err
		} else if changed {
			stored[m.fp] = r
			if supersede != "" {
				delete(stored, supersede)
			}
			if state == "parsed" {
				rep.Parsed++
			} else {
				rep.Skipped++
			}
			processed++
		}
	}

	// The file phase (phase 2, task 4): the instruction and memory
	// files are sources in their own right, read after the sessions
	// through the same coverage table, the same mined path and the
	// same run caps. A userHome of "" (no home to look under) skips
	// it: the sessions alone are covered.
	discovered := len(metas)
	if userHome != "" {
		if n, err := filePhase(d, cfg, userHome, stored, opt, now, &rep, &processed, &queueFull); err != nil {
			return rep, err
		} else {
			discovered += n
		}
	}

	// The repo phase (phase 2, task 5): the tracked repos' mistake
	// signals, after the sessions and the files, through the same
	// coverage table and the same run caps. Its two store-level
	// scans (superseded decisions, rejected review items) run once
	// per run, unless the queue is full; a scan that stops at the
	// cap, or does not run at all, comes back as pending (Codex fix
	// A.2).
	var storePending []string
	if n, sp, err := repoPhase(d, cfg, stored, opt, now, &rep, &processed, &queueFull); err != nil {
		return rep, err
	} else {
		discovered += n
		storePending = sp
	}

	if err := writeRunSettings(d, discovered, rep.Duplicates, rep.RootErrors, storePending, nowStr); err != nil {
		return rep, err
	}
	return rep, nil
}

// parseForProcessing re-parses one session file into its full
// Session. Phase A keeps only the light metadata (no turn text), so a
// winner that Phase B actually processes is re-parsed here to recover
// its turns: the extractors (task 3) read the turn text from the
// returned Session. Unchanged winners are skipped before this call, so
// they are never re-parsed.
func parseForProcessing(a history.Adapter, path string) (history.Session, error) {
	return a.Parse(path)
}

// memoraiRunCWD reports whether the session's recorded working
// folder is the agent run dir or under it, in either its literal
// form or its symlink-resolved form: macOS records /private/var/...
// for a /var/... path, so the recorded cwd and the run dir each
// match the other's resolved form. An empty cwd or runDir never
// matches: the folder cannot be compared.
func memoraiRunCWD(cwd, runDir string) bool {
	if cwd == "" || runDir == "" {
		return false
	}
	under := func(a, b string) bool {
		return a == b || strings.HasPrefix(a, b+string(filepath.Separator))
	}
	c, r := resolveExisting(cwd), resolveExisting(runDir)
	return under(cwd, runDir) || under(cwd, r) || under(c, runDir) || under(c, r)
}

// resolveExisting resolves the symlinks of the longest existing
// prefix of p and re-appends the rest: filepath.EvalSymlinks needs
// every component to exist, and the run dir does not exist until
// the first agent call.
func resolveExisting(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir, base := filepath.Dir(p), filepath.Base(p)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(r, base)
	}
	return p
}

// readCoverage reads the whole coverage table, keyed by source.
func readCoverage(d *db.DB) (map[string]covRow, error) {
	rows, err := d.SQL().Query(`SELECT source, kind, adapter, digest, state, reason, units,
		candidates, dropped_certain, dropped_uncertain, scanned_at FROM coverage`)
	if err != nil {
		return nil, fmt.Errorf("memorai: read coverage: %w", err)
	}
	defer rows.Close()
	out := map[string]covRow{}
	for rows.Next() {
		var r covRow
		if err := rows.Scan(&r.Source, &r.Kind, &r.Adapter, &r.Digest, &r.State, &r.Reason,
			&r.Units, &r.Candidates, &r.DroppedCertain, &r.DroppedUncertain, &r.ScannedAt); err != nil {
			return nil, fmt.Errorf("memorai: read coverage: %w", err)
		}
		out[r.Source] = r
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memorai: read coverage: %w", err)
	}
	return out, nil
}

// upsertCoverage writes r as the coverage row for r.Source in its
// own db.Write, with one audit event carrying the row before and
// after. When supersede names a source, that stale row (the
// path-keyed row of a session that parsed after failing) is deleted
// in the same transaction. A row equal to the stored one in
// everything but the scan time is left untouched: no write, no
// event — an unchanged re-run records nothing.
func upsertCoverage(d *db.DB, r covRow, supersede string) (bool, error) {
	changed := true
	err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		old, err := rowIn(tx, r.Source)
		if err != nil {
			return nil, err
		}
		if old != nil && sameRow(*old, r) {
			changed = false
			return nil, nil
		}
		if supersede != "" {
			if _, err := tx.Exec(`DELETE FROM coverage WHERE source=?`, supersede); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO coverage(source, kind, adapter, digest, state, reason, units, candidates,
				dropped_certain, dropped_uncertain, scanned_at)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(source) DO UPDATE SET
				kind=excluded.kind, adapter=excluded.adapter, digest=excluded.digest,
				state=excluded.state, reason=excluded.reason, units=excluded.units,
				candidates=excluded.candidates, dropped_certain=excluded.dropped_certain,
				dropped_uncertain=excluded.dropped_uncertain, scanned_at=excluded.scanned_at`,
			r.Source, r.Kind, r.Adapter, r.Digest, r.State, r.Reason, r.Units, r.Candidates,
			r.DroppedCertain, r.DroppedUncertain, r.ScannedAt); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: auditActor, Op: "backfill", Table: "coverage",
			RecordID: r.Source, Before: rowJSON(old), After: rowJSON(&r),
		}}, nil
	})
	return changed, err
}

// rowIn reads the coverage row for source from tx, or nil when
// absent.
func rowIn(tx *sql.Tx, source string) (*covRow, error) {
	row := tx.QueryRow(`SELECT source, kind, adapter, digest, state, reason, units, candidates,
		dropped_certain, dropped_uncertain, scanned_at FROM coverage WHERE source=?`, source)
	var r covRow
	if err := row.Scan(&r.Source, &r.Kind, &r.Adapter, &r.Digest, &r.State, &r.Reason,
		&r.Units, &r.Candidates, &r.DroppedCertain, &r.DroppedUncertain, &r.ScannedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("memorai: read coverage row %s: %w", source, err)
	}
	return &r, nil
}

// sameRow reports whether two coverage rows are equal in everything
// but the scan time: a re-read that changes nothing writes nothing.
func sameRow(a, b covRow) bool {
	return a.Kind == b.Kind && a.Adapter == b.Adapter && a.Digest == b.Digest &&
		a.State == b.State && a.Reason == b.Reason && a.Units == b.Units &&
		a.Candidates == b.Candidates && a.DroppedCertain == b.DroppedCertain &&
		a.DroppedUncertain == b.DroppedUncertain
}

// rowJSON renders a row for the audit event's before/after, empty
// for a missing row.
func rowJSON(r *covRow) string {
	if r == nil {
		return ""
	}
	b, _ := json.Marshal(r)
	return string(b)
}

// writeRunSettings stores the last run's time, the number of sources
// it discovered, its duplicates count, its root errors and its
// unfinished store-level scans (empty when both finished) in
// settings (migration 3), one audited write for the five keys
// together.
func writeRunSettings(d *db.DB, discovered, duplicates int, rootErrors, storePending []string, nowStr string) error {
	if rootErrors == nil {
		rootErrors = []string{}
	}
	errs, err := json.Marshal(rootErrors)
	if err != nil {
		return fmt.Errorf("memorai: store the root errors: %w", err)
	}
	values := [][2]string{
		{lastRunKey, nowStr},
		{discoveredKey, strconv.Itoa(discovered)},
		{duplicatesKey, strconv.Itoa(duplicates)},
		{rootErrorsKey, string(errs)},
		{storePendingKey, strings.Join(storePending, ",")},
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var evs []db.Event
		for _, kv := range values {
			var old string
			if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, kv[0]).Scan(&old); err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return nil, fmt.Errorf("memorai: read setting %s: %w", kv[0], err)
				}
			}
			if _, err := tx.Exec(
				`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
				kv[0], kv[1]); err != nil {
				return nil, err
			}
			evs = append(evs, db.Event{
				Actor: auditActor, Op: "backfill", Table: "settings",
				RecordID: kv[0], Before: old, After: kv[1],
			})
		}
		return evs, nil
	})
}

// Coverage reports the coverage table's state — the counts per kind,
// adapter and state, the reasons with their counts, the totals of
// dropped secret spans — and the completeness verdict. Complete is
// false when: no backfill has ever run; any root failed to read in
// the last run; any source is failed; or any source is pending
// (a --max run that stopped early, with its count). cfg is the
// current config: the pass-2 not-done count judges a skipped row
// with the same terminal rule mine uses, against the config's
// window limit (Codex #3).
func Coverage(d *db.DB, cfg store.Config) (Summary, error) {
	s := Summary{
		ByKind:    map[string]int{},
		ByAdapter: map[string]int{},
		ByState:   map[string]int{},
		Reasons:   map[string]int{},
	}
	q := d.SQL()

	counts := func(query string) (map[string]int, error) {
		out := map[string]int{}
		rows, err := q.Query(query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			var n int
			if err := rows.Scan(&key, &n); err != nil {
				return nil, err
			}
			out[key] = n
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return out, nil
	}

	var err error
	if s.ByKind, err = counts(`SELECT kind, COUNT(*) FROM coverage GROUP BY kind`); err != nil {
		return s, fmt.Errorf("memorai: coverage by kind: %w", err)
	}
	if byAdapter, err := counts(`SELECT adapter, COUNT(*) FROM coverage GROUP BY adapter`); err != nil {
		return s, fmt.Errorf("memorai: coverage by adapter: %w", err)
	} else {
		// The adapter is empty for file and repo rows without
		// one; it carries no information, so leave it out.
		delete(byAdapter, "")
		s.ByAdapter = byAdapter
	}
	if s.ByState, err = counts(`SELECT state, COUNT(*) FROM coverage GROUP BY state`); err != nil {
		return s, fmt.Errorf("memorai: coverage by state: %w", err)
	}
	if s.Reasons, err = counts(`SELECT reason, COUNT(*) FROM coverage WHERE reason != '' GROUP BY reason`); err != nil {
		return s, fmt.Errorf("memorai: coverage reasons: %w", err)
	}
	if err := q.QueryRow(`SELECT COALESCE(SUM(dropped_certain), 0), COALESCE(SUM(dropped_uncertain), 0)
		FROM coverage`).Scan(&s.DroppedCertain, &s.DroppedUncertain); err != nil {
		return s, fmt.Errorf("memorai: coverage dropped spans: %w", err)
	}
	// The pass-2 (mine) state (phase 3, task 3): the rows' states
	// and reasons, the pass-1-parsed sessions the job has not
	// reached a terminal state for, and the pause. Shown only when
	// there is anything to show (a row, an eligible session, or the
	// pause), so a home that never mined stays quiet about it.
	{
		p2 := &Pass2Summary{Reasons: map[string]int{}}
		states, err := counts(`SELECT state, COUNT(*) FROM pass2 GROUP BY state`)
		if err != nil {
			return s, fmt.Errorf("memorai: pass2 by state: %w", err)
		}
		p2.Summarized = states["summarized"]
		p2.Failed = states["failed"]
		p2.Skipped = states["skipped"]
		if reasons, err := counts(`SELECT reason, COUNT(*) FROM pass2 WHERE reason != '' GROUP BY reason`); err != nil {
			return s, fmt.Errorf("memorai: pass2 reasons: %w", err)
		} else {
			p2.Reasons = reasons
		}
		// The models that produced the stored rows (finding 8):
		// '' is not a model (a pre-migration-13 store), so the
		// count leaves it out and the report shows nothing.
		if models, err := counts(`SELECT model, COUNT(*) FROM pass2 WHERE model != '' GROUP BY model`); err != nil {
			return s, fmt.Errorf("memorai: pass2 models: %w", err)
		} else {
			p2.Models = models
		}
		// Not done: a parsed session the job has not reached a
		// terminal state for — judged with the same terminal rule
		// mine uses, against the current config's window limit
		// (Codex #3): no row yet, a failed row due a retry, a
		// source-gone skip (the file may be back), and a too-long
		// skip while a raised limit now fits the session — mine
		// would re-send it.
		{
			rows, err := q.Query(`SELECT p.source, p.state, p.reason, p.windows
				FROM coverage c LEFT JOIN pass2 p ON p.source = c.source
				WHERE c.kind = 'session' AND c.state = 'parsed'`)
			if err != nil {
				return s, fmt.Errorf("memorai: pass2 not done: %w", err)
			}
			for rows.Next() {
				var (
					src, state, reason sql.NullString
					windows            sql.NullInt64
				)
				if err := rows.Scan(&src, &state, &reason, &windows); err != nil {
					rows.Close()
					return s, fmt.Errorf("memorai: pass2 not done: %w", err)
				}
				if !src.Valid {
					p2.NotDone++
					continue
				}
				r := pass2Row{State: state.String, Reason: reason.String, Windows: int(windows.Int64)}
				if !terminalRow(r, cfg.Model.MaxWindows) {
					p2.NotDone++
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return s, fmt.Errorf("memorai: pass2 not done: %w", err)
			}
			rows.Close()
		}
		if v, err := settingOf(q, pausedKey); err != nil {
			return s, err
		} else {
			p2.Paused = v != ""
		}
		if p2.Summarized+p2.Failed+p2.Skipped > 0 || p2.NotDone > 0 || p2.Paused {
			s.Pass2 = p2
		}
	}

	lastRun := ""
	discovered := 0
	if v, err := settingOf(q, lastRunKey); err != nil {
		return s, err
	} else {
		lastRun = v
	}
	if v, err := settingOf(q, discoveredKey); err != nil {
		return s, err
	} else if v != "" {
		discovered, _ = strconv.Atoi(v)
	}
	if v, err := settingOf(q, duplicatesKey); err != nil {
		return s, err
	} else if v != "" {
		s.Duplicates, _ = strconv.Atoi(v)
	}
	var rootErrs []string
	if v, err := settingOf(q, rootErrorsKey); err != nil {
		return s, err
	} else if v != "" && v != "null" {
		if err := json.Unmarshal([]byte(v), &rootErrs); err != nil {
			rootErrs = []string{"the stored root errors cannot be read: " + err.Error()}
		}
	}

	var why []string
	if lastRun == "" {
		why = append(why, "no backfill has run yet")
	}
	for _, e := range rootErrs {
		why = append(why, "a root failed to read in the last run: "+e)
	}
	if n := s.ByState["failed"]; n > 0 {
		why = append(why, fmt.Sprintf("%d source(s) failed to read", n))
	}
	if n := s.ByState["pending"]; n > 0 {
		// A pending row exists only because a run stopped at the
		// MaxSources cap, so pending also means the run stopped
		// early. (Counting "discovered more sources than recorded"
		// instead would also fire when two files share a session
		// fingerprint — a collision, not a stop.)
		done := s.ByState["parsed"] + s.ByState["skipped"] + s.ByState["failed"]
		why = append(why,
			fmt.Sprintf("%d source(s) are pending", n),
			fmt.Sprintf("the last run stopped early: discovered %d sources, %d recorded as done",
				discovered, done))
	}
	// The store-level lesson scans that did not finish in the last
	// run (a queue-cap stop, Codex fix A.2): they are holes the
	// verdict names by the scan's name.
	if v, err := settingOf(q, storePendingKey); err != nil {
		return s, err
	} else if v != "" {
		for _, name := range strings.Split(v, ",") {
			why = append(why, "pending: store scan "+name+" (queue full)")
		}
	}
	s.Complete = len(why) == 0
	s.Why = why
	return s, nil
}

// settingOf reads one settings value through the read handle, ""
// when the key is absent.
func settingOf(q *sql.DB, key string) (string, error) {
	var v string
	if err := q.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("memorai: read setting %s: %w", key, err)
	}
	return v, nil
}
