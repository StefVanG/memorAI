// session.go implements the session-start hook: it reports the
// brief for the working directory's scopes, then the open review
// items and the drift — at most maxSessionStartLines lines on
// stdout. It never fails the session: any error is one line on
// stdout and the exit code stays 0, so a broken hook can never break
// an agent's session.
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
	"github.com/StefVanG/memorai/internal/review"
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
// open review items and the drift, at most maxSessionStartLines
// lines. It is exported so the MCP server's session-start tool
// reports exactly the same text (this package cannot be imported
// from mcpserver, so the function is the shared surface).
func SessionStart(d *db.DB, home string, stdout io.Writer, now time.Time) error {
	// An uninitialized (or unreadable) home is an error line, not a
	// failing session.
	if _, err := store.LoadConfig(home); err != nil {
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
		if id, err := repos.RootID(wd); err == nil {
			scopes = append(scopes, "repo:"+id)
		}
		if b, err := recall.Brief(d, scopes, recall.DefaultBriefBytes, now); err == nil && b != "" {
			lines = append(lines, strings.Split(strings.TrimRight(b, "\n"), "\n")...)
		}
	}
	items, err := review.Open(d)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		// Open review items await a human decision; the count plus
		// the lines give the session the full picture in one place.
		lines = append(lines, fmt.Sprintf("pending: %d", len(items)))
		for _, it := range items {
			lines = append(lines, review.Line(it))
		}
	}
	// Drift errors (lost patterns) do not change the count a session
	// needs: memorai check exists for the details.
	drift, _ := facts.Drift(d)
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
	return nil
}
