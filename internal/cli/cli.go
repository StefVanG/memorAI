// Package cli implements the memorai command-line interface. Exit
// codes: 0 success, 1 failure or findings, 2 usage error. Commands
// that own their locking (facts, propagate) are called without
// holding the home lock; the CLI takes the lock itself only for the
// writes those packages do not lock: repos.Save and repos.SetRole.
// memorAI is read-only over the world: every write goes to the data
// home, never to a target repo. session-start alone never fails the
// session: its errors are one line on stdout and the exit code stays 0.
package cli

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/guard"
	"github.com/StefVanG/memorai/internal/propagate"
	"github.com/StefVanG/memorai/internal/repos"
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
		return runReject(rest, stdout, stderr)
	case "edited", "rules", "sync", "summary":
		return removedCommand(cmd, stderr)
	case "session-start":
		return runSessionStart(rest, stdout, now)
	case "mcp":
		return runMCP(rest, stdout, stderr)
	case "guard":
		return runGuard(rest, stdout, stderr)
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
func fail(err error, stderr io.Writer) int {
	fmt.Fprintf(stderr, "memorai: %v\n", err)
	return 1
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

// factProposalLine is the one-line summary of a queued fact proposal:
// the approval ID, the fact, its value and why it waits for a human.
// The value and the evidence go through secrets.Redact: the line is
// shown to agents (pending, show, session-start) and the proposal JSON
// is editable by hand.
func factProposalLine(f facts.Fact) string {
	return fmt.Sprintf("fact-%s %s = %s (proposed by an agent, %s)", f.ID, f.ID, secrets.Redact(f.Value), secrets.Redact(f.Evidence))
}

// usage prints the command reference.
func usage(w io.Writer) {
	fmt.Fprint(w, `memorai keeps versioned values and reports where they drifted. It
never writes in your repos: a changed value is stored in the data
home and its stale copies are reported.

Usage:
  memorai init
  memorai repos scan
  memorai repos role <path> <role>
  memorai fact set <id> <value> --kind K [--origin stated|file|inferred] [--evidence E]
  memorai fact get <id>
  memorai fact list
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
	rs, errs := repos.Scan(cfg.Roots)
	for _, e := range errs {
		// A scan error names a repo that could not be tracked; the
		// rest of the scan is still saved.
		fmt.Fprintf(stderr, "memorai: %v\n", e)
	}
	unlock, err := store.Lock(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer unlock()
	if err := repos.Save(home, rs); err != nil {
		return fail(err, stderr)
	}
	if err := store.Commit(home, "repos: scan"); err != nil {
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
	unlock, err := store.Lock(home)
	if err != nil {
		return fail(err, stderr)
	}
	defer unlock()
	if err := repos.SetRole(home, pos[0], pos[1]); err != nil {
		return fail(err, stderr)
	}
	if err := store.Commit(home, "repos: role "+pos[1]); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "%s: %s\n", pos[0], pos[1])
	return 0
}

// --- fact ---

func runFact(rest []string, stdout, stderr io.Writer, now time.Time) int {
	if len(rest) == 0 {
		return usageErr(stderr, "usage: memorai fact set <id> <value> --kind K [--origin O] [--evidence E] | memorai fact get <id> | memorai fact list")
	}
	switch rest[0] {
	case "set":
		return runFactSet(rest[1:], stdout, stderr, now)
	case "get":
		return runFactGet(rest[1:], stdout, stderr)
	case "list":
		return runFactList(rest[1:], stdout, stderr)
	default:
		return usageErr(stderr, "unknown fact command %q (want set, get or list)", rest[0])
	}
}

// runFactSet stores the value and reports the fact's stale copies:
// one "stale: <repo>:<path>:<line>: <old> -> <new>" line per copy
// whose value differs, and exits 0. It never writes a target repo:
// memorAI reports drift, the owner decides what to do with it.
func runFactSet(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("fact set", stderr)
	var kind, origin, evidence string
	fs.StringVar(&kind, "kind", "", "the fact's kind (required)")
	fs.StringVar(&origin, "origin", "stated", "how memorAI learned the value: stated, file or inferred")
	fs.StringVar(&evidence, "evidence", "", "where the value came from")
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 2 || kind == "" {
		return usageErr(stderr, "usage: memorai fact set <id> <value> --kind K [--origin stated|file|inferred] [--evidence E]")
	}
	home := store.Home()
	f := facts.Fact{ID: pos[0], Kind: kind, Value: pos[1], Origin: origin, Evidence: evidence}
	old, err := facts.Set(home, f, now)
	if err != nil {
		return fail(err, stderr)
	}
	if old.Value == "" {
		fmt.Fprintf(stdout, "set: %s = %s\n", pos[0], pos[1])
	} else {
		fmt.Fprintf(stdout, "changed: %s %s -> %s\n", pos[0], secrets.Redact(old.Value), pos[1])
	}
	// The stored fact carries the merged where-used list; report the
	// copies that drifted from the new value, one line each. Copy
	// errors (lost patterns, untracked repos) go to stderr; the set
	// itself succeeded, so the exit code stays 0.
	cur, err := facts.Get(home, pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	lines, errs := propagate.StaleCopies(home, cur)
	for _, e := range errs {
		fmt.Fprintf(stderr, "memorai: %v\n", e)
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
	f, err := facts.Get(store.Home(), pos[0])
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "id: %s\n", f.ID)
	fmt.Fprintf(stdout, "kind: %s\n", secrets.Redact(f.Kind))
	fmt.Fprintf(stdout, "value: %s\n", secrets.Redact(f.Value))
	fmt.Fprintf(stdout, "origin: %s\n", f.Origin)
	fmt.Fprintf(stdout, "valid_from: %s\n", f.ValidFrom)
	if f.Evidence != "" {
		fmt.Fprintf(stdout, "evidence: %s\n", secrets.Redact(f.Evidence))
	}
	for _, u := range f.WhereUsed {
		fmt.Fprintf(stdout, "use: %s %s %s\n", u.Repo, u.Path, u.Pattern)
	}
	for _, p := range f.History {
		fmt.Fprintf(stdout, "past: %s (%s .. %s)\n", secrets.Redact(p.Value), p.ValidFrom, p.ValidTo)
	}
	return 0
}

func runFactList(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("fact list", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai fact list")
	}
	all, err := facts.List(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range all {
		fmt.Fprintf(stdout, "%s %s %s %s\n", f.ID, secrets.Redact(f.Kind), f.Origin, secrets.Redact(f.Value))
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
	home := store.Home()
	rs, err := repos.Load(home)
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
	if err := facts.AddUse(home, id, facts.Use{Repo: found.ID, Path: file, Pattern: pattern}); err != nil {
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
	all, err := facts.List(home)
	if err != nil {
		return fail(err, stderr)
	}
	byUse := map[string]facts.Fact{}
	for _, f := range all {
		for _, u := range f.WhereUsed {
			byUse[u.Repo+"\x00"+u.Path+"\x00"+u.Pattern] = f
		}
	}
	rs, err := repos.Load(home)
	if err != nil {
		return fail(err, stderr)
	}
	drift, errs := facts.Drift(home)
	for _, c := range drift {
		f := byUse[c.Use.Repo+"\x00"+c.Use.Path+"\x00"+c.Use.Pattern]
		base := c.Use.Repo
		if re, ok := rs[c.Use.Repo]; ok && re.Path != "" {
			base = filepath.Base(re.Path)
		}
		fmt.Fprintf(stdout, "drift: %s has %q in %s/%s:%d (want %q)\n",
			f.ID, secrets.Redact(c.Value), base, c.Use.Path, c.Line, secrets.Redact(f.Value))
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

// runPending lists the queued fact proposals, one line each: the user
// must be able to see every item that awaits a decision, including
// proposals the agent made.
func runPending(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("pending", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 0 {
		return usageErr(stderr, "usage: memorai pending")
	}
	fps, err := propagate.FactProposals(store.Home())
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range fps {
		fmt.Fprintln(stdout, factProposalLine(f.Fact))
	}
	return 0
}

// runShow prints a queued fact proposal's line. There are no queued
// changes anymore: memorAI never writes in repos, so the only thing a
// human reviews is a fact proposal (fact-<id>).
func runShow(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("show", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai show fact-<id>")
	}
	if !strings.HasPrefix(pos[0], "fact-") {
		return removedCommand("show", stderr)
	}
	f, err := propagate.GetFactProposal(store.Home(), strings.TrimPrefix(pos[0], "fact-"))
	if err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintln(stdout, factProposalLine(f.Fact))
	return 0
}

// runApprove stores the queued fact proposal fact-<id> as the human
// decided: the fact is set (origin inferred) and the proposal is
// removed. Nothing in a target repo is touched.
func runApprove(rest []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("approve", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai approve fact-<id>")
	}
	if !strings.HasPrefix(pos[0], "fact-") {
		return removedCommand("approve", stderr)
	}
	if err := propagate.ApproveFact(store.Home(), pos[0], now); err != nil {
		return fail(err, stderr)
	}
	fmt.Fprintf(stdout, "approved: %s\n", pos[0])
	return 0
}

// runReject removes the queued fact proposal fact-<id> so the value is
// never stored. Nothing in a target repo is touched.
func runReject(rest []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("reject", stderr)
	pos, err := parseArgs(fs, rest)
	if err != nil || len(pos) != 1 {
		return usageErr(stderr, "usage: memorai reject fact-<id>")
	}
	if !strings.HasPrefix(pos[0], "fact-") {
		return removedCommand("reject", stderr)
	}
	if err := propagate.RejectFact(store.Home(), pos[0]); err != nil {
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
// tracked repo's base name: the strings that identify this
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
	cfg, err := store.LoadConfig(home)
	if err != nil {
		return fail(err, stderr)
	}
	terms := append([]string{}, cfg.PrivateTerms...)
	fls, err := facts.List(home)
	if err != nil {
		return fail(err, stderr)
	}
	for _, f := range fls {
		terms = append(terms, f.Value)
	}
	rs, err := repos.Load(home)
	if err != nil {
		return fail(err, stderr)
	}
	for _, r := range rs {
		terms = append(terms, filepath.Base(r.Path))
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
