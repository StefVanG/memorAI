// impact (phase 5, task 4, design §5): what a change to a target
// touches, computed at read time by walking the verified edges from
// it — twice, once per direction. A node is a (repo, path) pair. The
// downstream walk follows only edges leaving a node downstream (its
// up end is the node, or — for an image edge — the Dockerfile its
// compose service builds, UpVia, is the node; a whole-repo template
// edge whose up repo is the node's repo maps the node to the same
// path in the down repo when tracked there). The upstream walk
// follows only edges whose down end is the node (a whole-repo
// template edge whose down repo is the node's repo maps the node to
// the same path in the up repo; arriving across an image edge goes to
// the Dockerfile the producing service builds, UpVia, so the walk
// reaches the settings the image inherits).
//
// Each walk is breadth-first, each node expanded once, depth <= 8,
// with its own visited set — the target in both — and a node reached
// by one walk is never expanded by the other: a node reached upstream
// is not then walked downstream, so a change in a repo does not list
// its siblings (the other copies of its template). Every verified
// edge that leaves an expanded node in the walk's direction is
// emitted as a hop, once per edge — also when its destination was
// already reached at a smaller depth, so the other side of a diamond
// (base -> site and base -> svc -> site) still shows: the edge is a
// dependency the change carries, not a repeat of a reach — and
// parallel edges between the same files (a template, a setting, an
// image) all show, the precise ones not hidden behind the
// first-seen. No edge is emitted twice in one walk (an image edge
// leaves both its compose file and its UpVia Dockerfile). A hop is
// not emitted when its destination is the target, or was reached by
// the other walk. The walks run one after the other, downstream
// first, so the second suppresses its hops into the first's nodes: a
// two-node cycle shows its forward edge, not the back one. The
// target's setting narrows only the first hop to edges whose leaving
// end carries that setting or none; later hops go by file.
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
	"sort"
	"strings"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/records"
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

// Impact is the rendered answer for one target: the hops both ways,
// the unknown boundaries and the lessons about the files at hand.
// Unknown holds "no known edges: unknown, not 'no impact'" when
// nothing is reachable, plus one "proposed, not followed: ..." line
// per open proposal touching a reached node. Lessons holds one
// rendered line per current lesson that matches a node of either
// walk (task 5): the target plus every node reached, matched by the
// lesson's subjects (setting-aware) or by its repo_file / repo_commit
// evidence.
type Impact struct {
	Target     End
	Downstream []Hop
	Upstream   []Hop
	Unknown    []string
	Lessons    []string
}

// ImpactOf walks the verified edges of d from target, twice — the
// downstream walk (what a change to target affects) and the upstream
// walk (what it inherits), each pure in its direction; the file
// comment says when a hop is emitted and when not. rs names the repos
// (the render shows their logical names, never the 40-hex identity),
// res resolves the state of every end it passes, and open holds the
// open edge proposals — listed as unknown boundaries when they touch
// a reached node, never followed (only verified edges are walked,
// design §4).
func ImpactOf(d *db.DB, rs map[string]repos.Repo, res resolve.Resolver, target End, open []Edge) (Impact, error) {
	es, err := Current(d)
	if err != nil {
		return Impact{}, err
	}
	im := Impact{Target: target}
	targetKey := nodeKey(target.Repo, target.Path)
	// The walks run one after the other, downstream first: the
	// second walk sees the first's reached nodes and suppresses the
	// hops into them (a cycle's back-edge the other way).
	downHops, downVisited := walkDirection(es, rs, res, target, true, map[string]bool{targetKey: true})
	im.Downstream = downHops
	upOther := map[string]bool{targetKey: true}
	for k := range downVisited {
		upOther[k] = true
	}
	upHops, upVisited := walkDirection(es, rs, res, target, false, upOther)
	im.Upstream = upHops
	if len(im.Downstream) == 0 && len(im.Upstream) == 0 {
		// A missing edge is unknown, never "no impact" (design §4).
		im.Unknown = append(im.Unknown, "no known edges: unknown, not 'no impact'")
	}
	for _, o := range open {
		upKey := nodeKey(o.Up.Repo, o.Up.Path)
		downKey := nodeKey(o.Down.Repo, o.Down.Path)
		if downVisited[upKey] || downVisited[downKey] || upVisited[upKey] || upVisited[downKey] {
			im.Unknown = append(im.Unknown,
				fmt.Sprintf("proposed, not followed: %s -> %s (%s)", o.Up.String(rs), o.Down.String(rs), o.Relation))
		}
	}
	lessons, err := lessonsFor(d, rs, res, im)
	if err != nil {
		return Impact{}, err
	}
	im.Lessons = lessons
	return im, nil
}

// impactNode is one node the impact's walks can be about, for the
// lesson matching: the target and every node of either walk, keyed
// by (repo, path), with its setting context — the settings a lesson
// subject may match on this node. The target's context is its own
// setting, or the whole file when it names none; a node reached by a
// hop gets, per arriving hop, the setting on its arriving end (a
// setting hop), the context of the node the hop left (a template
// hop — the copy follows its template's settings), or nothing (an
// image hop — the inherited values are shown as Inherited lines, not
// named settings).
type impactNode struct {
	repo     string
	path     string
	whole    bool // the context is the whole file
	settings map[string]bool
}

// nodesOf collects the nodes a lesson can match for im: the target
// first (with its context), then every node of both walks, merged by
// (repo, path), with the contexts grown per arriving hop. A
// template hop's carry can itself grow from a deeper hop, so the
// propagation runs to a fixed point — contexts only ever grow, so it
// terminates.
func nodesOf(im Impact) []impactNode {
	var nodes []impactNode
	byKey := map[string]int{}
	get := func(repo, path string) int {
		k := nodeKey(repo, path)
		if i, ok := byKey[k]; ok {
			return i
		}
		byKey[k] = len(nodes)
		nodes = append(nodes, impactNode{repo: repo, path: path, settings: map[string]bool{}})
		return len(nodes) - 1
	}
	t := get(im.Target.Repo, im.Target.Path)
	if im.Target.Setting != "" {
		nodes[t].settings[im.Target.Setting] = true
	} else {
		nodes[t].whole = true
	}
	type hopCtx struct {
		from, to          int
		relation, setting string
	}
	var hops []hopCtx
	for _, list := range [][]Hop{im.Downstream, im.Upstream} {
		for _, h := range list {
			hops = append(hops, hopCtx{
				from:     get(h.From.Repo, h.From.Path),
				to:       get(h.To.Repo, h.To.Path),
				relation: h.Edge.Relation,
				setting:  h.To.Setting,
			})
		}
	}
	for changed := true; changed; {
		changed = false
		for _, hp := range hops {
			to := &nodes[hp.to]
			switch hp.relation {
			case "setting":
				if hp.setting != "" && !to.settings[hp.setting] {
					to.settings[hp.setting] = true
					changed = true
				}
			case "template":
				from := nodes[hp.from]
				if from.whole && !to.whole {
					to.whole = true
					changed = true
				}
				for s := range from.settings {
					if !to.settings[s] {
						to.settings[s] = true
						changed = true
					}
				}
			}
		}
	}
	return nodes
}

// lessonsFor renders the current lessons that match a node of im's
// walks: the current lessons of kind lesson whose scope is global or
// one of the repos the walks reached (one scope per reached repo),
// in the order records.Current returns (kind, key, scope), one
// rendered line each.
func lessonsFor(d *db.DB, rs map[string]repos.Repo, res resolve.Resolver, im Impact) ([]string, error) {
	nodes := nodesOf(im)
	seen := map[string]bool{}
	var ids []string
	for _, n := range nodes {
		if !seen[n.repo] {
			seen[n.repo] = true
			ids = append(ids, n.repo)
		}
	}
	sort.Strings(ids)
	scopes := append([]string{"global"}, make([]string, 0, len(ids))...)
	for _, id := range ids {
		scopes = append(scopes, "repo:"+id)
	}
	recs, err := records.Current(d, "lesson", scopes)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range recs {
		if lessonMatches(r, nodes) {
			out = append(out, lessonLine(r, rs, res))
		}
	}
	return out, nil
}

// lessonMatches reports whether the stored lesson r is about any of
// the impact's nodes. A subject matches the node with its repo and
// path: a subject without a setting matches the node, a subject with
// a setting S matches when the node's context is the whole file or
// contains S (the node's context: the target's own setting or the
// whole file; a hop's arriving setting, or the context of the node a
// template hop left, on a reached node). A whole-repo subject
// (<repo-id>:) matches every node of its repo. A repo_file evidence
// row matches a node of its repo and path; a repo_commit one matches
// every node of its repo (a lesson mined from a revert carries only
// those).
func lessonMatches(r records.Record, nodes []impactNode) bool {
	for _, s := range r.Subjects {
		repoPart, rest, ok := strings.Cut(s, ":")
		if !ok {
			continue
		}
		if rest == "" {
			for _, n := range nodes {
				if n.repo == repoPart {
					return true
				}
			}
			continue
		}
		pathPart, setting, _ := strings.Cut(rest, "#")
		for _, n := range nodes {
			if n.repo == repoPart && n.path == pathPart && subjectHits(setting, n) {
				return true
			}
		}
	}
	for _, ev := range r.Evidence {
		if ev.RepoID == "" {
			continue
		}
		switch ev.Kind {
		case "repo_file":
			for _, n := range nodes {
				if n.repo == ev.RepoID && n.path == ev.RelPath {
					return true
				}
			}
		case "repo_commit":
			for _, n := range nodes {
				if n.repo == ev.RepoID {
					return true
				}
			}
		}
	}
	return false
}

// subjectHits applies the per-node setting context to one subject
// of a node: a subject without a setting matches the node; one with
// a setting S matches when the node's context is the whole file or
// contains S.
func subjectHits(setting string, n impactNode) bool {
	if setting == "" {
		return true
	}
	return n.whole || n.settings[setting]
}

// lessonLine renders one matched lesson the way the brief's template
// reads: "lesson <key>: <tried> → <outcome>; why: <reason>;
// conditions: <conditions>; evidence: <summary>[ (<state>)]". The
// reason falls back to "not recorded" (never invented, design §4);
// the conditions part appears only when the lesson has any. The
// evidence is the first repo-bound row (repo_file or repo_commit —
// what the match was about), else the first row; its summary is
// rendered with the repos' logical names, never the 40-hex identity,
// and its resolved state is printed only when it is not ok — the
// default, the way recall prints evidence states.
func lessonLine(r records.Record, rs map[string]repos.Repo, res resolve.Resolver) string {
	evIdx := 0
	for i, e := range r.Evidence {
		if e.RepoID != "" {
			evIdx = i
			break
		}
	}
	ev := r.Evidence[evIdx]
	why := r.Reason
	if why == "" {
		why = "not recorded"
	}
	line := fmt.Sprintf("lesson %s: %s → %s; why: %s", r.Key, oneLine(r.Text), oneLine(r.Outcome), oneLine(why))
	if r.Conditions != "" {
		line += "; conditions: " + oneLine(r.Conditions)
	}
	line += "; evidence: " + oneLine(namedSummary(ev.Summary, rs))
	if st := res.Resolve(ev); st != resolve.OK {
		line += " (" + string(st) + ")"
	}
	return line
}

// oneLine folds a stored string to one line: the whitespace runs to
// single spaces — the render is a line per lesson, and the stored
// text must not break it.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// namedSummary renders a stored summary with the repos' logical
// names instead of their 40-hex identities, wherever the summary
// quotes an id: the longest identities are replaced first, so a
// whole id is never replaced piecewise inside a longer one.
func namedSummary(text string, rs map[string]repos.Repo) string {
	type pair struct{ id, name string }
	var pairs []pair
	for id, r := range rs {
		if r.Name != "" && r.Name != id {
			pairs = append(pairs, pair{id, r.Name})
		}
	}
	sort.Slice(pairs, func(i, j int) bool { return len(pairs[i].id) > len(pairs[j].id) })
	for _, p := range pairs {
		text = strings.ReplaceAll(text, p.id, p.name)
	}
	return text
}

// walkDirection runs one walk of the verified edges es from target in
// one direction: breadth-first, each node expanded once, depth <=
// maxImpactDepth. other holds the nodes the other walk reached — a
// hop into one is not emitted, and the node is never expanded here
// (a node reached by one walk is never expanded by the other). Every
// edge that leaves an expanded node in this direction is emitted as a
// hop, once per edge — also when its destination was already reached
// at a smaller depth, the other side of a diamond; a hop is not
// emitted when its destination is the target, or was reached by the
// other walk. It returns the hops and the walk's reached nodes (the
// target among them).
func walkDirection(es []Edge, rs map[string]repos.Repo, res resolve.Resolver, target End, downstream bool, other map[string]bool) ([]Hop, map[string]bool) {
	targetKey := nodeKey(target.Repo, target.Path)
	depth := map[string]int{targetKey: 0}
	emitted := map[string]bool{}
	type step struct {
		from  End
		depth int
	}
	queue := []step{{from: target, depth: 0}}
	var hops []Hop
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if s.depth >= maxImpactDepth {
			continue
		}
		for _, e := range es {
			to, ok := leaves(e, s.from, downstream, rs)
			if !ok || !firstHopOK(target, s.depth, leavingSetting(e, downstream)) {
				continue
			}
			k := nodeKey(to.Repo, to.Path)
			if k == targetKey {
				continue // the destination is the target: a cycle closing
			}
			// The destination may already be reached at a smaller
			// depth (the other side of a diamond): the edge is
			// emitted anyway — every verified edge the walk's nodes
			// carry is in the answer.
			_, seen := depth[k]
			if other[k] {
				continue // reached by the other walk: claimed once
			}
			if emitted[e.Key()] {
				continue // the edge already left another node of this walk
			}
			emitted[e.Key()] = true
			hops = append(hops, hop(e, s.from, to, s.depth+1, rs, res))
			if !seen {
				depth[k] = s.depth + 1
				queue = append(queue, step{from: End{Repo: to.Repo, Path: to.Path}, depth: s.depth + 1})
			}
		}
	}
	visited := make(map[string]bool, len(depth))
	for k := range depth {
		visited[k] = true
	}
	return hops, visited
}

// leaves reports whether the verified edge e leaves the node from in
// the walk's direction, and the end the hop points at. Downstream the
// edge leaves when its up end is the node, or — for an image edge —
// the Dockerfile its compose service builds (UpVia) is the node; the
// hop arrives at the down end. Upstream the edge leaves when its down
// end is the node; the hop arrives at the up end — or, for an image
// edge, at the Dockerfile the producing service builds (UpVia), so
// the walk reaches the settings the image inherits. A file of a
// whole-repo template edge maps to the same path in the other repo
// (the copy's line 1) when it is tracked there, in the walk's
// direction; a repo node matches any end in its repo.
func leaves(e Edge, from End, downstream bool, rs map[string]repos.Repo) (End, bool) {
	leaving, arriving := e.Up, e.Down
	if !downstream {
		leaving, arriving = e.Down, e.Up
		if e.Relation == "image" && e.UpVia != "" {
			arriving = End{Repo: e.Up.Repo, Path: e.UpVia}
		}
	}
	if from.Path == "" {
		// The whole repo: the edge leaves when its leaving end is
		// any end in the repo.
		if leaving.Repo != from.Repo {
			return End{}, false
		}
		return arriving, true
	}
	if e.Relation == "template" && e.Up.Path == "" && e.Down.Path == "" {
		// A file of a whole-repo template edge: the copy at the
		// same path in the other repo, when tracked there.
		switch {
		case downstream && e.Up.Repo == from.Repo && trackedIn(rs, e.Down.Repo, from.Path):
			return End{Repo: e.Down.Repo, Path: from.Path, Line: 1}, true
		case !downstream && e.Down.Repo == from.Repo && trackedIn(rs, e.Up.Repo, from.Path):
			return End{Repo: e.Up.Repo, Path: from.Path, Line: 1}, true
		}
		return End{}, false
	}
	if leaving.Repo == from.Repo && leaving.Path == from.Path {
		return arriving, true
	}
	// The UpVia join, downstream only: the image edge also leaves
	// from the Dockerfile the producing service builds.
	if downstream && e.UpVia != "" && e.Up.Repo == from.Repo && e.UpVia == from.Path {
		return e.Down, true
	}
	return End{}, false
}

// leavingSetting is the setting of the end the edge leaves the node
// from in the walk's direction — the first hop's narrowing is
// checked against it, not the other end.
func leavingSetting(e Edge, downstream bool) string {
	if downstream {
		return e.Up.Setting
	}
	return e.Down.Setting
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

// Render is the text the CLI and the MCP tool return: the target
// (a whole-repo target with exactly one colon: impact of a:), then
// the hops each way (depth, both ends by logical repo name, the
// relation, the other repo's role on a cross-repo hop — printed only
// when it is known, an unknown role is not a fact — each end's state
// when it is not ok, and the inherited lines under the hop), then the
// unknown boundaries. An empty section reads "(none)" — the answer is
// never empty, and "unknown" is never "no impact".
func (im Impact) Render(rs map[string]repos.Repo) string {
	var b strings.Builder
	target := im.Target.String(rs)
	if !strings.HasSuffix(target, ":") {
		target += ":"
	}
	fmt.Fprintf(&b, "impact of %s\n", target)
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
			// The destination repo's role, only when it is known:
			// "unknown" is the default, not a fact worth printing.
			if r, ok := rs[h.To.Repo]; ok && r.Role != "unknown" {
				fmt.Fprintf(b, " [role: %s]", r.Role)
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

// CanonicalSubject canonicalizes a record subject in the ParseEnd
// form to the stored form: <full-repo-id>:<path>[#SETTING] (a
// whole-repo subject is <full-repo-id>:). The repo resolves like an
// end (full identity, name, 8-hex prefix), the line the subject was
// named with is dropped, the path is repo-relative and cleaned, and
// the file must be tracked in the repo's index — a subject names a
// file the record is about, never a file that merely was. An unknown
// repo is ParseEnd's error; an untracked file is an error naming the
// path and the repo's logical name. Exported so the CLI and the MCP
// tool store subjects only in the form records keeps (design §5).
func CanonicalSubject(s string, rs map[string]repos.Repo) (string, error) {
	e, err := ParseEnd(s, rs)
	if err != nil {
		return "", err
	}
	if e.Path == "" {
		return e.Repo + ":", nil
	}
	if !trackedIn(rs, e.Repo, e.Path) {
		re := rs[e.Repo]
		name := re.ID
		if re.Name != "" {
			name = re.Name
		}
		return "", fmt.Errorf("memorai: %s is not a tracked file of repo %s", e.Path, name)
	}
	out := e.Repo + ":" + e.Path
	if e.Setting != "" {
		out += "#" + e.Setting
	}
	return out, nil
}
