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
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/backup"
	"github.com/StefVanG/memorai/internal/connect"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/doctor"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/guard"
	"github.com/StefVanG/memorai/internal/history"
	"github.com/StefVanG/memorai/internal/mining"
	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/picture"
	"github.com/StefVanG/memorai/internal/probe"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/sightings"
	"github.com/StefVanG/memorai/internal/skill"
	"github.com/StefVanG/memorai/internal/store"
	toolusage "github.com/StefVanG/memorai/internal/usage"
	"golang.org/x/term"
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
	case "note":
		return runNote(rest, stdout, stderr, now)
	case "decision":
		return runDecision(rest, stdout, stderr, now)
	case "lesson":
		return runLesson(rest, stdout, stderr, now)
	case "rule":
		return runRule(rest, stdout, stderr, now)
	case "record":
		return runRecord(rest, stdout, stderr)
	case "query":
		return runQuery(rest, stdout, stderr)
	case "brief":
		return runBrief(rest, stdout, stderr, now)
	case "picture":
		return runPicture(rest, stdout, stderr, now)
	case "use":
		return runUse(rest, stdout, stderr)
	case "find":
		return runFind(rest, stdout, stderr)
	case "check":
		return runCheck(rest, stdout, stderr)
	case "verify":
		return runVerify(rest, stdout, stderr, now)
	case "pending":
		return runPending(rest, stdout, stderr)
	case "show":
		return runShow(rest, stdout, stderr)
	case "approve":
		return runApprove(rest, stdout, stderr, now)
	case "reject":
		return runReject(rest, stdout, stderr, now)
	case "undo":
		return runUndo(rest, stdout, stderr, now)
	case "retract":
		return runRetract(rest, stdout, stderr, now)
	case "edge":
		return runEdge(rest, stdout, stderr, now)
	case "impact":
		return runImpact(rest, stdout, stderr, now)
	case "ledger":
		return runLedger(rest, stdout, stderr, now)
	case "summary":
		return runSummary(rest, stdout, stderr, now)
	case "unattended":
		return runUnattended(rest, stdout, stderr, now)
	case "edited", "rules", "sync":
		return removedCommand(cmd, stderr)
	case "session-start":
		return runSessionStart(rest, stdout, now)
	case "mcp":
		return runMCP(rest, stdout, stderr)
	case "setup":
		return runSetup(rest, stdout, stderr)
	case "connect":
		return runConnect(rest, os.Stdin, stdout, stderr, now)
	case "guard":
		return runGuard(rest, stdout, stderr)
	case "history":
		return runHistory(rest, stdout, stderr)
	case "backfill":
		return runBackfill(rest, stdout, stderr, now)
	case "coverage":
		return runCoverage(rest, stdout, stderr)
	case "mine":
		return runMine(rest, stdout, stderr)
	case "doctor":
		return runDoctor(rest, stdout, stderr, now)
	case "backup":
		return runBackup(rest, stdout, stderr)
	case "restore":
		return runRestore(rest, stdout, stderr)
	case "ui":
		return runUI(rest, stdout, stderr)
	case "version", "--version":
		fmt.Fprintf(stdout, "memorai %s\n", Version)
		return 0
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

// stringSlice is a repeatable flag value: each --flag occurrence
// appends to the list. The stdlib flag has no StringArray, so the
// commands that take a repeatable flag register it with fs.Var.
type stringSlice []string

func (s *stringSlice) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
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

// usage prints the command reference.
func usage(w io.Writer) {
	fmt.Fprint(w, `memorai keeps versioned values and reports where they drifted. It
never writes in your repos: a changed value is stored in the data
home and its stale copies or possible conflicts are reported.

Usage:
  memorai init [--roots <dir>[,<dir>...]]
  memorai repos scan
  memorai repos role <path> <role>
  memorai fact set <id> <value> --kind K --evidence E [--origin stated|file|inferred]
  memorai fact get <id>
  memorai fact list
  memorai fact history <id>
  memorai note <key> <text> [--repo <path>] [--evidence <text>]
  memorai decision <key> --question Q --choice C [--reason R] [--why-changed W] [--repo <path>] [--evidence <text>]
  memorai lesson <key> --tried T --outcome O [--reason R] [--conditions C] [--why-changed W] [--repo <path>] [--subject <end>] [--evidence <text>]
  memorai rule <key> <text> [--repo <path>] [--evidence <text>]
  memorai record history <kind> <key> [--repo <path>]
  memorai query <text> [--repo <path>]
  memorai brief [--repo <path>]
  memorai picture [--repo <path>] [<path>...]
  memorai picture update [--repo <path>]
  memorai use add <id> <repo-path> <file> <pattern>
  memorai find <literal>
  memorai check
  memorai verify [<fact key>]
  memorai pending [--mined]
  memorai show <id>
  memorai approve <id>
  memorai reject <id>
  memorai undo <id> --reason <text>
  memorai retract <kind> <key> --reason <text> [--repo <path>]
  memorai edge add <up> <down> --relation R [--note N]
  memorai edge list
  memorai edge retract <row> --reason <text>
  memorai edge suggest
  memorai impact <path[#SETTING]|repo:path[:line][#SETTING]|repo>
  memorai ledger [--all]
  memorai summary [--days N] [--all]
  memorai unattended [until <HH:MM> | off]
  memorai session-start
  memorai mcp
  memorai setup <agent>
  memorai setup model [--yes] [--model NAME] [--replace]
  memorai connect [claude-code|codex|qwen-code|opencode|pi|mistral-vibe]... [--yes] [--undo] [--status]
  memorai guard <repo>
  memorai history survey
  memorai backfill [--max N]
  memorai coverage
  memorai mine [--max N] [--until HH:MM]
  memorai mine pause
  memorai mine resume
  memorai doctor
  memorai backup <file>
  memorai restore <file> [--force]
  memorai restore --check
  memorai ui [--no-open]
  memorai version
`)
}

// --- init ---

// runInit initializes the data home — the guided first run
// (docs/superpowers/specs/2026-12-13-v1-design.md, goal 2). With
// --roots it stores the folders as the config's roots and runs the
// same scan as repos scan. On a TTY without --roots it asks which
// folders hold the repos, shows what the scan found, and stores the
// roots only after the user confirms. Without a TTY and without
// --roots it behaves exactly as the plain init: create the default
// home, print nothing.
func runInit(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("init", stderr)
	roots := fs.String("roots", "", "the folders that hold your repos, comma-separated: stored as the config's roots and scanned (guided first run)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai init [--roots <dir>[,<dir>...]]")
	}
	home := store.Home()
	// The guided first run is for a fresh home only: on an initialized
	// home the roots the user already has are never replaced (spec:
	// an already initialized home is unchanged). --roots is refused;
	// a plain init, on a terminal or not, stays today's silent no-op.
	if store.RequireInitialized(home) == nil {
		if *roots != "" {
			return fail(errors.New("memorai: already initialized; your roots stay as they are (edit roots in config.json, then run memorai repos scan)"), stderr)
		}
		if err := store.Init(home); err != nil {
			return fail(err, stderr)
		}
		return 0
	}
	if *roots != "" {
		folders, ok := splitRoots(*roots)
		if !ok {
			return usageErr(stderr, "usage: memorai init [--roots <dir>[,<dir>...]]")
		}
		return initWithRoots(home, folders, stdout, stderr)
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return initInteractive(home, stdout, stderr)
	}
	if err := store.Init(home); err != nil {
		return fail(err, stderr)
	}
	return 0
}

// splitRoots splits a comma-separated root list: surrounding spaces
// are dropped and empty entries ignored. ok is false when nothing is
// left.
func splitRoots(v string) ([]string, bool) {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out, len(out) > 0
}

// initWithRoots is the guided first run over explicit --roots
// folders: it checks that every folder exists before anything is
// written (a refused init leaves the disk exactly as it was),
// initializes the home, stores the folders as the config's roots —
// as written: a ~/ prefix stays in the file and is expanded at read
// time (docs/design.md §8) — and runs the scan.
func initWithRoots(home string, roots []string, stdout, stderr io.Writer) int {
	roots, err := checkRoots(roots)
	if err != nil {
		return fail(err, stderr)
	}
	if err := store.Init(home); err != nil {
		return fail(err, stderr)
	}
	if err := storeRoots(home, roots); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	rs, err := scanRoots(home, cfg.Roots, cfg.Skip, cfg.RepoNames, stderr)
	if err != nil {
		return fail(err, stderr)
	}
	printFoundRepos(stdout, rs)
	return 0
}

// initInteractive is the guided first run on a TTY: it asks which
// folders hold the repos — offering ~/code as the default only when
// the folder exists — shows what the scan found, and stores the roots
// only after the user confirms. On "n" the config keeps the defaults
// and the user is told how to set the roots later.
func initInteractive(home string, stdout, stderr io.Writer) int {
	def := ""
	if h, err := os.UserHomeDir(); err == nil {
		if fi, err := os.Stat(filepath.Join(h, "code")); err == nil && fi.IsDir() {
			def = "~/code"
		}
	}
	prompt := "Which folders hold your repos? (comma-separated)"
	if def != "" {
		prompt += " [~/code]"
	}
	// One buffered reader for the whole run: a fresh one per prompt
	// would swallow the rest of a piped answer.
	r := bufio.NewReader(os.Stdin)
	answer, err := initAskLine(r, stdout, prompt+" ")
	if err != nil {
		return fail(err, stderr)
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		if def == "" {
			return fail(errors.New("no root folders given; pass them with --roots"), stderr)
		}
		answer = def
	}
	folders, ok := splitRoots(answer)
	if !ok {
		return fail(errors.New("no root folders given; pass them with --roots"), stderr)
	}
	folders, err = checkRoots(folders)
	if err != nil {
		return fail(err, stderr)
	}
	if err := store.Init(home); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	var expanded []string
	for _, f := range folders {
		p, err := initExpand(f)
		if err != nil {
			return fail(fmt.Errorf("root %s: %v", f, err), stderr)
		}
		expanded = append(expanded, p)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, errs := repos.Scan(expanded, cfg.Skip, cfg.RepoNames)
	for _, e := range errs {
		fmt.Fprintf(stderr, "memorai: %s\n", unprefixed(e))
	}
	printFoundRepos(stdout, rs)
	okAnswer, err := initAskLine(r, stdout, "Use these? [Y/n] ")
	if err != nil {
		return fail(err, stderr)
	}
	okAnswer = strings.ToLower(strings.TrimSpace(okAnswer))
	if okAnswer != "" && okAnswer != "y" && okAnswer != "yes" {
		// Declined: the home is initialized, the config keeps its
		// defaults, the roots are set later by hand.
		fmt.Fprintf(stdout, "roots not set; add the folders that hold your repos to \"roots\" in %s/config.json, then run memorai repos scan\n", home)
		return 0
	}
	if err := storeRoots(home, folders); err != nil {
		return fail(err, stderr)
	}
	if err := repos.Save(d, "cli", rs); err != nil {
		return fail(err, stderr)
	}
	return 0
}

// checkRoots verifies that every root folder exists and is a
// directory, not a symlink; the error names the folder it refuses.
// It returns the roots to store: a relative one made absolute, the
// others as written.
func checkRoots(roots []string) ([]string, error) {
	var out []string
	for _, r := range roots {
		p, err := initExpand(r)
		if err != nil {
			return nil, fmt.Errorf("root %s: %v", r, err)
		}
		// The scan walks the cleaned path: a trailing / or /. would
		// make Lstat follow a symlinked root the scan then skips.
		p = filepath.Clean(p)
		fi, err := os.Lstat(p)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("root %s does not exist", r)
			}
			return nil, fmt.Errorf("root %s: %v", r, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			// The scan never follows a symlink, a root included
			// (repos.Scan): a symlinked root would scan nothing.
			target, err := filepath.EvalSymlinks(p)
			if err != nil {
				return nil, fmt.Errorf("root %s is a symlink that does not resolve: %v", r, err)
			}
			return nil, fmt.Errorf("root %s is a symlink; give the folder it points to: %s", r, target)
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("root %s is not a folder", r)
		}
		// A relative root is stored absolute: the scan resolves
		// roots against its own working directory, which is not
		// the one init ran in. A ~ or ~/ form stays as written; a
		// folder whose name only starts with ~ is relative.
		if r != "~" && !strings.HasPrefix(r, "~/") && !filepath.IsAbs(r) {
			abs, err := filepath.Abs(r)
			if err != nil {
				return nil, fmt.Errorf("root %s: %v", r, err)
			}
			r = abs
		}
		out = append(out, r)
	}
	return out, nil
}

// initExpand expands the ~ prefix the way the config's roots are
// read at load time (store.LoadConfig): a bare ~ or a leading ~/
// becomes the user's home; anything else — including ~user/ — is
// left as is (docs/design.md §8).
func initExpand(p string) (string, error) {
	if p == "~" {
		return os.UserHomeDir()
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

// storeRoots stores roots as the home's config's roots (as the user
// wrote them: a ~/ prefix stays in the file), keeping every other
// key.
func storeRoots(home string, roots []string) error {
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return err
	}
	cfg.Roots = roots
	return store.SaveConfig(home, cfg)
}

// initAskLine prints prompt to stdout and reads one line from the
// run's shared reader. An end of input before any line is an error.
func initAskLine(r *bufio.Reader, stdout io.Writer, prompt string) (string, error) {
	fmt.Fprint(stdout, prompt)
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("init: read the answer: %w", err)
	}
	if err == io.EOF && line == "" {
		return "", errors.New("init: no answer (end of input)")
	}
	return line, nil
}

// printFoundRepos shows the guided init's scan result: the count,
// then one line per repo in the repos scan's format.
func printFoundRepos(stdout io.Writer, rs []repos.Repo) {
	fmt.Fprintf(stdout, "found %d repos:\n", len(rs))
	for _, r := range rs {
		fmt.Fprintf(stdout, "%s %s (%s)\n", r.Role, r.Path, r.ID)
	}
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
	if len(cfg.Roots) == 0 {
		// A scan of nothing prints nothing: a fresh home (roots:
		// null) must say so, not stay silent.
		fmt.Fprintf(stderr, "memorai: no roots configured; add the folders that hold your repos to \"roots\" in %s/config.json\n", home)
		return 1
	}
	rs, err := scanRoots(home, cfg.Roots, cfg.Skip, cfg.RepoNames, stderr)
	if err != nil {
		return fail(err, stderr)
	}
	for _, r := range rs {
		fmt.Fprintf(stdout, "%s %s (%s)\n", r.Role, r.Path, r.ID)
	}
	return 0
}

// scanRoots runs the repos scan over roots and saves what it found
// to the database: the same sequence repos scan and the guided init
// run. A scan error names a repo that could not be tracked; the rest
// of the scan is still saved. The found repos are returned for the
// caller to print.
func scanRoots(home string, roots, skip []string, names map[string]string, stderr io.Writer) ([]repos.Repo, error) {
	d, err := openDB(home)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	rs, errs := repos.Scan(roots, skip, names)
	for _, e := range errs {
		fmt.Fprintf(stderr, "memorai: %s\n", unprefixed(e))
	}
	if err := repos.Save(d, "cli", rs); err != nil {
		return nil, err
	}
	return rs, nil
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
	lines, err := factHistoryLines(d, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	return 0
}

// factHistoryLines is every row of the fact, newest first:
// "<valid_from> <status> <value>", redacted. Supersede, never delete
// (design §4): the current row comes first, then the rows it
// superseded.
func factHistoryLines(d *db.DB, key string) ([]string, error) {
	rows, err := facts.History(d, key)
	if err != nil {
		return nil, err
	}
	lines := make([]string, 0, len(rows))
	for _, f := range rows {
		lines = append(lines, fmt.Sprintf("%s %s %s", f.ValidFrom, f.Status, secrets.Redact(f.Value)))
	}
	return lines, nil
}

// --- note / decision / lesson / rule / record ---

// defaultCLIEvidence is the record evidence summary the CLI stores
// when --evidence is absent: the user stated it at the command line.
const defaultCLIEvidence = "stated by the user at the CLI"

// recordScope resolves --repo to the record's scope: repo:<identity>
// for a repo path (the identity is the root commit plus the
// repo_names name when the repo's top folder is named in the config),
// global when the flag is absent. Records refer to repos by
// identity, never by path.
func recordScope(repoPath string) (string, error) {
	if repoPath == "" {
		return "global", nil
	}
	names, err := repoNames()
	if err != nil {
		return "", err
	}
	id, err := repos.Identity(repoPath, names)
	if err != nil {
		return "", err
	}
	return "repo:" + id, nil
}

// repoNames loads the config's repo_names (already ~-expanded at
// config read time): the configured identities of the repos whose
// top folder is named.
func repoNames() (map[string]string, error) {
	cfg, err := store.LoadConfig(store.Home())
	if err != nil {
		return nil, err
	}
	return cfg.RepoNames, nil
}

// storeRecord stores r with the user as the speaker — the CLI is the
// user talking: actor user, source class S1, the --evidence text as
// the evidence summary (default "stated by the user at the CLI") —
// and prints stored or unchanged.
func storeRecord(stdout, stderr io.Writer, now time.Time, r records.Record, evidence string) int {
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	r.SourceClass = "S1"
	r.DecidedBy = "user"
	r.Evidence = []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: evidence}}
	_, changed, err := records.Add(d, "user", r, now)
	if err != nil {
		return fail(err, stderr)
	}
	if changed {
		fmt.Fprintf(stdout, "stored: %s %s\n", r.Kind, r.Key)
	} else {
		fmt.Fprintf(stdout, "unchanged: %s %s\n", r.Kind, r.Key)
	}
	return 0
}

// runNote stores a note: memorai note <key> <text>.
func runNote(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("note", stderr)
	var repo, evidence string
	fs.StringVar(&repo, "repo", "", "the repo path the note is about (default: global)")
	fs.StringVar(&evidence, "evidence", defaultCLIEvidence, "where the note came from")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 {
		return usageErr(stderr, "usage: memorai note <key> <text> [--repo <path>] [--evidence <text>]")
	}
	scope, err := recordScope(repo)
	if err != nil {
		return fail(err, stderr)
	}
	return storeRecord(stdout, stderr, now, records.Record{
		Kind: "note", Key: pos[0], Scope: scope, Text: pos[1],
	}, evidence)
}

// runDecision stores a decision: memorai decision <key> --question Q
// --choice C [--reason R] [--why-changed W]. The choice is the
// stored text; a decision that replaces an earlier one needs
// --why-changed (Review Focus 1), a decision without a reason is
// stored and shown as "reason not recorded" later, never invented.
func runDecision(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("decision", stderr)
	var question, choice, reason, whyChanged, repo, evidence string
	fs.StringVar(&question, "question", "", "the question the decision answers (required)")
	fs.StringVar(&choice, "choice", "", "the choice made (required)")
	fs.StringVar(&reason, "reason", "", "why the choice was made")
	fs.StringVar(&whyChanged, "why-changed", "", "why the decision changed (required when replacing an earlier one)")
	fs.StringVar(&repo, "repo", "", "the repo path the decision is about (default: global)")
	fs.StringVar(&evidence, "evidence", defaultCLIEvidence, "where the decision came from")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 || question == "" || choice == "" {
		return usageErr(stderr, "usage: memorai decision <key> --question Q --choice C [--reason R] [--why-changed W] [--repo <path>] [--evidence <text>]")
	}
	scope, err := recordScope(repo)
	if err != nil {
		return fail(err, stderr)
	}
	return storeRecord(stdout, stderr, now, records.Record{
		Kind: "decision", Key: pos[0], Scope: scope, Text: choice,
		Question: question, Reason: reason, WhyChanged: whyChanged,
	}, evidence)
}

// runLesson stores a lesson: memorai lesson <key> --tried T
// --outcome O [--reason R] [--conditions C] [--why-changed W]. The
// tried text is the stored text; a lesson that replaces an earlier
// one needs --why-changed (Review Focus 1). --subject names a file
// or setting the lesson is about (repeatable), in the end's
// <repo>:<path>[:<line>][#SETTING] form or <repo>: for the whole
// repo; it is stored canonical — the repo by its full identity, the
// line dropped — and a subject that names an unknown repo or an
// untracked file is refused, nothing stored.
func runLesson(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("lesson", stderr)
	var tried, outcome, reason, conditions, whyChanged, repo, evidence string
	var subjects stringSlice
	fs.StringVar(&tried, "tried", "", "what was tried (required)")
	fs.StringVar(&outcome, "outcome", "", "the outcome (required)")
	fs.StringVar(&reason, "reason", "", "why it failed or worked")
	fs.StringVar(&conditions, "conditions", "", "when the lesson applies")
	fs.StringVar(&whyChanged, "why-changed", "", "why the lesson changed (required when replacing an earlier one)")
	fs.StringVar(&repo, "repo", "", "the repo path the lesson is about (default: global)")
	fs.StringVar(&evidence, "evidence", defaultCLIEvidence, "where the lesson came from")
	fs.Var(&subjects, "subject", "a file or setting the lesson is about, <repo>:<path>[:<line>][#SETTING] or <repo>: (repeatable)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 || tried == "" || outcome == "" {
		return usageErr(stderr, "usage: memorai lesson <key> --tried T --outcome O [--reason R] [--conditions C] [--why-changed W] [--repo <path>] [--subject <end>] [--evidence <text>]")
	}
	scope, err := recordScope(repo)
	if err != nil {
		return fail(err, stderr)
	}
	var canon []string
	if len(subjects) > 0 {
		d, err := openDB(store.Home())
		if err != nil {
			return fail(err, stderr)
		}
		defer d.Close()
		rs, err := repos.Load(d)
		if err != nil {
			return fail(err, stderr)
		}
		for _, s := range subjects {
			c, err := edges.CanonicalSubject(s, rs)
			if err != nil {
				return fail(err, stderr)
			}
			canon = append(canon, c)
		}
	}
	return storeRecord(stdout, stderr, now, records.Record{
		Kind: "lesson", Key: pos[0], Scope: scope, Text: tried,
		Outcome: outcome, Reason: reason, Conditions: conditions, WhyChanged: whyChanged,
		Subjects: canon,
	}, evidence)
}

// runRule stores a rule: memorai rule <key> <text>.
func runRule(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("rule", stderr)
	var repo, evidence string
	fs.StringVar(&repo, "repo", "", "the repo path the rule applies to (default: global)")
	fs.StringVar(&evidence, "evidence", defaultCLIEvidence, "where the rule came from")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 {
		return usageErr(stderr, "usage: memorai rule <key> <text> [--repo <path>] [--evidence <text>]")
	}
	scope, err := recordScope(repo)
	if err != nil {
		return fail(err, stderr)
	}
	return storeRecord(stdout, stderr, now, records.Record{
		Kind: "rule", Key: pos[0], Scope: scope, Text: pos[1],
	}, evidence)
}

// runRecord is the record command group.
func runRecord(rest []string, stdout, stderr io.Writer) int {
	if len(rest) == 0 {
		return usageErr(stderr, "usage: memorai record history <kind> <key> [--repo <path>]")
	}
	switch rest[0] {
	case "history":
		return runRecordHistory(rest[1:], stdout, stderr)
	default:
		return usageErr(stderr, "unknown record command %q (want history)", rest[0])
	}
}

// runRecordHistory prints every row of the record (kind, key, scope),
// newest first, one line per row: "<valid_from> <status> <text>". A
// retracted row appends " — <why_changed>": the reason the retraction
// took it back (phase 2, fixes D). Supersede, never delete: the
// current row comes first, then the rows it superseded.
func runRecordHistory(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("record history", stderr)
	var repo string
	fs.StringVar(&repo, "repo", "", "the repo path the record is in (default: global)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 {
		return usageErr(stderr, "usage: memorai record history <kind> <key> [--repo <path>]")
	}
	scope, err := recordScope(repo)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	lines, err := recordHistoryLines(d, pos[0], pos[1], scope)
	if err != nil {
		return fail(err, stderr)
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	return 0
}

// recordHistoryLines is every row of the record (kind, key, scope),
// newest first, one line per row: "<valid_from> <status> <text>",
// redacted. A retracted row appends " — <why_changed>". Supersede,
// never delete: the current row comes first, then the rows it
// superseded.
func recordHistoryLines(d *db.DB, kind, key, scope string) ([]string, error) {
	rows, err := records.History(d, kind, key, scope)
	if err != nil {
		return nil, err
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		line := fmt.Sprintf("%s %s %s", r.ValidFrom, r.Status, secrets.Redact(r.Text))
		if r.Status == "retracted" && r.WhyChanged != "" {
			line += " — " + secrets.Redact(r.WhyChanged)
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// --- query / brief / summary ---

// queryLimit is the default number of answers a query renders: an
// answer is multi-line, so the list stays short and memorai brief
// carries the standing picture.
const queryLimit = 10

// recallScopes is the read scopes for query, brief and
// session-start: global plus the identity of --repo, or without it
// the identity of the current directory's repo if there is one —
// outside a repo, global only, not an error (records are scoped by
// repo identity, design §4). The --repo form reuses recordScope, the
// record commands' --repo resolution.
func recallScopes(repoPath string) ([]string, error) {
	if repoPath != "" {
		scope, err := recordScope(repoPath)
		if err != nil {
			return nil, err
		}
		return []string{"global", scope}, nil
	}
	if wd, err := os.Getwd(); err == nil {
		names, err := repoNames()
		if err != nil {
			return nil, err
		}
		if id, err := repos.Identity(wd, names); err == nil {
			return []string{"global", "repo:" + id}, nil
		}
	}
	return []string{"global"}, nil
}

// runQuery answers a query against the store for the recall scopes:
// exact keys first, then full-text search over the records, then
// fact keys and values — one rendered answer per hit, redacted.
// Outside every repo, without --repo, the scopes are global only.
func runQuery(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("query", stderr)
	var repo string
	fs.StringVar(&repo, "repo", "", "the repo path the query is about (default: the repo of the current directory, if any)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) == 0 {
		return usageErr(stderr, "usage: memorai query <text> [--repo <path>]")
	}
	text := strings.Join(pos, " ")
	scopes, err := recallScopes(repo)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	// The resolver is built once per command (phase 1, task 5): the
	// tracked repos, the session index from the configured history
	// roots (file names only) and the user's home folder.
	res, err := resolve.NewResolver(d, store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	answers, err := recall.Query(d, text, scopes, queryLimit, res)
	if err != nil {
		return fail(err, stderr)
	}
	for i, a := range answers {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprint(stdout, recall.Render(a))
	}
	if len(answers) == 0 {
		// "no hits" is the MCP tool's words for the same case: a
		// person typing the query must tell "no match" from
		// "broken"; the exit code stays 0.
		fmt.Fprintln(stdout, "no hits")
	}
	return 0
}

// runBrief prints the standing memory for the recall scopes: the
// rules, the current decisions and lessons, what the reviewer agent
// decided for the user in the last 7 days, and the pending count —
// bounded to recall.DefaultBriefBytes so a large store cannot flood
// a terminal or an agent's context.
func runBrief(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("brief", stderr)
	var repo string
	fs.StringVar(&repo, "repo", "", "the repo path the brief is about (default: the repo of the current directory, if any)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai brief [--repo <path>]")
	}
	scopes, err := recallScopes(repo)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	b, err := recall.Brief(d, scopes, recall.DefaultBriefBytes, now)
	if err != nil {
		return fail(err, stderr)
	}
	if b != "" {
		fmt.Fprint(stdout, b)
	}
	return 0
}

// --- picture ---

// pictureDir resolves the repo checkout the picture command works in:
// --repo <path> when given, otherwise the current working directory.
func pictureDir(repo string) (string, error) {
	if repo != "" {
		return repo, nil
	}
	return os.Getwd()
}

// pictureRepo resolves the identity of the checkout at dir: refused
// with the per-repo error when dir is not inside a git checkout
// (the picture is per repo), refused with the no-commit error when
// the identity is empty (fail closed: an empty identity is one
// several checkouts would share), otherwise the root commit identity
// (plus the configured name, like every repo identity).
func pictureRepo(dir string) (string, error) {
	if !picture.InRepo(dir) {
		return "", picture.ErrNotInRepo
	}
	names, err := repoNames()
	if err != nil {
		return "", err
	}
	id, err := repos.Identity(dir, names)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", picture.ErrNoCommit
	}
	return id, nil
}

// runPicture dispatches the picture command group: the read
// (memorai picture) and the update (memorai picture update).
func runPicture(rest []string, stdout, stderr io.Writer, now time.Time) int {
	if len(rest) > 0 && rest[0] == "update" {
		return runPictureUpdate(rest[1:], stdout, stderr, now)
	}
	return runPictureRead(rest, stdout, stderr, now)
}

// runPictureRead prints the shared picture of the repo — the map,
// then each current section with its fresh/stale state, provenance
// and text: the same text the MCP memorai_picture tool returns.
// --repo names the repo checkout (default: the current directory);
// the positional paths filter the map and the sections to those
// files' packages.
func runPictureRead(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("picture", stderr)
	var repo string
	fs.StringVar(&repo, "repo", "", "the repo checkout (default: the current directory)")
	pos, err := parseArgs(fs, rest)
	if err != nil {
		return usageErr(stderr, "usage: memorai picture [--repo <path>] [<path>...]")
	}
	dir, err := pictureDir(repo)
	if err != nil {
		return fail(err, stderr)
	}
	id, err := pictureRepo(dir)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	text, err := picture.RenderPicture(d, dir, id, pos)
	if err != nil {
		return fail(err, stderr)
	}
	if text != "" {
		fmt.Fprintln(stdout, text)
	}
	return 0
}

// runPictureUpdate writes, updates or retires the repo's sections
// from the same JSON the MCP memorai_picture_update tool takes, read
// from stdin, with the writer recorded as "cli" (the orchestrator's
// scripts and the tests drive it this way).
func runPictureUpdate(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("picture update", stderr)
	var repo string
	fs.StringVar(&repo, "repo", "", "the repo checkout (default: the current directory)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai picture update [--repo <path>]")
	}
	dir, err := pictureDir(repo)
	if err != nil {
		return fail(err, stderr)
	}
	id, err := pictureRepo(dir)
	if err != nil {
		return fail(err, stderr)
	}
	dec := json.NewDecoder(os.Stdin)
	var in picture.UpdateInput
	if err := dec.Decode(&in); err != nil {
		return fail(fmt.Errorf("picture update: read the sections from stdin: %w", err), stderr)
	}
	// One JSON object per invocation: trailing input is refused
	// before the store is opened, not committed half and dropped
	// half (a script that piped two updates into one invocation
	// would otherwise lose the second silently).
	var trailing struct{}
	if err := dec.Decode(&trailing); err != io.EOF {
		return fail(errors.New("picture update: one JSON object on stdin; the trailing input is refused"), stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rep, err := picture.Update(d, dir, id, "cli", in.Sections, now)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintln(stdout, picture.RenderUpdateReport(rep))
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
	lines, err := driftLines(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	if len(lines) > 0 {
		return 1
	}
	return 0
}

// driftLines is the exact lines memorai check prints for the drift
// and its read errors, shared with the memory page's drift box so
// the two cannot diverge: one line per drifted copy — the fact's
// key, the copy's value, the repo's logical name, the path and line,
// the fact's current value, every value redacted — then one line per
// read error, its "memorai: " prefix dropped. An underlying read
// failure (the facts, the copies table, the repos) is returned as an
// error: check exits 1, the page fails the load.
func driftLines(d *db.DB) ([]string, error) {
	all, err := facts.List(d)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	for crows.Next() {
		var key, repo, path, pattern string
		if err := crows.Scan(&key, &repo, &path, &pattern); err != nil {
			crows.Close()
			return nil, err
		}
		keyByUse[repo+"\x00"+path+"\x00"+pattern] = key
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return nil, err
	}
	rs, err := repos.Load(d)
	if err != nil {
		return nil, err
	}
	drift, errs := facts.Drift(d)
	lines := make([]string, 0, len(drift)+len(errs))
	for _, c := range drift {
		f := factByKey[keyByUse[c.Use.Repo+"\x00"+c.Use.Path+"\x00"+c.Use.Pattern]]
		base := c.Use.Repo
		if re, ok := rs[c.Use.Repo]; ok && re.Name != "" {
			base = re.Name
		}
		lines = append(lines, fmt.Sprintf("drift: %s has %q in %s/%s:%d (want %q)",
			f.Key, secrets.Redact(c.Value), base, c.Use.Path, c.Line, secrets.Redact(f.Value)))
	}
	for _, e := range errs {
		lines = append(lines, strings.TrimPrefix(e.Error(), "memorai: "))
	}
	return lines, nil
}

// --- verify ---

// runVerify runs the config's allowlisted probes and checks the
// machine facts (phase 2, task 6, design §4): the equal value sets
// the current row to verified with last_checked = now, an audited
// metadata change with no new row; a different value sets the row
// to disputed — the value is kept, so an old-machine value can
// never mark a copy stale — and proposes the observed value as a
// fact review item for the user (proposer memorai-probe, evidence
// kind statement, source class S2), routed like the mined items.
// A missing exec or a failed probe leaves the fact as it is and is
// reported; a key argument restricts the run to that fact's probe.
func runVerify(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("verify", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) > 1 {
		return usageErr(stderr, "usage: memorai verify [<fact key>]")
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
	var probes []store.Probe
	for _, p := range cfg.Probes {
		if len(pos) == 0 || p.Fact == pos[0] {
			probes = append(probes, p)
		}
	}
	if len(pos) == 1 && len(probes) == 0 {
		fmt.Fprintf(stderr, "verify: no probe configured for %s\n", pos[0])
		return 1
	}
	if len(probes) == 0 {
		fmt.Fprintln(stdout, "verify: no probes configured")
		return 0
	}
	nowStr := now.UTC().Format(time.RFC3339)
	failed := false
	for _, p := range probes {
		// os.Stat follows symlinks: a linked executable is present.
		if fi, err := os.Stat(p.Exec); err != nil || !fi.Mode().IsRegular() {
			fmt.Fprintf(stderr, "probe %s: %s not found on this machine\n", p.Fact, p.Exec)
			failed = true
			continue
		}
		cur, err := facts.Get(d, p.Fact)
		if err != nil {
			if facts.IsNoFact(err) {
				fmt.Fprintf(stdout, "verify: %s: no current fact\n", p.Fact)
				if len(pos) == 1 {
					failed = true
				}
				continue
			}
			return fail(err, stderr)
		}
		value, err := probe.Run(p)
		if err != nil {
			fmt.Fprintln(stderr, unprefixed(err))
			failed = true
			continue
		}
		if value == cur.Value {
			if _, err := facts.MarkStatus(d, "verify", p.Fact, "verified", now); err != nil {
				return fail(err, stderr)
			}
			fmt.Fprintf(stdout, "verified: %s = %s (last checked %s)\n",
				p.Fact, secrets.Redact(value), nowStr)
			continue
		}
		if _, err := facts.MarkStatus(d, "verify", p.Fact, "disputed", time.Time{}); err != nil {
			return fail(err, stderr)
		}
		var open int
		if err := d.SQL().QueryRow(
			`SELECT COUNT(*) FROM review_items WHERE target='fact' AND fact_key=? AND state='open'`, p.Fact,
		).Scan(&open); err != nil {
			return fail(err, stderr)
		}
		if open > 0 {
			fmt.Fprintf(stdout, "disputed: %s = %s (the probe printed %s); a proposal is already pending\n",
				p.Fact, secrets.Redact(cur.Value), secrets.Redact(value))
			continue
		}
		prop, err := review.Propose(d, cfg, review.ProbeProposer, facts.Fact{
			Key: cur.Key, Kind: cur.Kind, Scope: cur.Scope, SourceClass: "S2",
			Value: value, LastChecked: nowStr,
			Evidence: []facts.Evidence{{
				SourceClass: "S2", Kind: "statement",
				Summary: "probe " + filepath.Base(p.Exec) + " printed " + value,
			}},
		}, now)
		if err != nil {
			return fail(err, stderr)
		}
		fmt.Fprintf(stdout, "disputed: %s = %s (the probe printed %s); proposed as fact-%d for review\n",
			p.Fact, secrets.Redact(cur.Value), secrets.Redact(value), prop.ID)
	}
	if failed {
		return 1
	}
	return 0
}

// --- pending / show / approve / reject ---

// runPending lists the open review items, one line each: the user
// must be able to see every item that awaits a decision, including
// proposals the agent made. By default it lists the user's queue;
// --mined lists the mined candidates, the items proposed by a
// machine proposer that wait for the configured reviewer agent
// (phase 2, task 3).
func runPending(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("pending", stderr)
	mined := fs.Bool("mined", false, "list the mined candidates (the reviewer agent's queue) instead of the user's queue")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai pending [--mined]")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	items, err := review.Open(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, it := range items {
		if review.IsMachineProposer(it.Proposer) != *mined {
			continue
		}
		// The ends render with the repos' logical names: the
		// human reviewing the queue reads names, not identities.
		fmt.Fprintln(stdout, review.Line(it, rs))
	}
	return 0
}

// runShow prints a review item's full detail — the one-line summary,
// every field of the proposal, its evidence, and the current version
// the approval would replace: the reviewer must see everything they
// approve (design §6). Every target's id is addressable — fact-<n>,
// note-<n>, decision-<n>, lesson-<n>, rule-<n> — and a prefix that
// is not the item's target is an error naming the target
// (review.GetByID).
func runShow(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("show", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai show <id>  (id: fact-<n>, edge-<n>, note-<n>, decision-<n>, lesson-<n> or rule-<n>)")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	it, err := review.GetByID(d, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	text, err := review.Detail(d, it, rs)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintln(stdout, text)
	return 0
}

// runApprove stores the proposed change as the human decided, for
// every target: facts via the fact path, records through the record
// path — change and audit event in one write (design §3). --edit
// approves with the user's own edit instead: the edit is stored as
// the user's record and the proposal closes as replaced by it (v1,
// task 3). Nothing in a target repo is touched.
func runApprove(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("approve", stderr)
	var edit bool
	var from string
	fs.BoolVar(&edit, "edit", false, "approve with your edit: it is stored as your own record and the proposal is replaced by it")
	fs.StringVar(&from, "from", "", "the edited JSON to approve (a file path, or - for stdin) instead of opening the editor")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai approve <id> [--edit [--from <file|->]]  (id: fact-<n>, edge-<n>, note-<n>, decision-<n>, lesson-<n> or rule-<n>)")
	}
	if from != "" && !edit {
		return usageErr(stderr, "--from needs --edit")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	it, err := review.GetByID(d, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	if !edit {
		if err := review.Approve(d, "user", "approved at the CLI", it.ID, now); err != nil {
			return fail(err, stderr)
		}
		fmt.Fprintf(stdout, "approved: %s\n", pos[0])
		return 0
	}
	edited, err := approveEditedJSON(it, from, stdout, stderr)
	if err != nil {
		return fail(err, stderr)
	}
	newID, err := review.ApproveEdited(d, it.ID, edited, now)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "approved with your edit: %s (%s replaced)\n", newID, pos[0])
	// The edit is the user's own record, and it can be undone with
	// the proposal's id — the same id approve --edit was called
	// with (v1, task 3b, J).
	fmt.Fprintf(stdout, "undo with: memorai undo %s --reason \"<why>\"\n", pos[0])
	return 0
}

// approveEditedJSON is the edit behind approve --edit. --from <file|->
// reads the edited JSON without an editor (scripts, the page, tests);
// otherwise $EDITOR (fallback vi) opens the proposal's JSON in a
// private scratch file of the data home (edit-<id>-*.json, created
// 0600, never following a pre-existing name), removed afterwards
// whether the editor saved it or not (v1, task 3b, M).
func approveEditedJSON(it review.Item, from string, stdout, stderr io.Writer) ([]byte, error) {
	if from != "" {
		if from == "-" {
			return io.ReadAll(os.Stdin)
		}
		b, err := os.ReadFile(from)
		if err != nil {
			return nil, fmt.Errorf("memorai: read the edit: %w", err)
		}
		return b, nil
	}
	body, err := review.EditableJSON(it)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(store.Home(), "edit-"+strconv.FormatInt(it.ID, 10)+"-*.json")
	if err != nil {
		return nil, fmt.Errorf("memorai: write the edit file: %w", err)
	}
	path := f.Name()
	// CreateTemp makes the file 0600; only that file is removed,
	// on every exit, from the moment it exists.
	defer os.Remove(path)
	if _, err := f.Write(body); err != nil {
		f.Close()
		return nil, fmt.Errorf("memorai: write the edit file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("memorai: write the edit file: %w", err)
	}
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.Command(editor, path)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("memorai: the editor: %w", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("memorai: read the edit: %w", err)
	}
	return b, nil
}

// runReject closes the review item as rejected, with the decision
// noted; the item is kept forever (design §4). Nothing in a target
// repo is touched.
func runReject(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("reject", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai reject <id>  (id: fact-<n>, edge-<n>, note-<n>, decision-<n>, lesson-<n> or rule-<n>)")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	it, err := review.GetByID(d, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	if err := review.Reject(d, "user", "rejected at the CLI", it.ID, now); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "rejected: %s\n", pos[0])
	return 0
}

// runUndo reverses the approved change of a review item (phase 4,
// task 4, spec §5): memorai undo <id> --reason <text>. The line says
// what is current now, each evidence row of the restored version is
// printed with its resolved status and locator (a statement has no
// locator), and the queued lesson is named (an edit undo queues
// none). The reason is required
// — it is stored with the undo and the lesson; a refusal exits 1
// with its text on stderr, a missing reason a usage error.
func runUndo(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("undo", stderr)
	var reason string
	fs.StringVar(&reason, "reason", "", "why the change is undone (required; stored with the undo and the queued lesson)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 || reason == "" {
		return usageErr(stderr, "usage: memorai undo <id> --reason <text>")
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
	res, err := review.Undo(d, cfg, pos[0], reason, now)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "undone %s: %s\n", pos[0], res.Restored)
	r, err := resolve.NewResolver(d, home)
	if err != nil {
		return fail(err, stderr)
	}
	for _, e := range res.Evidence {
		line := "evidence: " + string(r.Resolve(e))
		if loc := undoEvidenceLocator(e); loc != "" {
			line += " " + loc
		}
		fmt.Fprintln(stdout, line)
	}
	// An edit undo queues no lesson (the user undoes their own
	// words), so the line prints only when one was queued.
	if res.LessonID != "" {
		fmt.Fprintf(stdout, "lesson queued: %s\n", res.LessonID)
	}
	return 0
}

// undoEvidenceLocator is the one-line locator of one evidence row in
// the undo output: repo files and home files by repo identity and
// path (the home file by its path), sessions by adapter and
// fingerprint, commits by repo and sha; a statement has no source,
// so no locator.
func undoEvidenceLocator(e facts.Evidence) string {
	switch e.Kind {
	case "repo_file":
		if e.RelPath == "" {
			return e.RepoID
		}
		return e.RepoID + ":" + e.RelPath
	case "home_file":
		return e.RelPath
	case "session":
		return e.Adapter + ":" + e.SessionFP
	case "repo_commit":
		if e.Fingerprint == "" {
			return e.RepoID
		}
		return e.RepoID + ":" + e.Fingerprint
	}
	return ""
}

// runRetract takes back a stored record: it is the user's own undo
// for an approved record (phase 2, fixes D). The record is marked
// retracted with the reason in one Write — supersede-style, with
// valid_to and why_changed — so it leaves the current view, not the
// store: brief, query and the MCP instructions no longer show it,
// and record history shows it retracted with the reason. --repo
// resolves the scope like the record commands; the reason is
// required and cleaned through secrets.Clean before it is stored.
func runRetract(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("retract", stderr)
	var reason, repo string
	fs.StringVar(&reason, "reason", "", "why the record is taken back (required)")
	fs.StringVar(&repo, "repo", "", "the repo path the record is in (default: global)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 || reason == "" {
		return usageErr(stderr, "usage: memorai retract <kind> <key> --reason <text> [--repo <path>]")
	}
	reason, _ = secrets.Clean(reason)
	if reason == "" {
		return usageErr(stderr, "usage: memorai retract <kind> <key> --reason <text> [--repo <path>]")
	}
	scope, err := recordScope(repo)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	if _, err := records.Retract(d, "user", pos[0], pos[1], scope, reason, now); err != nil {
		return fail(err, stderr)
	}
	if scope == "global" {
		fmt.Fprintf(stdout, "retracted: %s %s\n", pos[0], pos[1])
	} else {
		fmt.Fprintf(stdout, "retracted: %s %s %s\n", pos[0], pos[1], scope)
	}
	return 0
}

// --- edge ---

// runEdge dispatches memorai edge add|list|retract|suggest: the
// edges the user states (S1, verified) with memorAI's own evidence
// on both ends, and the image parser's suggest, which queues its
// candidates through the review queue (phase 5, tasks 2–3).
func runEdge(rest []string, stdout, stderr io.Writer, now time.Time) int {
	if len(rest) == 0 {
		return usageErr(stderr, "usage: memorai edge add <up> <down> --relation R [--note N] | memorai edge list | memorai edge retract <row> --reason <text> | memorai edge suggest")
	}
	switch rest[0] {
	case "add":
		return runEdgeAdd(rest[1:], stdout, stderr, now)
	case "list":
		return runEdgeList(rest[1:], stdout, stderr)
	case "retract":
		return runEdgeRetract(rest[1:], stdout, stderr, now)
	case "suggest":
		return runEdgeSuggest(rest[1:], stdout, stderr, now)
	default:
		return usageErr(stderr, "unknown edge command %q (want add, list, retract or suggest)", rest[0])
	}
}

// runEdgeAdd stores a user-stated edge: the ends are parsed against
// the tracked repos (a whole-repo end needs --relation template and
// --note), the evidence is extracted from both ends, and the row
// lands with the audit events in one write.
func runEdgeAdd(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("edge add", stderr)
	var relation, note string
	fs.StringVar(&relation, "relation", "", "the edge relation: image, template or setting (required)")
	fs.StringVar(&note, "note", "", "why the edge holds; required when an end is a whole repo")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 || relation == "" {
		return usageErr(stderr, "usage: memorai edge add <up> <down> --relation R [--note N]")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	up, err := edges.ParseEnd(pos[0], rs)
	if err != nil {
		return fail(err, stderr)
	}
	down, err := edges.ParseEnd(pos[1], rs)
	if err != nil {
		return fail(err, stderr)
	}
	e, err := edges.Add(d, rs, "user", edges.Edge{
		Up: up, Down: down, Relation: relation, Note: note, SourceClass: "S1",
	}, now)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "stored: edge %s -> %s (%s)\n", e.Up.String(rs), e.Down.String(rs), e.Relation)
	return 0
}

// runEdgeList prints one line per verified edge: #row up -> down
// (relation) [source class].
func runEdgeList(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("edge list", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai edge list")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	es, err := edges.Current(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, e := range es {
		fmt.Fprintf(stdout, "#%d %s -> %s (%s) [%s]\n", e.Row, e.Up.String(rs), e.Down.String(rs), e.Relation, e.SourceClass)
	}
	return 0
}

// runEdgeRetract takes one edge back: it needs the row and a reason
// (stored on the row, like every retraction).
func runEdgeRetract(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("edge retract", stderr)
	var reason string
	fs.StringVar(&reason, "reason", "", "why the edge is taken back (required)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 || reason == "" {
		return usageErr(stderr, "usage: memorai edge retract <row> --reason <text>")
	}
	row, err := strconv.ParseInt(pos[0], 10, 64)
	if err != nil || row <= 0 {
		return usageErr(stderr, "usage: memorai edge retract <row> --reason <text>")
	}
	reason, _ = secrets.Clean(reason)
	if reason == "" {
		return usageErr(stderr, "usage: memorai edge retract <row> --reason <text>")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	if err := edges.Retract(d, "user", row, reason, now); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "retracted: edge #%d\n", row)
	return 0
}

// runEdgeSuggest runs the image parser over the tracked repos: its
// candidates (the same image name produced in one repo, consumed in
// another) are queued through the review queue as the parser's
// proposals (S2 on approval, one write for the whole run), and the
// report counts go to stdout.
func runEdgeSuggest(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("edge suggest", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai edge suggest")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	// The parser's proposals classify their buckets from the config
	// (phase 4, task 1): a config that cannot be read fails the run,
	// it does not propose with a guessed bucket.
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	cands, err := edges.Candidates(rs)
	if err != nil {
		return fail(err, stderr)
	}
	rep, err := review.ProposeEdges(d, rs, cfg, review.ParserProposer, cands, now)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "proposed %d, already open %d, previously rejected %d, already verified %d\n",
		rep.Proposed, rep.AlreadyOpen, rep.PreviouslyRejected, rep.AlreadyVerified)
	return 0
}

// runImpact prints what a change to the target affects downstream and
// inherits upstream, walking the verified edges with their evidence
// states and the unknown boundaries (design §5, phase 5 task 4). The
// target is a path, optionally with #SETTING, in the current
// checkout, an end in the <repo>: form, or a tracked repo name. The
// same render the MCP impact tool returns: repos by their logical
// names, each end's state when it is not ok, and "no known edges"
// when nothing is reachable — a missing edge is unknown, never "no
// impact".
func runImpact(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("impact", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai impact <path[#SETTING]|repo:path[:line][#SETTING]|repo>")
	}
	d, err := openDB(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	names, err := repoNames()
	if err != nil {
		return fail(err, stderr)
	}
	dir, err := os.Getwd()
	if err != nil {
		return fail(err, stderr)
	}
	target, err := edges.ParseImpactTarget(pos[0], dir, names, rs)
	if err != nil {
		return fail(err, stderr)
	}
	res, err := resolve.NewResolver(d, store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	open, err := review.OpenEdges(d)
	if err != nil {
		return fail(err, stderr)
	}
	im, err := edges.ImpactOf(d, rs, *res, target, open)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprint(stdout, im.Render(rs))
	return 0
}

// decidedCap caps the summary's Done alone and decided sections: a
// busy week must not flood the summary, and --all reaches the rest.
const decidedCap = 20

// runSummary reports what needs the user and what happened while the
// user was away, in this order: under "Needs your eye:", one line
// per flagged mine batch (design §7: a falling confirmation rate
// stops promotion from the batch until the user reviews it) and
// every open review item older than review_max_age_days — the queue
// must not pile up silently; under "Done alone:", the changes the
// ledger applied alone by policy in the window, each with its
// old -> new values and the rule that allowed it (caps at 20 lines;
// --all lifts the cap); the records and facts created or superseded
// in the window, one line each from the audit table, newest first;
// then, under "Decided for you by the reviewer agent:", the items
// the reviewer agent decided in the window (the policy's own changes
// are the Done alone section, not the reviewer's), with the way to
// reverse one — memorai undo — and the mined decisions reduced to
// one count line per decider; and the doctor's line, which always
// prints.
func runSummary(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("summary", stderr)
	days := fs.Int("days", 7, "the window in days (default 7)")
	all := fs.Bool("all", false, "do not cap the Done alone and decided sections at 20 lines")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai summary [--days N] [--all]")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	since := now.AddDate(0, 0, -*days).UTC()
	// The flagged mine batches (phase 3, task 5, design §7): one
	// line per flagged, not-cleared batch at the top of the section —
	// a falling confirmation rate stops promotion from the batch
	// until the user has reviewed it.
	batches, err := mining.BatchQuality(d, cfg)
	if err != nil {
		return fail(err, stderr)
	}
	var flaggedLines []string
	for i := range batches {
		if batches[i].Flagged && !batches[i].Cleared {
			flaggedLines = append(flaggedLines,
				fmt.Sprintf("batch %d flagged (%d%% rejected): review it, then memorai mine clear %d",
					batches[i].ID, batches[i].RejectPct(), batches[i].ID))
		}
	}
	// Open review items older than the configured age. A count of 0
	// disables the aging: the user keeps the queue as a pure log.
	var old []review.Item
	if cfg.ReviewMaxAgeDays > 0 {
		items, err := review.Open(d)
		if err != nil {
			return fail(err, stderr)
		}
		for i := range items {
			created, err := time.Parse(time.RFC3339, items[i].CreatedAt)
			if err != nil {
				continue
			}
			if now.Sub(created) > time.Duration(cfg.ReviewMaxAgeDays)*24*time.Hour {
				old = append(old, items[i])
			}
		}
	}
	if len(old) > 0 || len(flaggedLines) > 0 {
		fmt.Fprintln(stdout, "Needs your eye:")
		for _, l := range flaggedLines {
			fmt.Fprintln(stdout, l)
		}
		for i := range old {
			fmt.Fprintln(stdout, review.Line(old[i], rs))
		}
	}
	// The changes the ledger applied alone by policy in the window
	// (phase 4, task 5, spec §6): the user is told what was done
	// without them, each with the rule that allowed it — the
	// section caps at 20 lines, the rest named by the more line;
	// --all lifts the cap.
	done, err := review.DoneAlone(d, since, nil)
	if err != nil {
		return fail(err, stderr)
	}
	if len(done) > 0 {
		fmt.Fprintln(stdout, "Done alone:")
		shown := done
		if !*all && len(shown) > decidedCap {
			shown = shown[:decidedCap]
		}
		for i := range shown {
			line, err := review.DoneAloneLine(d.SQL(), shown[i], rs)
			if err != nil {
				return fail(err, stderr)
			}
			fmt.Fprintln(stdout, line)
		}
		if !*all && len(done) > decidedCap {
			fmt.Fprintf(stdout, "… %d more (memorai summary --all)\n", len(done)-decidedCap)
		}
	}
	// The memory that changed in the window: the records and facts
	// created or superseded, one line each from the audit table,
	// newest first.
	rows, err := d.SQL().Query(
		`SELECT at, op, tbl, after FROM audit ` +
			`WHERE tbl IN ('facts','records') AND op IN ('set','supersede') ORDER BY id DESC`)
	if err != nil {
		return fail(err, stderr)
	}
	for rows.Next() {
		var at, op, tbl, after string
		if err := rows.Scan(&at, &op, &tbl, &after); err != nil {
			rows.Close()
			return fail(err, stderr)
		}
		when, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			continue
		}
		if when.Before(since) {
			break // newest first: past the window
		}
		fmt.Fprintln(stdout, summaryLine(at, op, tbl, after))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fail(err, stderr)
	}
	// What the reviewer agent decided for the user in the window
	// (design §6, task 8): the decisions are made while the user is
	// away, and the user must see them, with the way to reverse one
	// — memorai undo (phase 4, task 4). Items the user decided are
	// not reported (they are the user's own), and neither are the
	// policy's own changes (they are the Done alone section). The
	// mined items do not list out: the count lines (phase 2, task
	// 3). The section caps at 20 lines, the rest named by the more
	// line; --all lifts the cap.
	decided, err := review.DecidedByOthers(d, since)
	if err != nil {
		return fail(err, stderr)
	}
	var listed []review.Item
	for _, it := range decided {
		if !review.IsMachineProposer(it.Proposer) {
			listed = append(listed, it)
		}
	}
	minedLines := review.MinedDecisionLines(decided)
	// The undo reverses an approval: the closing line is printed
	// only when the section represents one — listed item or mined
	// count line (phase 4, review round 2, D9).
	hasApproval := false
	for _, it := range decided {
		if it.State == "approved" {
			hasApproval = true
			break
		}
	}
	if len(listed) > 0 || len(minedLines) > 0 {
		fmt.Fprintln(stdout, "Decided for you by the reviewer agent:")
		shown := listed
		if !*all && len(shown) > decidedCap {
			shown = shown[:decidedCap]
		}
		for i := range shown {
			fmt.Fprintln(stdout, review.DecidedLine(shown[i], rs))
		}
		if !*all && len(listed) > decidedCap {
			fmt.Fprintf(stdout, "… %d more (memorai summary --all)\n", len(listed)-decidedCap)
		}
		for _, l := range minedLines {
			fmt.Fprintln(stdout, l)
		}
		if hasApproval {
			fmt.Fprintln(stdout, `To reverse an approval: memorai undo <id> --reason "<why>"`)
		}
	}
	// The doctor's line: when the store was last rescanned with the
	// current secret rules (phase 2, task 7, design §8).
	line, err := doctor.SummaryLine(d)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintln(stdout, line)
	return 0
}

// summaryLine renders one audit event as the summary's one-line form
// "<at> <op> <kind> <key>: <text>", the key and text parsed from the
// event's After field and redacted: the summary copies the store,
// and the store can be edited by hand (design §8).
func summaryLine(at, op, tbl, after string) string {
	var key, text string
	if tbl == "records" {
		var r struct {
			Kind string `json:"kind"`
			Key  string `json:"key"`
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(after), &r) == nil {
			key, text = r.Kind+" "+r.Key, r.Text
		}
	} else {
		var f struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if json.Unmarshal([]byte(after), &f) == nil {
			key, text = "fact "+f.Key, f.Value
		}
	}
	line := at + " " + op + " " + secrets.Redact(key)
	if text != "" {
		line += ": " + secrets.Redact(text)
	}
	return line
}

// runUnattended implements memorai unattended (design §6): only the
// user, from the CLI, decides when the configured reviewer agent may
// decide review items while the user is away — there is no MCP tool
// for it. until <HH:MM> switches the mode on at the next occurrence
// of that wall-clock time in the local zone (tomorrow when it already
// passed today), off switches it off, and no argument prints the
// state (off when absent or expired). A malformed time is a usage
// error, exit 2.
func runUnattended(rest []string, stdout, stderr io.Writer, now time.Time) int {
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	if len(rest) == 0 {
		until, on, err := review.Unattended(d, now)
		if err != nil {
			return fail(err, stderr)
		}
		if !on {
			fmt.Fprintln(stdout, "unattended: off")
			return 0
		}
		printUnattendedUntil(stdout, until.In(now.Location()))
		return 0
	}
	switch rest[0] {
	case "until":
		fs := newFlagSet("unattended until", stderr)
		pos, err := parseArgs(fs, rest[1:])
		if err != nil || len(pos) != 1 {
			return usageErr(stderr, "usage: memorai unattended until <HH:MM> | memorai unattended off")
		}
		target, ok := nextWallClock(now, pos[0])
		if !ok {
			return usageErr(stderr, "unattended until: %q is not a wall-clock time <HH:MM>", pos[0])
		}
		if err := review.SetUnattended(d, target, now); err != nil {
			return fail(err, stderr)
		}
		printUnattendedUntil(stdout, target)
		return 0
	case "off":
		fs := newFlagSet("unattended off", stderr)
		pos, err := parseArgs(fs, rest[1:])
		if err != nil || len(pos) != 0 {
			return usageErr(stderr, "usage: memorai unattended until <HH:MM> | memorai unattended off")
		}
		if err := review.ClearUnattended(d, now); err != nil {
			return fail(err, stderr)
		}
		fmt.Fprintln(stdout, "unattended: off")
		return 0
	default:
		return usageErr(stderr, "usage: memorai unattended until <HH:MM> | memorai unattended off")
	}
}

// printUnattendedUntil prints the confirmation and state line for an
// unattended mode that runs until (rendered in the local zone).
func printUnattendedUntil(stdout io.Writer, until time.Time) {
	fmt.Fprintf(stdout, "unattended until %s (local); the reviewer agent may decide review items until then\n",
		until.Format("2006-01-02 15:04"))
}

// nextWallClock returns the next occurrence of the strict HH:MM
// wall-clock time in now's local zone: today when it is later than
// now, tomorrow when it has already passed (a time equal to now has
// passed: the mode needs a time in the future). ok is false for a
// malformed time.
func nextWallClock(now time.Time, s string) (time.Time, bool) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return time.Time{}, false
	}
	target := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	if !target.After(now) {
		target = target.AddDate(0, 0, 1)
	}
	return target, true
}

// --- ledger ---

// runLedger prints the autonomy ledger (phase 4, task 2, spec §6):
// one line per bucket with a decided item — the level, the clean
// count over the threshold the bucket still needs — plus, when set,
// the last reset, the cooldown end and the floor that holds the
// bucket at ask. --all lists every bucket with an item, the open
// ones included. A store with no buckets prints nothing (exit 0):
// there is nothing to decide yet. The levels are computed from the
// stored decisions and the config's floors; the bucket key, the
// deciders and the checked notes can be edited by hand, and the
// state reads them as stored.
func runLedger(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("ledger", stderr)
	all := fs.Bool("all", false, "list every bucket with an item, the open ones included")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai ledger [--all]")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	// The floors come from the config: a proposal path that cannot
	// load it fails, and the ledger never runs without its floors.
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	q := `SELECT DISTINCT bucket FROM review_items WHERE bucket != ''`
	if !*all {
		q += ` AND state IN ('approved','rejected')`
	}
	q += ` ORDER BY bucket`
	rows, err := d.SQL().Query(q)
	if err != nil {
		return fail(err, stderr)
	}
	var buckets []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			rows.Close()
			return fail(err, stderr)
		}
		buckets = append(buckets, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fail(err, stderr)
	}
	for _, b := range buckets {
		st, err := review.BucketState(d.SQL(), cfg, b, now)
		if err != nil {
			return fail(err, stderr)
		}
		fmt.Fprintf(stdout, "%s  %s  %d/%d\n", b, st.Level, st.Clean, st.Need)
		if !st.LastReset.IsZero() {
			fmt.Fprintf(stdout, "  reset %s\n", st.LastReset.Format("2006-01-02"))
		}
		if !st.CooldownEnd.IsZero() {
			fmt.Fprintf(stdout, "  cooldown until %s\n", st.CooldownEnd.Format("2006-01-02"))
		}
		if st.Floor != "" {
			fmt.Fprintf(stdout, "  floor: %s\n", st.Floor)
		}
	}
	return 0
}

// Version is the build version the version command prints. The main
// command resolves it — the ldflags variable of internal/mcpserver
// first, then the build info — and assigns it here: this package
// cannot import internal/mcpserver directly (the import would cycle
// — mcpserver calls SessionStart).
var Version = "dev"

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

// --- setup ---

// setupAgent is what memorai setup prints for one agent: its MCP
// registration (with the running binary's absolute path, symlinks
// resolved) and the agent's global instruction file — printed as the
// file to edit, never edited (design §3: per-repo setup is not
// memorAI's job; the user or their own tooling puts both in place).
// reviewHint is an extra printed step for agents whose unattended
// runs need their own config entries first (codex: its MCP tools
// must be approved in Codex's config or codex exec refuses them).
type setupAgent struct {
	command    func(bin string) string
	file       string
	reviewHint string
}

// codexReviewHint is the user's step to let Codex decide review
// items unattended (codex exec): without an approval entry per tool
// in Codex's own config, codex exec refuses every MCP tool call
// (its approval policy is never). It also carries the reviewer
// agent's identity: the MCP client name Codex's initialize reports
// (clientInfo.name), which is what reviewer_agent must name.
// memorai setup prints it, never writes it.
const codexReviewHint = `To let Codex review unattended (codex exec), add this to ~/.codex/config.toml:
[mcp_servers.memorai.tools.memorai_brief]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_query]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_next]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_show]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_approve]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_reject]
approval_mode = "approve"
and set "reviewer_agent": "codex-mcp-client" in <MEMORAI_HOME>/config.json`

// setupAgents is the agents setup knows, with each registration
// checked against the CLI's mcp add --help on 2026-11-16 (Claude
// Code 2.1.325, Codex CLI 0.169.0, Qwen Code 0.27.3).
var setupAgents = map[string]setupAgent{
	"claude-code": {
		command: func(bin string) string { return "claude mcp add -s user memorai -- " + bin + " mcp" },
		file:    "~/.claude/CLAUDE.md",
	},
	"codex": {
		command:    func(bin string) string { return "codex mcp add memorai -- " + bin + " mcp" },
		file:       "~/.codex/AGENTS.md",
		reviewHint: codexReviewHint,
	},
	"qwen-code": {
		command: func(bin string) string { return "qwen mcp add -s user memorai " + bin + " mcp" },
		file:    "~/.qwen/QWEN.md",
	},
}

// executablePath is the absolute path of the running binary,
// symlinks resolved: the registration must point at the file that is
// actually executed, so a memorai reached through a symlink
// registers the target.
func executablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("find the running binary: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", fmt.Errorf("resolve the running binary: %w", err)
	}
	return resolved, nil
}

// connectBinPath is the memorai path the connect registrations and
// hooks point at: unlike executablePath it prefers the PATH name when
// that resolves to the running binary — a /opt/homebrew/bin/memorai
// stays valid across a brew upgrade, while the Cellar path the
// symlink resolves to does not, and the hook runs through a shell.
// memorai setup keeps executablePath.
func connectBinPath() (string, error) {
	exe, err := executablePath()
	if err != nil {
		return "", err
	}
	if p, err := exec.LookPath("memorai"); err == nil {
		if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved == exe {
			return p, nil
		}
	}
	return exe, nil
}

// runSetup prints the agent's MCP registration and the startup
// snippet for its global instruction file — recall.Preamble, the
// same text the MCP server sends in its initialize response, the
// fallback for agents that ignore server instructions (design §3) —
// and, when the agent has one, the extra step its unattended review
// needs (codex: the tool approvals in Codex's own config). It
// prints, never writes, and reads no data home. The model
// subcommand writes the data home's model block (phase 5b, task 4).
func runSetup(rest []string, stdout, stderr io.Writer) int {
	if len(rest) > 0 && rest[0] == "model" {
		return runSetupModel(rest[1:], stdout, stderr)
	}
	fs := newFlagSet("setup", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai setup <claude-code|codex|qwen-code|model>")
	}
	agent, ok := setupAgents[pos[0]]
	if !ok {
		return usageErr(stderr, "unknown agent %q (want claude-code, codex or qwen-code)", pos[0])
	}
	bin, err := executablePath()
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "Register memorai with %s (run this):\n%s\n\n", pos[0], agent.command(bin))
	fmt.Fprintf(stdout, "Then add this to %s:\n%s\n", agent.file, recall.Preamble)
	if agent.reviewHint != "" {
		fmt.Fprintf(stdout, "\n%s\n", agent.reviewHint)
	}
	return 0
}

// --- connect ---

// connectBuildEnv builds the connect environment: the user home for
// the agent config paths, the data home for the backups, the stable
// binary path for the registrations (connectBinPath), and the real
// tool CLIs. A package var so the tests run hermetically.
var connectBuildEnv = func() (connect.Env, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return connect.Env{}, fmt.Errorf("find the user home: %v", err)
	}
	bin, err := connectBinPath()
	if err != nil {
		return connect.Env{}, err
	}
	return connect.Env{
		Home:     home,
		DataHome: store.Home(),
		Bin:      bin,
		LookPath: exec.LookPath,
		Run:      runToolCommand,
	}, nil
}

// connectTTY reports whether stdin is an interactive terminal: only
// then does connect prompt for confirmation. A package var so the
// tests pin the non-TTY path regardless of the caller's terminal.
var connectTTY = func(stdin io.Reader) bool {
	f, ok := stdin.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// runToolCommand runs one agent tool CLI call — an mcp add/remove or
// an mcp get/list query — and returns its combined output. The
// timeout is generous: a cold Node CLI takes a few seconds.
func runToolCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("timed out after 60s: %s", strings.TrimSpace(string(out)))
	}
	return out, err
}

// runConnect connects the agent tools memorAI serves
// (docs/superpowers/specs/2026-12-13-v1-design.md, goal 3): it
// detects which supported tools are installed, shows the exact
// changes each connection would make, applies them only after the
// user confirms — with backups and a manifest in the data home — and
// prints each tool's trust step, the one step only the user can
// take. --undo removes memorAI's own entries; --status reports the
// two checks from the sightings. This is the one command that writes
// outside the data home, and only after confirmation.
func runConnect(rest []string, stdin io.Reader, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("connect", stderr)
	yes := fs.Bool("yes", false, "apply the planned changes without asking")
	undo := fs.Bool("undo", false, "remove memorAI's own entries for the named tools")
	status := fs.Bool("status", false, "report each tool's connection status")
	pos, err := parseArgs(fs, rest)
	if err != nil {
		return usageErr(stderr, "usage: memorai connect [claude-code|codex|qwen-code|opencode|pi|mistral-vibe]... [--yes] [--undo] [--status]")
	}
	if *status && (*undo || *yes) {
		return usageErr(stderr, "connect --status takes no tools and no --yes or --undo")
	}
	home := store.Home()
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	env, err := connectBuildEnv()
	if err != nil {
		return fail(err, stderr)
	}
	tools, err := connectTools(pos, env)
	if err != nil {
		return fail(err, stderr)
	}
	if len(tools) == 0 {
		if len(pos) == 0 {
			fmt.Fprintln(stdout, "no supported agent tools found on PATH (claude, codex, qwen, opencode, pi or vibe)")
			return 1
		}
		return fail(fmt.Errorf("none of the requested tools are installed: %s", strings.Join(pos, ", ")), stderr)
	}
	// A named tool the user asked for must be on PATH: the plan
	// could not tell the difference between "not registered" and
	// "not installed".
	for _, t := range tools {
		if len(pos) > 0 {
			if _, err := env.LookPath(t.Binary); err != nil {
				return fail(fmt.Errorf("connect %s: %s not found on PATH", t.ID, t.Binary), stderr)
			}
		}
	}
	if *status {
		return connectStatus(d, tools, env, now, stdout, stderr)
	}
	if *undo {
		return connectUndo(env, tools, stdout, stderr, now)
	}
	// The plan, tool by tool: what connect would change.
	type toolPlan struct {
		tool connect.Tool
		acts []connect.Action
	}
	var plans []toolPlan
	any := false
	planFailed := false
	for _, t := range tools {
		acts, err := connect.Plan(env, t)
		if err != nil {
			fmt.Fprintf(stderr, "memorai: %s: %s\n", t.ID, unprefixed(err))
			planFailed = true
			continue
		}
		if len(acts) == 0 {
			fmt.Fprintf(stdout, "%s: already connected\n", t.ID)
			continue
		}
		any = true
		fmt.Fprintf(stdout, "%s:\n", t.ID)
		for _, a := range acts {
			fmt.Fprintf(stdout, "  %s\n", a.Describe)
		}
		plans = append(plans, toolPlan{tool: t, acts: acts})
	}
	// A tool whose plan failed makes the run fail: the failure is
	// printed per tool above, the other tools' plans still apply.
	rc := 0
	if planFailed {
		rc = 1
	}
	if !any {
		if planFailed {
			return rc
		}
		fmt.Fprintln(stdout, "already connected: nothing to do")
		return 0
	}
	apply := *yes
	if !apply {
		if !connectTTY(stdin) {
			// A script or a piped run cannot confirm: the plan is
			// the answer, nothing is changed.
			fmt.Fprintln(stdout, "nothing changed (run again with --yes to apply)")
			return rc
		}
		fmt.Fprint(stdout, "Apply these changes? [y/N] ")
		r := bufio.NewReader(stdin)
		line, _ := r.ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(stdout, "nothing changed (run again with --yes to apply)")
			return rc
		}
	}
	for _, p := range plans {
		if err := connect.Apply(env, p.acts, now); err != nil {
			fmt.Fprintf(stderr, "memorai: %s\n", unprefixed(err))
			rc = 1
			continue // one tool's refusal does not stop the rest
		}
		fmt.Fprintf(stdout, "%s: connected\n", p.tool.ID)
		if p.tool.TrustStep != "" {
			fmt.Fprintf(stdout, "%s: %s\n", p.tool.ID, p.tool.TrustStep)
		}
	}
	return rc
}

// connectTools resolves the requested tool ids to their specs; with
// no ids it is the detection: the supported tools on PATH.
func connectTools(pos []string, env connect.Env) ([]connect.Tool, error) {
	known := connect.Tools()
	if len(pos) == 0 {
		return connect.Detect(env), nil
	}
	var out []connect.Tool
	seen := map[string]bool{}
	for _, p := range pos {
		var found *connect.Tool
		for i := range known {
			if known[i].ID == p {
				found = &known[i]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("unknown tool %q (want claude-code|codex|qwen-code|opencode|pi|mistral-vibe)", p)
		}
		if !seen[found.ID] {
			seen[found.ID] = true
			out = append(out, *found)
		}
	}
	return out, nil
}

// connectStatus prints the connect status to stdout and keeps
// today's exit behaviour: an error from writeConnectStatus goes to
// stderr and exits 1, a printed status exits 0.
func connectStatus(d *db.DB, tools []connect.Tool, env connect.Env, now time.Time, stdout, stderr io.Writer) int {
	if err := writeConnectStatus(d, tools, env, now, stdout); err != nil {
		return fail(err, stderr)
	}
	return 0
}

// writeConnectStatus writes the connect status to w: two lines per
// tool, the two checks from the sightings (the repo by its logical
// name), then the tool's memorai skill state and the tool's calls of
// memorAI's MCP tools over the 7 days before now — a tool without a
// skill action prints no skill part. A skill-read or count-read error
// is printed in its part of the line and does not fail the status;
// only StatusOf failing does.
func writeConnectStatus(d *db.DB, tools []connect.Tool, env connect.Env, now time.Time, w io.Writer) error {
	sts, err := connect.StatusOf(d, tools)
	if err != nil {
		return err
	}
	// The repo ids become their logical names; a lookup failure
	// keeps the raw id.
	byID, _ := repos.Load(d)
	// The tool column fits the longest id printed (at least 11, the
	// width the first three tools always had): mistral-vibe is 12,
	// and a narrower column would push its line out of alignment.
	width := 11
	for _, st := range sts {
		if len(st.Tool) > width {
			width = len(st.Tool)
		}
	}
	for i, t := range tools {
		// Two lines per tool: the connection, then the skill and the
		// use under it, aligned with the checks — one line ran past
		// 250 characters and wrapped mid-part in a terminal. A tool
		// without a skill action prints no skill part: the used part
		// stands alone.
		fmt.Fprintf(w, "%-*s  %s · %s\n", width, sts[i].Tool,
			statusCheck("connected", sts[i].Connected, byID),
			statusCheck("receiving", sts[i].Receiving, byID))
		parts := []string{skillStatusPart(env, t), usageUsedPart(d, t, now)}
		seen := parts[:0]
		for _, p := range parts {
			if p != "" {
				seen = append(seen, p)
			}
		}
		fmt.Fprintf(w, "%*s%s", width+2, "", strings.Join(seen, " · "))
		if never := usageNeverPart(d, t, now); never != "" {
			fmt.Fprintf(w, " · %s", never)
		}
		fmt.Fprintln(w)
	}
	return nil
}

// skillStatusPart is the skill part of one status line: the tool's
// installed memorai skill as connect.SkillState reports it, or the
// read error in its place.
func skillStatusPart(env connect.Env, t connect.Tool) string {
	state, err := connect.SkillState(env, t)
	if err != nil {
		// A tool without a skill action (opencode, pi and
		// mistral-vibe in v1 plan D1) prints no skill part, not an
		// error.
		if errors.Is(err, connect.ErrNoSkill) {
			return ""
		}
		return "skill: " + err.Error()
	}
	switch state {
	case "installed":
		return "skill ✓"
	case "outdated":
		return "skill outdated: run memorai connect"
	case "missing":
		return "skill missing: run memorai connect"
	}
	return "skill: not memorAI's (left alone)"
}

// usageWindow is the days of tool use the status reports.
const usageWindow = 7

// usageUsedPart is the used part of one status line: the tool's
// calls of memorAI's MCP tools over the 7-day window, per tool by
// count descending (name ascending on ties), names without the
// memorai_ prefix. A read error is printed in place.
func usageUsedPart(d *db.DB, t connect.Tool, now time.Time) string {
	counts, err := toolusage.Counts(d, t.ClientNames, now, usageWindow)
	if err != nil {
		return "used: " + err.Error()
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if total == 0 {
		return fmt.Sprintf("used: no calls in %d days", usageWindow)
	}
	type toolUse struct {
		name string
		n    int
	}
	uses := make([]toolUse, 0, len(counts))
	for name, n := range counts {
		uses = append(uses, toolUse{strings.TrimPrefix(name, "memorai_"), n})
	}
	sort.Slice(uses, func(i, j int) bool {
		if uses[i].n != uses[j].n {
			return uses[i].n > uses[j].n
		}
		return uses[i].name < uses[j].name
	})
	parts := make([]string, 0, len(uses))
	for _, u := range uses {
		parts = append(parts, fmt.Sprintf("%s %d", u.name, u.n))
	}
	calls := "calls"
	if total == 1 {
		calls = "call"
	}
	return fmt.Sprintf("used: %d %s in %d days (%s)", total, calls, usageWindow, strings.Join(parts, ", "))
}

// usageNeverPart is the never part of one status line: the skill
// table's tools the tool's clients never called in the 7-day window,
// in table order, names without the prefix. It prints only when the
// tool has at least one call in the window and the list is non-empty.
// A read error prints nothing: the used part already carries it.
func usageNeverPart(d *db.DB, t connect.Tool, now time.Time) string {
	counts, err := toolusage.Counts(d, t.ClientNames, now, usageWindow)
	if err != nil {
		return ""
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if total == 0 {
		return ""
	}
	var unused []string
	for _, name := range skill.Tools() {
		if counts[name] == 0 {
			unused = append(unused, strings.TrimPrefix(name, "memorai_"))
		}
	}
	if len(unused) == 0 {
		return ""
	}
	return "never: " + strings.Join(unused, ", ")
}

// statusCheck is one check of a status line: the time and the repo a
// sighting recorded, or the waiting line when it has not happened
// yet.
func statusCheck(label string, s *sightings.Sighting, byID map[string]repos.Repo) string {
	if s == nil {
		return label + ": waiting for first session"
	}
	where := "(global)"
	if s.Repo != "global" {
		name := s.Repo
		if r, ok := byID[s.Repo]; ok {
			name = r.Name
		}
		where = "(repo " + name + ")"
	}
	return fmt.Sprintf("%s ✓ %s %s", label, s.At.Format("2006-01-02 15:04"), where)
}

// connectUndo removes memorAI's own entries for each tool, printing
// what was removed. The run's now names the undo's backup folder, so
// a same-second connect and undo never collide.
func connectUndo(env connect.Env, tools []connect.Tool, stdout, stderr io.Writer, now time.Time) int {
	rc := 0
	for _, t := range tools {
		lines, err := connect.Undo(env, t.ID, now)
		for _, l := range lines {
			fmt.Fprintln(stdout, l)
		}
		if err != nil {
			fmt.Fprintf(stderr, "memorai: %s\n", unprefixed(err))
			rc = 1
		}
	}
	return rc
}

// --- setup model ---

// setupServers are the local endpoints setup model probes, in
// order: the known local servers and their ports, each served under
// /v1 on loopback. A package var so the tests point one entry at a
// fixture port.
var setupServers = []struct {
	Name string
	Port int
}{{"oMLX", 8000}, {"Ollama", 11434}, {"LM Studio", 1234}}

// setupStdin is the interactive input of setup model (the key
// source, the key value, the model number, the confirmation). A
// package var so the tests point it at a fixed reader.
var setupStdin io.Reader = os.Stdin

// setupProbeTimeout bounds each endpoint probe: a server that does
// not answer in 2 s is treated as absent (the probe is a
// reachability check, not a health check).
const setupProbeTimeout = 2 * time.Second

// setupAgentTimeout bounds the setup's own agent canary calls: 120
// s is long enough for a cold CLI (the canary is a real model call)
// and short enough that a hung one does not hold the run. A
// package var so a test can shorten it (the timeout test cannot
// wait 120 s).
var setupAgentTimeout = 120 * time.Second

// setupProbe is the probe's HTTP client: loopback-only dials, no
// redirects, bounded.
var setupProbe = newSetupProbeClient()

func newSetupProbeClient() *http.Client {
	c := &http.Client{
		Timeout:   setupProbeTimeout,
		Transport: &http.Transport{Proxy: nil, DialContext: setupLoopbackDial},
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("memorai: setup model: the endpoint redirected")
	}
	return c
}

// setupLoopbackDial dials only loopback addresses (the same rule
// model.New applies with allow_remote off): the probe targets are
// built by the client as 127.0.0.1:port, and anything else is
// refused before a connection is made.
func setupLoopbackDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, errors.New("memorai: setup model: the probe address is not loopback")
	}
	return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
}

// setupParseModelList reads an OpenAI-compatible /models body and
// returns its model names and whether the body is a model list at
// all (an unparseable body is not; neither is one without a present
// data array — {} or "data":null, or a data that is not an array:
// another server answering on the port, not a model list). Only a
// present, empty array is the server's saying "I am here, but no
// model is loaded" — found, with no names, not absent.
func setupParseModelList(body []byte) (ids []string, valid bool) {
	var list struct {
		Data *[]struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, false
	}
	if list.Data == nil {
		return nil, false
	}
	for _, m := range *list.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, true
}

// setupProbeEndpoint does one bounded GET of <base>/models and
// reports the server: absent (no answer, another status, or a body
// that is not a model list), present without a key (the list,
// possibly empty — the server answers but holds no model), or
// present behind a key (a 401).
func setupProbeEndpoint(base string) (models []string, needsKey, found bool) {
	req, err := http.NewRequest(http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, false, false
	}
	resp, err := setupProbe.Do(req)
	if err != nil {
		return nil, false, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, false, false
	}
	switch resp.StatusCode {
	case http.StatusOK:
		ids, valid := setupParseModelList(body)
		return ids, false, valid
	case http.StatusUnauthorized:
		return nil, true, true
	}
	return nil, false, false
}

// setupKeyedModels does the key's single GET /v1/models and returns
// its model list, or nil when the server refuses the key (a 401) or
// does not answer with a list.
func setupKeyedModels(base, key string) []string {
	req, err := http.NewRequest(http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := setupProbe.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil
	}
	ids, valid := setupParseModelList(body)
	if !valid {
		return nil
	}
	return ids
}

// setupReader carries one buffered line reader over setupStdin (one
// buffer for the whole run: a fresh bufio per prompt would swallow
// the rest of the input) and the prompts' writer.
type setupReader struct {
	in *bufio.Reader
	w  io.Writer
}

// setupAsk prints prompt to stdout and reads one line from
// setupStdin. A missing or empty answer is an error.
func (s *setupReader) ask(prompt string) (string, error) {
	fmt.Fprint(s.w, prompt)
	line, err := s.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("memorai: setup model: read the answer: %w", err)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", errors.New("memorai: setup model: no answer (end of input)")
	}
	return line, nil
}

// runSetupModel runs `memorai setup model` (phase 5b, task 4): it
// finds the transport — the local endpoints in setupServers order
// (a 2 s probe of <base>/models, loopback only, no redirects), then
// the agent CLIs on PATH (claude, then codex), each canary-checked
// with the same Check mine runs — and writes the model block with
// store.SetModelTransport (which keeps every other config key and
// the block's tuning fields, backs up the old bytes and replaces
// atomically). The key, when the endpoint needs one, is given
// interactively (an environment variable name, or a command),
// resolved with model.ResolveKey, checked by one keyed GET, and
// never printed.
func runSetupModel(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("setup model", stderr)
	yes := fs.Bool("yes", false, "write without asking (the endpoint must need no key; an existing enabled block needs --replace)")
	modelName := fs.String("model", "", "the model name to write (skips the numbered choice)")
	replace := fs.Bool("replace", false, "replace an existing enabled model block")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai setup model [--yes] [--model NAME] [--replace]")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	r := &setupReader{in: bufio.NewReader(setupStdin), w: stdout}

	block, found := setupFindTransport(home, *yes, *modelName, r, stdout, stderr)
	if !found {
		return 1
	}
	// The current transport (when an enabled block exists) and the
	// proposed one, printed together.
	if cfg.Model.Enabled {
		fmt.Fprintln(stdout, "current model block:")
		fmt.Fprintln(stdout, setupModelBlockPrint(cfg.Model))
	}
	fmt.Fprintln(stdout, "proposed model block:")
	fmt.Fprintln(stdout, setupModelBlockPrint(block))
	// The decision: --yes writes at once (refusing an existing
	// block without --replace); otherwise one y/N.
	if *yes {
		if cfg.Model.Enabled && !*replace {
			fmt.Fprintln(stderr, "memorai: setup model: an enabled model block exists; rerun with --replace to replace it")
			return 1
		}
	} else {
		prompt := "write the model block? [y/N]: "
		if cfg.Model.Enabled {
			prompt = "replace the model block? [y/N]: "
		}
		line, err := r.ask(prompt)
		if err != nil {
			return fail(err, stderr)
		}
		if line != "y" && line != "yes" {
			return 0
		}
	}
	bak, err := store.SetModelTransport(home, block, time.Now())
	if err != nil {
		return fail(err, stderr)
	}
	written, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintln(stdout, "wrote the model block:")
	fmt.Fprintln(stdout, setupModelBlockPrint(written.Model))
	if block.Agent != "" {
		fmt.Fprintf(stdout, "note: mining runs through the %s subscription's allowance; start small (memorai mine --max 20)\n", block.Agent)
		if line := model.BillingWarning(block); line != "" {
			fmt.Fprintln(stdout, line)
		}
	}
	fmt.Fprintf(stdout, "backup: %s\n", bak)
	return 0
}

// setupFindTransport looks for the transport in the Global
// Constraints order: the setupServers endpoints, then the agent
// CLIs on PATH (claude, then codex), each canary-checked with the
// same Check mine runs. A failing agent is reported by name and
// fixed reason and skipped. An endpoint that answers decides the
// transport: a refused key or model selection is a fixed error,
// with no fallback. Nothing is written.
func setupFindTransport(home string, yes bool, modelName string, r *setupReader, stdout, stderr io.Writer) (store.ModelConfig, bool) {
	for _, s := range setupServers {
		base := fmt.Sprintf("http://127.0.0.1:%d/v1", s.Port)
		models, needsKey, found := setupProbeEndpoint(base)
		if !found {
			continue
		}
		// The endpoint answers but holds no model: it is the
		// transport the user meant, and a silent fallback to an
		// agent would hide the empty server. Fixed error, no
		// fallback.
		if !needsKey && len(models) == 0 {
			fmt.Fprintf(stderr, "memorai: setup model: the endpoint at %s lists no models; load a model in it and rerun\n", base)
			return store.ModelConfig{}, false
		}
		return setupEndpointBlock(base, models, needsKey, yes, modelName, r, stdout, stderr)
	}
	for _, name := range []string{"claude", "codex"} {
		// The canary is a real model call through the CLI: it gets
		// the setup's own agent timeout, not the block's 300 s
		// write-time default (a hung CLI must not hold the run).
		c, err := model.Open(store.ModelConfig{
			Enabled: true, Agent: name,
			TimeoutSeconds: int(setupAgentTimeout.Seconds()),
		}, home)
		if errors.Is(err, model.ErrAgentMissing) {
			continue
		}
		if err != nil {
			fail(err, stderr)
			return store.ModelConfig{}, false
		}
		// The billing warning, before the canary: the user reads
		// what the canary is about to spend before it is spent.
		if line := model.BillingWarning(store.ModelConfig{Agent: name}); line != "" {
			fmt.Fprintln(stdout, line)
		}
		if err := c.Check(context.Background()); err != nil {
			fmt.Fprintf(stdout, "%s: %s, not used\n", name, model.Reason(err))
			continue
		}
		return store.ModelConfig{Enabled: true, Agent: name}, true
	}
	ports := make([]string, 0, len(setupServers))
	for _, s := range setupServers {
		ports = append(ports, strconv.Itoa(s.Port))
	}
	fmt.Fprintf(stderr, "memorai: setup model: no local endpoint answers on 127.0.0.1 ports %s, and no logged-in claude or codex is on PATH (start a local endpoint such as oMLX, Ollama or LM Studio, or log into the claude or codex CLI)\n", strings.Join(ports, ", "))
	return store.ModelConfig{}, false
}

// envVarNameRE is the shape of a valid environment variable name.
// The answer at the "environment variable name" prompt that does
// not match — a pasted key, anything else — is refused without
// being echoed back: the input may be the key itself, and a key in
// the output is a key on the screen.
var envVarNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// setupEndpointBlock builds the block for a responding endpoint
// (base, its model list, whether it needs a key). When it needs
// one: with --yes it is refused (a key is interactive material);
// otherwise the key source (an environment variable name, or a
// command) is read from setupStdin, the key is resolved with
// model.ResolveKey on the proposed block, and one keyed
// GET /v1/models decides it — a refusal is the fixed error, the
// key is never printed. Then the model is chosen: --model skips
// the choice, --yes requires a single model, otherwise the
// numbered list is answered from setupStdin.
func setupEndpointBlock(base string, models []string, needsKey, yes bool, modelName string, r *setupReader, stdout, stderr io.Writer) (store.ModelConfig, bool) {
	block := store.ModelConfig{Enabled: true, BaseURL: base}
	if needsKey {
		if yes {
			fmt.Fprintln(stderr, "memorai: setup model: the server needs a key: run memorai setup model without --yes")
			return store.ModelConfig{}, false
		}
		src, err := r.ask("key source (env or command): ")
		if err != nil {
			fail(err, stderr)
			return store.ModelConfig{}, false
		}
		switch src {
		case "env":
			name, err := r.ask("environment variable name: ")
			if err != nil {
				fail(err, stderr)
				return store.ModelConfig{}, false
			}
			// The answer is printed back on neither refusal: the
			// user may have pasted the key itself at this prompt.
			if !envVarNameRE.MatchString(name) {
				fmt.Fprintln(stderr, "memorai: setup model: that is not an environment variable name")
				return store.ModelConfig{}, false
			}
			// A named variable that is unset or empty can never
			// yield a key: fail now, not on the first mined
			// request.
			if os.Getenv(name) == "" {
				fmt.Fprintln(stderr, "memorai: setup model: that environment variable is not set")
				return store.ModelConfig{}, false
			}
			block.KeyEnv = name
		case "command":
			cmdLine, err := r.ask("command, one argument per space (no spaces in paths): ")
			if err != nil {
				fail(err, stderr)
				return store.ModelConfig{}, false
			}
			args := strings.Fields(cmdLine)
			// An argument that looks like a credential is
			// refused before the command runs and before anything
			// of it is printed: the key belongs in the keychain or
			// an environment variable, not in the config. The same
			// rule the config parser enforces at read (the command
			// would otherwise be stored, printed, and run — with
			// the credential in every one).
			for _, a := range args {
				if secrets.Contains(a) {
					fmt.Fprintln(stderr, "memorai: setup model: an argument of the key command looks like a credential; put the key in the keychain or an environment variable")
					return store.ModelConfig{}, false
				}
			}
			block.KeyCommand = args
		default:
			fmt.Fprintln(stderr, "memorai: setup model: the key source must be env or command")
			return store.ModelConfig{}, false
		}
		// The key is resolved on the proposed block and checked
		// with one keyed GET: the key goes in the header only,
		// never printed.
		key, err := model.ResolveKey(context.Background(), block)
		if err != nil {
			fmt.Fprintln(stderr, "memorai: setup model: the key could not be read (key command failed)")
			return store.ModelConfig{}, false
		}
		if list := setupKeyedModels(base, key); len(list) > 0 {
			models = list
		} else {
			fmt.Fprintln(stderr, "memorai: setup model: the key was refused by the server")
			return store.ModelConfig{}, false
		}
	}
	// The model: the named one, or the choice.
	if modelName != "" {
		block.Model = modelName
		return block, true
	}
	chosen, ok := setupChooseModel(models, yes, r, stdout, stderr)
	if !ok {
		return store.ModelConfig{}, false
	}
	block.Model = chosen
	return block, true
}

// setupChooseModel picks the model: --yes accepts a single listed
// model (several are printed by name and refused — the caller
// reruns with --model), otherwise the numbered list is answered
// from setupStdin.
func setupChooseModel(models []string, yes bool, r *setupReader, stdout, stderr io.Writer) (string, bool) {
	for i, m := range models {
		fmt.Fprintf(stdout, "%d. %s\n", i+1, m)
	}
	if yes {
		if len(models) != 1 {
			fmt.Fprintln(stderr, "memorai: setup model: the server lists several models; rerun with --model NAME")
			return "", false
		}
		return models[0], true
	}
	line, err := r.ask("model number: ")
	if err != nil {
		fail(err, stderr)
		return "", false
	}
	n, err := strconv.Atoi(line)
	if err != nil || n < 1 || n > len(models) {
		fmt.Fprintf(stderr, "memorai: setup model: the model number must be between 1 and %d\n", len(models))
		return "", false
	}
	return models[n-1], true
}

// redactedBaseURL is the base_url with its userinfo removed: a
// loopback URL with a user:pass is a credential the print may not
// carry. A URL that does not parse prints as <redacted> rather than
// as itself.
func redactedBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<redacted>"
	}
	if u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// setupModelBlockPrint is the model block as setup model prints it:
// the set transport fields, then the tuning fields, empty ones left
// out — the same fields the written file carries, the base_url
// without its userinfo.
func setupModelBlockPrint(m store.ModelConfig) string {
	fields := map[string]any{"enabled": m.Enabled}
	if m.BaseURL != "" {
		fields["base_url"] = redactedBaseURL(m.BaseURL)
	}
	if m.Model != "" {
		fields["model"] = m.Model
	}
	if m.KeyEnv != "" {
		fields["key_env"] = m.KeyEnv
	}
	if m.Agent != "" {
		fields["agent"] = m.Agent
	}
	if len(m.KeyCommand) > 0 {
		fields["key_command"] = m.KeyCommand
	}
	if m.AllowRemote {
		fields["allow_remote"] = m.AllowRemote
	}
	if m.TimeoutSeconds > 0 {
		fields["timeout_seconds"] = m.TimeoutSeconds
	}
	if m.WindowChars > 0 {
		fields["window_chars"] = m.WindowChars
	}
	if m.MaxWindows > 0 {
		fields["max_windows"] = m.MaxWindows
	}
	b, _ := json.MarshalIndent(fields, "", "  ")
	return string(b)
}

// --- guard ---

// runGuard scans the git repository at rest[0] for material that must
// not be published and prints one finding per line:
// <file>:<line>: <rule or term>. Secret findings carry only the rule
// name — never the secret text — and term findings carry the term,
// not the rest of the line. Exit 1 on findings, 0 when clean. The
// terms are the configured private_terms, every fact value and every
// tracked repo's logical name: the strings that identify this
// installation. The filters below apply to DERIVED terms (fact
// values, repo names) only: a derived term equal to a word in
// guard_ignore_terms is dropped (case-insensitive) — a public word
// the store happens to hold — and a derived term equal to the guarded
// repo's own base name is dropped: guarding a repo must not flag
// every mention of its own name, however that name got into the term
// list. An explicit private_terms entry is never dropped, even when
// it matches the checkout folder or the ignore list. Terms under 4
// chars are not scanned; each is reported once on stderr as ignored,
// never silently. The argument is resolved to an absolute,
// symlink-free path, then to the git root (a nested path guards the
// whole repository), so "guard .", "guard <abs path>" and
// "guard <repo>/subdir" agree, and the own-name check sees the root's
// base name.
//
// With --push the scan covers what the push transfers instead of the
// worktree: the first positional is the destination remote's name
// (the pre-push hook's $1), and stdin carries git's pre-push lines
// ("<local ref> <local sha> <remote ref> <remote sha>" per ref
// update). Deletions (local sha all zeros) are skipped. The
// destination's real state is read once with `git ls-remote` on the
// remote's push URL (its fetch URL without a pushurl) — not the local
// tracking refs, which may be stale or reflect a different URL: a
// non-zero remote sha present locally is the exact range
// "<remote sha>..<local sha>"; otherwise the scan covers
// "<local sha> --not <sha>" for every destination sha that is
// present in the local object store. A destination sha that is not
// local cannot bound a range: it is never used to exclude, and the
// scan is conservative — it may rescan, it never skips, and it does
// not fail. Commit messages, the names of pushed files, directories
// and refs, and an annotated tag's annotation (its commit may already
// be at the destination) are scanned too. So every line scans exactly
// what the push would add, and a secret removed only in the worktree
// still blocks the push.
func runGuard(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("guard", stderr)
	push := fs.Bool("push", false, "scan the commits being pushed (reads the pre-push stdin)")
	destURL := fs.String("url", "", "with --push: the URL git is pushing to (the pre-push hook's $2)")
	pos, err := parseArgs(fs, rest)
	// --push takes the destination remote's name so the scan can
	// cover exactly what that remote lacks.
	remote := ""
	repoArg := ""
	if *push {
		if err != nil || len(pos) != 2 {
			return usageErr(stderr, "usage: memorai guard --push [--url <url>] <remote> <repo>")
		}
		remote, repoArg = pos[0], pos[1]
	} else if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai guard [--push <remote>] <repo>")
	} else {
		repoArg = pos[0]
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
	// The repo argument resolved to an absolute, symlink-free path,
	// then to the git repository root: "guard ." run from inside a
	// repo must skip the repo's own name the same way "guard <abs>"
	// does, a nested path (<repo>/internal) must guard the whole
	// repository, and the own-name check below sees the root's base
	// name.
	repo, err := filepath.Abs(repoArg)
	if err != nil {
		return fail(err, stderr)
	}
	repo, err = filepath.EvalSymlinks(repo)
	if err != nil {
		return fail(err, stderr)
	}
	if top, err := guard.Toplevel(repo); err == nil {
		repo = top
	}
	// Derived terms (fact values, repo names) are dropped when they
	// equal a word in guard_ignore_terms — a public word the store
	// happens to hold — or the guarded repo's own base name
	// (case-insensitive). Explicit private_terms are never dropped
	// by either filter.
	own := strings.ToLower(filepath.Base(repo))
	ignored := make(map[string]bool, len(cfg.GuardIgnoreTerms))
	for _, term := range cfg.GuardIgnoreTerms {
		ignored[strings.ToLower(term)] = true
	}
	terms := append([]string{}, cfg.PrivateTerms...)
	addDerived := func(value string) {
		if ignored[strings.ToLower(value)] {
			return
		}
		if own != "" && own != "." && strings.ToLower(value) == own {
			return
		}
		terms = append(terms, value)
	}
	fls, err := facts.List(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range fls {
		addDerived(f.Value)
	}
	rs, err := repos.Load(d)
	if err != nil {
		return fail(err, stderr)
	}
	for _, r := range rs {
		addDerived(r.Name)
	}
	// A term under the scanner's minimum is not scanned: one stderr
	// line for it, never silently.
	warned := make(map[string]bool)
	for _, term := range terms {
		if len(term) >= guard.MinTermLen || warned[strings.ToLower(term)] {
			continue
		}
		warned[strings.ToLower(term)] = true
		fmt.Fprintln(stderr, guard.ShortTermWarning(term))
	}
	if *push {
		return runGuardPush(repo, remote, *destURL, terms, os.Stdin, stdout, stderr)
	}
	findings, err := guard.Check(repo, terms)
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
// stdin and scans, per ref update, exactly what the push transfers —
// the commits the destination really lacks, their messages, the names
// of the pushed files, directories and refs, and any annotated tag's
// annotation. A line is "<local ref> <local sha> <remote ref>
// <remote sha>"; deletions (local sha all zeros) are skipped. The
// destination's state is read once with git ls-remote on the URL git
// is pushing to (--url, the hook's $2; without it, the remote's push
// URL), not from the local tracking refs: those may be stale, or
// reflect a different URL than the pushurl. The scan covers
// "<local sha> ^<sha>..." for every destination sha present in the
// local object store. A destination sha that is not local is never
// used to exclude: the scan may rescan, it never skips, and it does
// not fail on it. The destination ref's name is scanned (the local
// ref's name is not published); a deleted path is not. A
// malformed line is an error (the push is refused), never skipped: a
// guard that cannot verify a line must not allow it.
func runGuardPush(repo, remote, destURL string, terms []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// The URL git is really pushing to, when the hook passes it
	// ($2): with several pushurls git runs the hook once per URL,
	// and the URL it passes is already resolved — re-deriving it
	// from the remote's name could pick another endpoint.
	pushURL := destURL
	if pushURL == "" {
		var err error
		pushURL, err = guard.PushURL(repo, remote)
		if err != nil {
			return fail(err, stderr)
		}
	}
	destShas, err := guard.RemoteShas(repo, pushURL)
	if err != nil {
		return fail(err, stderr)
	}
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
		localSHA, remoteRef := fields[1], fields[2]
		if localSHA == zeroSHA {
			continue // ref deletion: nothing to push
		}
		// The name the push publishes: the destination ref. The
		// local ref's name stays local.
		all = append(all, guard.Scan(remoteRef, "ref:"+remoteRef, terms)...)
		// The range bounds: every destination sha present in the
		// local object store (the advertised old sha of this ref
		// is among them) — history reachable from any destination
		// ref is already there and is not rescanned. A sha that is
		// not local cannot bound a rev-list range and is left out:
		// the scan is conservative, it never skips.
		var bounds []string
		for _, sha := range destShas {
			if guard.ObjectPresent(repo, sha) {
				bounds = append(bounds, sha)
			}
		}
		// "^sha" per bound, not "--not sha" each: rev-list's --not
		// toggles, so a second "--not" would turn the next bound
		// back into a positive rev and rescan its history.
		revs := []string{localSHA}
		for _, b := range bounds {
			revs = append(revs, "^"+b)
		}
		findings, err := guard.CheckRange(repo, revs, terms)
		if err != nil {
			return fail(err, stderr)
		}
		all = append(all, findings...)
		// An annotated tag on a commit the destination already
		// has transfers no commits — but the tag object (its
		// name, tagger and annotation) still goes up.
		if typ, err := guard.ObjectType(repo, localSHA); err == nil && typ == "tag" {
			tagFindings, err := guard.CheckTag(repo, localSHA, terms)
			if err != nil {
				return fail(err, stderr)
			}
			all = append(all, tagFindings...)
		}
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

// --- backfill / coverage ---

// runBackfill runs one bounded, resumable pass of pass 1 over the
// configured history roots (design §7) and prints one line per
// counter — sources, parsed, skipped, failed, pending, duplicates,
// the mined candidates (proposed, dropped, the turn skips by
// reason), the dropped secret spans — then one line per root that
// failed to read. Exit 0 on a finished run; the failed and pending
// sources are reported by `memorai coverage`. Sessions whose recorded
// working folder is memorAI's own agent run folder are skipped with
// reason memorai run — memorai never mines its own runs.
func runBackfill(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("backfill", stderr)
	max := fs.Int("max", 0, "the most sources to process in this run (0: no limit)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 || *max < 0 {
		return usageErr(stderr, "usage: memorai backfill [--max N]")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	// The user's home folder: file sources and home_file evidence
	// are relative to it, never to the data home.
	userHome, err := os.UserHomeDir()
	if err != nil {
		return fail(fmt.Errorf("memorai: the user home: %w", err), stderr)
	}
	rep, err := mining.Backfill(d, cfg, userHome, mining.Options{MaxSources: *max, Extract: true, AgentRunDir: store.AgentRunDir(home)}, now)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "backfill: sources %d\n", rep.Sources)
	fmt.Fprintf(stdout, "backfill: parsed %d\n", rep.Parsed)
	fmt.Fprintf(stdout, "backfill: skipped %d\n", rep.Skipped)
	fmt.Fprintf(stdout, "backfill: failed %d\n", rep.Failed)
	fmt.Fprintf(stdout, "backfill: pending %d\n", rep.Pending)
	fmt.Fprintf(stdout, "backfill: duplicates %d\n", rep.Duplicates)
	fmt.Fprintf(stdout, "backfill: candidates %d\n", rep.Candidates)
	if rep.Proposed > 0 {
		fmt.Fprintf(stdout, "backfill: proposed %d\n", rep.Proposed)
	}
	if rep.DroppedCandidates > 0 {
		fmt.Fprintf(stdout, "backfill: candidates dropped %d\n", rep.DroppedCandidates)
	}
	if len(rep.TurnSkips) > 0 {
		fmt.Fprintf(stdout, "backfill: turn skips: %s\n", joinPairs(rep.TurnSkips))
	}
	fmt.Fprintf(stdout, "backfill: dropped certain %d\n", rep.DroppedCertain)
	fmt.Fprintf(stdout, "backfill: dropped uncertain %d\n", rep.DroppedUncertain)
	for _, e := range rep.RootErrors {
		fmt.Fprintf(stdout, "backfill: root error: %s\n", e)
	}
	return 0
}

// runCoverage prints the coverage summary — the sources per kind,
// adapter and state, the reasons with their counts, the totals of
// dropped secret spans — and ends with the verdict (design §7):
// either `coverage: complete` or
// `coverage: cannot prove complete: <why>`.
func runCoverage(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("coverage", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai coverage")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	// The current config: the pass-2 not-done count judges skipped
	// rows with the same terminal rule mine uses, against the
	// config's window limit (Codex #3).
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	s, err := mining.Coverage(d, cfg)
	if err != nil {
		return fail(err, stderr)
	}
	total := 0
	for _, n := range s.ByState {
		total += n
	}
	fmt.Fprintf(stdout, "coverage: %d sources\n", total)
	if len(s.ByKind) > 0 {
		fmt.Fprintf(stdout, "  by kind: %s\n", joinPairs(s.ByKind))
	}
	if len(s.ByAdapter) > 0 {
		fmt.Fprintf(stdout, "  by adapter: %s\n", joinPairs(s.ByAdapter))
	}
	if len(s.ByState) > 0 {
		fmt.Fprintf(stdout, "  by state: %s\n", joinPairs(s.ByState))
	}
	if len(s.Reasons) > 0 {
		fmt.Fprintf(stdout, "  reasons: %s\n", joinPairs(s.Reasons))
	}
	if s.Duplicates > 0 {
		fmt.Fprintf(stdout, "  duplicates: %d file(s) share a session id with a longer file (the longest is used)\n", s.Duplicates)
	}
	fmt.Fprintf(stdout, "  dropped: certain %d, uncertain %d\n", s.DroppedCertain, s.DroppedUncertain)
	if s.Pass2 != nil {
		p2 := s.Pass2
		fmt.Fprintf(stdout, "  pass 2: summarized %d, failed %d, skipped %d\n", p2.Summarized, p2.Failed, p2.Skipped)
		if len(p2.Reasons) > 0 {
			fmt.Fprintf(stdout, "    pass 2 reasons: %s\n", joinPairs(p2.Reasons))
		}
		if len(p2.Models) > 0 {
			fmt.Fprintf(stdout, "    pass 2 models: %s\n", joinPairs(p2.Models))
		}
		if p2.NotDone > 0 {
			fmt.Fprintf(stdout, "    pass 2: eligible, not yet done: %d\n", p2.NotDone)
		}
		if p2.Paused {
			fmt.Fprintln(stdout, "    pass 2: paused")
		}
	}
	if s.Complete {
		fmt.Fprintln(stdout, "coverage: complete")
	} else {
		fmt.Fprintf(stdout, "coverage: cannot prove complete: %s\n", strings.Join(s.Why, "; "))
	}
	return 0
}

// runMine runs one bounded, pausable pass of pass 2 over the
// pass-1-parsed sessions (design §7) and prints one line per counter
// — batch, sessions, summarized, failed, skipped, requests,
// candidates, the items the parser dropped, the dropped secret spans
// — then the stop reason when the run stopped early. It never prints
// chat text: counters and reasons only. The exit status is 0 for a
// finished run and a planned stop (the cap, the deadline, the pause,
// the queue full, a flagged batch), and 1 when a session failed, the
// model stopped the run, or the pause flag could not be read (the
// run failed closed) — one line on stderr after the counters:
// `mine: <n> sessions failed`, `mine: stopped by a model failure`,
// or `mine: the pause flag could not be read`; the other sessions'
// summaries are stored either way.
// Off by default: a disabled or
// incomplete model block prints the exact hint and exits 1, without
// sending anything; an agent block whose CLI is not on PATH prints
// the fixed hint and exits 1, and an agent whose API key variable is
// set gets the billing note on stderr (the CLI may bill the key
// instead of the subscription). The subcommands act on the pause and
// on the batch quality: report reads it, clear lifts a flagged
// batch's hold (task 5, design §7).
func runMine(rest []string, stdout, stderr io.Writer) int {
	if len(rest) > 0 && (rest[0] == "pause" || rest[0] == "resume") {
		return runMinePause(rest, stdout, stderr)
	}
	if len(rest) > 0 && rest[0] == "report" {
		return runMineReport(rest, stdout, stderr)
	}
	if len(rest) > 0 && rest[0] == "clear" {
		return runMineClear(rest, stdout, stderr)
	}
	fs := newFlagSet("mine", stderr)
	max := fs.Int("max", 0, "the most sessions to process in this run (0: the built-in default, 20)")
	until := fs.String("until", "", "stop sending requests after this time of day, HH:MM (today)")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 || *max < 0 {
		return usageErr(stderr,
			"usage: memorai mine [--max N] [--until HH:MM] | memorai mine pause | memorai mine resume | memorai mine report | memorai mine clear <id>")
	}
	var untilT time.Time
	if *until != "" {
		hm, err := time.Parse("15:04", *until)
		if err != nil {
			return usageErr(stderr, "usage: --until takes HH:MM, got %q", *until)
		}
		n := time.Now()
		untilT = time.Date(n.Year(), n.Month(), n.Day(), hm.Hour(), hm.Minute(), 0, 0, n.Location())
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	// Off by default: no enabled model block, no request. The hint is
	// the exact words the config needs, printed on stdout, exit 1.
	c, err := model.Open(cfg.Model, home)
	if errors.Is(err, model.ErrDisabled) {
		fmt.Fprintln(stdout, mining.ErrMiningOff)
		return 1
	}
	if errors.Is(err, model.ErrAgentMissing) {
		// The block names an agent CLI that is not on PATH: the
		// fixed hint, the agent name from the block (a fixed set of
		// two), exit 1.
		fmt.Fprintf(stderr, "mining: the %s command is not on PATH\n", cfg.Model.Agent)
		return 1
	}
	if err != nil {
		return fail(err, stderr)
	}
	// The agent may bill an API key instead of the subscription:
	// one line on stderr, before the run.
	if line := model.BillingWarning(cfg.Model); line != "" {
		fmt.Fprintln(stderr, line)
	}
	// The user's home folder: the proposal step (task 4) scopes a
	// record to the session's directory through it.
	userHome, err := os.UserHomeDir()
	if err != nil {
		return fail(fmt.Errorf("memorai: the user home: %w", err), stderr)
	}
	rep, err := mining.Mine(context.Background(), d, cfg, c, userHome,
		mining.MineOptions{MaxSessions: *max, Until: untilT}, time.Now)
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "mine: batch %d\n", rep.Batch)
	fmt.Fprintf(stdout, "mine: sessions %d\n", rep.Sessions)
	fmt.Fprintf(stdout, "mine: summarized %d\n", rep.Summarized)
	fmt.Fprintf(stdout, "mine: failed %d\n", rep.Failed)
	fmt.Fprintf(stdout, "mine: skipped %d\n", rep.Skipped)
	if rep.Waiting > 0 {
		fmt.Fprintf(stdout, "mine: waiting for review %d\n", rep.Waiting)
	}
	fmt.Fprintf(stdout, "mine: requests %d\n", rep.Requests)
	fmt.Fprintf(stdout, "mine: candidates %d\n", rep.Candidates)
	if rep.Invalid > 0 {
		fmt.Fprintf(stdout, "mine: invalid items %d\n", rep.Invalid)
	}
	fmt.Fprintf(stdout, "mine: dropped certain %d\n", rep.DroppedCertain)
	fmt.Fprintf(stdout, "mine: dropped uncertain %d\n", rep.DroppedUncertain)
	if rep.Stopped != "" {
		fmt.Fprintf(stdout, "stopped: %s\n", rep.Stopped)
	}
	// A failed session, a model stop or an unreadable pause flag
	// makes the run unclean: everything printed, one line on stderr,
	// exit 1. The stored work (the other sessions' summaries) is
	// kept.
	if rep.Failed > 0 {
		fmt.Fprintf(stderr, "mine: %d sessions failed\n", rep.Failed)
		return 1
	}
	if rep.ModelFailed {
		fmt.Fprintln(stderr, "mine: stopped by a model failure")
		return 1
	}
	if rep.PauseUnreadable {
		// The run failed closed on a store read (Codex #4): a
		// scheduler that polls the exit status must not record
		// success.
		fmt.Fprintln(stderr, "mine: the pause flag could not be read")
		return 1
	}
	return 0
}

// runMinePause sets (pause) or clears (resume) the mine pause in one
// audited write and prints the new state. The running job reads the
// key from the database before every request, so the change lands at
// once, from any shell.
func runMinePause(rest []string, stdout, stderr io.Writer) int {
	if len(rest) != 1 {
		return usageErr(stderr, "usage: memorai mine pause | memorai mine resume")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	paused := rest[0] == "pause"
	if err := mining.SetPaused(d, paused); err != nil {
		return fail(err, stderr)
	}
	if paused {
		fmt.Fprintln(stdout, "mine: paused")
	} else {
		fmt.Fprintln(stdout, "mine: resumed")
	}
	return 0
}

// runMineReport prints one line per stored mine batch (phase 3,
// task 5, design §7): the counts over the batch's review items —
// proposed, approved, rejected, open — and the confirmed rate, the
// FLAGGED mark when the batch is flagged. The flag is a fact about
// the batch, so it shows whether or not the batch is cleared; the
// cleared flag only lifts the hold on the open items and on new
// runs, so a cleared batch keeps the mark with ", cleared"
// appended. A batch with no decided item prints "confirmed -": a
// 0% would read as "everything was rejected" while nothing was
// decided yet. A read-only command: it works with the model block
// off or on.
func runMineReport(rest []string, stdout, stderr io.Writer) int {
	if len(rest) != 1 {
		return usageErr(stderr,
			"usage: memorai mine [--max N] [--until HH:MM] | memorai mine pause | memorai mine resume | memorai mine report | memorai mine clear <id>")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	batches, err := mining.BatchQuality(d, cfg)
	if err != nil {
		return fail(err, stderr)
	}
	if len(batches) == 0 {
		fmt.Fprintln(stdout, "mine: no batches (a run that sends a request opens the first one)")
		return 0
	}
	for _, b := range batches {
		confirmed := fmt.Sprintf("%d%%", b.ConfirmedPct())
		if b.Approved+b.Rejected == 0 {
			confirmed = "-"
		}
		line := fmt.Sprintf("batch %d: %d proposed, %d approved, %d rejected, %d open, confirmed %s",
			b.ID, b.Proposed, b.Approved, b.Rejected, b.Open, confirmed)
		if b.Model != "" {
			// The model of the run that opened the batch
			// (finding 8): shown only when a row recorded one.
			line += ", model " + b.Model
		}
		if b.Flagged {
			line += ", FLAGGED"
			if b.Cleared {
				line += ", cleared"
			}
		}
		fmt.Fprintln(stdout, line)
	}
	return 0
}

// runMineClear clears one flagged batch's hold (phase 3, task 5,
// design §7): it stores the setting pass2_cleared_<id> in one
// audited write — CLI only, there is no MCP tool — so the reviewer
// agent may decide the batch's open items again and a new mine run
// starts again. An id that is not a stored batch is refused: a typo
// cannot clear a flag that does not exist.
func runMineClear(rest []string, stdout, stderr io.Writer) int {
	if len(rest) != 2 {
		return usageErr(stderr,
			"usage: memorai mine [--max N] [--until HH:MM] | memorai mine pause | memorai mine resume | memorai mine report | memorai mine clear <id>")
	}
	id, err := strconv.Atoi(rest[1])
	if err != nil || id <= 0 {
		return usageErr(stderr, "usage: memorai mine clear <id> (a stored batch id)")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	if err := mining.SetCleared(d, id); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "mine: batch %d cleared\n", id)
	return 0
}

// joinPairs renders a count map as "k n, k n" with the keys sorted.
func joinPairs(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

// --- doctor ---

// runDoctor runs the doctor (phase 2, task 7, design §8): the store
// scan scrubs the secret spans it finds with today's rules — the
// audit event names the table, row and column, never the value —
// the canary self-test must drop every built-in canary through the
// mining path, and the data folder must be 0700/0600, outside every
// tracked repo and configured root, and not under a cloud-sync
// folder. The exit code is 1 on any problem or canary failure;
// scrubs alone exit 0.
func runDoctor(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("doctor", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai doctor")
	}
	home := store.Home()
	if err := store.RequireInitialized(home); err != nil {
		return fail(err, stderr)
	}
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	d, err := openDB(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer d.Close()
	rep, err := doctor.Run(d, home, cfg, now)
	if err != nil {
		return fail(err, stderr)
	}
	total := 0
	tables := make([]string, 0, len(rep.Scrubbed))
	for t, n := range rep.Scrubbed {
		tables = append(tables, t)
		total += n
	}
	sort.Strings(tables)
	if total == 0 {
		fmt.Fprintln(stdout, "scrubbed: 0 span(s)")
	} else {
		for _, t := range tables {
			fmt.Fprintf(stdout, "scrubbed: %s: %d span(s)\n", t, rep.Scrubbed[t])
		}
	}
	names := doctor.Canaries()
	if len(rep.CanaryFailures) == 0 {
		fmt.Fprintf(stdout, "canaries: %d of %d dropped\n", len(names), len(names))
	} else {
		// Each failure is a complete line ("canary <name>: not
		// extracted" or "canary <name>: not dropped"), printed
		// verbatim.
		for _, f := range rep.CanaryFailures {
			fmt.Fprintln(stdout, f)
		}
	}
	for _, p := range rep.Problems {
		fmt.Fprintf(stdout, "problem: %s\n", secrets.Redact(p))
	}
	if len(rep.Problems) > 0 || len(rep.CanaryFailures) > 0 {
		fmt.Fprintf(stdout, "doctor: failed: %d problem(s), %d canary failure(s)\n",
			len(rep.Problems), len(rep.CanaryFailures))
		return 1
	}
	fmt.Fprintln(stdout, "doctor: ok")
	return 0
}

// --- backup / restore ---

// passphraseEnv is the non-interactive passphrase: tests and scripts
// set it. It is read, never printed and never logged.
const passphraseEnv = "MEMORAI_PASSPHRASE"

// passphrases reads n passphrases without echo: from the terminal
// (golang.org/x/term) when stdin is a tty, from $MEMORAI_PASSPHRASE
// when it is not (one value, used n times — there is no second
// party to ask). An empty passphrase is refused: an age file with an
// empty passphrase is encryption for show.
func passphrases(n int, stderr io.Writer) ([]string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		pass := os.Getenv(passphraseEnv)
		if pass == "" {
			return nil, fmt.Errorf("memorai: no passphrase: use a terminal or set %s", passphraseEnv)
		}
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, pass)
		}
		return out, nil
	}
	var out []string
	for i := 0; i < n; i++ {
		prompt := "memorai: passphrase: "
		if i > 0 {
			prompt = "memorai: passphrase again: "
		}
		fmt.Fprint(stderr, prompt)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(stderr)
		if err != nil {
			return nil, fmt.Errorf("memorai: read the passphrase: %w", err)
		}
		pass := string(b)
		if pass == "" {
			return nil, errors.New("memorai: the passphrase must not be empty")
		}
		out = append(out, pass)
	}
	return out, nil
}

// runBackup writes the encrypted backup of the data home to the file
// the user names — the one write memorAI makes outside the home.
// The passphrase is asked twice (terminal) and must match; it never
// appears in the output.
func runBackup(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("backup", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai backup <file>")
	}
	passes, err := passphrases(2, stderr)
	if err != nil {
		return fail(err, stderr)
	}
	if passes[0] != passes[1] {
		return fail(errors.New("memorai: the passphrases do not match"), stderr)
	}
	if err := backup.Write(store.Home(), pos[0], passes[0]); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "backup: %s\n", pos[0])
	return 0
}

// runRestore installs an encrypted backup into the data home, or
// re-runs the reconcile on the current store with --check (no file,
// no passphrase). The report prints one line per found repo (its new
// path), per missing repo, per unresolved piece of evidence, and the
// config keys that differ when the home kept its own config. --check
// exits 1 while a repo is missing or evidence is unresolved, like
// check while drift exists. The file restore exits 1 when the
// post-install doctor reports a problem (the store stays installed,
// as memorai doctor does for the same findings); scrubs alone keep
// exit 0.
func runRestore(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("restore", stderr)
	force := fs.Bool("force", false, "replace the existing store (it is kept in home/replaced-<utc timestamp>/)")
	check := fs.Bool("check", false, "re-run the reconcile on the current store and print the report (no file, no passphrase)")
	pos, err := parseArgs(fs, rest)
	if err != nil {
		return usageErr(stderr, "usage: memorai restore <file> [--force]   (or memorai restore --check)")
	}
	if *check {
		if len(pos) != 0 {
			return usageErr(stderr, "usage: memorai restore --check   (no file)")
		}
		home := store.Home()
		d, err := openDB(home)
		if err != nil {
			return fail(err, stderr)
		}
		defer d.Close()
		rep, err := backup.Reconcile(d, home)
		if err != nil {
			return fail(err, stderr)
		}
		printReport(stdout, rep)
		if len(rep.ReposMissing) > 0 || len(rep.Unresolved) > 0 {
			return 1
		}
		return 0
	}
	if len(pos) != 1 {
		return usageErr(stderr, "usage: memorai restore <file> [--force]   (or memorai restore --check)")
	}
	passes, err := passphrases(1, stderr)
	if err != nil {
		return fail(err, stderr)
	}
	rep, err := backup.Restore(pos[0], store.Home(), passes[0], *force)
	if err != nil {
		return fail(err, stderr)
	}
	printReport(stdout, rep)
	if len(rep.DoctorProblems) > 0 {
		// The store stays installed (that is the design); the
		// problems are the doctor's, and memorai doctor exits 1
		// for the same findings: restore does the same. Scrubs
		// alone keep exit 0 (Codex fix C.3).
		return 1
	}
	return 0
}

// printReport prints the restore report: one line per found repo
// (its new path), per missing repo, per unresolved piece of
// evidence, and the differing config keys when the home kept its own
// config. Every stored value that reaches a line goes through
// secrets.Redact: the store can be edited by hand, and a report is
// what an agent (or a person) will read.
func printReport(stdout io.Writer, rep backup.Report) {
	for _, r := range rep.ReposFound {
		fmt.Fprintf(stdout, "repo found: %s\n", secrets.Redact(r))
	}
	for _, r := range rep.ReposMissing {
		fmt.Fprintf(stdout, "repo missing: %s\n", secrets.Redact(r))
	}
	for _, u := range rep.Unresolved {
		fmt.Fprintf(stdout, "unresolved: %s\n", secrets.Redact(u))
	}
	for _, r := range rep.Recheck {
		fmt.Fprintf(stdout, "%s\n", secrets.Redact(r))
	}
	for _, p := range rep.ProbeProblems {
		fmt.Fprintf(stdout, "%s\n", secrets.Redact(p))
	}
	for _, p := range rep.DoctorProblems {
		fmt.Fprintf(stdout, "doctor: %s\n", secrets.Redact(p))
	}
	if len(rep.Scrubbed) > 0 {
		tables := make([]string, 0, len(rep.Scrubbed))
		for t := range rep.Scrubbed {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		for _, t := range tables {
			fmt.Fprintf(stdout, "doctor: scrubbed %d span(s) in %s\n", rep.Scrubbed[t], t)
		}
	}
	if len(rep.ConfigDiffs) > 0 {
		keys := make([]string, len(rep.ConfigDiffs))
		for i, k := range rep.ConfigDiffs {
			keys[i] = secrets.Redact(k)
		}
		fmt.Fprintf(stdout, "config: kept the home's config.json (differing keys: %s)\n", strings.Join(keys, ", "))
	}
}
