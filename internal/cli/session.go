// session.go implements the session-start hook: it records reverts,
// then reports the auto commits since the last run, the pending queue
// and the drift count — at most maxSessionStartLines lines on stdout.
// It never fails the session: any error is one line on stdout and the
// exit code stays 0, so a broken hook can never break an agent's
// session.
package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/propagate"
	"github.com/StefVanG/memorai/internal/store"
)

// maxSessionStartLines caps the session-start report: a session hook
// must never flood the agent's context.
const maxSessionStartLines = 40

// sessionStartPath is where the last session-start run is stamped,
// relative to the data home. It is git-ignored: it is bookkeeping, not
// a fact, and it is never committed.
const sessionStartPath = "ledger/last-session-start"

// firstRunLookback is the window the very first session-start (no
// stored timestamp) reports on.
const firstRunLookback = 24 * time.Hour

// runSessionStart is the session hook. Extra args are ignored: a hook
// that is ever invoked wrong must still report, not fail.
func runSessionStart(rest []string, stdout io.Writer, now time.Time) int {
	if err := SessionStart(store.Home(), stdout, now); err != nil {
		fmt.Fprintf(stdout, "memorai: %v\n", err)
	}
	return 0
}

// SessionStart is the session hook report for the data home home: it
// records reverts, then prints the auto commits since the last run,
// the pending queue and the drift count, at most maxSessionStartLines
// lines. It is exported so the MCP server's session-start tool reports
// exactly the same text (this package cannot be imported from
// mcpserver through the CLI, so the builder is the shared surface).
func SessionStart(home string, stdout io.Writer, now time.Time) error {
	// An uninitialized (or unreadable) home is an error line, not a
	// failing session.
	if _, err := store.LoadConfig(home); err != nil {
		return err
	}
	// Record reverts of earlier auto and approved commits first: a
	// reverted change is exactly what a session should hear about.
	if _, err := propagate.SyncReverts(home); err != nil {
		return err
	}
	last := now.Add(-firstRunLookback)
	if ts, err := os.ReadFile(filepath.Join(home, sessionStartPath)); err == nil {
		if t, perr := time.Parse(time.RFC3339, strings.TrimSpace(string(ts))); perr == nil {
			last = t
		}
	}
	var lines []string
	outs, err := ledger.Load(home)
	if err != nil {
		return err
	}
	for _, o := range outs {
		if o.Decision != "auto" || o.Commit == "" || o.At.Before(last) {
			continue
		}
		commit := o.Commit
		if len(commit) > 12 {
			commit = commit[:12]
		}
		lines = append(lines, fmt.Sprintf("auto: %s in %s commit %s", o.ChangeID, o.Repo, commit))
	}
	ps, err := propagate.Pending(home)
	if err != nil {
		return err
	}
	fps, err := propagate.FactProposals(home)
	if err != nil {
		return err
	}
	if len(ps) > 0 || len(fps) > 0 {
		// Fact proposals count as pending too: they await a human
		// decision exactly like queued changes do.
		lines = append(lines, fmt.Sprintf("pending: %d", len(ps)+len(fps)))
		for _, p := range ps {
			lines = append(lines, pendingLine(p))
		}
		for _, f := range fps {
			lines = append(lines, factProposalLine(f.Fact))
		}
	}
	// Drift errors (lost patterns) do not change the count a session
	// needs: memorai check exists for the details.
	drift, _ := facts.Drift(home)
	if len(drift) > 0 {
		lines = append(lines, fmt.Sprintf("drift: %d", len(drift)))
	}
	if len(lines) > maxSessionStartLines {
		hidden := len(lines) - (maxSessionStartLines - 1)
		lines = append(lines[:maxSessionStartLines-1],
			fmt.Sprintf("… %d more: run memorai pending", hidden))
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	return stampSessionStart(home, now)
}

// stampSessionStart records this run's time (RFC3339) as the next
// run's "since the last run" baseline. It writes under the home lock
// and does not commit: the file is git-ignored.
func stampSessionStart(home string, now time.Time) error {
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()
	return os.WriteFile(filepath.Join(home, sessionStartPath),
		[]byte(now.UTC().Format(time.RFC3339)+"\n"), 0o644)
}
