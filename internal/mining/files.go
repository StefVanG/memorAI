// The file sources (phase 2, task 4): the instruction files the user
// writes (source class S2) and the agents' native memory files
// (source class S3: written by a model, not the user) are sources in
// their own right, read by the backfill after the sessions — same
// coverage table (kind file), same mined path, same queue cap.
//
// The configured patterns are paths or globs under the user's home
// (~ allowed, * within one path component). A pattern that matches no
// file is recorded skipped with reason no match: a missing root is
// visible, never silently absent, and when a file later appears its
// row supersedes the no-match row. Opening is the ingest boundary:
// no follow (a symlink is skipped and counted, never read), regular
// files only, credential paths never opened, at most 1 MiB.
//
// After secrets.Clean, an instruction file yields a unit per list
// item and per paragraph: a paragraph is the consecutive non-blank
// lines that are not a heading, a list item, a fence line or the
// startup snippet, joined with single spaces, at least 20 chars
// joined; a list item carries its continuation lines — the following
// non-blank lines indented deeper than the marker — the same way, in
// every file. A memory file yields list items only. Fenced code
// blocks and memorAI's own startup snippet (the recall preamble) are
// skipped and counted. A unit's line is its first line, the
// evidence's line_end its last, the quote the joined text. A rule or
// decision marker on a unit gives that kind; any other unit is a
// rule (instruction file) or a note (memory file). Each unit goes
// through the mined path: a stable mined.<slug>-<hash6> key,
// deduplicated by hash, queue-capped, and one home_file evidence per
// unit (the file's relative path and SHA-256 fingerprint, the lines,
// the joined text as quote). The file's coverage digest carries the
// units version (u2: + the file's SHA-256), so a changed unit
// extraction re-reads every file once.
//
// When a file changes or is removed, the current records backed only
// by it — every evidence a home_file of the file — whose quoted line
// is gone are sent back to review as retractions: a proposal on the
// mined path (proposer memorai-mining, its own hash, so a re-run
// never proposes it twice and a rejection is remembered) carrying
// the record with the retracted status and the reason naming the
// file. An approved retraction marks the current row retracted,
// supersede-style with valid_to: the record leaves the current view,
// not the store.
package mining

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// maxFileSize is the longest file the backfill opens: a file longer
// is probably a dump, not an instruction.
const maxFileSize = 1 << 20

// minUnitChars is the shortest joined paragraph of an instruction
// file that is a unit: shorter paragraphs are filler.
const minUnitChars = 20

// fileDigestVersion prefixes the file's coverage digest (phase 2,
// fixes D2): when the unit extraction changes, the version changes,
// every stored digest stops matching and every file is re-read once.
// The evidence's fingerprint keeps the raw SHA-256: resolve compares
// it against the raw file digest.
const fileDigestVersion = "u2"

// fileDigest is the file's coverage digest: the file's SHA-256 with
// the units version prefix (see fileDigestVersion).
func fileDigest(sha string) string {
	return fileDigestVersion + ":" + sha
}

// listItemRe is a markdown list item: "- ", "* " or "1. " with any
// leading whitespace.
var listItemRe = regexp.MustCompile(`^\s*(?:[-*]|\d+\.)\s+`)

// indexPointerRe is the leading markdown link of a memory file's
// index pointer: a list item that starts with [text](target).
var indexPointerRe = regexp.MustCompile(`^\[[^\]]*\]\(([^)]+)\)`)

// fileSource is one file the patterns matched: its absolute and
// home-relative paths, the pattern that found it first (a file under
// two patterns belongs to the first), and whether it is a memory
// file (S3) or an instruction file (S2).
type fileSource struct {
	abs     string
	rel     string
	pattern string
	memory  bool
}

// fileUnit is one statement of a file: its text (the unit's lines
// joined with single spaces, the list item's marker stripped from the
// first line), its quote (the unit's lines as they stand in the file,
// cleaned, joined with single spaces — the line itself for a
// single-line unit) and its 1-based first and last lines.
type fileUnit struct {
	text    string
	quote   string
	line    int
	lineEnd int
}

// errFileGone marks a file that vanished between the discovery and
// the open: it is handled as a removal.
var errFileGone = errors.New("memorai: the file is gone between the discovery and the open")

// expandTilde expands a ~ or ~/ prefix to the user's home; a
// relative path is joined to it (LoadConfig validated it as under
// the home); every other path is returned as is.
func expandTilde(userHome, p string) string {
	switch {
	case p == "~":
		return userHome
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(userHome, p[2:])
	case !filepath.IsAbs(p):
		return filepath.Join(userHome, p)
	}
	return p
}

// globFiles expands one pattern to the files it matches under the
// user's home, sorted. A pattern outside the home matches nothing
// (LoadConfig is the trust boundary that refuses such patterns).
// Intermediate components must be real directories — a symlinked
// directory is not followed (no follow) — while the last component
// may be a symlink: it is a match, and the opening check skips it
// and counts it.
func globFiles(userHome, pattern string) []string {
	root := filepath.Clean(expandTilde(userHome, pattern))
	rel, err := filepath.Rel(userHome, root)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	if rel == "." {
		return nil // the home itself is not a file source
	}
	var out []string
	walkGlob(userHome, strings.Split(rel, string(filepath.Separator)), 0, &out)
	sort.Strings(out)
	return out
}

// walkGlob descends one level of the pattern per call: the component
// matches by filepath.Match, and only real directories are entered
// (the final component keeps every non-directory entry, so a
// symlinked file is matched and skipped at the open).
func walkGlob(dir string, comps []string, i int, out *[]string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // the pattern does not match here
	}
	last := i == len(comps)-1
	for _, e := range entries {
		matched, err := filepath.Match(comps[i], e.Name())
		if err != nil || !matched {
			continue
		}
		t := e.Type()
		if last {
			if t&iofs.ModeDir != 0 {
				continue // a directory is not a file source
			}
			*out = append(*out, filepath.Join(dir, e.Name()))
			continue
		}
		if t&iofs.ModeDir == 0 {
			continue
		}
		walkGlob(filepath.Join(dir, e.Name()), comps, i+1, out)
	}
}

// discoverFileSources expands the configured instruction and memory
// patterns (instruction first, in the listed order) to their file
// sources, and the patterns that match no file (each recorded as a
// no-match coverage row by the caller). A file under two patterns
// belongs to the first.
func discoverFileSources(cfg store.Config, userHome string) (srcs []fileSource, noMatch []string) {
	seen := map[string]bool{}
	add := func(pattern string, memory bool) {
		found := globFiles(userHome, pattern)
		if len(found) == 0 {
			noMatch = append(noMatch, pattern)
			return
		}
		for _, abs := range found {
			if seen[abs] {
				continue
			}
			seen[abs] = true
			rel, err := filepath.Rel(userHome, abs)
			if err != nil {
				continue
			}
			srcs = append(srcs, fileSource{abs: abs, rel: rel, pattern: pattern, memory: memory})
		}
	}
	for _, p := range cfg.InstructionFiles {
		add(p, false)
	}
	for _, p := range cfg.MemoryFiles {
		add(p, true)
	}
	return srcs, noMatch
}

// fileUnits turns the cleaned file text into its units and the skip
// counts (phase 2, fixes D2: whole paragraphs and wrapped list
// items, not wrapped lines). A fenced code block (the fence lines
// included) and memorAI's own startup snippet are quoted material,
// not statements. A list item is one unit in every file: its first
// line plus its continuation lines, which themselves are not list
// items. A paragraph — the consecutive non-blank lines that are not
// a heading, a list item, a fence line or the snippet — is one unit
// in an instruction file only, at least minUnitChars joined. A unit
// sits on its first line, its lineEnd on its last, its quote is the
// joined text.
func fileUnits(cleaned string, memory bool) ([]fileUnit, Skips) {
	skips := Skips{}
	var units []fileUnit
	lines := strings.Split(cleaned, "\n")
	inFence := false
	for i := 0; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			inFence = !inFence
			skips["fenced_code"]++
			i++
		case inFence:
			skips["fenced_code"]++
			i++
		case trimmed == "":
			// a blank line is structure, not material
			i++
		case startupSnippet(trimmed):
			// memorAI's own startup snippet, pasted into the
			// agent's instruction file: not the user's statement.
			skips["snippet"]++
			i++
		case strings.HasPrefix(trimmed, "#"):
			// a heading is structure, not material
			i++
		case listItemRe.MatchString(line):
			markerCol := leadingSpaces(line)
			last := i
			for last+1 < len(lines) && isContinuation(lines[last+1], markerCol) {
				last++
			}
			first := strings.TrimSpace(listItemRe.ReplaceAllString(line, ""))
			if memory && isIndexPointer(first) {
				// An index pointer (a MEMORY.md line like
				// "- [Title](file.md) — hook") names a file
				// that is read on its own anyway: the index's
				// structure, not a statement. The check stays
				// on the first line's text.
				skips["pointer"]++
				i = last + 1
				continue
			}
			parts := append([]string{first}, trimmedLines(lines, i+1, last)...)
			units = append(units, fileUnit{
				text:    strings.Join(parts, " "),
				quote:   strings.Join(trimmedLines(lines, i, last), " "),
				line:    i + 1,
				lineEnd: last + 1,
			})
			i = last + 1
		case memory:
			// a memory file carries list items only: its
			// paragraph lines are the model's prose, not
			// statements.
			i++
		default:
			last := i
			for last+1 < len(lines) && isParagraphLine(lines[last+1]) {
				last++
			}
			joined := strings.Join(trimmedLines(lines, i, last), " ")
			if len([]rune(joined)) >= minUnitChars {
				units = append(units, fileUnit{
					text:    joined,
					quote:   joined,
					line:    i + 1,
					lineEnd: last + 1,
				})
			}
			i = last + 1
		}
	}
	return units, skips
}

// FileUnits returns the text of every unit the file-unit path makes
// of text, in file order: the e2e precondition (phase 2, fixes C.7)
// runs it on the file's raw content to prove a planted canary
// reaches a unit before cleaning drops it.
func FileUnits(text string, memory bool) []string {
	units, _ := fileUnits(text, memory)
	out := make([]string, 0, len(units))
	for _, u := range units {
		out = append(out, u.text)
	}
	return out
}

// leadingSpaces is the number of leading spaces and tabs of a line.
func leadingSpaces(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

// startupSnippet reports whether the trimmed line carries memorAI's
// own startup snippet — the current preamble or the old one
// (PreambleV1, still pasted by setups that predate the impact call):
// pasted instructions, not the user's statement.
func startupSnippet(trimmed string) bool {
	return strings.Contains(trimmed, recall.Preamble) ||
		strings.Contains(trimmed, recall.PreambleV1)
}

// isContinuation reports whether a line is a continuation of the
// list item whose marker sits at markerCol: it is non-blank, indented
// deeper than the marker, and not itself a list item, a heading, a
// fence line or the startup snippet.
func isContinuation(line string, markerCol int) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed != "" &&
		leadingSpaces(line) > markerCol &&
		!listItemRe.MatchString(line) &&
		!strings.HasPrefix(trimmed, "#") &&
		!strings.HasPrefix(trimmed, "```") &&
		!startupSnippet(trimmed)
}

// isParagraphLine reports whether a line belongs to the instruction
// file paragraph being joined: non-blank, and not a heading, a list
// item, a fence line or the startup snippet.
func isParagraphLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed != "" &&
		!strings.HasPrefix(trimmed, "#") &&
		!listItemRe.MatchString(line) &&
		!strings.HasPrefix(trimmed, "```") &&
		!startupSnippet(trimmed)
}

// trimmedLines is the trimmed lines i..last (inclusive, 0-based); a
// degenerate range (last < i) is empty.
func trimmedLines(lines []string, i, last int) []string {
	parts := make([]string, 0, last-i+1)
	for k := i; k <= last; k++ {
		parts = append(parts, strings.TrimSpace(lines[k]))
	}
	return parts
}

// isIndexPointer reports whether a memory file's list item is an
// index pointer: it starts with a markdown link whose target is a
// relative .md path — no scheme, no leading slash — the shape of a
// MEMORY.md index line. A link to a non-.md target, a URL or an
// absolute path is ordinary content and stays a unit.
func isIndexPointer(text string) bool {
	m := indexPointerRe.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	target := m[1]
	return strings.HasSuffix(target, ".md") &&
		!strings.Contains(target, "://") &&
		!strings.HasPrefix(target, "/")
}

// fileMarkerKind is the kind of a file unit: a rule marker gives a
// rule, a decision marker a decision (checked first, in the phrase
// order), any other instruction-file unit a rule, any other memory-
// file unit a note.
func fileMarkerKind(text string, c ExtractConfig, memory bool) string {
	lower := strings.ToLower(text)
	for _, kind := range []string{"rule", "decision"} {
		for _, phrase := range c.Markers[kind] {
			if phrase != "" && strings.Contains(lower, phrase) {
				return kind
			}
		}
	}
	if memory {
		return "note"
	}
	return "rule"
}

// fileRecordOf is the record a file unit's proposal carries: a
// decision keeps the choice as text and the question is not
// invented; a rule or note keeps the unit's text.
func fileRecordOf(kind, text string) records.Record {
	if kind == "decision" {
		return records.Record{
			Kind: "decision", Text: text,
			Question: "not recorded (mined)",
		}
	}
	return records.Record{Kind: kind, Text: text}
}

// evidenceSummaryFile is the home_file evidence's summary: which
// file, and who wrote it (the user, for an instruction file, or the
// agent, for a memory file) — no line text in the summary.
func evidenceSummaryFile(class, rel string) string {
	if class == "S2" {
		return "instruction file " + rel + ": the user wrote it"
	}
	return "memory file " + rel + ": the agent wrote it"
}

// openFileSource runs the opening check (no-follow regular-file
// only, never a credential path, at most 1 MiB) and reads the file:
// it returns the bytes and the file's SHA-256 digest, the skip
// reason when the opening is refused (skipped and counted, never
// read), or errFileGone when the file vanished after the discovery.
// The open is the boundary (Codex fix A.6): O_NOFOLLOW, then the
// regular-file requirement re-checked on the opened descriptor —
// the same pattern as history.openSession — and the read is capped
// at the size plus one byte, so a file that grows past the cap
// between the stat and the read is refused as too large instead of
// read whole.
func openFileSource(fs fileSource) (data []byte, digest, skipReason string, err error) {
	fi, err := os.Lstat(fs.abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", "", errFileGone
		}
		return nil, "", "", err
	}
	switch {
	case fi.Mode()&iofs.ModeSymlink != 0:
		return nil, "", "symlink", nil
	case !fi.Mode().IsRegular():
		return nil, "", "not a file", nil
	case ledger.IsCredentialPath(fs.rel):
		return nil, "", "credential", nil
	case fi.Size() > maxFileSize:
		return nil, "", "too large", nil
	}
	f, err := os.OpenFile(fs.abs, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", "", errFileGone
		}
		return nil, "", "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", "", err
	}
	if !st.Mode().IsRegular() {
		return nil, "", "not a file", nil
	}
	data, err = io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, "", "", err
	}
	if len(data) > maxFileSize {
		return nil, "", "too large", nil
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), "", nil
}

// mineFile mines one read file source: the cleaned text yields the
// units (fenced code and the startup snippet skipped and counted),
// each unit goes through the mined path (same key, deduplication and
// queue cap as the session sentences), and the records backed only
// by this file whose quoted unit is gone are sent back to review as
// retractions. It returns the coverage row the caller records (parsed
// with its units, or pending reason queue full when the mined queue
// hit its cap) and whether the cap was reached (the caller then
// leaves the sources after this one pending).
func mineFile(d *db.DB, cfg store.Config, fs fileSource, data []byte, digest string, queueMax int, now time.Time, rep *Report) (covRow, bool, error) {
	src := "file:" + fs.rel
	nowStr := now.UTC().Format(time.RFC3339)
	text, dropped := secrets.Clean(string(data))
	units, skips := fileUnits(text, fs.memory)
	foldSkips(rep, skips)
	rep.Candidates += len(units)
	rep.DroppedCertain += dropped.Certain
	rep.DroppedUncertain += dropped.Uncertain
	class := "S2"
	if fs.memory {
		class = "S3"
	}
	ecfg := ExtractConfigFrom(cfg)
	full := false
	for _, u := range units {
		ckind := fileMarkerKind(u.text, ecfg, fs.memory)
		ctext := cutAtWord(u.text, maxCandidateChars)
		// A unit the cleaning emptied, or of which more than
		// half the words were dropped, is a secret rather than a
		// statement: dropped and counted, never stored. Clean is
		// idempotent, so the count of the placeholder is the count
		// of the dropped words of the unit.
		droppedTokens := strings.Count(ctext, "[dropped]")
		if ctext == "" || droppedTokens*2 > len(strings.Fields(ctext)) {
			rep.DroppedCandidates++
			continue
		}
		rec := fileRecordOf(ckind, ctext)
		hash := minedHash(ckind, "global", ctext)
		rec.Key = minedKey(minedSlug(ctext, ckind), hash)
		rec.Scope = "global"
		rec.SourceClass = class
		rec.Evidence = []facts.Evidence{{
			SourceClass: class, Kind: "home_file",
			RelPath: fs.rel, Fingerprint: digest,
			LineStart: u.line, LineEnd: u.lineEnd,
			ObservedAt: nowStr,
			Summary:    evidenceSummaryFile(class, fs.rel),
			Quote:      u.quote,
		}}
		outcome, err := minedProposalTx(d, cfg, rec, hash, queueMax, now)
		if err != nil {
			return covRow{}, false, err
		}
		switch outcome {
		case candProposed:
			rep.Proposed++
		case candQueueFull:
			full = true
		}
		if full {
			break
		}
	}
	// The coverage digest carries the units version (phase 2,
	// fixes D2): a changed unit extraction stops matching every
	// stored digest and re-reads every file once. The evidence's
	// fingerprint above keeps the raw digest.
	row := covRow{
		Source: src, Kind: "file", Digest: fileDigest(digest), State: "parsed",
		Units: len(units), Candidates: len(units),
		DroppedCertain: dropped.Certain, DroppedUncertain: dropped.Uncertain,
		ScannedAt: nowStr,
	}
	if !full {
		// The retraction check (phase 2, fixes D2): the quoted
		// unit is gone when it is neither a current line nor a
		// current unit's joined quote.
		currentLines := map[string]bool{}
		for _, l := range strings.Split(text, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				currentLines[l] = true
			}
		}
		currentQuotes := map[string]bool{}
		for _, u := range units {
			currentQuotes[u.quote] = true
		}
		if rfull, err := retractFileRecords(d, cfg, fs.rel, currentLines, currentQuotes, queueMax, now, rep); err != nil {
			return covRow{}, false, err
		} else if rfull {
			full = true
		}
	}
	if full {
		row.State = "pending"
		row.Reason = "queue full"
		row.Units = 0
		row.Candidates = 0
	}
	return row, full, nil
}

// processRemovedFile records one file that was a source of a last
// run and is gone: its records backed only by it are sent back to
// review as retractions, and its row records the removal (or stays
// pending when the mined queue is at its cap).
func processRemovedFile(d *db.DB, cfg store.Config, rel string, queueMax int, now time.Time, rep *Report) (covRow, bool, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	row := covRow{
		Source: "file:" + rel, Kind: "file",
		State: "skipped", Reason: "removed", ScannedAt: nowStr,
	}
	full, err := retractFileRecords(d, cfg, rel, nil, nil, queueMax, now, rep)
	if err != nil {
		return covRow{}, false, err
	}
	if full {
		row.State = "pending"
		row.Reason = "queue full"
	}
	return row, full, nil
}

// retractFileRecords sends the current records of rel back to review
// as retractions: every current record whose every evidence is a
// home_file of this file and whose quoted unit is gone — neither a
// line of the file as it stands now (currentLines) nor a current
// unit's joined quote (currentQuotes, phase 2, fixes D2; both empty
// for a removed file) — gets a retraction proposal on the mined
// path. It returns whether the mined queue hit its cap.
func retractFileRecords(d *db.DB, cfg store.Config, rel string, currentLines, currentQuotes map[string]bool, queueMax int, now time.Time, rep *Report) (bool, error) {
	rows, err := d.SQL().Query(
		`SELECT DISTINCT e.record_row FROM evidence e
		 JOIN records r ON r.row = e.record_row
		 AND r.status NOT IN ('superseded','retracted')
		 WHERE e.record_tbl='records' AND e.kind='home_file' AND e.rel_path=?`, rel)
	if err != nil {
		return false, fmt.Errorf("memorai: find the records backed by %s: %w", rel, err)
	}
	var rowIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		rowIDs = append(rowIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	for _, id := range rowIDs {
		var kind, key, scope string
		if err := d.SQL().QueryRow(`SELECT kind, key, scope FROM records WHERE row=?`, id).
			Scan(&kind, &key, &scope); err != nil {
			return false, fmt.Errorf("memorai: read the record backed by %s: %w", rel, err)
		}
		rec, err := records.Get(d, kind, key, scope)
		if err != nil {
			continue // it left the current view since
		}
		backed := true
		for _, ev := range rec.Evidence {
			if ev.Kind != "home_file" || ev.RelPath != rel {
				backed = false
				break
			}
		}
		if !backed {
			continue // backed by more than this file: it stands
		}
		gone := false
		for _, ev := range rec.Evidence {
			if ev.Quote != "" && !currentLines[ev.Quote] && !currentQuotes[ev.Quote] {
				gone = true
				break
			}
		}
		if !gone {
			continue
		}
		full, err := oneRetraction(d, cfg, rec, rel, queueMax, now, rep)
		if err != nil {
			return false, err
		}
		if full {
			return true, nil
		}
	}
	return false, nil
}

// retractionReason is the retraction proposal's reason: it names the
// file whose line changed or was removed.
func retractionReason(rel string) string {
	return "its source line changed or was removed: " + rel
}

// retractHash is the mined row's identity of a retraction proposal:
// distinct from the candidate's hash (a known candidate hash would
// make the retraction a no-op forever) and stable across runs, so a
// retraction is never proposed twice and a rejection is remembered.
// The full digest, like every mined identity (Codex fix A.7).
func retractHash(kind, scope, text string) string {
	return minedHashFn("retract|" + kind + "|" + scope + "|" + normalizeText(text))
}

// oneRetraction proposes the retraction of the current record rec
// (whose backing in rel is gone): a copy of the record with the
// retracted status and the reason, through the review path and its
// own mined row, in one write. A retraction already stored, in any
// state, is a no-op; at the queue cap it is not proposed. It
// increments rep.Proposed when it proposed.
func oneRetraction(d *db.DB, cfg store.Config, rec records.Record, rel string, queueMax int, now time.Time, rep *Report) (full bool, err error) {
	hash := retractHash(rec.Kind, rec.Scope, rec.Text)
	nowStr := now.UTC().Format(time.RFC3339)
	out := 0 // 0 nothing, 1 proposed, 2 queue full
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var known int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM mined WHERE hash=?`, hash).Scan(&known); err != nil {
			return nil, fmt.Errorf("mining: read the mined row for %s: %w", hash, err)
		}
		if known > 0 {
			return nil, nil // a legal no-op write: no row change, no event
		}
		var open int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM mined WHERE state='open'`).Scan(&open); err != nil {
			return nil, err
		}
		if open >= queueMax {
			out = 2
			return nil, nil
		}
		r := rec
		r.Status = "retracted"
		r.WhyChanged = retractionReason(rel)
		it, evs, err := review.ProposeRecordTx(tx, cfg, review.MinerProposer, r, now)
		if err != nil {
			return nil, err
		}
		if err := insertMinedRowTx(tx, hash, rec.Kind, rec.Scope, it.ID, "open", nowStr); err != nil {
			return nil, err
		}
		out = 1
		return append(evs, minedEvent("mine", "open", hash, it.ID)), nil
	})
	if err != nil {
		return false, err
	}
	if out == 1 {
		rep.Proposed++
	}
	return out == 2, nil
}

// foldSkips folds the skip counts of a source into the report's
// by-reason map.
func foldSkips(rep *Report, skips Skips) {
	for reason, n := range skips {
		if rep.TurnSkips == nil {
			rep.TurnSkips = map[string]int{}
		}
		rep.TurnSkips[reason] += n
	}
}

// filePhase runs the file sources of one backfill run (phase 2,
// task 4), after the sessions: it records the no-match patterns,
// processes the discovered files and the removed ones through the
// same coverage table and the same mined queue cap, and returns the
// number of file sources discovered this run (for the last-run
// settings). It shares the run's queueFull state and processed count
// with the session phase: the caps are per run, not per phase.
func filePhase(d *db.DB, cfg store.Config, userHome string, stored map[string]covRow, opt Options, now time.Time, rep *Report, processed *int, queueFull *bool) (int, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	srcs, noMatch := discoverFileSources(cfg, userHome)
	// The removed files: a file row of a last run whose file is
	// gone. A no-match row is a pattern, not a file, and an
	// unreadable stat is not a removal: the row stays as it is.
	var removed []string
	for source, r := range stored {
		if r.Kind != "file" || r.Reason == "no match" {
			continue
		}
		if r.State != "parsed" && r.State != "pending" && r.State != "failed" {
			continue
		}
		rel := strings.TrimPrefix(source, "file:")
		_, err := os.Lstat(filepath.Join(userHome, rel))
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			continue
		}
		removed = append(removed, source)
	}
	sort.Strings(removed)
	discovered := len(srcs) + len(noMatch) + len(removed)
	rep.Sources += discovered

	// A no-match pattern is a visible hole, never a silent
	// absence: one skipped row per pattern, unconditional — it
	// reads nothing and proposes nothing, so the caps do not
	// apply to it.
	for _, p := range noMatch {
		r := covRow{
			Source: "file:" + p, Kind: "file",
			State: "skipped", Reason: "no match", ScannedAt: nowStr,
		}
		if changed, err := upsertCoverage(d, r, ""); err != nil {
			return discovered, err
		} else if changed {
			stored[r.Source] = r
			rep.Skipped++
		}
	}

	queueMax := cfg.MiningQueueMax
	if queueMax <= 0 {
		queueMax = defaultQueueMax
	}
	// The jobs: the discovered files, then the removed ones, in
	// the caps' order.
	type fileJob struct {
		fs      fileSource
		removed bool
	}
	jobs := make([]fileJob, 0, len(srcs)+len(removed))
	for _, s := range srcs {
		jobs = append(jobs, fileJob{fs: s})
	}
	for _, source := range removed {
		jobs = append(jobs, fileJob{fs: fileSource{rel: strings.TrimPrefix(source, "file:")}, removed: true})
	}
	for _, job := range jobs {
		src := "file:" + job.fs.rel
		if *queueFull {
			r := covRow{Source: src, Kind: "file", State: "pending", Reason: "queue full", ScannedAt: nowStr}
			if changed, err := upsertCoverage(d, r, ""); err != nil {
				return discovered, err
			} else if changed {
				stored[r.Source] = r
				rep.Pending++
			}
			continue
		}
		if opt.MaxSources > 0 && *processed >= opt.MaxSources {
			r := covRow{Source: src, Kind: "file", State: "pending", Reason: "max reached", ScannedAt: nowStr}
			if changed, err := upsertCoverage(d, r, ""); err != nil {
				return discovered, err
			} else if changed {
				stored[r.Source] = r
				rep.Pending++
			}
			continue
		}
		var row covRow
		var full, changed bool
		var err error
		if job.removed {
			row, full, err = processRemovedFile(d, cfg, job.fs.rel, queueMax, now, rep)
		} else {
			data, digest, skipReason, oerr := openFileSource(job.fs)
			switch {
			case errors.Is(oerr, errFileGone):
				row, full, err = processRemovedFile(d, cfg, job.fs.rel, queueMax, now, rep)
			case oerr != nil:
				row = covRow{Source: src, Kind: "file", State: "failed", Reason: oerr.Error(), ScannedAt: nowStr}
			case skipReason != "":
				foldSkips(rep, Skips{skipReason: 1})
				row = covRow{Source: src, Kind: "file", State: "skipped", Reason: skipReason, ScannedAt: nowStr}
			default:
				// The unchanged check compares the units-versioned
				// digest (phase 2, fixes D2): a row stored before
				// the version — the unprefixed digest — stops
				// matching, so every file is re-read once.
				if old, ok := stored[src]; ok && old.State == "parsed" && old.Digest == fileDigest(digest) {
					// Unchanged since the last run: no write,
					// nothing counted, nothing re-proposed.
					continue
				}
				if opt.Extract {
					row, full, err = mineFile(d, cfg, job.fs, data, digest, queueMax, now, rep)
				} else {
					text, _ := secrets.Clean(string(data))
					units, skips := fileUnits(text, job.fs.memory)
					foldSkips(rep, skips)
					row = covRow{
						Source: src, Kind: "file", Digest: fileDigest(digest),
						State: "parsed", Units: len(units), ScannedAt: nowStr,
					}
				}
			}
		}
		if err != nil {
			return discovered, err
		}
		if full {
			*queueFull = true
		}
		// A file that appeared supersedes the no-match row of the
		// pattern that found it, in the same write.
		supersede := ""
		if nm, ok := stored["file:"+job.fs.pattern]; ok && nm.Reason == "no match" {
			supersede = nm.Source
		}
		if changed, err = upsertCoverage(d, row, supersede); err != nil {
			return discovered, err
		} else if changed {
			stored[row.Source] = row
			if supersede != "" {
				delete(stored, supersede)
			}
			switch row.State {
			case "parsed":
				rep.Parsed++
			case "skipped":
				rep.Skipped++
			case "failed":
				rep.Failed++
			case "pending":
				rep.Pending++
			}
			*processed++
		}
	}
	return discovered, nil
}
