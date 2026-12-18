package picture

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/secrets"
)

// The limits of the shared picture (spec 2026-11-20, §7): they keep
// reading the picture far cheaper than reading the code. The lengths
// count characters (runes), not bytes: accented text must not hit
// the cap early.
const (
	maxSectionTitleLen = 80
	maxSectionTextLen  = 2000
	maxCurrentSections = 60
)

// BoundFile is one file a section is bound to, and the sha256 (hex)
// of its content when the writer last read it.
type BoundFile struct{ Path, Hash string }

// Section is one understanding section, the shared picture's second
// layer (spec §3.2): the files it describes, the agent's account of
// them, and the provenance of that account. State is current,
// superseded or retired; only current sections are served, the rest
// stay in the store, never deleted.
type Section struct {
	ID                                                int64
	Repo, Title, Text, Writer, WrittenAt, Head, State string // State: current, superseded, retired
	Files                                             []BoundFile
}

// SectionInput is one section a writer writes, updates or retires.
// Files is the full binding after this update; Read is the bound
// files the writer read in this session — the only ones whose hash
// may be refreshed (spec §3.2). The field names are the JSON shape
// the MCP tool and the CLI stdin share (title, text, files, read,
// retire, reason). Only the title is required in the schema: a
// retire names just a title and a reason, and the rest of the
// per-kind checks (a section needs files, a new one needs them read,
// a retire needs a reason) run in Update, where they can name the
// title.
type SectionInput struct {
	Title  string   `json:"title"`
	Text   string   `json:"text,omitempty"`
	Files  []string `json:"files,omitempty"`
	Read   []string `json:"read,omitempty"`
	Retire bool     `json:"retire,omitempty"`
	Reason string   `json:"reason,omitempty"` // required when Retire
}

// UpdateReport is what Update did and saw: the sections it wrote and
// retired, the secret spans the cleaning dropped (never kept), and
// one line per backticked Go identifier the checkout's map does not
// know (a warning, not an error).
type UpdateReport struct {
	Written, Retired                 int
	DroppedCertain, DroppedUncertain int
	Warnings                         []string
}

// Freshness is a section checked against the checkout at dir
// (spec §5): fresh (every bound file unchanged), stale (one or more
// bound files changed or removed; the section is still served, with
// those files listed in Changed), or files-gone (every bound file is
// gone).
type Freshness struct {
	State   string // fresh, stale, files-gone
	Changed []string
}

// Update writes, updates and retires sections in one all-or-nothing
// write (spec §3.2, §7): the map is computed from the checkout at
// dir, every input is validated against it (title and text cleaned,
// limits after cleaning, bound paths staying inside the repo and
// tracked, honest hashes), then everything applies in a single
// db.Write, one audit event per written or retired section. Any
// refusal rolls the whole call back: nothing is stored. A repo that
// would end up over its current-section cap is refused the same
// way. Unknown Go identifiers in backticks are reported as warnings;
// the section is still stored.
func Update(d *db.DB, dir, repo, writer string, in []SectionInput, now time.Time) (UpdateReport, error) {
	m, err := BuildMap(dir, nil)
	if err != nil {
		return UpdateReport{}, err
	}
	// The repo's HEAD at write time: the provenance a stale section
	// is shown with ("changed since <date>, <commit>", spec §5).
	head, err := gitOutput(m.Top, "rev-parse", "--short", "HEAD")
	if err != nil {
		return UpdateReport{}, fmt.Errorf("memorai: picture update: %w", err)
	}
	nowStr := now.UTC().Format(time.RFC3339)

	var rep UpdateReport
	err = d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		var events []db.Event
		for _, s := range in {
			ev, err := applySection(tx, repo, writer, head, nowStr, m, m.Top, s, &rep)
			if err != nil {
				return nil, err
			}
			events = append(events, ev)
			if s.Retire {
				rep.Retired++
			} else {
				rep.Written++
			}
		}
		var n int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM picture_sections WHERE repo=? AND state='current'`, repo).Scan(&n); err != nil {
			return nil, err
		}
		if n > maxCurrentSections {
			return nil, fmt.Errorf("memorai: repo %s has %d current sections after this update; the cap is %d — condense or retire instead of piling up",
				repo, n, maxCurrentSections)
		}
		return events, nil
	})
	if err != nil {
		return UpdateReport{}, err
	}
	return rep, nil
}

// Current returns the repo's current sections ordered by title: the
// picture the next task starts from. Superseded and retired rows
// stay in the store, never returned here.
func Current(d *db.DB, repo string) ([]Section, error) {
	rows, err := d.SQL().Query(
		`SELECT id, repo, title, files, text, writer, written_at, head, state
		 FROM picture_sections WHERE repo=? AND state='current' ORDER BY title`, repo)
	if err != nil {
		return nil, fmt.Errorf("memorai: current sections: %w", err)
	}
	defer rows.Close()
	var out []Section
	for rows.Next() {
		var s Section
		var files string
		if err := rows.Scan(&s.ID, &s.Repo, &s.Title, &files, &s.Text, &s.Writer, &s.WrittenAt, &s.Head, &s.State); err != nil {
			return nil, err
		}
		s.Files, err = parseFilesJSON(files)
		if err != nil {
			return nil, fmt.Errorf("memorai: section %q: %w", s.Title, err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Check compares each bound file's current content at the checkout
// dir against the hash the writer recorded (spec §5): fresh while
// every bound file is unchanged, stale with the changed or removed
// paths once one or more differ, files-gone once every bound file is
// gone. The hashes come from the checkout the caller works in,
// uncommitted edits included — a worktree on an older commit reads
// the sections it does not match as stale, which is correct for what
// it is reading.
func Check(dir string, s Section) Freshness {
	if len(s.Files) == 0 {
		return Freshness{State: "fresh"}
	}
	top, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		// The checkout is not a repo (moved, not cloned yet): no
		// bound file is in it. The tools serving sections refuse to
		// run outside a repo, so this is the defensive arm.
		changed := make([]string, len(s.Files))
		for i, f := range s.Files {
			changed[i] = f.Path
		}
		return Freshness{State: "files-gone", Changed: changed}
	}
	missing := 0
	var changed []string
	for _, f := range s.Files {
		h, err := hashFile(top, f.Path)
		if err != nil {
			missing++
			changed = append(changed, f.Path)
			continue
		}
		if h != f.Hash {
			changed = append(changed, f.Path)
		}
	}
	switch {
	case len(changed) == 0:
		return Freshness{State: "fresh"}
	case missing == len(s.Files):
		return Freshness{State: "files-gone", Changed: changed}
	default:
		return Freshness{State: "stale", Changed: changed}
	}
}

// storedSection is a picture_sections row read inside the write
// transaction.
type storedSection struct {
	ID         int64
	Title      string
	Files      []BoundFile
	Text       string
	Writer     string
	WrittenAt  string
	Head       string
	Supersedes int64
}

// applySection validates and applies one input inside the open write
// transaction and returns its audit event — one per written or
// retired section, never more. It accumulates the cleaning's dropped
// spans and the identifier warnings into rep.
func applySection(tx *sql.Tx, repo, writer, head, nowStr string, m RepoMap, top string, s SectionInput, rep *UpdateReport) (db.Event, error) {
	if strings.TrimSpace(s.Title) == "" {
		return db.Event{}, fmt.Errorf("memorai: a section needs a title")
	}
	// Agent text passes the secret filter before it is stored: the
	// dropped spans are counted and reported, never kept.
	title, dTitle := secrets.Clean(s.Title)
	text, dText := secrets.Clean(s.Text)
	rep.DroppedCertain += dTitle.Certain + dText.Certain
	rep.DroppedUncertain += dTitle.Uncertain + dText.Uncertain
	if utf8.RuneCountInString(title) > maxSectionTitleLen {
		return db.Event{}, fmt.Errorf("memorai: section %q: title is %d characters after cleaning; the cap is %d",
			title, utf8.RuneCountInString(title), maxSectionTitleLen)
	}

	// The current row is read inside the write transaction, not
	// before it: Write begins IMMEDIATE, so concurrent updates of
	// the same title serialize on the write lock and each sees the
	// row the previous one committed (the records pattern).
	cur, err := currentStored(tx, repo, title)
	if err != nil {
		return db.Event{}, err
	}

	if s.Retire {
		// The reason is agent text like the title and the text: it
		// passes the secret filter before it is validated, stored or
		// audited (a reason that quotes the credential being removed
		// would otherwise keep it).
		reason, dReason := secrets.Clean(s.Reason)
		rep.DroppedCertain += dReason.Certain
		rep.DroppedUncertain += dReason.Uncertain
		if strings.TrimSpace(reason) == "" {
			return db.Event{}, fmt.Errorf("memorai: section %q: retiring needs a reason", title)
		}
		if cur.ID == 0 {
			return db.Event{}, fmt.Errorf("memorai: section %q: there is no current section to retire", title)
		}
		if _, err := tx.Exec(`UPDATE picture_sections SET state='retired', reason=? WHERE id=?`,
			reason, cur.ID); err != nil {
			return db.Event{}, err
		}
		return db.Event{
			Actor: writer, Op: "retire", Table: "picture_sections",
			RecordID: strconv.FormatInt(cur.ID, 10),
			Before:   sectionAuditJSON(sectionAudit{ID: cur.ID, Repo: repo, Title: cur.Title, Files: cur.Files, Text: cur.Text, Writer: cur.Writer, WrittenAt: cur.WrittenAt, Head: cur.Head, State: "current", Supersedes: cur.Supersedes}),
			After:    sectionAuditJSON(sectionAudit{ID: cur.ID, Repo: repo, Title: cur.Title, Files: cur.Files, Text: cur.Text, Writer: cur.Writer, WrittenAt: cur.WrittenAt, Head: cur.Head, State: "retired", Supersedes: cur.Supersedes, Reason: reason}),
		}, nil
	}

	if utf8.RuneCountInString(text) > maxSectionTextLen {
		return db.Event{}, fmt.Errorf("memorai: section %q: text is %d characters after cleaning; the cap is %d",
			title, utf8.RuneCountInString(text), maxSectionTextLen)
	}
	if len(s.Files) == 0 {
		return db.Event{}, fmt.Errorf("memorai: section %q: a section is bound to at least one file", title)
	}

	// The bound files the writer read in this session; only they
	// may carry a refreshed hash (spec §3.2).
	read := make(map[string]bool, len(s.Read))
	for _, p := range s.Read {
		read[filepath.Clean(p)] = true
	}
	oldHash := make(map[string]string, len(cur.Files))
	for _, f := range cur.Files {
		oldHash[f.Path] = f.Hash
	}

	var files []BoundFile
	for _, p := range s.Files {
		cleaned, err := checkBoundPath(m, top, p)
		if err != nil {
			return db.Event{}, err
		}
		switch {
		case read[cleaned]:
			h, err := hashFile(top, cleaned)
			if err != nil {
				return db.Event{}, fmt.Errorf("memorai: section %q: hashing %s: %w", title, cleaned, err)
			}
			files = append(files, BoundFile{Path: cleaned, Hash: h})
		case cur.ID != 0:
			// A bound file the writer did not read keeps its stored
			// hash: re-hashing it would make an unread change look
			// checked — a stale part shown as fresh.
			files = append(files, BoundFile{Path: cleaned, Hash: oldHash[cleaned]})
		default:
			return db.Event{}, fmt.Errorf("memorai: section %q: %s is newly bound but was not read in this session; nothing to hash honestly", title, p)
		}
	}

	for _, w := range unknownIdentifiers(m, title, text) {
		rep.Warnings = append(rep.Warnings, w)
	}

	// The old row is superseded, never deleted; the new row points
	// at it.
	op, before, supersedes := "write", "", any(nil) // NULL for a first row
	if cur.ID != 0 {
		op = "update"
		before = sectionAuditJSON(sectionAudit{ID: cur.ID, Repo: repo, Title: cur.Title, Files: cur.Files, Text: cur.Text, Writer: cur.Writer, WrittenAt: cur.WrittenAt, Head: cur.Head, State: "current", Supersedes: cur.Supersedes})
		if _, err := tx.Exec(`UPDATE picture_sections SET state='superseded' WHERE id=?`, cur.ID); err != nil {
			return db.Event{}, err
		}
		supersedes = cur.ID
	}
	filesJSON, err := filesToJSON(files)
	if err != nil {
		return db.Event{}, err
	}
	res, err := tx.Exec(
		`INSERT INTO picture_sections(repo, title, files, text, writer, written_at, head, state, supersedes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'current', ?)`,
		repo, title, filesJSON, text, writer, nowStr, head, supersedes)
	if err != nil {
		return db.Event{}, err
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return db.Event{}, err
	}
	return db.Event{
		Actor: writer, Op: op, Table: "picture_sections",
		RecordID: strconv.FormatInt(newID, 10),
		Before:   before,
		After:    sectionAuditJSON(sectionAudit{ID: newID, Repo: repo, Title: title, Files: files, Text: text, Writer: writer, WrittenAt: nowStr, Head: head, State: "current", Supersedes: cur.ID}),
	}, nil
}

// currentStored reads the current row of (repo, title) from inside
// the write transaction; a zero row means the title is new.
func currentStored(tx *sql.Tx, repo, title string) (storedSection, error) {
	var s storedSection
	var files string
	var sup sql.NullInt64
	err := tx.QueryRow(
		`SELECT id, title, files, text, writer, written_at, head, supersedes
		 FROM picture_sections WHERE repo=? AND state='current' AND title=?`,
		repo, title).Scan(&s.ID, &s.Title, &files, &s.Text, &s.Writer, &s.WrittenAt, &s.Head, &sup)
	if errors.Is(err, sql.ErrNoRows) {
		return storedSection{}, nil
	}
	if err != nil {
		return storedSection{}, err
	}
	s.Supersedes = sup.Int64
	s.Files, err = parseFilesJSON(files)
	if err != nil {
		return storedSection{}, fmt.Errorf("memorai: section %q: %w", title, err)
	}
	return s, nil
}

// checkBoundPath validates a bound path against the Global
// Constraints and returns it cleaned: repo-relative, no "..", a
// tracked file of the checkout at top, openable without following
// symlinks (O_NOFOLLOW, regular file only). Every error names the
// path as given; the untracked one also names the checkout, so an
// agent working in another repo than the session's sees why.
func checkBoundPath(m RepoMap, top, p string) (string, error) {
	cleaned := filepath.Clean(p)
	switch {
	case filepath.IsAbs(cleaned):
		return "", fmt.Errorf("memorai: bound path %s is absolute; bound paths are repo-relative", p)
	case cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)):
		return "", fmt.Errorf("memorai: bound path %s escapes the repo", p)
	}
	if !m.Has(cleaned) {
		return "", fmt.Errorf("memorai: bound path %s is not a tracked file of the checkout %s", p, top)
	}
	f, err := openInRepo(top, cleaned)
	if err != nil {
		return "", fmt.Errorf("memorai: bound path %s is not a regular file inside the repo (symlinks are not followed): %v", p, err)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return cleaned, nil
}

// openInRepo opens the cleaned repo-relative file rel inside the
// checkout at top without ever following a symlink: every parent
// component of rel under top is lstatted and refused if it is a
// symlink or not a directory — O_NOFOLLOW alone guards only the last
// component, so a tracked pkg/a.go kept in the index while pkg is
// replaced by a symlink to another folder would otherwise be parsed
// and hashed outside the checkout — then the file itself is opened
// with resolve.OpenRegular (no symlink, regular file only).
func openInRepo(top, rel string) (*os.File, error) {
	dir := top
	parts := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	for _, part := range parts[:len(parts)-1] {
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(dir, part)
		st, err := os.Lstat(next)
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return nil, fmt.Errorf("%s is a symlink or not a directory inside the repo", part)
		}
		dir = next
	}
	return resolve.OpenRegular(filepath.Join(top, rel))
}

// hashFile sha256-hashes the repo-relative file rel inside the
// checkout at top (hex), opening it the way every bound file is
// opened: no symlink in any component, regular file only.
func hashFile(top, rel string) (string, error) {
	f, err := openInRepo(top, rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// boundFileJSON is the files column's JSON shape, one entry per
// bound file.
type boundFileJSON struct {
	Path string `json:"path"`
	Hash string `json:"hash"`
}

func filesToJSON(files []BoundFile) (string, error) {
	out := make([]boundFileJSON, len(files))
	for i, f := range files {
		out[i] = boundFileJSON{Path: f.Path, Hash: f.Hash}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

func parseFilesJSON(s string) ([]BoundFile, error) {
	var out []boundFileJSON
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	files := make([]BoundFile, len(out))
	for i, f := range out {
		files[i] = BoundFile{Path: f.Path, Hash: f.Hash}
	}
	return files, nil
}

// sectionAudit is the audit Before/After JSON of one
// picture_sections row: enough to reconstruct what the row said,
// since the tool never deletes a superseded one.
type sectionAudit struct {
	ID         int64       `json:"id"`
	Repo       string      `json:"repo"`
	Title      string      `json:"title"`
	Files      []BoundFile `json:"files"`
	Text       string      `json:"text"`
	Writer     string      `json:"writer"`
	WrittenAt  string      `json:"written_at"`
	Head       string      `json:"head"`
	State      string      `json:"state"`
	Supersedes int64       `json:"supersedes,omitempty"`
	Reason     string      `json:"reason,omitempty"`
}

func sectionAuditJSON(a sectionAudit) string {
	b, _ := json.Marshal(a)
	return string(b)
}

// backtickRe is one backtick-quoted span of the section text.
var backtickRe = regexp.MustCompile("`([^`]+)`")

// identRe is one Go identifier (no package prefix).
var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// fileExtRe is a file-name extension tail: a dot, then 1 to 5
// lowercase letters or digits (map.go, README.md, a/b.py).
var fileExtRe = regexp.MustCompile(`\.[a-z0-9]{1,5}$`)

// unknownIdentifiers returns one warning line per backticked span in
// text the checkout's map can tell is wrong: a file name (a "/" or a
// .ext tail) the checkout does not track; an X.Y span whose X is a
// repo package (a directory base name of tracked .go files) or a
// type the map knows, and whose Y is neither a symbol of that
// package's directory nor a method of the type; or a single
// identifier with an uppercase letter and no "_". Spans the map
// cannot tell about (standard library, lowercase words, ALL_CAPS
// constants) produce no warning: a writer who hears mostly noise
// learns to ignore the one signal that catches a slip. Warnings, not
// errors: the section is stored, the writer is told.
func unknownIdentifiers(m RepoMap, title, text string) []string {
	// What the map can tell, built once from the checkout: the
	// tracked paths, and the base names of the directories that
	// hold tracked .go files (the repo's packages).
	tracked := make(map[string]bool, len(m.Files))
	packages := make(map[string]bool)
	for _, f := range m.Files {
		tracked[f.Path] = true
		if strings.HasSuffix(f.Path, ".go") {
			packages[filepath.Base(f.Package)] = true
		}
	}

	var out []string
	seen := map[string]bool{}
	for _, match := range backtickRe.FindAllStringSubmatch(text, -1) {
		span := strings.TrimSpace(match[1])
		span = strings.TrimSuffix(span, "()")
		if seen[span] {
			continue
		}
		seen[span] = true

		if strings.Contains(span, "/") || fileExtRe.MatchString(span) {
			// A file name: the checkout must track it, exactly or
			// under any directory (map.go == picture/map.go).
			known := tracked[span]
			for p := range tracked {
				if strings.HasSuffix(p, "/"+span) {
					known = true
					break
				}
			}
			if !known {
				out = append(out, fmt.Sprintf("section %q: %s is not a file of this checkout", title, span))
			}
			continue
		}

		if i := strings.IndexByte(span, '.'); i > 0 && i < len(span)-1 {
			// X.Y, both identifier-shaped: checked only if X is a
			// repo package or a type the map knows — otherwise
			// (filepath, a local variable) the map cannot tell,
			// so no warning. Then Y must be a symbol of that
			// package's directory, or a method of that type.
			x, y := span[:i], span[i+1:]
			if !identRe.MatchString(x) || !identRe.MatchString(y) {
				continue
			}
			if !packages[x] && !m.knowsType(x) {
				continue
			}
			known := m.Knows(span) || (packages[x] && m.packageSymbol(x, y))
			if !known {
				out = append(out, fmt.Sprintf("section %q: %s is not a Go identifier this checkout's map knows", title, span))
			}
			continue
		}

		// A single identifier: checked only if it contains an
		// uppercase letter and no "_" — lowercase words (current)
		// and ALL_CAPS / underscore names (O_NOFOLLOW) are values
		// and system constants, not code the map indexes.
		if identRe.MatchString(span) &&
			strings.ContainsAny(span, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") &&
			!strings.Contains(span, "_") {
			if !m.Knows(span) {
				out = append(out, fmt.Sprintf("section %q: %s is not a Go identifier this checkout's map knows", title, span))
			}
		}
	}
	return out
}

// knowsType reports whether the map indexes a top-level type named
// name: one half of the gate that lets an X.Y span be checked when
// X is a type (the other being a repo package).
func (m RepoMap) knowsType(name string) bool {
	for _, f := range m.Files {
		for _, s := range f.Symbols {
			if s.Kind == "type" && s.Name == name {
				return true
			}
		}
	}
	return false
}

// packageSymbol reports whether a file in a directory whose base
// name is pkg carries a symbol named name (any kind, including
// methods and consts).
func (m RepoMap) packageSymbol(pkg, name string) bool {
	for _, f := range m.Files {
		if filepath.Base(f.Package) != pkg {
			continue
		}
		for _, s := range f.Symbols {
			if s.Name == name {
				return true
			}
		}
	}
	return false
}
