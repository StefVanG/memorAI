// Package mining is pass 1 over the world's sources (design §7):
// this file covers the agent session history; later tasks add the
// instruction and memory files and the repos' mistake signals. It is
// read-only over the world: sources are only read, and everything it
// writes — the coverage state, and from task 3 on the mined review
// proposals — goes to the data home through db.Write. When the
// extractors land, every text from a source passes secrets.Clean
// before it is stored or queued: certain and uncertain secret spans
// are dropped and counted, never kept (design §8).
package mining

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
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
)

// covRow is one row of the coverage table (migration 4). Source is
// the session's fingerprint for parsed, skipped and pending sessions,
// and the session file's path for failed ones: a session that cannot
// be parsed yields no id, so its path is the only identity it has.
// When a failed session later parses, its row moves from the path key
// to the fingerprint key in one write.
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

// Options bounds one Backfill run.
type Options struct {
	// MaxSources is the most sources this run processes — writes a
	// coverage row for; 0 means no limit. A source stopped at the
	// limit stays pending and is re-read in full by a later run.
	MaxSources int
	// Extract switches on the extractors that turn read sources
	// into candidates. False is coverage only (this task); tasks
	// 3-5 plug the extractors in.
	Extract bool
}

// Report is what one Backfill run did. The counters count the rows
// written by the run: a source that is unchanged since the last run
// is skipped without a write and counts under nothing.
type Report struct {
	Sources          int      // sources discovered
	Parsed           int      // rows written as parsed
	Skipped          int      // rows written as skipped
	Failed           int      // rows written as failed
	Pending          int      // rows written as pending at the cap
	Candidates       int      // candidates the extractors produced
	DroppedCertain   int      // certain secret spans dropped
	DroppedUncertain int      // uncertain secret spans dropped
	RootErrors       []string // roots that failed to read
}

// Summary is the coverage table's state plus the completeness
// verdict (design §7): an explicit "cannot prove complete" state,
// with the reasons.
type Summary struct {
	ByKind           map[string]int
	ByAdapter        map[string]int
	ByState          map[string]int
	Reasons          map[string]int
	DroppedCertain   int
	DroppedUncertain int
	Complete         bool
	Why              []string
}

// Backfill runs one bounded, resumable pass over the configured
// history roots (design §7, pass 1). It discovers the sessions
// (history.Discover), reads each one (history.Parse) and records it
// as one coverage row in its own db.Write, so a stop mid-run loses
// nothing:
//
//   - a source whose stored digest equals the current one and whose
//     state is parsed or skipped is unchanged: no write, nothing
//     counted, nothing proposed twice;
//   - a session parses to skipped (reason delegated or subagent, by
//     origin), to failed (the adapter's safe error, recorded under
//     its file path), or to parsed with units = its user turns;
//   - a source the run stops at because of MaxSources is recorded as
//     pending (reason max reached) and re-read in full next time.
//
// Every row and the last-run settings (time, discovered count, root
// errors) are audited. The function never returns a partial error
// from a source: a read failure becomes the source's failed state,
// and a root it cannot read is a root error, not a stop.
func Backfill(d *db.DB, cfg store.Config, userHome string, opt Options, now time.Time) (Report, error) {
	// userHome is the user's home folder: file sources and
	// home_file evidence are relative to it (tasks 3-5). It is
	// carried here so the later tasks need not change the
	// signature.
	_ = userHome

	stored, err := readCoverage(d)
	if err != nil {
		return Report{}, err
	}
	nowStr := now.UTC().Format(time.RFC3339)

	type source struct {
		adapter history.Adapter
		path    string
	}
	var sources []source
	seenPath := map[string]bool{}
	var rep Report
	for _, h := range cfg.History {
		a, ok := history.ByName(h.Adapter)
		if !ok {
			// LoadConfig rejects unknown adapters; unreachable
			// unless the config was bypassed.
			return rep, fmt.Errorf("memorai: config.json: unknown history adapter %q", h.Adapter)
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
			rep.RootErrors = append(rep.RootErrors, err.Error())
			continue
		}
		for _, p := range found.Sessions {
			if seenPath[p] {
				// The same file under two roots (a root nested
				// in another): one source, first root wins.
				continue
			}
			seenPath[p] = true
			sources = append(sources, source{adapter: a, path: p})
		}
	}
	rep.Sources = len(sources)

	var processed int
	for _, src := range sources {
		s, err := src.adapter.Parse(src.path)
		if err != nil {
			// Failed sessions carry no id: the row is keyed by
			// the file path, with the adapter's safe error.
			r := covRow{
				Source: src.path, Kind: "session", Adapter: src.adapter.Name(),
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
		fp := s.Fingerprint()
		row, have := stored[fp]
		if have && row.Digest == s.Digest && (row.State == "parsed" || row.State == "skipped") {
			// Unchanged and already covered: no write, nothing
			// counted, nothing re-proposed.
			continue
		}
		if opt.MaxSources > 0 && processed >= opt.MaxSources {
			// Stopped at the cap: the source was read but not
			// processed; it stays pending and is re-read in
			// full next time.
			r := covRow{
				Source: fp, Kind: "session", Adapter: src.adapter.Name(),
				Digest: s.Digest, State: "pending", Reason: "max reached", ScannedAt: nowStr,
			}
			supersede := ""
			if _, ok := stored[src.path]; ok {
				// This session failed before its file was fixed:
				// drop the stale path-keyed row with the new one.
				supersede = src.path
			}
			if changed, err := upsertCoverage(d, r, supersede); err != nil {
				return rep, err
			} else if changed {
				stored[fp] = r
				if supersede != "" {
					delete(stored, supersede)
				}
				rep.Pending++
			}
			continue
		}
		state, reason := "parsed", ""
		switch s.Origin {
		case history.Delegated:
			// Its "user" turns were written by a program, not by
			// the person: never mined.
			state, reason = "skipped", "delegated"
		case history.Subagent:
			state, reason = "skipped", "subagent"
		}
		units := 0
		if state == "parsed" {
			for _, tr := range s.Turns {
				if tr.Kind == history.User {
					units++
				}
			}
		}
		r := covRow{
			Source: fp, Kind: "session", Adapter: src.adapter.Name(),
			Digest: s.Digest, State: state, Reason: reason, Units: units, ScannedAt: nowStr,
		}
		supersede := ""
		if _, ok := stored[src.path]; ok {
			supersede = src.path
		}
		if changed, err := upsertCoverage(d, r, supersede); err != nil {
			return rep, err
		} else if changed {
			stored[fp] = r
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

	if err := writeRunSettings(d, len(sources), rep.RootErrors, nowStr); err != nil {
		return rep, err
	}
	return rep, nil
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
// it discovered and its root errors in settings (migration 3), one
// audited write for the three keys together.
func writeRunSettings(d *db.DB, discovered int, rootErrors []string, nowStr string) error {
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
		{rootErrorsKey, string(errs)},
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
// (a --max run that stopped early, with its count).
func Coverage(d *db.DB) (Summary, error) {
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

	lastRun := ""
	discovered := 0
	var rootErrs []string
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
