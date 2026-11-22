// The deterministic image parser (phase 5, task 3, design §5): it
// reads the tracked build files of every tracked repo — Dockerfiles
// and compose files, line by line, no YAML dependency — and suggests
// the image edges it finds: a producer (a compose service with both
// build: and image:) to a consumer (a FROM, or a compose image:
// without build:) of the same image name, in different repos only.
// A reference it cannot resolve to a name — a variable the file
// never gave a value to, an earlier stage, scratch — yields no
// candidate: a missing edge is an unknown boundary, never a guess
// (design §4). Candidates carry no evidence and are not stored:
// review.ProposeEdges builds the evidence and queues them through
// the review queue, where the parser is the proposer (S2 on
// approval). The pass is pure and deterministic: repos in sorted
// identity order, files in git's order.
package edges

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/StefVanG/memorai/internal/repos"
)

// maxImageFile is the size cap of a build file the line parser
// reads: over-cap files are outside the parser's input (design §8 —
// oversized inputs are rejected), skipped, not read.
const maxImageFile = 1 << 20

// ImageRef is one image name the parser read from a repo file: where
// (Repo, Path, Line), the normalised bare name, and — for a
// producer — the Dockerfile its compose service builds (Via), which
// the impact traversal joins the edge to.
type ImageRef struct {
	Repo string
	Path string
	Line int
	Name string
	Via  string
}

// isDockerfileName reports whether the repo-relative file name is a
// Dockerfile the parser reads: Dockerfile, Containerfile, or a
// *.Dockerfile variant, in any directory.
func isDockerfileName(rel string) bool {
	base := filepath.Base(rel)
	return base == "Dockerfile" || base == "Containerfile" || strings.HasSuffix(base, ".Dockerfile")
}

// isComposeFileName reports whether the repo-relative file name is a
// compose file the parser reads: compose.y(a)ml or
// docker-compose*.y(a)ml, in any directory.
func isComposeFileName(rel string) bool {
	base := filepath.Base(rel)
	if base == "compose.yaml" || base == "compose.yml" {
		return true
	}
	return strings.HasPrefix(base, "docker-compose") &&
		(strings.HasSuffix(base, ".yaml") || strings.HasSuffix(base, ".yml"))
}

// trackedFiles returns every tracked file of the checkout at top,
// NUL-separated from git so a path with spaces or quotes stays
// exact, in git's (sorted) order.
func trackedFiles(top string) ([]string, error) {
	out, err := gitOutput(top, "ls-files", "-z")
	if err != nil {
		return nil, fmt.Errorf("memorai: list the tracked files: %w", err)
	}
	var files []string
	for _, f := range strings.Split(out, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// imageFiles is the parser's input: the tracked files named as build
// files (Dockerfile, Containerfile, *.Dockerfile, compose.y(a)ml,
// docker-compose*.y(a)ml), in git's order.
func imageFiles(top string) ([]string, error) {
	files, err := trackedFiles(top)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rel := range files {
		if isDockerfileName(rel) || isComposeFileName(rel) {
			out = append(out, rel)
		}
	}
	return out, nil
}

// overCap reports whether the file at top/rel is over the size cap
// (or not statable): such a file is skipped, not read.
func overCap(top, rel string) bool {
	st, err := os.Lstat(filepath.Join(top, rel))
	return err != nil || st.Size() > maxImageFile
}

// readImageFile reads the repo-relative build file rel: no symlink
// in any path component and regular only (openInRepo), split into
// lines the way EndEvidence quotes them.
func readImageFile(top, rel string) ([]string, error) {
	f, err := openInRepo(top, rel)
	if err != nil {
		return nil, fmt.Errorf("memorai: %s is not a regular file inside the repo (symlinks are not followed): %v", rel, err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("memorai: read %s: %v", rel, err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"), nil
}

// NormalizeImage resolves the variables of ref the way a Docker
// build would, from the ARG defaults the file ref was read from
// (args: the names the file set, a bare ARG re-declaration keeping
// the earlier default), and returns the bare image name: the @digest
// and the :tag stripped (a registry port, a colon before the last
// slash, is kept), lowercased. It reports false when the name is
// scratch or a variable the file never gave a value to — that
// reference cannot be resolved to a name, and a candidate built on a
// guess would be a false edge (design §4).
func NormalizeImage(ref string, args map[string]string) (string, bool) {
	name, ok := resolveVariables(ref, args)
	if !ok {
		return "", false
	}
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name = name[:i]
	}
	if i := strings.LastIndexByte(name, ':'); i >= 0 && strings.LastIndexByte(name, '/') < i {
		name = name[:i]
	}
	name = strings.ToLower(name)
	if name == "" || name == "scratch" {
		return "", false
	}
	return name, true
}

// resolveVariables expands the ${...} and $name words of s from
// args. An unexpanded $ (a variable args has no value for, a bare
// $, an unclosed ${) makes s unresolvable: false.
func resolveVariables(s string, args map[string]string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '$' {
			b.WriteByte(s[i])
			i++
			continue
		}
		i++
		if i >= len(s) {
			return "", false
		}
		if s[i] == '{' {
			end := strings.IndexByte(s[i+1:], '}')
			if end < 0 {
				return "", false
			}
			val, ok := argWord(s[i+1:i+1+end], args)
			if !ok {
				return "", false
			}
			b.WriteString(val)
			// i points at the '{'; the '}' is i+1+end — the next
			// unprocessed character is one past it.
			i += end + 2
			continue
		}
		if !(s[i] == '_' || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z')) {
			return "", false
		}
		j := i
		for j < len(s) && (s[j] == '_' || (s[j] >= 'A' && s[j] <= 'Z') ||
			(s[j] >= 'a' && s[j] <= 'z') || (s[j] >= '0' && s[j] <= '9')) {
			j++
		}
		val, ok := args[s[i:j]]
		if !ok {
			return "", false
		}
		b.WriteString(val)
		i = j
	}
	return b.String(), true
}

// argWord resolves the inside of a ${...} word: V, V:-default or
// V-default — for a build arg the two default forms mean the same
// (the value when V is unset or empty). A set V wins over its
// default.
func argWord(inner string, args map[string]string) (string, bool) {
	name, def, hasDef := inner, "", false
	if i := strings.Index(inner, ":-"); i >= 0 {
		name, def, hasDef = inner[:i], inner[i+2:], true
	} else if i := strings.IndexByte(inner, '-'); i >= 0 {
		name, def, hasDef = inner[:i], inner[i+1:], true
	}
	if v, ok := args[name]; ok {
		return v, true
	}
	if hasDef {
		return def, true
	}
	return "", false
}

// Consumed returns the image references repo r consumes: the FROM
// lines of its Dockerfiles (an earlier stage is not a reference) and
// its compose image: lines without a build:. A reference the file
// cannot resolve is left out: no candidate on a guess.
func Consumed(r repos.Repo) ([]ImageRef, error) {
	files, err := imageFiles(r.Path)
	if err != nil {
		return nil, err
	}
	var out []ImageRef
	for _, rel := range files {
		if overCap(r.Path, rel) {
			continue
		}
		switch {
		case isDockerfileName(rel):
			refs, err := consumedDockerfile(r, rel)
			if err != nil {
				return nil, err
			}
			out = append(out, refs...)
		case isComposeFileName(rel):
			svcs, err := parseCompose(r.Path, rel)
			if err != nil {
				return nil, err
			}
			for _, s := range svcs {
				if s.image == "" || s.hasBuild {
					// a build: service is a producer, not a
					// consumer of its own image
					continue
				}
				name, ok := NormalizeImage(s.image, nil)
				if !ok {
					continue
				}
				out = append(out, ImageRef{Repo: r.ID, Path: rel, Line: s.imageLine, Name: name})
			}
		}
	}
	return out, nil
}

// consumedDockerfile reads the FROM lines of one Dockerfile, in
// order, keeping the ARG defaults the file states before the first
// FROM (the global build args — the only ARG form a FROM may use; an
// ARG set after a FROM is stage-local and never reaches a FROM),
// where a bare "ARG X" re-declaration is not a set: the earlier
// default is kept, the same rule setOnLine applies to an end — and
// the stage names the file declares. A FROM naming an earlier stage
// builds on it, it does not pull an image, and is left out.
func consumedDockerfile(r repos.Repo, rel string) ([]ImageRef, error) {
	lines, err := readImageFile(r.Path, rel)
	if err != nil {
		return nil, err
	}
	var (
		out       []ImageRef
		args      = map[string]string{} // global only: set before the first FROM
		stages    = map[string]bool{}
		firstFrom bool
	)
	for n, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch {
		case strings.EqualFold(fields[0], "ARG"):
			if firstFrom {
				// stage-local: it sets a value for this stage's
				// instructions, not for a FROM
				continue
			}
			for _, f := range fields[1:] {
				if name, value, hasEq := strings.Cut(f, "="); hasEq {
					args[name] = value
				}
			}
		case strings.EqualFold(fields[0], "FROM"):
			firstFrom = true
			rest := fields[1:]
			for len(rest) > 0 && strings.HasPrefix(rest[0], "--") {
				rest = rest[1:]
			}
			if len(rest) == 0 {
				continue
			}
			ref := rest[0]
			stage := ""
			if len(rest) >= 3 && strings.EqualFold(rest[1], "AS") {
				stage = rest[2]
			}
			if !stages[strings.ToLower(ref)] {
				if name, ok := NormalizeImage(ref, args); ok {
					out = append(out, ImageRef{Repo: r.ID, Path: rel, Line: n + 1, Name: name})
				}
			}
			// The stage's own name is declared even when it
			// builds on an earlier stage.
			if stage != "" {
				stages[strings.ToLower(stage)] = true
			}
		}
	}
	return out, nil
}

// Produced returns the images repo r produces: its compose services
// with both build: (a string context, or a map with context: and
// dockerfile:) and image:, at the producer's image: line, with the
// Dockerfile the service builds as Via (kept only when that file is
// tracked, the way the read-only floor requires). A service whose
// image it cannot resolve produces nothing it could name.
func Produced(r repos.Repo) ([]ImageRef, error) {
	files, err := imageFiles(r.Path)
	if err != nil {
		return nil, err
	}
	var out []ImageRef
	for _, rel := range files {
		if !isComposeFileName(rel) || overCap(r.Path, rel) {
			continue
		}
		svcs, err := parseCompose(r.Path, rel)
		if err != nil {
			return nil, err
		}
		for _, s := range svcs {
			if s.image == "" || !s.hasBuild || s.build == "" {
				continue
			}
			name, ok := NormalizeImage(s.image, nil)
			if !ok {
				continue
			}
			out = append(out, ImageRef{Repo: r.ID, Path: rel, Line: s.imageLine, Name: name,
				Via: s.via(r.Path, filepath.Dir(rel))})
		}
	}
	return out, nil
}

// composeService is what the line parser keeps of one compose
// service: the image: value and its line when present, and the
// build context and dockerfile when the service builds — a service
// with both produces an image, with image: alone consumes one.
type composeService struct {
	name       string
	build      string // the build context; "" when build: is a map without context:
	dockerfile string // "" = the default Dockerfile
	hasBuild   bool
	buildMap   bool // build: had no inline value: its keys are context: / dockerfile:
	image      string
	imageLine  int
}

// via is the Dockerfile the service builds — the build context
// (the directory the compose file sits in when the context is
// empty), then the dockerfile or the default Dockerfile, cleaned
// relative to the repo root — kept only when that file is tracked
// in the checkout: a Via that is not a tracked file cannot be
// quoted, a context that walks out of the repo refuses the join,
// and an absolute context points outside the checkout altogether —
// no tracked repo-relative file can be the Via (a naive join would
// fold it into a repo-relative path).
func (s composeService) via(top, composeDir string) string {
	dockerfile := s.dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	ctx := s.build
	if ctx == "" {
		ctx = "."
	}
	if filepath.IsAbs(ctx) {
		return ""
	}
	via := filepath.Clean(filepath.Join(composeDir, ctx, dockerfile))
	if filepath.IsAbs(via) || via == ".." || strings.HasPrefix(via, ".."+string(filepath.Separator)) {
		return ""
	}
	if !tracked(top, via) {
		return ""
	}
	return via
}

// cutKey splits a compose line body into a key and its inline value:
// a key is a run of key characters then a colon at the line's end or
// before whitespace ("image: reg/x", "build:"). "image:reg/x" (no
// space) is a scalar in YAML, not a key, and so is a list item or a
// plain value.
func cutKey(s string) (key, value string, ok bool) {
	i := 0
	for i < len(s) && (s[i] == '-' || s[i] == '_' || s[i] == '.' ||
		(s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z') ||
		(s[i] >= '0' && s[i] <= '9')) {
		i++
	}
	if i == 0 || i >= len(s) || s[i] != ':' {
		return "", "", false
	}
	rest := s[i+1:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", "", false
	}
	return s[:i], cleanComposeValue(rest), true
}

// cleanComposeValue strips the surrounding whitespace, a trailing
// comment, and a matching quote pair from an inline YAML value — the
// trim before the dequote is what lets a quoted value ("image:
// "reg/x:1"") resolve to the bare name: enough for the keys the
// parser reads, nothing more. A value that is only a comment is the
// null value: the key takes its value from the nested block below
// it, so the result is empty.
func cleanComposeValue(v string) string {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "#") {
		return ""
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') ||
		(v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}

// parseCompose parses a compose file line by line, no YAML
// dependency: services: at indent 0; a service is a key at the first
// indentation under it; build: (a string context, or a map with
// context: and dockerfile:) and image: are keys at the next level.
// Anything deeper — a ports list, a deploy block — is substructure,
// skipped: the parser reads the two keys it needs and nothing else,
// and never executes the file's content (design §8).
func parseCompose(top, rel string) ([]composeService, error) {
	lines, err := readImageFile(top, rel)
	if err != nil {
		return nil, err
	}
	var (
		svcs        []composeService
		cur         *composeService
		inServices  bool
		svcIndent   int // the indentation of the service keys (0: not seen yet)
		keyIndent   int // the indentation of the current service's direct keys
		buildIndent int // the indentation of the build map's keys
	)
	flush := func() {
		if cur != nil {
			svcs = append(svcs, *cur)
			cur = nil
		}
	}
	for n, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(trimmed)
		key, value, isKey := cutKey(trimmed)
		if indent == 0 {
			flush()
			inServices = isKey && key == "services"
			svcIndent, keyIndent, buildIndent = 0, 0, 0
			continue
		}
		if !inServices || !isKey {
			// A scalar, a list item, or depth the parser does
			// not track: substructure, skipped.
			continue
		}
		switch {
		case svcIndent == 0:
			// The first indented key under services: is the
			// first service: its indentation is the service level.
			svcIndent = indent
			cur = &composeService{name: key}
		case indent == svcIndent:
			flush()
			cur = &composeService{name: key}
		case indent < svcIndent:
			// Indented, but shallower than the service level
			// outside services: a layout the line parser does
			// not understand — skipped.
		default:
			// Inside a service.
			if cur == nil {
				continue
			}
			if keyIndent == 0 {
				keyIndent = indent
			}
			if indent == keyIndent {
				buildIndent = 0
				switch key {
				case "build":
					cur.hasBuild = true
					cur.build = value
					cur.buildMap = value == ""
				case "image":
					cur.image = value
					cur.imageLine = n + 1
				default:
					// Any other service-level key ends the build
					// map: its nested keys belong to it, not to
					// build.
					cur.buildMap = false
				}
			} else if cur.hasBuild && cur.buildMap && indent > keyIndent {
				if buildIndent == 0 {
					buildIndent = indent
				}
				if indent == buildIndent {
					switch key {
					case "context":
						cur.build = value
					case "dockerfile":
						cur.dockerfile = value
					}
				}
			}
		}
	}
	flush()
	return svcs, nil
}

// Candidates is the parser's pure pass over the tracked repos: one
// image edge per producer/consumer pair of the same image name in
// different repos — up is the producer's image: line (its compose
// service's Dockerfile as UpVia), down the consumer's FROM or image:
// line. Same-repo pairs are not edges (a repo does not depend on
// itself, cross-repo impact is what the edges are for), and no
// evidence is built here: review.ProposeEdges quotes both ends. The
// order is deterministic — repos in sorted identity order, files in
// git's order — so a re-run produces the same candidates.
func Candidates(rs map[string]repos.Repo) ([]Edge, error) {
	ids := make([]string, 0, len(rs))
	for id := range rs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var producers, consumers []ImageRef
	for _, id := range ids {
		r := rs[id]
		p, err := Produced(r)
		if err != nil {
			return nil, err
		}
		producers = append(producers, p...)
		c, err := Consumed(r)
		if err != nil {
			return nil, err
		}
		consumers = append(consumers, c...)
	}
	var out []Edge
	for _, p := range producers {
		for _, c := range consumers {
			if p.Name != c.Name || p.Repo == c.Repo {
				continue
			}
			out = append(out, Edge{
				Up:       End{Repo: p.Repo, Path: p.Path, Line: p.Line},
				UpVia:    p.Via,
				Down:     End{Repo: c.Repo, Path: c.Path, Line: c.Line},
				Relation: "image",
			})
		}
	}
	return out, nil
}
