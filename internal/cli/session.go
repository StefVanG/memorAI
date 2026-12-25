// session.go implements the session-start hook: it reports the
// brief for the working directory's scopes, then the drift — at
// most maxSessionStartLines lines on stdout. It never fails the
// session: any error is one line on stdout and the exit code stays
// 0, so a broken hook can never break an agent's session.
package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/picture"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/sightings"
	"github.com/StefVanG/memorai/internal/store"
)

// maxSessionStartLines caps the session-start report: a session hook
// must never flood the agent's context.
const maxSessionStartLines = 40

// runSessionStart is the session hook. Extra args are ignored: a hook
// that is ever invoked wrong must still report, not fail. The
// --client flag names the agent the hook runs for: a receiving
// sighting is recorded for that client and the working directory's
// repo. The --format flag names the output: text (today's lines) or
// vibe — an unknown value is ignored, the text report printed: the
// hook path must never fail.
func runSessionStart(rest []string, stdout io.Writer, now time.Time) int {
	fs := flag.NewFlagSet("session-start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	client := fs.String("client", "", "the agent client to record a receiving sighting for")
	format := fs.String("format", "text", "the report format: text or vibe")
	_ = fs.Parse(rest) // a wrong invocation still reports, not fails
	if *format == "vibe" {
		return runSessionStartVibe(stdout, *client, now)
	}
	d, err := openDB(store.Home())
	if err != nil {
		// The error text appears once: the home error already
		// carries the "memorai: " prefix.
		fmt.Fprintf(stdout, "memorai: %s\n", unprefixed(err))
		return 0
	}
	defer d.Close()
	err = SessionStart(d, store.Home(), stdout, now)
	if err != nil {
		fmt.Fprintf(stdout, "memorai: %s\n", unprefixed(err))
	}
	// The receiving sighting means the session got the rules: it is
	// recorded only after the report was delivered, never for a
	// failed one.
	recordReceiving(d, store.Home(), *client, now, err == nil)
	return 0
}

// runSessionStartVibe is the session hook for the tools whose
// session_start hook reads one line of JSON from the hook's stdout:
// the whole report as {"hook_specific_output":{"additional_context":
// "<the text report>"}}, built with encoding/json, never by string
// concatenation. On any error — an uninitialized home, an unreadable
// store — the output is still that JSON, the error line as the
// context, and the exit code stays 0: a hook must never break the
// user's session.
func runSessionStartVibe(stdout io.Writer, client string, now time.Time) int {
	report := ""
	var err error
	var d *db.DB
	d, err = openDB(store.Home())
	if err == nil {
		defer d.Close()
		var buf bytes.Buffer
		err = SessionStart(d, store.Home(), &buf, now)
		if err == nil {
			report = buf.String()
		}
	}
	if err != nil {
		// The same error line the text report prints, as the
		// context: the text appears exactly once.
		report = "memorai: " + unprefixed(err)
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(vibeOutput{HookSpecificOutput: vibeOutputHook{
		AdditionalContext: report,
	}}) != nil {
		return 0 // a report that cannot be built is still not a failing session
	}
	if _, werr := stdout.Write(out.Bytes()); werr != nil {
		return 0 // a report that could not be written was not delivered
	}
	recordReceiving(d, store.Home(), client, now, err == nil)
	return 0
}

// vibeOutput is the one line of JSON the tools' session_start hooks
// read from stdout.
type vibeOutput struct {
	HookSpecificOutput vibeOutputHook `json:"hook_specific_output"`
}

type vibeOutputHook struct {
	AdditionalContext string `json:"additional_context"`
}

// recordReceiving records the receiving sighting for client — the
// working directory's repo, or global outside a repo (or when it
// cannot be resolved) — only when delivered is set: the report was
// delivered, never for a failed one. The error is dropped: a
// sighting must never fail the session.
func recordReceiving(d *db.DB, home, client string, now time.Time, delivered bool) {
	if d == nil || client == "" || !delivered {
		return
	}
	repo := "global"
	if cfg, err := store.LoadConfig(home); err == nil {
		if wd, err := os.Getwd(); err == nil {
			if id, err := repos.Identity(wd, cfg.RepoNames); err == nil {
				repo = id
			}
		}
	}
	_ = sightings.Record(d, client, sightings.Receiving, repo, now)
}

// SessionStart is the session hook report for the data home home: it
// prints the brief for the working directory's scopes (the rules,
// the current decisions and lessons, the pending count), then the
// drift, at most maxSessionStartLines lines. It is exported so the
// MCP server's session-start tool reports exactly the same text
// (this package cannot be imported from mcpserver, so the function
// is the shared surface).
func SessionStart(d *db.DB, home string, stdout io.Writer, now time.Time) error {
	wd, err := os.Getwd()
	if err != nil {
		// A working directory that cannot be resolved skips the
		// brief entirely — the drift line only, the hook's
		// behaviour before the split; wd == "" would mean outside
		// every repo (a global-only brief), so the skip branches.
		return sessionStartAt(d, home, "", false, stdout, now)
	}
	return SessionStartAt(d, home, wd, stdout, now)
}

// SessionStartAt is the session-start report for the working
// directory wd: the brief for wd's scopes (global, plus the repo wd
// is in when it is in one), wd's picture line, then the drift, at
// most maxSessionStartLines lines. wd == "" is outside every repo:
// the brief is global-only and there is no picture line — whatever
// directory the process itself sits in. The page reports it for the
// repo the user chose; SessionStart reports it for the working
// directory.
func SessionStartAt(d *db.DB, home, wd string, stdout io.Writer, now time.Time) error {
	return sessionStartAt(d, home, wd, true, stdout, now)
}

func sessionStartAt(d *db.DB, home, wd string, brief bool, stdout io.Writer, now time.Time) error {
	// An uninitialized (or unreadable) home is an error line, not a
	// failing session.
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return err
	}
	var lines []string
	// tail holds the lines the cap never cuts: the picture line and
	// the drift line are one line each, and nothing else carries them.
	var tail []string
	// The standing memory comes first: the rules and the current
	// decisions and lessons for the repo of wd (plus global), so a
	// session starts from what is always true here, not only from
	// the queue. Outside every repo the brief is global-only, not
	// an error.
	if brief {
		scopes := []string{"global"}
		// git -C "" resolves to the process cwd, so an empty wd is
		// outside every repo by definition, not by lookup.
		if wd != "" {
			if id, err := repos.Identity(wd, cfg.RepoNames); err == nil {
				scopes = append(scopes, "repo:"+id)
				l, err := pictureLine(d, wd, id)
				if err != nil {
					return err
				}
				tail = append(tail, l)
			}
		}
		// A brief that cannot be read is a failed report, not an
		// empty one: the caller prints the error and records no
		// receiving sighting (v1, re-review).
		b, err := recall.Brief(d, scopes, recall.DefaultBriefBytes, now)
		if err != nil {
			return err
		}
		if b != "" {
			lines = append(lines, strings.Split(strings.TrimRight(b, "\n"), "\n")...)
		}
	}
	// The open review items are not repeated here: the brief carries
	// its "Pending review: <n>" line, and the per-item lines would
	// duplicate memorai pending. The drift stays — nothing else in
	// the report carries it.
	drift, _ := facts.Drift(d)
	if len(drift) > 0 {
		tail = append(tail, fmt.Sprintf("drift: %d", len(drift)))
	}
	if room := maxSessionStartLines - len(tail); len(lines) > room {
		// The overflow is the brief's own lines (its sections are
		// not all bounded), so the pointer is the brief, not the
		// queue.
		hidden := len(lines) - (room - 1)
		lines = append(lines[:room-1],
			fmt.Sprintf("… %d more: run memorai brief", hidden))
	}
	lines = append(lines, tail...)
	// A report that could not be written was not delivered.
	for _, l := range lines {
		if _, err := fmt.Fprintln(stdout, l); err != nil {
			return err
		}
	}
	return nil
}

// pictureLine is the session report's line about the shared picture
// of the repo at wd (identity repo): none yet, or how many current
// sections it holds and how many are stale against this checkout. It
// names the two calls, so an agent learns the picture exists from the
// one text every session surely receives.
func pictureLine(d *db.DB, wd, repo string) (string, error) {
	secs, err := picture.Current(d, repo)
	if err != nil {
		return "", err
	}
	if len(secs) == 0 {
		return "picture: none yet for this repo; at the end of a task, write what you learned with memorai_picture_update", nil
	}
	stale := 0
	for _, s := range secs {
		if picture.Check(wd, s).State != "fresh" {
			stale++
		}
	}
	noun := "sections"
	if len(secs) == 1 {
		noun = "section"
	}
	return fmt.Sprintf("picture: %d %s, %d stale; call memorai_picture with your task's files before reading code", len(secs), noun, stale), nil
}
