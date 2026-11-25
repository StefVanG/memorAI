// The mistake signals (phase 2, task 5): the world's own record of
// what went wrong becomes lesson candidates on the mined path —
// clean, keyed, hashed, deduplicated, queue-capped, proposer
// memorai-mining.
//
// Three sources, all read-only:
//
//   - reverts: for each tracked repo, a commit whose body carries
//     git's pointer line "This reverts commit <sha>" is a mistake
//     with an answer: the lesson's tried is the reverted commit's
//     subject, its outcome reverted, its reason the revert body
//     without the pointer line, its scope the repo, and its
//     evidence the two commits as repo_commit. The git history is
//     streamed (never held: only the reverts survive the walk),
//     read incrementally — the previous run's branch tips as
//     --not — and read in full again when a previous tip is no
//     longer reachable (a rewrite), where the hash dedupe keeps the
//     re-read safe;
//   - superseded decisions: a decision row superseded by a
//     replacement that carries a why_changed is a lesson — tried is
//     the old choice, the outcome names the replacement, the reason
//     is the why_changed, and the old row's evidence is copied
//     as-is;
//   - rejected review items: a rejected item that is not a mined
//     one, with a reject reason, is a lesson — the proposed text
//     was tried, it was rejected, and why.
//
// Every git command runs with a 60 s timeout and a 32 MiB output
// cap, read-only subcommands only (for-each-ref, log, cat-file); a
// repo that hits either bound stays pending (reason git limit) and
// is re-read next time. All source text from the world passes
// secrets.Clean before it is stored or queued (design §8).
package mining

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// The bounds of every git run (design §7: a backfill must stay
// bounded): 60 s wall clock and 32 MiB of streamed output. A repo
// that reaches either is left pending (reason git limit).
const (
	gitTimeout     = 60 * time.Second
	gitOutputLimit = 32 << 20
)

// errGitLimit marks a git run that hit a bound (the 60 s timeout or
// the 32 MiB output cap); the caller leaves the source pending,
// reason git limit.
var errGitLimit = errors.New("memorai: git hit a bound (timeout or output cap)")

// errGitStop asks runGit to end the walk early (a first-match scan);
// it is a stop, not an error.
var errGitStop = errors.New("memorai: git walk stopped")

// errRewrite marks a repo whose stored tips are no longer reachable
// (a branch deleted, a history rewritten): the caller re-reads
// everything, and the hash dedupe keeps the re-read safe.
var errRewrite = errors.New("memorai: stored tips no longer reachable (rewrite)")

// cappedReader counts the bytes it serves and fails with errGitLimit
// once the cap is crossed.
type cappedReader struct {
	r    io.Reader
	lim  int64
	n    int64
	over bool
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.over {
		return 0, errGitLimit
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.lim {
		c.over = true
	}
	return n, err
}

// cappedBuf is an io.Writer that keeps at most lim bytes (the first
// lines of a git error); the rest is dropped silently.
type cappedBuf struct {
	b   bytes.Buffer
	lim int
}

func (c *cappedBuf) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > c.lim {
		return 0, nil
	}
	return c.b.Write(p)
}

func (c *cappedBuf) String() string { return c.b.String() }

// runGit runs git in dir and streams its stdout to fn as records
// separated by sep, in order; a record with only whitespace is
// skipped, and a trailing partial record (no final sep) is flushed.
// Every run is bounded (gitTimeout, gitOutputLimit), read-only (the
// caller passes read-only subcommands) and runs with the controlled
// git environment (repos.GitEnv), never the inherited one (Codex fix
// A.4); a repo that hits a bound yields errGitLimit. fn may return
// errGitStop to end the walk — the git process is killed at once,
// and the stop is not an error; any other fn error stops the walk
// and is returned. A git failure (non-zero exit) is an error
// carrying the subcommand and the first line of stderr — never the
// output itself, which can carry source text.
func runGit(dir string, sep byte, fn func(string) error, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = repos.GitEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("memorai: git stdout pipe: %w", err)
	}
	stderr := &cappedBuf{lim: 64 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("memorai: start git: %w", err)
	}

	lr := &cappedReader{r: stdout, lim: gitOutputLimit}
	buf := make([]byte, 32<<10)
	var rec []byte
	var fnErr error // a fn error other than errGitStop
	stopped := false
	feed := func(chunk []byte) {
		for len(chunk) > 0 {
			i := bytes.IndexByte(chunk, sep)
			if i < 0 {
				rec = append(rec, chunk...)
				return
			}
			rec = append(rec, chunk[:i]...)
			s := strings.TrimRight(string(rec), "\r")
			rec = nil
			chunk = chunk[i+1:]
			if strings.TrimSpace(s) == "" {
				continue
			}
			if ferr := fn(s); ferr != nil {
				stopped = true
				if !errors.Is(ferr, errGitStop) {
					fnErr = ferr
				}
				return
			}
		}
	}
	limited := false
	for {
		n, rerr := lr.Read(buf)
		if n > 0 && !stopped {
			feed(buf[:n])
		}
		if stopped || rerr != nil {
			if errors.Is(rerr, errGitLimit) {
				limited = true
			}
			break
		}
	}
	if stopped {
		cancel() // the walk is done: kill git at once
		_ = cmd.Wait()
		return fnErr
	}
	if len(rec) > 0 {
		// The trailing partial record (git log with a final
		// separator can end without one).
		s := strings.TrimRight(string(rec), "\r")
		if strings.TrimSpace(s) != "" {
			if ferr := fn(s); ferr != nil && !errors.Is(ferr, errGitStop) {
				fnErr = ferr
			}
		}
	}
	waitErr := cmd.Wait()
	if fnErr != nil {
		return fnErr
	}
	if limited || ctx.Err() == context.DeadlineExceeded {
		return errGitLimit
	}
	if waitErr != nil {
		line := firstLine(stderr.String())
		if line == "" {
			line = waitErr.Error()
		}
		return fmt.Errorf("memorai: git %s: %s", args[0], line)
	}
	return nil
}

// firstLine is the first non-empty line of s, trimmed.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return ""
}

// readGitLines streams git's stdout to fn line by line.
func readGitLines(dir string, fn func(string) error, args ...string) error {
	return runGit(dir, '\n', fn, args...)
}

// readGitRecords streams git's stdout to fn as records separated by
// \x1e (the git log format's %x1e record separator).
func readGitRecords(dir string, fn func(string) error, args ...string) error {
	return runGit(dir, 0x1e, fn, args...)
}

// repoTip is one branch tip of a tracked repo: the ref and the
// commit at its head. The sorted list, as JSON, is stored in
// settings under repo_tips:<repo id> for the next run's
// incremental read.
type repoTip struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// tipsKey is the settings key of a repo's stored tips.
func tipsKey(repoID string) string { return "repo_tips:" + repoID }

// repoTips returns the repo's branch tips sorted by ref and their
// digest: the SHA-256 of the sorted "ref sha" lines. The digest is
// the repo coverage row's digest: any branch tip that moved is new
// history to read. An empty repo (no branches) digests the empty
// string — deterministic, and its read finds nothing.
func repoTips(dir string) ([]repoTip, string, error) {
	var tips []repoTip
	err := readGitLines(dir, func(line string) error {
		ref, sha, ok := strings.Cut(line, " ")
		if !ok {
			return nil
		}
		tips = append(tips, repoTip{Ref: ref, SHA: sha})
		return nil
	}, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads")
	if err != nil {
		return nil, "", err
	}
	sort.Slice(tips, func(i, j int) bool { return tips[i].Ref < tips[j].Ref })
	h := sha256.New()
	for _, t := range tips {
		fmt.Fprintf(h, "%s %s\n", t.Ref, t.SHA)
	}
	return tips, hex.EncodeToString(h.Sum(nil)), nil
}

// storedTips reads the previous run's tips of repoID from settings;
// nil when none are stored (the first run reads everything).
func storedTips(d *db.DB, repoID string) ([]repoTip, error) {
	var v string
	err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key=?`, tipsKey(repoID)).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memorai: read the stored tips of %s: %w", repoID, err)
	}
	var tips []repoTip
	if err := json.Unmarshal([]byte(v), &tips); err != nil {
		return nil, fmt.Errorf("memorai: read the stored tips of %s: %w", repoID, err)
	}
	return tips, nil
}

// prevContained reports whether prev is an ancestor of at least one
// of the current branch tips: git log prev --not <tips> is empty
// when it is. It stops at the first commit it sees (one is enough to
// know) — the walk stopped with errGitStop means a commit was found,
// so prev is not an ancestor. A non-limit git failure (a dangling or
// GC'd tip) is errRewrite: the safe answer is a full re-read.
func prevContained(dir, prev string, tips []repoTip) (bool, error) {
	cur := make([]string, 0, len(tips))
	for _, t := range tips {
		cur = append(cur, t.SHA)
	}
	args := append([]string{"log", prev, "--not", "--format=%H"}, cur...)
	found := false
	err := readGitLines(dir, func(string) error {
		found = true
		return errGitStop
	}, args...)
	if err != nil {
		if errors.Is(err, errGitLimit) {
			return false, err
		}
		// A dangling or GC'd tip fails the walk: the safe answer
		// is a full re-read.
		return false, errRewrite
	}
	return !found, nil
}

// logArgsFor returns the --not arguments of this run's git log for
// the repo: nil for a full read (no stored tips — the first run),
// otherwise the stored tips' shas that are still valid excludes.
// errRewrite is returned when a stored ref is gone or a stored tip
// is no longer reachable (a rewrite): the caller reads everything
// again, and the hash dedupe keeps the re-read safe.
func logArgsFor(d *db.DB, id, dir string, cur []repoTip) ([]string, error) {
	prev, err := storedTips(d, id)
	if err != nil {
		return nil, err
	}
	if len(prev) == 0 {
		return nil, nil
	}
	byRef := make(map[string]string, len(cur))
	for _, t := range cur {
		byRef[t.Ref] = t.SHA
	}
	var not []string
	for _, p := range prev {
		csha, ok := byRef[p.Ref]
		if !ok {
			// The branch is gone: its tip can neither be an
			// exclude nor be trusted.
			return nil, errRewrite
		}
		if csha == p.SHA {
			not = append(not, p.SHA)
			continue
		}
		contained, err := prevContained(dir, p.SHA, cur)
		if err != nil {
			if errors.Is(err, errGitLimit) {
				return nil, err
			}
			return nil, errRewrite
		}
		if !contained {
			return nil, errRewrite
		}
		not = append(not, p.SHA)
	}
	return not, nil
}

// revertSignal is one revert found in the history: the revert commit
// and the commit it reverts, with the revert commit's subject and
// body (raw, not yet cleaned).
type revertSignal struct {
	sha      string // the revert commit
	reverted string // the commit it reverts
	subject  string
	body     string
}

// revertsRe is git's own pointer line in a revert commit's body; the
// captured sha is the reverted commit.
var revertsRe = regexp.MustCompile(`This reverts commit ([0-9a-f]{40})`)

// scanReverts streams the range's commits — git log over every
// branch, the not shas excluded — and hands fn every commit whose
// body carries the pointer line. Commits are streamed, never held:
// only the reverts' data survive the walk.
func scanReverts(dir string, fn func(revertSignal) error, not []string) error {
	args := []string{"log", "--branches", "--format=%H%x00%s%x00%b%x1e"}
	if len(not) > 0 {
		args = append(args, "--not")
		args = append(args, not...)
	}
	return readGitRecords(dir, func(rec string) error {
		// git appends a newline after each record's %x1e
		// separator: every record after the first arrives with a
		// leading \n in the sha field, which would break the
		// sha-to-sha comparisons and the evidence fingerprints.
		rec = strings.TrimLeft(rec, " \t\r\n")
		parts := strings.SplitN(rec, "\x00", 3)
		if len(parts) != 3 {
			return nil
		}
		sha, subject, body := parts[0], parts[1], parts[2]
		m := revertsRe.FindStringSubmatch(body)
		if m == nil {
			return nil
		}
		return fn(revertSignal{sha: sha, reverted: m[1], subject: subject, body: body})
	}, args...)
}

// revertedSubject is the reverted commit's subject (the lesson's
// tried). A commit that is gone (rewritten away or GC'd) yields its
// sha: the lesson still points at what was tried.
func revertedSubject(dir, sha string) (string, error) {
	var subj string
	err := readGitLines(dir, func(line string) error {
		subj = line
		return errGitStop
	}, "log", "-1", "--format=%s", sha)
	if err != nil {
		return "", err
	}
	if subj == "" {
		return sha, nil
	}
	return subj, nil
}

// revertReason is the revert body without git's pointer lines: the
// author's reason for the revert, when there is one (a plain
// revert's body is only the pointer line, and the reason is empty).
func revertReason(body string) string {
	var lines []string
	for _, l := range strings.Split(body, "\n") {
		if revertsRe.MatchString(l) {
			continue
		}
		lines = append(lines, l)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// mineRevert turns one revert into a lesson candidate on the mined
// path: tried is the reverted commit's subject, outcome reverted,
// reason the revert body without the pointer line, scope the repo,
// evidence the two commits as repo_commit. Every text from the
// world passes secrets.Clean before it is stored or queued (design
// §8); a candidate the cleaning empties is dropped and counted. It
// returns the candidate's outcome and the spans dropped.
func mineRevert(d *db.DB, cfg store.Config, repoID, dir string, sig revertSignal, queueMax int, now time.Time, rep *Report) (candOutcome, int, int, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	subject, err := revertedSubject(dir, sig.reverted)
	if err != nil {
		if errors.Is(err, errGitLimit) {
			return candNoop, 0, 0, err
		}
		subject = sig.reverted // the commit is gone: point at the sha
	}
	tried, dt := secrets.Clean(subject)
	reason, dr := secrets.Clean(revertReason(sig.body))
	certain := dt.Certain + dr.Certain
	uncertain := dt.Uncertain + dr.Uncertain
	// A subject the cleaning emptied, or of which more than half
	// the words were dropped, is a secret, not a lesson: dropped
	// and counted, never stored.
	if tried == "" || (certain+uncertain)*2 > wordCount(tried) {
		rep.DroppedCandidates++
		return candDropped, certain, uncertain, nil
	}
	scope := "repo:" + repoID
	rec := records.Record{
		Kind: "lesson", Text: tried, Outcome: "reverted", Reason: reason,
	}
	hash := minedHash(rec.Kind, scope, tried+" | "+rec.Outcome+" | "+reason)
	rec.Key = minedKey(minedSlug(tried, rec.Kind), hash)
	rec.Scope = scope
	rec.SourceClass = "S2"
	revertSubject, _ := secrets.Clean(sig.subject)
	rec.Evidence = []facts.Evidence{
		{
			SourceClass: "S2", Kind: "repo_commit", RepoID: repoID,
			Fingerprint: sig.reverted, ObservedAt: nowStr,
			Summary: "commit " + sig.reverted + " was reverted",
			Quote:   tried,
		},
		{
			SourceClass: "S2", Kind: "repo_commit", RepoID: repoID,
			Fingerprint: sig.sha, ObservedAt: nowStr,
			Summary: "the revert commit",
			Quote:   revertSubject,
		},
	}
	outcome, err := minedProposalTx(d, cfg, rec, hash, queueMax, now)
	if err != nil {
		return candNoop, certain, uncertain, err
	}
	return outcome, certain, uncertain, nil
}

// upsertRepoCoverage writes the repo coverage row r in its own
// db.Write with the row's audit event, and — when tipsJSON is not
// empty, i.e. the row is parsed — the repo's tips under
// repo_tips:<repoID> in the same transaction, with their own
// audited event. A pending or failed row passes "": the stored tips
// stay where they were, so the next run re-reads from the last
// fully covered point (the re-read is safe — the hash dedupe never
// re-proposes). A row equal to the stored one in everything but the
// scan time writes nothing.
func upsertRepoCoverage(d *db.DB, r covRow, repoID, tipsJSON string) (bool, error) {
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
		evs := []db.Event{{
			Actor: auditActor, Op: "backfill", Table: "coverage",
			RecordID: r.Source, Before: rowJSON(old), After: rowJSON(&r),
		}}
		if tipsJSON != "" {
			key := tipsKey(repoID)
			var oldTips string
			if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&oldTips); err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return nil, fmt.Errorf("memorai: read setting %s: %w", key, err)
				}
			}
			if _, err := tx.Exec(
				`INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
				key, tipsJSON); err != nil {
				return nil, err
			}
			evs = append(evs, db.Event{
				Actor: auditActor, Op: "backfill", Table: "settings",
				RecordID: key, Before: oldTips, After: tipsJSON,
			})
		}
		return evs, nil
	})
	return changed, err
}

// repoPhase runs the tracked repos' mistake signals (phase 2,
// task 5) after the sessions and the files, through the same
// coverage table (kind repo, adapter git) and the same run caps:
// each repo's reverts are mined as lesson candidates, and after
// every repo — once per run, unless the queue is full — the
// superseded decisions with a reason and the rejected, non-mined
// review items with a reason become lessons too. A repo that hits a
// git bound stays pending (reason git limit); a repo whose path is
// gone is failed (reason repo not found), like an unreadable
// session. It returns the number of tracked repos discovered, for
// the last-run settings, and the store-level scans that did not
// finish in the run (Codex fix A.2): a scan that stops at the queue
// cap, or never runs because the queue was already full, is
// unfinished — its candidates are still to propose.
func repoPhase(d *db.DB, cfg store.Config, stored map[string]covRow, opt Options, now time.Time, rep *Report, processed *int, queueFull *bool) (int, []string, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	rs, err := repos.Load(d)
	if err != nil {
		return 0, nil, err
	}
	ids := make([]string, 0, len(rs))
	for id := range rs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rep.Sources += len(ids)

	queueMax := cfg.MiningQueueMax
	if queueMax <= 0 {
		queueMax = defaultQueueMax
	}
	record := func(r covRow, tipsJSON string) error {
		r.Kind = "repo"
		r.Adapter = "git"
		r.ScannedAt = nowStr
		changed, err := upsertRepoCoverage(d, r, strings.TrimPrefix(r.Source, "repo:"), tipsJSON)
		if err != nil {
			return err
		}
		if changed {
			stored[r.Source] = r
			switch r.State {
			case "parsed":
				rep.Parsed++
			case "pending":
				rep.Pending++
			case "failed":
				rep.Failed++
			}
		}
		return nil
	}
	for _, id := range ids {
		re := rs[id]
		src := "repo:" + id
		if *queueFull {
			if err := record(covRow{Source: src, State: "pending", Reason: "queue full"}, ""); err != nil {
				return len(ids), nil, err
			}
			continue
		}
		if opt.MaxSources > 0 && *processed >= opt.MaxSources {
			if err := record(covRow{Source: src, State: "pending", Reason: "max reached"}, ""); err != nil {
				return len(ids), nil, err
			}
			continue
		}
		if _, err := os.Stat(re.Path); err != nil {
			if err := record(covRow{Source: src, State: "failed", Reason: "repo not found"}, ""); err != nil {
				return len(ids), nil, err
			}
			continue
		}
		tips, digest, err := repoTips(re.Path)
		if err != nil {
			if errors.Is(err, errGitLimit) {
				err = record(covRow{Source: src, State: "pending", Reason: "git limit"}, "")
			} else {
				err = record(covRow{Source: src, State: "failed", Reason: err.Error()}, "")
			}
			if err != nil {
				return len(ids), nil, err
			}
			continue
		}
		if old, ok := stored[src]; ok && old.Digest == digest && (old.State == "parsed" || old.State == "skipped") {
			// Unchanged and already covered: no write, nothing
			// counted, nothing re-proposed, no re-read.
			continue
		}
		not, err := logArgsFor(d, id, re.Path, tips)
		if errors.Is(err, errRewrite) {
			not = nil // the rewrite: a full re-read, safe by dedupe
		} else if err != nil {
			if errors.Is(err, errGitLimit) {
				err = record(covRow{Source: src, Digest: digest, State: "pending", Reason: "git limit"}, "")
			} else {
				err = record(covRow{Source: src, State: "failed", Reason: err.Error()}, "")
			}
			if err != nil {
				return len(ids), nil, err
			}
			continue
		}
		// The reverts of the range, streamed (only the reverts'
		// data survive the walk); the not shas are the previous
		// tips that are still ancestors.
		var reverts []revertSignal
		err = scanReverts(re.Path, func(sig revertSignal) error {
			reverts = append(reverts, sig)
			return nil
		}, not)
		if err != nil {
			if errors.Is(err, errGitLimit) {
				err = record(covRow{Source: src, Digest: digest, State: "pending", Reason: "git limit"}, "")
			} else {
				err = record(covRow{Source: src, State: "failed", Reason: err.Error()}, "")
			}
			if err != nil {
				return len(ids), nil, err
			}
			continue
		}
		// A revert becomes a lesson only with a reason and when
		// it is not reapplied (phase 2, fixes D): git's default
		// revert body is the pointer line only — no lesson
		// without a why — and a revert another commit in the same
		// walk reverts was undone again: the mistake stands
		// corrected, both skips counted like the other turn
		// skips.
		revertedBy := map[string]bool{}
		for _, sig := range reverts {
			revertedBy[sig.reverted] = true
		}
		kept := reverts[:0]
		for _, sig := range reverts {
			if revertReason(sig.body) == "" {
				foldSkips(rep, Skips{"revert_no_reason": 1})
				continue
			}
			if revertedBy[sig.sha] {
				foldSkips(rep, Skips{"revert_reapplied": 1})
				continue
			}
			kept = append(kept, sig)
		}
		reverts = kept
		row := covRow{Source: src, Digest: digest, State: "parsed", Units: len(reverts)}
		full := false
		droppedC, droppedU := 0, 0
		if opt.Extract {
			rep.Candidates += len(reverts)
			for _, sig := range reverts {
				outcome, dc, du, err := mineRevert(d, cfg, id, re.Path, sig, queueMax, now, rep)
				droppedC += dc
				droppedU += du
				if err != nil {
					return len(ids), nil, err
				}
				switch outcome {
				case candProposed:
					rep.Proposed++
				case candDropped:
					rep.DroppedCandidates++
				case candQueueFull:
					full = true
				}
				if full {
					break
				}
			}
		}
		row.DroppedCertain = droppedC
		row.DroppedUncertain = droppedU
		if full {
			*queueFull = true
			row.State = "pending"
			row.Reason = "queue full"
			row.Units = 0
			row.Candidates = 0
		} else {
			row.Candidates = len(reverts)
		}
		tipsJSON := ""
		if row.State == "parsed" {
			// The tips move only with a parsed row: a pending row
			// keeps the last fully covered tips, so the next run
			// re-reads from there (the dedupe keeps it safe).
			b, err := json.Marshal(tips)
			if err != nil {
				return len(ids), nil, fmt.Errorf("memorai: encode the tips of %s: %w", id, err)
			}
			tipsJSON = string(b)
		}
		if err := record(row, tipsJSON); err != nil {
			return len(ids), nil, err
		}
		if row.State == "parsed" || row.State == "pending" || row.State == "failed" {
			*processed++
		}
	}
	// The store-level scans: a scan is pending if it stopped at
	// the queue cap, or never ran because the queue was already
	// full — its candidates are still to propose, so the next
	// run must finish it (coverage shows the pending name).
	pending := make([]string, 0, 2)
	if *queueFull {
		pending = append(pending, scanSupersededDecisions, scanRejectedItems)
	} else {
		full, err := supersededDecisionLessons(d, cfg, queueMax, now, rep)
		if err != nil {
			return len(ids), nil, err
		}
		if full {
			*queueFull = true
			pending = append(pending, scanSupersededDecisions)
		}
		if *queueFull {
			// The scan never ran: the queue filled up on the
			// way here, so it is unfinished too.
			pending = append(pending, scanRejectedItems)
		} else {
			full, err = rejectedItemLessons(d, cfg, queueMax, now, rep)
			if err != nil {
				return len(ids), nil, err
			}
			if full {
				pending = append(pending, scanRejectedItems)
			}
		}
	}
	return len(ids), pending, nil
}

// signalLesson proposes one store-sourced lesson through the mined
// path and returns whether the mined queue hit its cap. The store is
// hand-editable, so every text that goes into the lesson — tried,
// outcome, reason and every copied evidence summary and quote — is
// re-cleaned before it is hashed and proposed (design §8); the drop
// counts fold into the report like every other source. A tried the
// cleaning empties, or of which more than half the words were
// dropped, is dropped and counted, never stored.
func signalLesson(d *db.DB, cfg store.Config, kind, scope, tried, outcome, reason string, ev []facts.Evidence, class string, queueMax int, now time.Time, rep *Report) (bool, error) {
	tried, td := secrets.Clean(tried)
	outcome, od := secrets.Clean(outcome)
	reason, rd := secrets.Clean(reason)
	certain := td.Certain + od.Certain + rd.Certain
	uncertain := td.Uncertain + od.Uncertain + rd.Uncertain
	for i := range ev {
		s, sd := secrets.Clean(ev[i].Summary)
		q, qd := secrets.Clean(ev[i].Quote)
		ev[i].Summary = s
		ev[i].Quote = q
		certain += sd.Certain + qd.Certain
		uncertain += sd.Uncertain + qd.Uncertain
	}
	rep.DroppedCertain += certain
	rep.DroppedUncertain += uncertain
	if tried == "" || (td.Certain+td.Uncertain)*2 > wordCount(tried) {
		rep.DroppedCandidates++
		return false, nil
	}
	rec := records.Record{
		Kind: "lesson", Text: tried, Outcome: outcome, Reason: reason,
	}
	hash := minedHash(rec.Kind, scope, tried+" | "+outcome+" | "+reason)
	rec.Key = minedKey(minedSlug(tried, rec.Kind), hash)
	rec.Scope = scope
	rec.SourceClass = class
	rec.Evidence = ev
	out, err := minedProposalTx(d, cfg, rec, hash, queueMax, now)
	if err != nil {
		return false, err
	}
	switch out {
	case candProposed:
		rep.Proposed++
	case candDropped:
		rep.DroppedCandidates++
	case candQueueFull:
		return true, nil
	}
	return false, nil
}

// supersededDecisionLessons mines the superseded decisions: each
// decision row superseded by a replacement that carries a
// why_changed becomes a lesson — tried is the old choice, the
// outcome names the replacement, the reason is the why_changed, the
// scope and source class are the old row's, and the old row's
// evidence is copied as-is. Each row found counts as a candidate;
// a known hash is a no-op, so a re-run proposes nothing. It returns
// whether the mined queue hit its cap.
func supersededDecisionLessons(d *db.DB, cfg store.Config, queueMax int, now time.Time, rep *Report) (bool, error) {
	rows, err := d.SQL().Query(
		`SELECT x.row, x.scope, x.text, x.source_class, y.text, y.why_changed
		 FROM records x JOIN records y ON y.supersedes = x.row
		 WHERE x.kind='decision' AND x.status='superseded' AND y.why_changed != ''
		 ORDER BY x.row`)
	if err != nil {
		return false, fmt.Errorf("memorai: find the superseded decisions: %w", err)
	}
	type dec struct {
		row     int64
		scope   string
		text    string
		class   string
		newText string
		why     string
	}
	var decs []dec
	for rows.Next() {
		var x dec
		if err := rows.Scan(&x.row, &x.scope, &x.text, &x.class, &x.newText, &x.why); err != nil {
			rows.Close()
			return false, fmt.Errorf("memorai: find the superseded decisions: %w", err)
		}
		decs = append(decs, x)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("memorai: find the superseded decisions: %w", err)
	}
	rows.Close()
	for _, x := range decs {
		ev, err := facts.LoadEvidence(d.SQL(), "records", x.row)
		if err != nil {
			return false, fmt.Errorf("memorai: read the evidence of superseded decision %d: %w", x.row, err)
		}
		rep.Candidates++
		full, err := signalLesson(d, cfg, "lesson", x.scope, x.text, "replaced by: "+x.newText,
			x.why, ev, x.class, queueMax, now, rep)
		if err != nil {
			return false, err
		}
		if full {
			return true, nil
		}
	}
	return false, nil
}

// rejectedItemLessons mines the rejected review items that are not
// mined ones: a rejected item with a reject reason becomes a lesson
// — the proposed text was tried, it was rejected, and why. The
// item's scope, source class and evidence are the proposal's. The
// mined and probe proposers are excluded: their rejections are
// already remembered by their mined rows (a known hash is a no-op),
// and mining them again would propose the same lesson under a
// different identity. Each item found counts as a candidate. It
// returns whether the mined queue hit its cap.
func rejectedItemLessons(d *db.DB, cfg store.Config, queueMax int, now time.Time, rep *Report) (bool, error) {
	rows, err := d.SQL().Query(
		`SELECT id, target, scope, proposal, checked
		 FROM review_items
		 WHERE state='rejected' AND checked != '' AND proposer NOT IN (?, ?)
		 ORDER BY id`, review.MinerProposer, review.ProbeProposer)
	if err != nil {
		return false, fmt.Errorf("memorai: find the rejected review items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, target, scope, proposal, checked string
		if err := rows.Scan(&id, &target, &scope, &proposal, &checked); err != nil {
			return false, fmt.Errorf("memorai: find the rejected review items: %w", err)
		}
		class := ""
		var tried string
		var ev []facts.Evidence
		if target == "fact" {
			var f facts.Fact
			if err := json.Unmarshal([]byte(proposal), &f); err != nil {
				continue // unparseable: nothing to mine, nothing to report
			}
			tried, ev, class = f.Value, f.Evidence, f.SourceClass
		} else {
			var r records.Record
			if err := json.Unmarshal([]byte(proposal), &r); err != nil {
				continue
			}
			tried, ev, class = r.Text, r.Evidence, r.SourceClass
		}
		rep.Candidates++
		full, err := signalLesson(d, cfg, "lesson", scope, tried, "rejected", checked, ev, class, queueMax, now, rep)
		if err != nil {
			return false, err
		}
		if full {
			return true, nil
		}
	}
	return false, nil
}
