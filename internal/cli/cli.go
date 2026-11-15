// Package cli implements the memorai command-line interface. Exit
// codes: 0 success, 1 failure or findings, 2 usage error. The CLI
// opens the data home's database once per command and passes the
// handle down: every write goes through db.Write, which commits the
// change and its audit event in one transaction, so no file lock is
// needed. memorAI is read-only over the world: every write goes to
// the data home, never to a target repo. session-start alone never
// fails the session: its errors are one line on stdout and the exit
// code stays 0.
package cli

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/guard"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// Run executes args against the data home in store.Home() and returns
// the process exit code. stdout and stderr are the process streams;
// now is the time the commands that store it record (fact set,
// approve).
func Run(args []string, stdout, stderr io.Writer, now time.Time) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "init":
		return runInit(rest, stdout, stderr)
	case "repos":
		return runRepos(rest, stdout, stderr)
	case "fact":
		return runFact(rest, stdout, stderr, now)
	case "use":
		return runUse(rest, stdout, stderr)
	case "find":
		return runFind(rest, stdout, stderr)
	case "check":
		return runCheck(rest, stdout, stderr)
	case "pending":
		return runPending(rest, stdout, stderr)
	case "show":
		return runShow(rest, stdout, stderr)
	case "approve":
		return runApprove(rest, stdout, stderr, now)
	case "reject":
		return runReject(rest, stdout, stderr, now)
	case "edited", "rules", "sync", "summary":
		return removedCommand(cmd, stderr)
	case "session-start":
		return runSessionStart(rest, stdout, now)
	case "mcp":
		return runMCP(rest, stdout, stderr)
	case "guard":
		return runGuard(rest, stdout, stderr)
	case "history":
		return runHistory(rest, stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "memorai: unknown command %q\n", cmd)
		usage(stderr)
		return 2
	}
}

// --- shared helpers ---

// newFlagSet returns a FlagSet that reports to stderr and continues on
// error, so Run alone controls the exit code.
func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parseArgs separates flags from positional args for fs, accepting
// flags both before and after the positionals: Go's flag package stops
// at the first non-flag argument, so the loop feeds it one flag block
// at a time and collects the positionals in between.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if !strings.HasPrefix(args[0], "-") || args[0] == "-" {
			pos = append(pos, args[0])
			args = args[1:]
			continue
		}
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
	}
	return pos, nil
}

// fail prints the error to stderr and returns the failure exit code.
// The error text appears exactly once: errors from the store packages
// already carry the "memorai: " prefix, so it is stripped before the
// CLI adds its own.
func fail(err error, stderr io.Writer) int {
	fmt.Fprintf(stderr, "memorai: %s\n", unprefixed(err))
	return 1
}

// unprefixed returns err's text without a leading "memorai: ", for
// the sites that print errors under their own "memorai: " prefix:
// the text must appear exactly once, never doubled.
func unprefixed(err error) string {
	return strings.TrimPrefix(err.Error(), "memorai: ")
}

// usageErr prints the formatted msg to stderr and returns the usage
// exit code.
func usageErr(stderr io.Writer, format string, args ...any) int {
	fmt.Fprintf(stderr, "memorai: "+format+"\n", args...)
	return 2
}

// removedCommand reports a command the phase-0 rework removed:
// memorAI no longer writes in repos, so there is nothing left for it
// to do (docs/design.md).
func removedCommand(cmd string, stderr io.Writer) int {
	fmt.Fprintf(stderr, "memorai: %q was removed: memorAI no longer writes in repos (see docs/design.md)\n", cmd)
	return 1
}

// openDB opens the data home's database. The home must be initialized
// (config.json present): only init creates the home and runs its
// checks, so every other command refuses an uninitialized home instead
// of creating memorai.db in it (which would bypass those checks). A
// handle is one per command, closed when the command returns.
func openDB(home string) (*db.DB, error) {
	if err := store.RequireInitialized(home); err != nil {
		return nil, err
	}
	return db.Open(filepath.Join(home, "memorai.db"))
}

// reviewItemID parses the CLI form of a review item ID: "fact-" plus
// the item's numeric ID. An ID that has the prefix but no number is
// an error naming it.
func reviewItemID(id string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimPrefix(id, "fact-"), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("memorai: invalid review item id %q (want fact-<n>)", id)
	}
	return n, nil
}

// usage prints the command reference.
func usage(w io.Writer) {
	fmt.Fprint(w, `memorai keeps versioned values and reports where they drifted. It
never writes in your repos: a changed value is stored in the data
home and its stale copies or possible conflicts are reported.

Usage:
  memorai init
  memorai repos scan
  memorai repos role <path> <role>
  memorai fact set <id> <value> --kind K --evidence E [--origin stated|file|inferred]
  memorai fact get <id>
  memorai fact list
  memorai fact history <id>
  memorai use add <id> <repo-path> <file> <pattern>
  memorai find <literal>
  memorai check
  memorai pending
  memorai show fact-<id>
  memorai approve fact-<id>
  memorai reject fact-<id>
  memorai session-start
  memorai mcp
  memorai guard <repo>
  memorai history survey
`)
}

// --- init ---

func runInit(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("init", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai init")
	}
	if err := store.Init(store.Home()); err != nil {
		return fail(err, stderr)
	}
	return 0
}

// --- repos ---

func runRepos(rest []string, stdout, stderr io.Writer) int {
	if len(rest) == 0 {
		return usageErr(stderr, "usage: memorai repos scan | memorai repos role <path> <role>")
	}
	switch rest[0] {
	case "scan":
		return runReposScan(rest[1:], stdout, stderr)
	case "role":
		return runReposRole(rest[1:], stdout, stderr)
	default:
		return usageErr(stderr, "unknown repos command %q (want scan or role)", rest[0])
	}
}

func runReposScan(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("repos scan", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai repos scan")
	}
	home := store.Home()
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, errs := repos.Scan(cfg.Roots)
	for _, e := range errs {
		// A scan error names a repo that could not be tracked; the
		// rest of the scan is still saved.
		fmt.Fprintf(stderr, "memorai: %s\n", unprefixed(e))
	}
	if err := repos.Save(d, "cli", rs); err != nil {
		return fail(err, stderr)
	}
	for _, r := range rs {
		fmt.Fprintf(stdout, "%s %s (%s)\n", r.Role, r.Path, r.ID)
	}
	return 0
}

func runReposRole(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("repos role", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 {
		return usageErr(stderr, "usage: memorai repos role <path> <role>")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	if err := repos.SetRole(d, "cli", pos[0], pos[1]); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "%s: %s\n", pos[0], pos[1])
	return 0
}

// --- fact ---

func runFact(rest []string, stdout, stderr io.Writer, now time.Time) int {
	if len(rest) == 0 {
		return usageErr(stderr, "usage: memorai fact set <id> <value> --kind K --evidence E [--origin O] | memorai fact get <id> | memorai fact list | memorai fact history <id>")
	}
	switch rest[0] {
	case "set":
		return runFactSet(rest[1:], stdout, stderr, now)
	case "get":
		return runFactGet(rest[1:], stdout, stderr)
	case "list":
		return runFactList(rest[1:], stdout, stderr)
	case "history":
		return runFactHistory(rest[1:], stdout, stderr)
	default:
		return usageErr(stderr, "unknown fact command %q (want set, get, list or history)", rest[0])
	}
}

// runFactSet stores the value and reports the copies that drifted
// from the new value, one line per copy whose value differs, and
// exits 0. Which form depends on the stored status (design §5: only a
// verified value can mark a copy stale): a verified value gets
// "stale: <repo>:<path>:<line>: <old> -> <new>"; an unverified one
// gets the possible-conflict form
// "conflict: <repo>:<path>:<line>: the file has <old>, memorAI has
// <new>". It never writes a target repo: memorAI reports drift, the
// owner decides what to do with it.
func runFactSet(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("fact set", stderr)
	var kind, origin, evidence string
	fs.StringVar(&kind, "kind", "", "the fact's kind (required)")
	fs.StringVar(&origin, "origin", "stated", "how memorAI learned the value: stated, file or inferred")
	fs.StringVar(&evidence, "evidence", "", "where the value came from (required, stored as the fact's evidence summary)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 || kind == "" || evidence == "" {
		return usageErr(stderr, "usage: memorai fact set <id> <value> --kind K --evidence E [--origin stated|file|inferred]")
	}
	// --evidence is required: the value is stored as a self-contained
	// statement (design §2), not as a bare string with a provenance
	// note.
	sc, ok := facts.SourceClassFor(origin)
	if !ok {
		return usageErr(stderr, "origin must be stated, file or inferred")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	f := facts.Fact{
		Key:         pos[0],
		Kind:        kind,
		Value:       pos[1],
		SourceClass: sc,
		Evidence:    []facts.Evidence{{SourceClass: sc, Kind: "statement", Summary: evidence}},
	}
	old, err := facts.Set(d, "cli", f, now)
	if err != nil {
		return fail(err, stderr)
	}
	if old.Value == "" {
		fmt.Fprintf(stdout, "set: %s = %s\n", pos[0], pos[1])
	} else if old.Value == pos[1] {
		// Set the value a fact already has: a no-op. Say so — a
		// "changed: X -> X" line for an identical value is wrong.
		fmt.Fprintf(stdout, "unchanged: %s = %s\n", pos[0], pos[1])
	} else {
		fmt.Fprintf(stdout, "changed: %s %s -> %s\n", pos[0], secrets.Redact(old.Value), pos[1])
	}
	// Report the copies that drifted from the new value, one line
	// each. Copy errors (lost patterns, untracked repos) go to
	// stderr; the set itself succeeded, so the exit code stays 0.
	cur, err := facts.Get(d, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	lines, errs := facts.StaleCopies(d, cur)
	for _, e := range errs {
		fmt.Fprintf(stderr, "memorai: %s\n", unprefixed(e))
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	return 0
}

func runFactGet(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fact get", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai fact get <id>")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	f, err := facts.Get(d, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "key: %s\n", f.Key)
	fmt.Fprintf(stdout, "kind: %s\n", secrets.Redact(f.Kind))
	fmt.Fprintf(stdout, "value: %s\n", secrets.Redact(f.Value))
	fmt.Fprintf(stdout, "source_class: %s\n", f.SourceClass)
	fmt.Fprintf(stdout, "status: %s\n", f.Status)
	fmt.Fprintf(stdout, "scope: %s\n", f.Scope)
	fmt.Fprintf(stdout, "valid_from: %s\n", f.ValidFrom)
	if f.ValidTo != "" {
		fmt.Fprintf(stdout, "valid_to: %s\n", f.ValidTo)
	}
	if f.LastChecked != "" {
		fmt.Fprintf(stdout, "last_checked: %s\n", f.LastChecked)
	}
	if f.Supersedes > 0 {
		fmt.Fprintf(stdout, "supersedes: %d\n", f.Supersedes)
	}
	for _, e := range f.Evidence {
		line := "evidence: " + secrets.Redact(e.Summary)
		if e.Quote != "" {
			line += " (" + secrets.Redact(e.Quote) + ")"
		}
		fmt.Fprintln(stdout, line)
	}
	rows, err := d.SQL().Query(
		`SELECT repo_id, rel_path, pattern FROM copies WHERE fact_key=? ORDER BY id`, f.Key)
	if err != nil {
		return fail(err, stderr)
	}
	defer rows.Close()
	for rows.Next() {
		var u facts.Use
		if err := rows.Scan(&u.Repo, &u.Path, &u.Pattern); err != nil {
			return fail(err, stderr)
		}
		fmt.Fprintf(stdout, "use: %s %s %s\n", u.Repo, u.Path, u.Pattern)
	}
	if err := rows.Err(); err != nil {
		return fail(err, stderr)
	}
	return 0
}

func runFactList(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fact list", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai fact list")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	all, err := facts.List(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range all {
		fmt.Fprintf(stdout, "%s %s %s %s\n", f.Key, secrets.Redact(f.Kind), f.SourceClass, secrets.Redact(f.Value))
	}
	return 0
}

// runFactHistory prints every row of the fact, newest first:
// "<valid_from> <status> <value>". Supersede, never delete (design §4):
// the current row comes first, then the rows it superseded.
func runFactHistory(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fact history", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai fact history <id>")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rows, err := facts.History(d, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range rows {
		fmt.Fprintf(stdout, "%s %s %s\n", f.ValidFrom, f.Status, secrets.Redact(f.Value))
	}
	return 0
}

// --- use ---

// runUse registers where a fact's value is written. The repo path is
// resolved to a tracked repo by comparing resolved (symlink-free)
// paths, so a path spelled through a symlink still matches.
func runUse(rest []string, stdout, stderr io.Writer) int {
	if len(rest) == 0 || rest[0] != "add" {
		return usageErr(stderr, "usage: memorai use add <id> <repo-path> <file> <pattern>")
	}
	fs := newFlagSet("use add", stderr)
	pos, err := parseArgs(fs, rest[1:])
	if err != nil || len(pos) != 4 {
		return usageErr(stderr, "usage: memorai use add <id> <repo-path> <file> <pattern>")
	}
	id, repoPath, file, pattern := pos[0], pos[1], pos[2], pos[3]
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	want, err := filepath.EvalSymlinks(repoPath)
	if err != nil {
		return fail(err, stderr)
	}
	var found *repos.Repo
	for i := range rs {
		got, err := filepath.EvalSymlinks(rs[i].Path)
		if err != nil {
			continue
		}
		if got == want {
			r := rs[i]
			found = &r
			break
		}
	}
	if found == nil {
		return fail(fmt.Errorf("no tracked repo at %s (run memorai repos scan)", repoPath), stderr)
	}
	if err := facts.AddUse(d, "cli", id, facts.Use{Repo: found.ID, Path: file, Pattern: pattern}); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "use: %s %s %s\n", id, file, pattern)
	return 0
}

// --- find ---

func runFind(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("find", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai find <literal>")
	}
	cfg, err := store.LoadConfig(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	hits, err := facts.FindLiteral(cfg.Roots, pos[0])
	for _, h := range hits {
		fmt.Fprintf(stdout, "%s:%d: %s\n", h.File, h.Line, h.Text)
	}
	if err != nil {
		return fail(err, stderr)
	}
	return 0
}

// --- check ---

// runCheck prints every drifted copy and every lost pattern; it exits
// 1 when there is anything to fix, 0 when everything is in sync.
func runCheck(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("check", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai check")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	all, err := facts.List(d)
	if err != nil {
		return fail(err, stderr)
	}
	factByKey := map[string]facts.Fact{}
	for _, f := range all {
		factByKey[f.Key] = f
	}
	// Every registered copy, keyed the same way Drift's results are:
	// the fact's key must be printed next to the drifted copy.
	keyByUse := map[string]string{}
	crows, err := d.SQL().Query(
		`SELECT fact_key, repo_id, rel_path, pattern FROM copies ORDER BY id`)
	if err != nil {
		return fail(err, stderr)
	}
	for crows.Next() {
		var key, repo, path, pattern string
		if err := crows.Scan(&key, &repo, &path, &pattern); err != nil {
			crows.Close()
			return fail(err, stderr)
		}
		keyByUse[repo+"\x00"+path+"\x00"+pattern] = key
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return fail(err, stderr)
	}
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	drift, errs := facts.Drift(d)
	for _, c := range drift {
		f := factByKey[keyByUse[c.Use.Repo+"\x00"+c.Use.Path+"\x00"+c.Use.Pattern]]
		base := c.Use.Repo
		if re, ok := rs[c.Use.Repo]; ok && re.Name != "" {
			base = re.Name
		}
		fmt.Fprintf(stdout, "drift: %s has %q in %s/%s:%d (want %q)\n",
			f.Key, secrets.Redact(c.Value), base, c.Use.Path, c.Line, secrets.Redact(f.Value))
	}
	for _, e := range errs {
		fmt.Fprintf(stdout, "%s\n", strings.TrimPrefix(e.Error(), "memorai: "))
	}
	if len(drift) > 0 || len(errs) > 0 {
		return 1
	}
	return 0
}

// --- pending / show / approve / reject ---

// runPending lists the open review items, one line each: the user
// must be able to see every item that awaits a decision, including
// proposals the agent made.
func runPending(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("pending", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai pending")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	items, err := review.Open(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, it := range items {
		fmt.Fprintln(stdout, review.Line(it))
	}
	return 0
}

// runShow prints a review item's line. There are no queued changes
// anymore: memorAI never writes in repos, so the only thing a human
// reviews is a fact proposal (fact-<n>, the item's ID).
func runShow(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("show", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai show fact-<id>")
	}
	if !strings.HasPrefix(pos[0], "fact-") {
		return removedCommand("show", stderr)
	}
	n, err := reviewItemID(pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	it, err := review.Get(d, n)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintln(stdout, review.Line(it))
	return 0
}

// runApprove stores the proposed fact as the human decided: the fact
// is set (source class kept, status stated-unverified) and the item
// closes — in one write, change and audit event together. Nothing in
// a target repo is touched.
func runApprove(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("approve", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai approve fact-<id>")
	}
	if !strings.HasPrefix(pos[0], "fact-") {
		return removedCommand("approve", stderr)
	}
	n, err := reviewItemID(pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	if err := review.Approve(d, "user", "approved at the CLI", n, now); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "approved: %s\n", pos[0])
	return 0
}

// runReject closes the review item as rejected, with the decision
// noted; the item is kept forever. Nothing in a target repo is
// touched.
func runReject(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("reject", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai reject fact-<id>")
	}
	if !strings.HasPrefix(pos[0], "fact-") {
		return removedCommand("reject", stderr)
	}
	n, err := reviewItemID(pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	if err := review.Reject(d, "user", "rejected at the CLI", n, now); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "rejected: %s\n", pos[0])
	return 0
}

// RunMCP runs the MCP server on stdin/stdout for the data home home.
// It is set by the main command: this package cannot import
// internal/mcpserver directly (the import would cycle — mcpserver
// calls SessionStart for its session-start tool). While nil the
// command reports the server as unavailable.
var RunMCP func(home string) error

// --- mcp ---

// runMCP runs the MCP server on stdin/stdout: the agent host starts
// the process, speaks MCP on the standard streams and reads nothing
// else from them.
func runMCP(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("mcp", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai mcp")
	}
	if RunMCP == nil {
		return fail(fmt.Errorf("MCP server not available"), stderr)
	}
	if err := RunMCP(store.Home()); err != nil {
		return fail(err, stderr)
	}
	return 0
}

// --- guard ---

// runGuard scans the git repository at rest[0] for material that must
// not be published and prints one finding per line:
// <file>:<line>: <rule or term>. Secret findings carry only the rule
// name — never the secret text — and term findings carry the term,
// not the rest of the line. Exit 1 on findings, 0 when clean. The
// terms are the configured private_terms, every fact value and every
// tracked repo's logical name: the strings that identify this
// installation. Terms under 4 chars are skipped by the scan itself.
// The guarded repo's own base name is skipped as a term (case-
// insensitive): guarding a repo must not flag every mention of its
// own name, however that name got into the term list.
//
// With --push the scan covers what the push transfers instead of the
// worktree: stdin carries git's pre-push lines
// ("<local ref> <local sha> <remote ref> <remote sha>" per ref
// update), deletions (local sha all zeros) are skipped, and every
// other line scans "<local sha> --not --remotes" — exactly the
// commits and messages the push would add, so a secret removed only
// in the worktree still blocks the push.
func runGuard(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("guard", stderr)
	push := fs.Bool("push", false, "scan the commits being pushed (reads the pre-push stdin)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai guard [--push] <repo>")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	terms := append([]string{}, cfg.PrivateTerms...)
	fls, err := facts.List(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range fls {
		terms = append(terms, f.Value)
	}
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, r := range rs {
		terms = append(terms, r.Name)
	}
	own := strings.ToLower(filepath.Base(pos[0]))
	if own != "" && own != "." {
		kept := terms[:0]
		for _, term := range terms {
			if strings.ToLower(term) != own {
				kept = append(kept, term)
			}
		}
		terms = kept
	}
	if *push {
		return runGuardPush(pos[0], terms, os.Stdin, stdout, stderr)
	}
	findings, err := guard.Check(pos[0], terms)
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range findings {
		fmt.Fprintf(stdout, "%s:%d: %s\n", f.File, f.Line, f.Text)
	}
	if len(findings) > 0 {
		return 1
	}
	fmt.Fprintln(stdout, "guard: no findings")
	return 0
}

// zeroSHA is the all-zero object ID git uses for the absent end of a
// ref update: a pre-push line with it as the local sha is a ref
// deletion, which pushes no new content.
const zeroSHA = "0000000000000000000000000000000000000000"

// runGuardPush is the --push mode of guard: it reads the pre-push
// stdin from stdin and scans, per line, the commits the push would
// add. A malformed line is an error (the push is refused), never
// skipped: a guard that cannot verify a line must not allow it.
func runGuardPush(repo string, terms []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var all []guard.Finding
	scanner := bufio.NewScanner(stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			return fail(fmt.Errorf("guard --push: malformed pre-push line %q", line), stderr)
		}
		localSHA := fields[1]
		if localSHA == zeroSHA {
			continue // ref deletion: nothing to push
		}
		findings, err := guard.CheckRange(repo, []string{localSHA, "--not", "--remotes"}, terms)
		if err != nil {
			return fail(err, stderr)
		}
		all = append(all, findings...)
	}
	if err := scanner.Err(); err != nil {
		return fail(err, stderr)
	}
	for _, f := range all {
		fmt.Fprintf(stdout, "%s:%d: %s\n", f.File, f.Line, f.Text)
	}
	if len(all) > 0 {
		return 1
	}
	fmt.Fprintln(stdout, "guard: no findings")
	return 0
}

// --- history ---

func runHistory(rest []string, stdout, stderr io.Writer) int {
	if len(rest) == 0 {
		return usageErr(stderr, "usage: memorai history survey")
	}
	switch rest[0] {
	case "survey":
		return runHistorySurvey(rest[1:], stdout, stderr)
	default:
		return usageErr(stderr, "unknown history command %q (want survey)", rest[0])
	}
}

// runHistorySurvey reports, per configured history root, how many of
// that agent's sessions memorAI can read (design §7, pass 1): the
// sessions found, parsed, incomplete, failed and skipped, the parsed
// turns per kind, the parsed sessions per origin, and one line per
// failed session (file base name and reason — never turn text, at
// most 20 per root, then a "… more" line). It is read-only: it needs
// only config.json and opens no database. A missing root is a line,
// not an error: the agent may not be installed. Exit 0 unless the
// config cannot be read.
func runHistorySurvey(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("history survey", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai history survey")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	for _, h := range cfg.History {
		a, ok := history.ByName(h.Adapter)
		if !ok {
			// LoadConfig rejects unknown adapters; unreachable.
			return fail(fmt.Errorf("config.json: unknown history adapter %q", h.Adapter), stderr)
		}
		found, err := history.Discover(a, h.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// A missing root is not an error: the agent may
				// not be installed.
				fmt.Fprintf(stdout, "%s %s: not found\n", h.Adapter, h.Root)
				continue
			}
			return fail(err, stderr)
		}
		parsed, incomplete, failed := 0, 0, 0
		kinds := map[history.Kind]int{}
		origins := map[history.Origin]int{}
		var failures []string
		for _, p := range found.Sessions {
			s, err := a.Parse(p)
			if err != nil {
				failed++
				failures = append(failures, filepath.Base(p)+": "+err.Error())
				continue
			}
			parsed++
			if s.Incomplete {
				incomplete++
			}
			origins[s.Origin]++
			for _, tr := range s.Turns {
				kinds[tr.Kind]++
			}
		}
		fmt.Fprintf(stdout, "%s %s: %d sessions, %d parsed, %d incomplete, %d failed, %d skipped (symlink)\n",
			h.Adapter, h.Root, len(found.Sessions), parsed, incomplete, failed, found.Skipped["symlink"])
		fmt.Fprintf(stdout, "  turns: user %d, meta %d, assistant %d, tool_call %d, tool_result %d, summary %d\n",
			kinds[history.User], kinds[history.Meta], kinds[history.Assistant],
			kinds[history.ToolCall], kinds[history.ToolResult], kinds[history.Summary])
		fmt.Fprintf(stdout, "  origins: interactive %d, delegated %d, subagent %d\n",
			origins[history.Interactive], origins[history.Delegated], origins[history.Subagent])
		for i, fl := range failures {
			if i == 20 {
				fmt.Fprintf(stdout, "  … %d more\n", len(failures)-20)
				break
			}
			fmt.Fprintf(stdout, "  failed %s\n", fl)
		}
	}
	return 0
}
