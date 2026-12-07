// Package edges stores the verified edges between repos, files and
// settings that impact walks (design §4, §5). An edge links an up end
// (the producer/definer) to a down end (the consumer/user) with one
// of the fixed relations — image, template, setting — and carries
// evidence on both ends that memorAI extracts itself: a repo_file row
// (line, whole-file fingerprint, cleaned quote) for a file end, and a
// statement row holding the user's note for a whole-repo end
// (template edges only). The user states edges (S1, verified); agents
// and the deterministic parsers propose them through review (S2, S3).
// Only verified edges are ever followed: a missing edge is an unknown
// boundary, never "no impact". Edges supersede and retract, never
// delete (design §4); every change and its audit events commit in one
// db.Write (design §3). Repo files are opened only after a
// parent-component symlink check and then with resolve.OpenRegular,
// and git runs with the controlled environment — memorAI is
// read-only over the world (design §2, §8).
package edges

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
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/secrets"
)

// End is one end of an edge. Repo is the full repo identity
// (repos.Repo.ID, which may end in -<name>); Path is the repo-relative
// file, and the empty Path is the whole repo — a template edge only.
// Setting is an optional exact key inside the file (e.g.
// NGINX_VERSION); Line is 1-based and 0 only when Path is "".
type End struct {
	Repo    string
	Path    string
	Setting string
	Line    int
}

// Edge is one relation between two ends. UpVia names, for image
// edges from compose, the Dockerfile path (in Up.Repo) the producing
// service builds; it is "" otherwise. Note is cleaned (memorAI
// quotes, agents don't) and, for an agent's note, the evidence is
// marked agent's account. Evidence holds the up end's row first, then
// the down end's row.
type Edge struct {
	Row         int64
	Up, Down    End
	UpVia       string
	Relation    string // image | template | setting
	Note        string
	Status      string // verified | superseded | retracted
	SourceClass string // S1 stated by the user, S2 parser proposal approved, S3 agent proposal approved
	ValidFrom   string
	Evidence    []facts.Evidence
}

// Key is the edge's seven-part identity: an edge is the same as
// another when both ends (repo, path, setting) and the relation
// match, whatever the line or note.
func (e Edge) Key() string {
	return strings.Join([]string{
		e.Up.Repo, e.Up.Path, e.Up.Setting,
		e.Down.Repo, e.Down.Path, e.Down.Setting,
		e.Relation,
	}, "|")
}

// String renders the end the way the CLI parses it: the repo's
// logical name (its full identity when the repo is no longer
// tracked), the path, the line and the setting, each piece only when
// present — a whole-repo end is "<name>:".
func (e End) String(rs map[string]repos.Repo) string {
	name := e.Repo
	if r, ok := rs[e.Repo]; ok && r.Name != "" {
		name = r.Name
	}
	s := name + ":"
	if e.Path != "" {
		s += e.Path
		if e.Line > 0 {
			s += ":" + strconv.Itoa(e.Line)
		}
	}
	if e.Setting != "" {
		s += "#" + e.Setting
	}
	return s
}

// relations are the fixed edge relations (design §5): image (down
// builds from or runs an image up produces), template (down copies up
// and should follow it), setting (down uses a setting up defines).
// Anything else is refused.
var relations = map[string]bool{"image": true, "template": true, "setting": true}

// idPrefixRe is the shape of a repo identity prefix: 8 or more
// lowercase hex chars — short enough prefixes match too many roots,
// long enough ones are how a user names a repo from memory.
var idPrefixRe = regexp.MustCompile(`^[0-9a-f]{8,}$`)

// keyNameRe is the shape of a setting after #: a key name, never
// free text — an end names where a setting is set, and a pasted
// assignment (a "#DB_PASSWORD=<value>") is not a name.
var keyNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// ResolveRepo names a tracked repo from rs (keyed by full ID): the
// exact full identity first, then the exact logical name, then a
// unique id prefix of 8+ hex. Two repos that share the hex part and
// differ only in the -name suffix therefore resolve by full ID and by
// name, and their shared hex prefix is refused as ambiguous — so are
// a prefix that matches nothing and a name that matches several.
func ResolveRepo(s string, rs map[string]repos.Repo) (repos.Repo, error) {
	if r, ok := rs[s]; ok {
		return r, nil
	}
	var byName []repos.Repo
	for _, r := range rs {
		if r.Name == s {
			byName = append(byName, r)
		}
	}
	if len(byName) == 1 {
		return byName[0], nil
	}
	if len(byName) > 1 {
		return repos.Repo{}, fmt.Errorf("memorai: repo name %q is ambiguous: %d tracked repos share it", s, len(byName))
	}
	if idPrefixRe.MatchString(s) {
		var byPrefix []repos.Repo
		for _, r := range rs {
			if strings.HasPrefix(r.ID, s) {
				byPrefix = append(byPrefix, r)
			}
		}
		if len(byPrefix) == 1 {
			return byPrefix[0], nil
		}
		if len(byPrefix) > 1 {
			return repos.Repo{}, fmt.Errorf("memorai: repo %q is ambiguous: %d tracked repos share the id prefix", s, len(byPrefix))
		}
	}
	return repos.Repo{}, fmt.Errorf("memorai: unknown repo %q", s)
}

// ParseEnd parses "<repo>:<path>[:<line>][#SETTING]" or "<repo>:" and
// returns the end with the repo resolved to its full identity. Line
// and Setting may be absent here: EndEvidence then needs one of them
// (a setting that occurs on exactly one line fills the line). The
// line is the last colon-separated piece when it is all digits, so a
// colon inside an earlier path component stays part of the path.
func ParseEnd(s string, rs map[string]repos.Repo) (End, error) {
	// The selector is checked before any other part of the end — the
	// repo included: a later error prints the refused end, and the
	// refusal must never carry a pasted secret in the selector to
	// the terminal or the audit. An empty selector is not a key
	// name: the # says a setting follows.
	_, setting, hasSetting := strings.Cut(s, "#")
	if hasSetting && (setting == "" || !keyNameRe.MatchString(setting) || secrets.Contains(setting)) {
		return End{}, fmt.Errorf("memorai: the setting after # is not a key name")
	}
	repoPart, rest, ok := strings.Cut(s, ":")
	if !ok || repoPart == "" {
		return End{}, fmt.Errorf("memorai: bad end %q (want <repo>:<path>[:<line>][#SETTING] or <repo>:)", s)
	}
	r, err := ResolveRepo(repoPart, rs)
	if err != nil {
		return End{}, err
	}
	if rest == "" {
		return End{Repo: r.ID}, nil
	}
	// The selector was checked above; cut it off the path.
	pathPart, _, _ := strings.Cut(rest, "#")
	line := 0
	if i := strings.LastIndex(pathPart, ":"); i >= 0 {
		tail := pathPart[i+1:]
		if allDigits(tail) {
			line, err = strconv.Atoi(tail)
			if err != nil {
				return End{}, fmt.Errorf("memorai: bad line in end %q: %w", s, err)
			}
			pathPart = pathPart[:i]
		}
	}
	if pathPart == "" {
		// "<repo>:" with a trailing line or setting is not a
		// whole-repo end: the whole repo is named alone.
		return End{}, fmt.Errorf("memorai: bad end %q: a whole-repo end is named alone (<repo>:)", s)
	}
	cleaned := filepath.Clean(pathPart)
	if filepath.IsAbs(pathPart) {
		return End{}, fmt.Errorf("memorai: path %q in end %q is absolute; end paths are repo-relative", pathPart, s)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return End{}, fmt.Errorf("memorai: path %q in end %q escapes the repo", pathPart, s)
	}
	if line < 0 {
		return End{}, fmt.Errorf("memorai: line %d in end %q is not 1-based", line, s)
	}
	return End{Repo: r.ID, Path: cleaned, Setting: setting, Line: line}, nil
}

// allDigits reports whether s is one or more ASCII digits.
func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isIdentByte is a key-identifier byte: letters, digits, _ and $ —
// the last so that a variable reference ($BASE) is not mistaken for
// the key it references.
func isIdentByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' ||
		c >= '0' && c <= '9' || c == '_' || c == '$'
}

// argLine reports whether line's first word (after leading spaces)
// is ARG, case-insensitive. A stage re-declares a global arg with a
// bare "ARG X" (no =) to bring the value into the stage: that line
// names X, it does not set it.
func argLine(line string) bool {
	t := strings.TrimLeft(line, " \t")
	i := 0
	for i < len(t) && ((t[i] >= 'A' && t[i] <= 'Z') || (t[i] >= 'a' && t[i] <= 'z')) {
		i++
	}
	return i > 0 && strings.EqualFold(t[:i], "ARG")
}

// setOnLine reports whether line sets setting as an exact key:
// bounded by non-identifier bytes or the line's ends, so NGINX_VERSION
// matches "ARG NGINX_VERSION=1.25" and "NGINX_VERSION=1.25" but not
// NGINX_VERSIONS, XNGINX_VERSION or a reference like
// "$NGINX_VERSION" or "${NGINX_VERSION}" — the evidence is where the
// setting is set, not where it is used. On an ARG line the key must
// be followed by "=": the bare re-declaration is not a set, so an end
// #X resolves to the "ARG X=default" line, not both.
func setOnLine(line, setting string) bool {
	arg := argLine(line)
	from := 0
	for {
		i := strings.Index(line[from:], setting)
		if i < 0 {
			return false
		}
		i += from
		preOK := i == 0 || !isIdentByte(line[i-1])
		j := i + len(setting)
		postOK := j == len(line) || !isIdentByte(line[j])
		if preOK && postOK && !strings.HasSuffix(line[:i], "${") {
			if !arg || (j < len(line) && line[j] == '=') {
				return true
			}
		}
		from = i + 1
	}
}

// EndEvidence extracts the repo_file evidence for a file end e: the
// end must name a Line, or a Setting that occurs on exactly one line
// of the file (the line is then filled in and returned). The quote is
// that line read by memorAI from the file, cleaned through
// secrets.Clean — memorAI quotes, agents don't — the fingerprint is
// the whole file's sha256 (hex), so any byte change anywhere in the
// file re-flags the edge (design §4). The file must be a tracked file
// of the repo's recorded checkout (git ls-files), opened with no
// symlink in any path component and regular only: the read-only floor
// (design §8). A whole-repo end has no file to quote: Add builds its
// statement evidence instead. Every error names the input it refuses.
func EndEvidence(rs map[string]repos.Repo, e End, now time.Time) (facts.Evidence, End, error) {
	if e.Path == "" {
		return facts.Evidence{}, e, fmt.Errorf("memorai: %s is a whole-repo end: it takes the user's statement as evidence, not a file line", e.Repo)
	}
	re, ok := rs[e.Repo]
	if !ok {
		return facts.Evidence{}, e, fmt.Errorf("memorai: repo %s is not tracked; track it with `memorai repos scan`", e.Repo)
	}
	if _, err := os.Stat(re.Path); err != nil {
		return facts.Evidence{}, e, fmt.Errorf("memorai: the path %s recorded for repo %s is not reachable", re.Path, e.Repo)
	}
	if !tracked(re.Path, e.Path) {
		return facts.Evidence{}, e, fmt.Errorf("memorai: %s is not a tracked file of repo %s", e.Path, e.Repo)
	}
	f, err := openInRepo(re.Path, e.Path)
	if err != nil {
		return facts.Evidence{}, e, fmt.Errorf("memorai: %s is not a regular file inside repo %s (symlinks are not followed): %v", e.Path, e.Repo, err)
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return facts.Evidence{}, e, fmt.Errorf("memorai: read %s in repo %s: %v", e.Path, e.Repo, err)
	}

	// Lines are split on \n; a trailing \r (CRLF files) is stripped
	// from the quoted line, and the fingerprint covers the raw
	// bytes, \r included.
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	line, lineText := 0, ""
	switch {
	case e.Line > 0:
		if e.Line > len(lines) {
			return facts.Evidence{}, e, fmt.Errorf("memorai: line %d of %s in repo %s: the file has %d lines", e.Line, e.Path, e.Repo, len(lines))
		}
		line, lineText = e.Line, lines[e.Line-1]
	case e.Setting != "":
		var hits []int
		for i, l := range lines {
			if setOnLine(l, e.Setting) {
				hits = append(hits, i+1)
			}
		}
		switch len(hits) {
		case 0:
			return facts.Evidence{}, e, fmt.Errorf("memorai: setting %s not found in %s of repo %s", e.Setting, e.Path, e.Repo)
		case 1:
			line, lineText = hits[0], lines[hits[0]-1]
		default:
			return facts.Evidence{}, e, fmt.Errorf("memorai: setting %s occurs on %d lines of %s in repo %s; name the line", e.Setting, len(hits), e.Path, e.Repo)
		}
	default:
		return facts.Evidence{}, e, fmt.Errorf("memorai: %s in repo %s needs a line or a setting", e.Path, e.Repo)
	}
	quote, _ := secrets.Clean(strings.TrimSuffix(lineText, "\r"))
	fp := sha256.Sum256(data)
	summary := fmt.Sprintf("line %d of %s (repo %s)", line, e.Path, e.Repo)
	if e.Setting != "" {
		summary = fmt.Sprintf("where %s is set: %s:%d (repo %s)", e.Setting, e.Path, line, e.Repo)
	}
	ev := facts.Evidence{
		Kind:        "repo_file",
		RepoID:      e.Repo,
		RelPath:     e.Path,
		LineStart:   line,
		LineEnd:     line,
		Fingerprint: hex.EncodeToString(fp[:]),
		ObservedAt:  now.UTC().Format(time.RFC3339),
		Summary:     summary,
		Quote:       quote,
	}
	e.Line = line
	return ev, e, nil
}

// openInRepo opens the cleaned repo-relative file rel inside the
// checkout at top without ever following a symlink: every parent
// component of rel under top is lstatted and refused if it is a
// symlink or not a directory — O_NOFOLLOW alone guards only the last
// component, so a tracked pkg/a.go kept in the index while pkg is
// replaced by a symlink to another folder would otherwise be quoted
// from outside the checkout — then the file itself is opened with
// resolve.OpenRegular (no symlink, regular file only). The same check
// picture.openInRepo applies.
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

// tracked reports whether the repo-relative path is in the repo's
// index — git ls-files with the literal pathspec, run with the
// controlled environment (repos.GitEnv), never the inherited one.
// The literal pathspec and the exact-output check keep the match
// exact: a plain pathspec also matches a directory that holds
// tracked files and glob characters in the name, and either would
// stand in for the file the edge quotes. -z (NUL-separated,
// unquoted) is required: git quotes non-ASCII paths in its default
// output and the quote would break the exact match.
func tracked(top, rel string) bool {
	out, err := gitOutput(top, "ls-files", "-z", "--", ":(literal)"+rel)
	if err != nil {
		return false
	}
	return out == rel+"\x00"
}

// gitOutput runs a read-only git command in dir and returns its
// output, the way repos and picture run git: the controlled
// environment only, the error carrying git's first line.
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = repos.GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = strings.TrimSpace(msg[:i])
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return string(out), nil
}

// edgeRow is the JSON shape of an edges row in audit Before/After
// fields.
type edgeRow struct {
	Row         int64  `json:"row"`
	UpRepo      string `json:"up_repo"`
	UpPath      string `json:"up_path"`
	UpSetting   string `json:"up_setting"`
	UpLine      int    `json:"up_line"`
	UpVia       string `json:"up_via"`
	DownRepo    string `json:"down_repo"`
	DownPath    string `json:"down_path"`
	DownSetting string `json:"down_setting"`
	DownLine    int    `json:"down_line"`
	Relation    string `json:"relation"`
	Note        string `json:"note"`
	Status      string `json:"status"`
	SourceClass string `json:"source_class"`
	ValidFrom   string `json:"valid_from"`
	ValidTo     string `json:"valid_to,omitempty"`
	Supersedes  int64  `json:"supersedes,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func rowJSON(r edgeRow) string {
	b, _ := json.Marshal(r)
	return string(b)
}

// scanEdgeRow reads the stored row at row into its audit shape.
func scanEdgeRow(q facts.Querier, row int64) (edgeRow, error) {
	var r edgeRow
	err := q.QueryRow(
		`SELECT row, up_repo, up_path, up_setting, up_line, COALESCE(up_via,''), down_repo, down_path, `+
			`down_setting, down_line, relation, note, status, source_class, valid_from, COALESCE(valid_to,''), `+
			`COALESCE(supersedes,0), COALESCE(reason,'') FROM edges WHERE row=?`, row).
		Scan(&r.Row, &r.UpRepo, &r.UpPath, &r.UpSetting, &r.UpLine, &r.UpVia,
			&r.DownRepo, &r.DownPath, &r.DownSetting, &r.DownLine, &r.Relation,
			&r.Note, &r.Status, &r.SourceClass, &r.ValidFrom, &r.ValidTo,
			&r.Supersedes, &r.Reason)
	return r, err
}

// validate checks the fields every edge write must carry: one of the
// fixed relations, and a source class the design knows.
func validate(e Edge) error {
	if !relations[e.Relation] {
		return fmt.Errorf("memorai: invalid relation %q (want image, template or setting)", secrets.Redact(e.Relation))
	}
	if e.SourceClass != "S1" && e.SourceClass != "S2" && e.SourceClass != "S3" {
		return fmt.Errorf("memorai: invalid source class %q for an edge", secrets.Redact(e.SourceClass))
	}
	return nil
}

// Validate checks e the way Add checks it before the write: one of
// the fixed relations and a source class the design knows. Exported
// so review can check a proposed edge before it becomes a review
// item.
func Validate(e Edge) error {
	return validate(e)
}

// keyWhere and keyArgs are the seven-part key as a WHERE clause: the
// current verified row of the same key is the one an add supersedes
// and a re-read looks for.
const keyWhere = `up_repo=? AND up_path=? AND up_setting=? AND down_repo=? AND down_path=? AND down_setting=? AND relation=?`

func keyArgs(e Edge) []any {
	return []any{e.Up.Repo, e.Up.Path, e.Up.Setting, e.Down.Repo, e.Down.Path, e.Down.Setting, e.Relation}
}

// AddTx stores e inside the already open write transaction tx and
// returns the change's audit events: e.Evidence is already built (the
// up end's row first, then the down end's row). The current verified
// edge of the same seven-part key — read inside the transaction, so
// same-key writes serialize — is superseded with valid_to = now, and
// the new row is stored verified with its supersedes link: one edge
// event (plus the supersede event when there was a current row) plus
// one event per evidence row (design §3). The caller commits.
func AddTx(tx *sql.Tx, actor string, e Edge, now time.Time) ([]db.Event, error) {
	if err := validate(e); err != nil {
		return nil, err
	}
	if len(e.Evidence) != 2 {
		return nil, fmt.Errorf("memorai: an edge needs exactly two evidence rows (up end first), got %d", len(e.Evidence))
	}
	nowStr := now.UTC().Format(time.RFC3339)
	var events []db.Event

	var curRow int64
	err := tx.QueryRow(`SELECT row FROM edges WHERE status='verified' AND `+keyWhere, keyArgs(e)...).
		Scan(&curRow)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	supersedes := int64(0)
	var superseded any // NULL for a first row
	if err == nil {
		cur, serr := scanEdgeRow(tx, curRow)
		if serr != nil {
			return nil, serr
		}
		if _, err := tx.Exec(`UPDATE edges SET status='superseded', valid_to=? WHERE row=? AND status='verified'`, nowStr, curRow); err != nil {
			return nil, err
		}
		after := cur
		after.Status = "superseded"
		after.ValidTo = nowStr
		events = append(events, db.Event{
			Actor: actor, Op: "supersede", Table: "edges",
			RecordID: strconv.FormatInt(curRow, 10),
			Before:   rowJSON(cur), After: rowJSON(after),
		})
		supersedes = curRow
		superseded = curRow
	}
	res, err := tx.Exec(
		`INSERT INTO edges(up_repo, up_path, up_setting, up_line, up_via, down_repo, down_path, down_setting, down_line, `+
			`relation, note, status, source_class, valid_from, supersedes) `+
			`VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.Up.Repo, e.Up.Path, e.Up.Setting, e.Up.Line, e.UpVia,
		e.Down.Repo, e.Down.Path, e.Down.Setting, e.Down.Line,
		e.Relation, e.Note, "verified", e.SourceClass, nowStr, superseded)
	if err != nil {
		return nil, err
	}
	newRow, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	row := edgeRow{
		Row: newRow, UpRepo: e.Up.Repo, UpPath: e.Up.Path, UpSetting: e.Up.Setting,
		UpLine: e.Up.Line, UpVia: e.UpVia, DownRepo: e.Down.Repo, DownPath: e.Down.Path,
		DownSetting: e.Down.Setting, DownLine: e.Down.Line, Relation: e.Relation,
		Note: e.Note, Status: "verified", SourceClass: e.SourceClass,
		ValidFrom: nowStr, Supersedes: supersedes,
	}
	events = append(events, db.Event{
		Actor: actor, Op: "add", Table: "edges",
		RecordID: strconv.FormatInt(newRow, 10), After: rowJSON(row),
	})
	evEvents, err := facts.InsertEvidence(tx, actor, "edges", newRow, e.SourceClass, e.Evidence, now)
	if err != nil {
		return nil, err
	}
	return append(events, evEvents...), nil
}

// statementEv is the whole-repo end's evidence: a statement row
// holding the user's cleaned note (the quote — the only evidence a
// whole-repo end has) and a summary saying what the end is. A note
// that is not the user's own (an approved parser or agent proposal)
// is marked agent's account, the design's marking for agent-authored
// text.
func statementEv(e Edge, end End, now time.Time) facts.Evidence {
	return facts.Evidence{
		Kind:          "statement",
		RepoID:        end.Repo,
		Summary:       "whole-repo end of a template edge (repo " + end.Repo + "): the user's note is the evidence",
		Quote:         e.Note,
		ObservedAt:    now.UTC().Format(time.RFC3339),
		AgentsAccount: e.SourceClass != "S1",
	}
}

// Add stores e as the current verified edge of its key. It validates
// e (the fixed relations; a whole-repo end only on a template edge,
// with the user's note), builds the evidence for both ends —
// EndEvidence for file ends (which fills a Line from a Setting that
// occurs on exactly one line) and the statement evidence holding the
// cleaned note for whole-repo ends — then runs AddTx in one Write.
// The returned Edge carries the stored row, the filled lines and its
// evidence. Every error names the input it refuses.
func Add(d *db.DB, rs map[string]repos.Repo, actor string, e Edge, now time.Time) (Edge, error) {
	if err := validate(e); err != nil {
		return Edge{}, err
	}
	if e.Up.Path == "" && e.Relation != "template" {
		return Edge{}, fmt.Errorf("memorai: the whole-repo end %s needs relation template", e.Up.String(rs))
	}
	if e.Down.Path == "" && e.Relation != "template" {
		return Edge{}, fmt.Errorf("memorai: the whole-repo end %s needs relation template", e.Down.String(rs))
	}
	if e.Up.Path == "" || e.Down.Path == "" {
		if strings.TrimSpace(e.Note) == "" {
			whole := e.Up
			if whole.Path != "" {
				whole = e.Down
			}
			return Edge{}, fmt.Errorf("memorai: the whole-repo end %s on a template edge needs a note stating why", whole.String(rs))
		}
	}
	e.Note, _ = secrets.Clean(e.Note)

	up, down := e.Up, e.Down
	var evidence []facts.Evidence
	if up.Path == "" {
		evidence = append(evidence, statementEv(e, up, now))
	} else {
		ev, filled, err := EndEvidence(rs, up, now)
		if err != nil {
			return Edge{}, err
		}
		up = filled
		evidence = append(evidence, ev)
	}
	if down.Path == "" {
		evidence = append(evidence, statementEv(e, down, now))
	} else {
		ev, filled, err := EndEvidence(rs, down, now)
		if err != nil {
			return Edge{}, err
		}
		down = filled
		evidence = append(evidence, ev)
	}
	e.Up, e.Down, e.Evidence = up, down, evidence

	if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		return AddTx(tx, actor, e, now)
	}); err != nil {
		return Edge{}, err
	}
	// The write committed; read the stored row back (its row number
	// and evidence in storage order: up first, then down).
	rows, err := d.SQL().Query(`SELECT row FROM edges WHERE status='verified' AND `+keyWhere, keyArgs(e)...)
	if err != nil {
		return Edge{}, err
	}
	var row int64
	for rows.Next() {
		if err := rows.Scan(&row); err != nil {
			rows.Close()
			return Edge{}, err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return Edge{}, err
	}
	if row == 0 {
		return Edge{}, fmt.Errorf("memorai: the edge was written but cannot be read back: %s", e.Key())
	}
	e.Row = row
	e.Status = "verified"
	e.ValidFrom = now.UTC().Format(time.RFC3339)
	return e, nil
}

// RetractTx marks the edge at row retracted with the reason (already
// cleaned, required), setting valid_to, inside the already open
// write transaction tx, and returns the change's audit event: the
// row stays in the store with its reason (supersede or retract,
// never delete, design §4) and leaves Current. A missing row, or a
// row that is no longer verified, is an error naming it. The caller
// commits the transaction; the event it returns commits the change
// and its audit row together (design §3). Exported so the undo can
// retract an edge inside its own decision write.
func RetractTx(tx *sql.Tx, actor string, row int64, reason string, now time.Time) ([]db.Event, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	cur, err := scanEdgeRow(tx, row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("memorai: no edge %d", row)
	}
	if err != nil {
		return nil, err
	}
	if cur.Status != "verified" {
		return nil, fmt.Errorf("memorai: edge %d is %s, not verified", row, cur.Status)
	}
	if _, err := tx.Exec(`UPDATE edges SET status='retracted', valid_to=?, reason=? WHERE row=? AND status='verified'`, nowStr, reason, row); err != nil {
		return nil, err
	}
	after := cur
	after.Status = "retracted"
	after.ValidTo = nowStr
	after.Reason = reason
	return []db.Event{{
		Actor: actor, Op: "retract", Table: "edges",
		RecordID: strconv.FormatInt(row, 10),
		Before:   rowJSON(cur), After: rowJSON(after),
	}}, nil
}

// Retract marks the edge at row retracted with the reason (cleaned;
// required), setting valid_to: the row stays in the store with its
// reason (supersede or retract, never delete, design §4) and leaves
// Current. A missing row, or a row that is no longer verified, is an
// error naming it. The change and its audit event commit in one
// Write.
func Retract(d *db.DB, actor string, row int64, reason string, now time.Time) error {
	reason, _ = secrets.Clean(reason)
	if reason == "" {
		return fmt.Errorf("memorai: retracting edge %d needs a reason", row)
	}
	return d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		return RetractTx(tx, actor, row, reason, now)
	})
}

// Current returns every verified edge, in row order, each with its
// evidence (the up end's row first, then the down end's row, storage
// order). Superseded and retracted edges stay in the store but not
// here (design §4).
func Current(d *db.DB) ([]Edge, error) {
	rows, err := d.SQL().Query(
		`SELECT row, up_repo, up_path, up_setting, up_line, COALESCE(up_via,''), down_repo, down_path, down_setting, ` +
			`down_line, relation, note, status, source_class, valid_from FROM edges WHERE status='verified' ORDER BY row`)
	if err != nil {
		return nil, fmt.Errorf("memorai: list edges: %w", err)
	}
	defer rows.Close()
	var out []Edge
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.Row, &e.Up.Repo, &e.Up.Path, &e.Up.Setting, &e.Up.Line,
			&e.UpVia, &e.Down.Repo, &e.Down.Path, &e.Down.Setting, &e.Down.Line,
			&e.Relation, &e.Note, &e.Status, &e.SourceClass, &e.ValidFrom); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Evidence, err = facts.LoadEvidence(d.SQL(), "edges", out[i].Row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
