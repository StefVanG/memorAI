// impact (phase 5, task 4, design §5): what a change to a target
// touches, computed at read time by walking the verified edges from
// it — downstream (what it affects) and upstream (what it inherits).
// A node is a (repo, path) pair; the walk is breadth-first, each node
// once, depth <= 8. An edge leaves a node downstream when its up end
// — or the Dockerfile its compose service builds (UpVia) — is that
// node; upstream when its down end is that node. A hop that would
// arrive at a node already visited is not emitted: the result is a
// tree, and a cycle of verified edges terminates. The target's
// setting narrows the first hop to edges whose leaving end carries
// that setting or none; later hops go by file. A whole-repo template
// edge maps a file node to the same path in the other repo when it
// is tracked there (the copy's line 1). Arriving upstream across an
// image edge goes to the Dockerfile the producing service builds
// (UpVia), so the walk reaches the settings the image inherits.
//
// Every hop carries the resolved state of both ends — a followed edge
// is never silently trusted: stale (re-check) and unresolved (repo
// not found) are flagged in the render, and image/template hops carry
// the inherited ARG/ENV lines of the up Dockerfile, cleaned. Open
// proposals are never traversed: one touching a reached node is
// listed as an unknown boundary, and a target nothing is connected to
// answers "no known edges: unknown, not 'no impact'" — a missing edge
// is unknown, never "no impact".

package edges

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/secrets"
)

// maxImpactDepth caps the walk: deeper hops restate what the cycle or
// the chain already said, and the bound keeps a tangled store finite.
const maxImpactDepth = 8

// Hop is one edge the walk followed: From is the node left, To the
// end the edge points at (a bare node for image hops that continue
// through UpVia), Depth the hop's position in the walk (the target is
// depth 0). UpState and DownState are the resolved states of the
// edge's up and down evidence ("ok", "stale", "unresolved",
// "source-gone"; a missing evidence row reads "unresolved"). Inherited
// holds, for image and template hops, the ARG/ENV lines of the up
// Dockerfile (UpVia when set, else Up.Path) as "file:line: text",
// cleaned; nil when the file cannot be read — the states carry the
// flag, not an error.
type Hop struct {
	From      End
	To        End
	Edge      Edge
	Depth     int
	UpState   string
	DownState string
	Inherited []string
}

// Impact is the rendered answer for one target: the hops both ways
// and the unknown boundaries. Unknown holds "no known edges: unknown,
// not 'no impact'" when nothing is reachable, plus one "proposed, not
// followed: ..." line per open proposal touching a reached node.
// Lessons is filled by task 5.
type Impact struct {
	Target     End
	Downstream []Hop
	Upstream   []Hop
	Unknown    []string
	Lessons    []string
}

// ImpactOf walks the verified edges of d from target, both ways:
// downstream what a change to target affects, upstream what it
// inherits. rs names the repos (the render shows their logical names,
// never the 40-hex identity), res resolves the state of every end it
// passes, and open holds the open edge proposals — listed as unknown
// boundaries when they touch a reached node, never followed (only
// verified edges are walked, design §4).
func ImpactOf(d *db.DB, rs map[string]repos.Repo, res resolve.Resolver, target End, open []Edge) (Impact, error) {
	es, err := Current(d)
	if err != nil {
		return Impact{}, err
	}
	im := Impact{Target: target}
	visited := map[string]bool{nodeKey(target.Repo, target.Path): true}
	type step struct {
		repo, path string
		from       End
		depth      int
	}
	queue := []step{{repo: target.Repo, path: target.Path, from: target, depth: 0}}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if s.depth >= maxImpactDepth {
			continue
		}
		for _, e := range es {
			// Downstream: the edge leaves when its up end is
			// this node, or the Dockerfile its compose service
			// builds is. A repo node matches any end in the repo.
			var matchUp bool
			if s.path == "" {
				matchUp = e.Up.Repo == s.repo
			} else {
				matchUp = (e.Up.Repo == s.repo && e.Up.Path == s.path) ||
					(e.UpVia != "" && e.Up.Repo == s.repo && e.UpVia == s.path)
			}
			if matchUp && firstHopOK(target, s.depth, e.Up.Setting) {
				if k := nodeKey(e.Down.Repo, e.Down.Path); !visited[k] {
					visited[k] = true
					queue = append(queue, step{repo: e.Down.Repo, path: e.Down.Path, from: End{Repo: e.Down.Repo, Path: e.Down.Path}, depth: s.depth + 1})
					im.Downstream = append(im.Downstream, hop(e, s.from, e.Down, s.depth+1, rs, res))
				}
			}
			// A whole-repo template edge maps a file node to the
			// same path in the other repo, when it is tracked
			// there (the copy's line 1) — both directions.
			if s.path != "" && e.Relation == "template" && e.Up.Path == "" && e.Down.Path == "" {
				var other string
				switch {
				case e.Up.Repo == s.repo:
					other = e.Down.Repo
				case e.Down.Repo == s.repo:
					other = e.Up.Repo
				default:
					other = ""
				}
				if other != "" && trackedIn(rs, other, s.path) {
					to := End{Repo: other, Path: s.path, Line: 1}
					if k := nodeKey(other, s.path); !visited[k] {
						visited[k] = true
						queue = append(queue, step{repo: other, path: s.path, from: End{Repo: other, Path: s.path}, depth: s.depth + 1})
						h := hop(e, s.from, to, s.depth+1, rs, res)
						if e.Down.Repo == s.repo {
							im.Upstream = append(im.Upstream, h)
						} else {
							im.Downstream = append(im.Downstream, h)
						}
					}
				}
			}
			// Upstream: the edge leaves when its down end is this
			// node. Arriving across an image edge continues from
			// the Dockerfile the producing service builds (UpVia),
			// so the walk reaches the settings the image inherits.
			var matchDown bool
			if s.path == "" {
				matchDown = e.Down.Repo == s.repo
			} else {
				matchDown = e.Down.Repo == s.repo && e.Down.Path == s.path
			}
			if matchDown && firstHopOK(target, s.depth, e.Down.Setting) {
				to := e.Up
				if e.Relation == "image" && e.UpVia != "" {
					to = End{Repo: e.Up.Repo, Path: e.UpVia}
				}
				if k := nodeKey(to.Repo, to.Path); !visited[k] {
					visited[k] = true
					queue = append(queue, step{repo: to.Repo, path: to.Path, from: End{Repo: to.Repo, Path: to.Path}, depth: s.depth + 1})
					im.Upstream = append(im.Upstream, hop(e, s.from, to, s.depth+1, rs, res))
				}
			}
		}
	}
	if len(im.Downstream) == 0 && len(im.Upstream) == 0 {
		// A missing edge is unknown, never "no impact" (design §4).
		im.Unknown = append(im.Unknown, "no known edges: unknown, not 'no impact'")
	}
	for _, o := range open {
		if visited[nodeKey(o.Up.Repo, o.Up.Path)] || visited[nodeKey(o.Down.Repo, o.Down.Path)] {
			im.Unknown = append(im.Unknown,
				fmt.Sprintf("proposed, not followed: %s -> %s (%s)", o.Up.String(rs), o.Down.String(rs), o.Relation))
		}
	}
	return im, nil
}

// firstHopOK applies the target's setting to the first hop only: the
// hop is kept when the target has no setting, or the leaving end
// carries that setting or none. Later hops go by file.
func firstHopOK(target End, depth int, leavingSetting string) bool {
	if depth != 0 || target.Setting == "" {
		return true
	}
	return leavingSetting == target.Setting || leavingSetting == ""
}

// nodeKey is the walk's node identity: the repo and the path. The
// empty path is the whole repo, a node of its own. Line and setting
// are how an end is quoted, not where the node sits.
func nodeKey(repo, path string) string {
	return repo + "\x00" + path
}

// hop builds the hop the edge e makes from the node s.from to the end
// to, with the resolved state of both ends and, for image and
// template hops, the inherited ARG/ENV lines of the up Dockerfile.
func hop(e Edge, from, to End, depth int, rs map[string]repos.Repo, res resolve.Resolver) Hop {
	return Hop{
		From:      from,
		To:        to,
		Edge:      e,
		Depth:     depth,
		UpState:   endState(e, 0, res),
		DownState: endState(e, 1, res),
		Inherited: inheritedOf(e, rs),
	}
}

// endState resolves the edge's evidence at index (0 up, 1 down). A
// missing row — a hand-corrupted store — reads "unresolved", the
// state that says "not checkable", not "the source changed".
func endState(e Edge, idx int, res resolve.Resolver) string {
	if idx >= len(e.Evidence) {
		return string(resolve.Unresolved)
	}
	return string(res.Resolve(e.Evidence[idx]))
}

// trackedIn reports whether rel is a tracked file of the repo other,
// the way the template mapping checks the copy exists before it
// points at it: the repo must be in the registry (its checkout
// recorded) and the file in its index.
func trackedIn(rs map[string]repos.Repo, other, rel string) bool {
	re, ok := rs[other]
	if !ok {
		return false
	}
	return tracked(re.Path, rel)
}

// inheritedOf returns the ARG/ENV lines of the up Dockerfile for an
// image or template hop — the settings the consumer inherits — as
// "file:line: text", cleaned through secrets.Clean: memorAI quotes,
// agents don't. The file is UpVia (the Dockerfile the compose
// service builds) when set, else Up.Path; a file that cannot be read
// yields nil, and the end states carry the flag.
func inheritedOf(e Edge, rs map[string]repos.Repo) []string {
	if e.Relation != "image" && e.Relation != "template" {
		return nil
	}
	file := e.UpVia
	if file == "" {
		file = e.Up.Path
	}
	if file == "" {
		return nil
	}
	re, ok := rs[e.Up.Repo]
	if !ok {
		return nil
	}
	lines, err := readImageFile(re.Path, file)
	if err != nil {
		return nil
	}
	var out []string
	for n, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if w := strings.ToLower(fields[0]); w == "arg" || w == "env" {
			clean, _ := secrets.Clean(line)
			out = append(out, fmt.Sprintf("%s:%d: %s", file, n+1, clean))
		}
	}
	return out
}

// Render is the text the CLI and the MCP tool return: the target,
// then the hops each way (depth, both ends by logical repo name, the
// relation, the other repo's role on a cross-repo hop, each end's
// state when it is not ok, and the inherited lines under the hop),
// then the unknown boundaries. An empty section reads "(none)" —
// the answer is never empty, and "unknown" is never "no impact".
func (im Impact) Render(rs map[string]repos.Repo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "impact of %s:\n", im.Target.String(rs))
	renderHops(&b, "downstream", im.Downstream, rs)
	renderHops(&b, "upstream", im.Upstream, rs)
	b.WriteString("unknown:\n")
	if len(im.Unknown) == 0 {
		b.WriteString("  (none)\n")
	} else {
		for _, u := range im.Unknown {
			fmt.Fprintf(&b, "  %s\n", u)
		}
	}
	if len(im.Lessons) > 0 {
		b.WriteString("lessons:\n")
		for _, l := range im.Lessons {
			fmt.Fprintf(&b, "  %s\n", l)
		}
	}
	return b.String()
}

// renderHops writes one direction's section: "(none)" when the walk
// found nothing that way.
func renderHops(b *strings.Builder, title string, hops []Hop, rs map[string]repos.Repo) {
	fmt.Fprintf(b, "%s:\n", title)
	if len(hops) == 0 {
		b.WriteString("  (none)\n")
		return
	}
	for _, h := range hops {
		fmt.Fprintf(b, "  %d: %s -> %s (%s)", h.Depth, h.From.String(rs), h.To.String(rs), h.Edge.Relation)
		if h.To.Repo != h.From.Repo {
			if r, ok := rs[h.To.Repo]; ok {
				fmt.Fprintf(b, " [to: %s]", r.Role)
			}
		}
		if h.UpState != string(resolve.OK) {
			fmt.Fprintf(b, " up %s", stateText(h.Edge, 0, h.UpState))
		}
		if h.DownState != string(resolve.OK) {
			fmt.Fprintf(b, " down %s", stateText(h.Edge, 1, h.DownState))
		}
		b.WriteString("\n")
		for _, l := range h.Inherited {
			fmt.Fprintf(b, "    inherits: %s\n", l)
		}
	}
}

// stateText is the render's flag for one end's state: stale names the
// date the evidence was last observed (the edge's valid_from when the
// store lost it) so the agent knows what to re-check; unresolved says
// the repo was not found. Any other state (source-gone) is shown as
// is.
func stateText(e Edge, idx int, state string) string {
	switch state {
	case string(resolve.Stale):
		date := e.ValidFrom
		if idx < len(e.Evidence) && e.Evidence[idx].ObservedAt != "" {
			date = e.Evidence[idx].ObservedAt
		}
		return "stale: evidence changed since " + date + ", re-check"
	case string(resolve.Unresolved):
		return "unresolved: repo not found"
	default:
		return state
	}
}

// ParseImpactTarget resolves the impact's target in the three forms
// the CLI and the MCP tool accept: an end in the <repo>: form (a
// colon anywhere), a tracked repo name (or full identity, or a
// unique id prefix) for the whole repo, and a path — optionally with
// #SETTING — in the checkout at dir (its repo's identity, with the
// home's config repo_names). A path need not be tracked: an unlisted
// file is a valid target, and its answer is the unknown line. An
// absolute path, or one that escapes the checkout, is refused.
func ParseImpactTarget(s, dir string, names map[string]string, rs map[string]repos.Repo) (End, error) {
	if strings.Contains(s, ":") {
		return ParseEnd(s, rs)
	}
	if r, err := ResolveRepo(s, rs); err == nil {
		return End{Repo: r.ID}, nil
	}
	id, err := repos.Identity(dir, names)
	if err != nil {
		return End{}, fmt.Errorf("memorai: impact target %q is not a tracked repo and %s is not in a repo: %v", s, dir, err)
	}
	pathPart, setting, _ := strings.Cut(s, "#")
	pathPart = strings.TrimSpace(pathPart)
	if pathPart == "" || pathPart == "." {
		return End{Repo: id}, nil
	}
	if filepath.IsAbs(pathPart) {
		return End{}, fmt.Errorf("memorai: impact path %q is absolute; use a path in the current checkout or the <repo>: form", pathPart)
	}
	cleaned := filepath.Clean(pathPart)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return End{}, fmt.Errorf("memorai: impact path %q escapes the checkout", pathPart)
	}
	return End{Repo: id, Path: cleaned, Setting: setting}, nil
}
