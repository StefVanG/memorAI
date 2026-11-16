// session.go implements the session-start hook: it reports the
// brief for the working directory's scopes, then the drift — at
// most maxSessionStartLines lines on stdout. It never fails the
// session: any error is one line on stdout and the exit code stays
// 0, so a broken hook can never break an agent's session.
package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

// maxSessionStartLines caps the session-start report: a session hook
// must never flood the agent's context.
const maxSessionStartLines = 40

// runSessionStart is the session hook. Extra args are ignored: a hook
// that is ever invoked wrong must still report, not fail.
func runSessionStart(rest []string, stdout io.Writer, now time.Time) int {
	d, err := openDB(store.Home())
	if err != nil {
		// The error text appears once: the home error already
		// carries the "memorai: " prefix.
		fmt.Fprintf(stdout, "memorai: %s\n", unprefixed(err))
		return 0
	}
	defer d.Close()
	if err := SessionStart(d, store.Home(), stdout, now); err != nil {
		fmt.Fprintf(stdout, "memorai: %s\n", unprefixed(err))
	}
	return 0
}

// SessionStart is the session hook report for the data home home: it
// prints the brief for the working directory's scopes (the rules,
// the current decisions and lessons, the pending count), then the
// drift, at most maxSessionStartLines lines. It is exported so the
// MCP server's session-start tool reports exactly the same text
// (this package cannot be imported from mcpserver, so the function
// is the shared surface).
func SessionStart(d *db.DB, home string, stdout io.Writer, now time.Time) error {
	// An uninitialized (or unreadable) home is an error line, not a
	// failing session.
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return err
	}
	var lines []string
	// The standing memory comes first: the rules and the current
	// decisions and lessons for the repo of the working directory
	// (plus global), so a session starts from what is always true
	// here, not only from the queue. Outside every repo — or when
	// the working directory cannot be resolved — the brief is
	// global-only, not an error.
	if wd, err := os.Getwd(); err == nil {
		scopes := []string{"global"}
		if id, err := repos.Identity(wd, cfg.RepoNames); err == nil {
			scopes = append(scopes, "repo:"+id)
		}
		if b, err := recall.Brief(d, scopes, recall.DefaultBriefBytes, now); err == nil && b != "" {
			lines = append(lines, strings.Split(strings.TrimRight(b, "\n"), "\n")...)
		}
	}
	// The open review items are not repeated here: the brief carries
	// its "Pending review: <n>" line, and the per-item lines would
	// duplicate memorai pending. The drift stays — nothing else in
	// the report carries it.
	drift, _ := facts.Drift(d)
	if len(drift) > 0 {
		lines = append(lines, fmt.Sprintf("drift: %d", len(drift)))
	}
	if len(lines) > maxSessionStartLines {
		// The overflow is the brief's own lines (its sections are
		// not all bounded), so the pointer is the brief, not the
		// queue.
		hidden := len(lines) - (maxSessionStartLines - 1)
		lines = append(lines[:maxSessionStartLines-1],
			fmt.Sprintf("… %d more: run memorai brief", hidden))
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	return nil
}
