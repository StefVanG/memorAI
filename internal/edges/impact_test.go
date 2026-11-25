// impact (phase 5, task 4, design §5): what a change to a target
// touches, computed at read time by walking the verified edges from
// it — downstream (what it affects) and upstream (what it inherits)
// — breadth-first, each node once, depth <= 8. The walk carries the
// files and lines the edges quote, the inherited ARG/ENV settings of
// image and template hops, the resolved state of every end (a
// followed edge is never silently trusted), and the unknown
// boundaries: an open proposal touching a reached node is listed and
// never traversed, and a target nothing is connected to answers "no
// known edges: unknown, not 'no impact'" (a missing edge is
// unknown, never "no impact"). Temp git repos in t.TempDir,
// synthetic data only.
package edges_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/resolve"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// impactFixture is the chain of the design test 3: the host's
// web.env sets BASE_TAG in the image's Dockerfile (a user-stated
// setting edge); the image repo produces reg.example/base through a
// compose service that builds its Dockerfile (the image: line is
// line 4, UpVia the Dockerfile); svc-a and svc-b build from that
// base; svc-a produces reg.example/svc-a which site runs. The image
// edges come from Candidates on the fixture files, stored verified
// (their proposal and approval are tasks 2-3's job; the walk needs
// the verified edges). It returns the repo ids by fixture name.
func impactFixture(t *testing.T, d *db.DB) map[string]string {
	t.Helper()
	root := t.TempDir()
	mk := func(dirName, name, role string, files map[string]string) string {
		t.Helper()
		id := addRepo(t, d, root, dirName, name, files)
		if err := repos.SetRole(d, "test", filepath.Join(root, dirName), role); err != nil {
			t.Fatalf("SetRole %s: %v", name, err)
		}
		return id
	}
	ids := map[string]string{
		"host": mk("host", "host", "host-config", map[string]string{
			"hosts/web.env": "BASE_TAG=2026.11\n",
		}),
		"image": mk("image", "image", "image", map[string]string{
			"Dockerfile":   "ARG BASE=1.2\nARG BASE_TAG=2026.11\nFROM ${BASE}:${BASE_TAG}\nRUN echo base\n",
			"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
		}),
		"svca": mk("svca", "svc-a", "service", map[string]string{
			"Dockerfile":   "FROM reg.example/base:1.2\nRUN echo a\n",
			"compose.yaml": "services:\n  svca:\n    build: .\n    image: reg.example/svc-a\n",
		}),
		"svcb": mk("svcb", "svc-b", "service", map[string]string{
			"Dockerfile": "FROM reg.example/base:1.2\n",
		}),
		"site": mk("site", "site", "site", map[string]string{
			"compose.yaml": "services:\n  site:\n    image: reg.example/svc-a:latest\n",
		}),
	}
	rs := loadRS(t, d)
	// The user's stated setting edge: the host's BASE_TAG is where
	// the image's tag comes from.
	if _, err := addEnds(t, d, rs, "host:hosts/web.env#BASE_TAG", "image:Dockerfile#BASE_TAG", "setting", "the image's tag comes from the host config"); err != nil {
		t.Fatalf("setting edge: %v", err)
	}
	// The parser's image edges on the fixture files, stored
	// verified: image->svc-a and image->svc-b (both UpVia the
	// image's Dockerfile) and svc-a->site (UpVia svc-a's Dockerfile).
	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("candidates = %d (%+v), want 3 (image->svc-a, image->svc-b, svc-a->site)", len(cands), cands)
	}
	// Stored in a deterministic order (the parser's own order is by
	// root commit, random per fixture): the row order is the walk's
	// hop order, so the tests' expectations stay stable.
	sort.Slice(cands, func(i, j int) bool {
		n := func(e edges.End) string {
			if r, ok := rs[e.Repo]; ok {
				return r.Name + e.Path
			}
			return e.Repo + e.Path
		}
		return n(cands[i].Up)+n(cands[i].Down) < n(cands[j].Up)+n(cands[j].Down)
	})
	for i := range cands {
		// The class the deterministic parser earns on approval
		// (review.ProposeEdgeTx sets the same one).
		cands[i].SourceClass = "S2"
		if _, err := edges.Add(d, rs, "user", cands[i], now); err != nil {
			t.Fatalf("Add candidate %d: %v", i, err)
		}
	}
	return ids
}

// freshResolver builds a resolver over the current registry, the way
// the CLI and the MCP server do (their home is a temp dir with no
// history roots: no sessions).
func freshResolver(t *testing.T, d *db.DB) resolve.Resolver {
	t.Helper()
	rs, err := repos.Load(d)
	if err != nil {
		t.Fatalf("repos.Load: %v", err)
	}
	return resolve.Resolver{Repos: rs, Sessions: resolve.SessionIndex{}, Home: t.TempDir()}
}

// TestImpactDownstream: the impact of the host's BASE_TAG walks the
// verified edges downstream — the image's Dockerfile (depth 1, the
// setting edge), svc-a's and svc-b's Dockerfiles (depth 2, the
// parser's image edges, reached through the UpVia join with the
// image's Dockerfile) and the site (depth 3) — each hop with its
// file and line: a host change lists image, services and sites
// (design test 3). The target's setting narrows the first hop: a
// setting no edge's up end carries follows nothing.
func TestImpactDownstream(t *testing.T) {
	d := newDB(t)
	ids := impactFixture(t, d)
	res := freshResolver(t, d)
	rs := loadRS(t, d)
	target, err := edges.ParseEnd("host:hosts/web.env#BASE_TAG", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Upstream) != 0 {
		t.Fatalf("upstream = %+v, want none (the host's setting is a source)", im.Upstream)
	}
	if len(im.Downstream) != 4 {
		t.Fatalf("downstream = %d hops, want 4:\n%+v", len(im.Downstream), im.Downstream)
	}
	want := []struct {
		repo, path  string
		line, depth int
	}{
		{ids["image"], "Dockerfile", 2, 1},
		{ids["svca"], "Dockerfile", 1, 2},
		{ids["svcb"], "Dockerfile", 1, 2},
		{ids["site"], "compose.yaml", 3, 3},
	}
	for i, w := range want {
		h := im.Downstream[i]
		if h.To.Repo != w.repo || h.To.Path != w.path || h.To.Line != w.line || h.Depth != w.depth {
			t.Fatalf("downstream hop %d = %s %s:%d depth %d, want %s %s:%d depth %d",
				i, h.To.Repo, h.To.Path, h.To.Line, h.Depth, w.repo, w.path, w.line, w.depth)
		}
	}
	// The first hop is the setting edge, from the target itself
	// (its setting carried).
	h0 := im.Downstream[0]
	if h0.From.Repo != ids["host"] || h0.From.Path != "hosts/web.env" || h0.From.Setting != "BASE_TAG" {
		t.Fatalf("first hop from = %+v, want the target host:hosts/web.env#BASE_TAG", h0.From)
	}
	if h0.Edge.Relation != "setting" || h0.Edge.Down.Setting != "BASE_TAG" {
		t.Fatalf("first hop edge = %+v, want the setting edge", h0.Edge)
	}
	// The image hops leave the image's Dockerfile (the UpVia join),
	// not the compose file.
	for _, i := range []int{1, 2} {
		h := im.Downstream[i]
		if h.From.Repo != ids["image"] || h.From.Path != "Dockerfile" {
			t.Fatalf("hop %d from = %+v, want image:Dockerfile (the UpVia join)", i, h.From)
		}
		if h.Edge.Relation != "image" || h.Edge.UpVia != "Dockerfile" || h.Edge.Up.Path != "compose.yaml" || h.Edge.Up.Line != 4 {
			t.Fatalf("hop %d edge = %+v, want the image edge (up compose.yaml:4, via Dockerfile)", i, h.Edge)
		}
	}
	// The target's setting narrows the first hop: a setting no edge's
	// up end carries follows nothing — and the answer is the unknown
	// line, not an empty one.
	narrowed := edges.End{Repo: ids["host"], Path: "hosts/web.env", Setting: "OTHER"}
	im2, err := edges.ImpactOf(d, rs, res, narrowed, nil)
	if err != nil {
		t.Fatalf("ImpactOf (narrowed): %v", err)
	}
	if len(im2.Downstream) != 0 || len(im2.Upstream) != 0 {
		t.Fatalf("impact of the unmatched setting = %+v, want no hops", im2)
	}
	if len(im2.Unknown) != 1 || im2.Unknown[0] != "no known edges: unknown, not 'no impact'" {
		t.Fatalf("narrowed unknown = %v, want the no-known-edges line", im2.Unknown)
	}
}

// TestImpactUpstreamInherits: the impact of svc-a's Dockerfile walks
// the verified edges upstream — the image's Dockerfile (depth 1: the
// image edge's down end is this file, and the walk arrives at the
// Dockerfile the producing service builds, the UpVia), with the
// image's ARG lines as the settings the consumer inherits, then the
// host's web.env (depth 2, the setting edge): a service change lists
// what it inherits (design test 3). Downstream the same target
// reaches only the site (depth 1): svc-b is a sibling of svc-a
// through the shared base image, not a downstream of it.
func TestImpactUpstreamInherits(t *testing.T) {
	d := newDB(t)
	ids := impactFixture(t, d)
	res := freshResolver(t, d)
	rs := loadRS(t, d)
	target, err := edges.ParseEnd("svc-a:Dockerfile", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Upstream) != 2 {
		t.Fatalf("upstream = %d hops, want 2:\n%+v", len(im.Upstream), im.Upstream)
	}
	h0 := im.Upstream[0]
	if h0.From.Repo != ids["svca"] || h0.From.Path != "Dockerfile" {
		t.Fatalf("first upstream hop from = %+v, want the target svc-a:Dockerfile", h0.From)
	}
	if h0.To.Repo != ids["image"] || h0.To.Path != "Dockerfile" || h0.Depth != 1 {
		t.Fatalf("first upstream hop to = %+v depth %d, want image:Dockerfile depth 1 (the UpVia)", h0.To, h0.Depth)
	}
	if h0.Edge.Relation != "image" {
		t.Fatalf("first upstream hop edge = %+v, want the image edge", h0.Edge)
	}
	if len(h0.Inherited) != 2 || h0.Inherited[0] != "Dockerfile:1: ARG BASE=1.2" || h0.Inherited[1] != "Dockerfile:2: ARG BASE_TAG=2026.11" {
		t.Fatalf("inherited = %v, want the image's ARG lines cleaned", h0.Inherited)
	}
	h1 := im.Upstream[1]
	if h1.To.Repo != ids["host"] || h1.To.Path != "hosts/web.env" || h1.To.Setting != "BASE_TAG" || h1.To.Line != 1 || h1.Depth != 2 {
		t.Fatalf("second upstream hop to = %+v depth %d, want host:hosts/web.env#BASE_TAG:1 depth 2", h1.To, h1.Depth)
	}
	if h1.Edge.Relation != "setting" {
		t.Fatalf("second upstream hop edge = %+v, want the setting edge", h1.Edge)
	}
	// Downstream the same target reaches only the site (depth 1):
	// svc-b is a sibling of svc-a — both build from the same base
	// image — so a change in svc-a's Dockerfile does not affect
	// svc-b. A node reached upstream (the image's Dockerfile) is
	// never expanded downstream, so the walk does not hop from the
	// base back down to the sibling.
	if len(im.Downstream) != 1 {
		t.Fatalf("downstream = %d hops, want 1 (only the site):\n%+v", len(im.Downstream), im.Downstream)
	}
	if im.Downstream[0].To.Repo != ids["site"] || im.Downstream[0].To.Path != "compose.yaml" || im.Downstream[0].To.Line != 3 || im.Downstream[0].Depth != 1 {
		t.Fatalf("downstream hop 0 = %+v depth %d, want site:compose.yaml:3 depth 1", im.Downstream[0].To, im.Downstream[0].Depth)
	}
}

// TestImpactTemplateSamePath: a whole-repo template edge maps a file
// target to the same path in the other repo, when it is tracked
// there (the copy's line 1) — downstream from the template, upstream
// from the copy — and maps nothing for a path the other repo does
// not track: nothing is reachable, and the answer is the unknown
// line, not an empty one.
func TestImpactTemplateSamePath(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idT := addRepo(t, d, root, "tmpl", "tmpl", map[string]string{
		".docker/site/Dockerfile": "FROM golang:1.24\nCOPY . /app/\n",
	})
	idS := addRepo(t, d, root, "site2", "site2", map[string]string{
		".docker/site/Dockerfile": "FROM golang:1.24\nCOPY . /app/\n",
		"notes.md":                "a site\n",
	})
	rs := loadRS(t, d)
	if _, err := addEnds(t, d, rs, "tmpl:", "site2:", "template", "site2 copies the starter template and should follow it"); err != nil {
		t.Fatalf("template edge: %v", err)
	}
	res := freshResolver(t, d)

	target := edges.End{Repo: idT, Path: ".docker/site/Dockerfile"}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Downstream) != 1 {
		t.Fatalf("downstream = %d hops, want 1:\n%+v", len(im.Downstream), im.Downstream)
	}
	h := im.Downstream[0]
	if h.To.Repo != idS || h.To.Path != ".docker/site/Dockerfile" || h.To.Line != 1 || h.Depth != 1 {
		t.Fatalf("downstream hop to = %+v depth %d, want site2's same-path copy (line 1) depth 1", h.To, h.Depth)
	}
	if h.Edge.Relation != "template" {
		t.Fatalf("downstream hop edge = %+v, want the template edge", h.Edge)
	}

	target2 := edges.End{Repo: idS, Path: ".docker/site/Dockerfile"}
	im2, err := edges.ImpactOf(d, rs, res, target2, nil)
	if err != nil {
		t.Fatalf("ImpactOf (site2): %v", err)
	}
	if len(im2.Upstream) != 1 || im2.Upstream[0].To.Repo != idT || im2.Upstream[0].To.Path != ".docker/site/Dockerfile" || im2.Upstream[0].To.Line != 1 {
		t.Fatalf("upstream = %+v, want the template's same-path file (line 1)", im2.Upstream)
	}
	if len(im2.Downstream) != 0 {
		t.Fatalf("downstream = %+v, want none (the copy follows the template)", im2.Downstream)
	}

	// A path the other repo does not track: no mapping, nothing
	// reachable — the unknown line.
	target3 := edges.End{Repo: idT, Path: "README.md"}
	im3, err := edges.ImpactOf(d, rs, res, target3, nil)
	if err != nil {
		t.Fatalf("ImpactOf (README): %v", err)
	}
	if len(im3.Downstream) != 0 || len(im3.Upstream) != 0 {
		t.Fatalf("impact of the untracked path = %+v, want no hops", im3)
	}
	if len(im3.Unknown) != 1 || im3.Unknown[0] != "no known edges: unknown, not 'no impact'" {
		t.Fatalf("unknown = %v, want the no-known-edges line", im3.Unknown)
	}
}

// TestImpactUnknownBoundary: a target with no edges — a fresh repo
// of its own and an unlisted file of a repo that has edges —
// answers "no known edges: unknown, not 'no impact'", never an
// empty answer (Review Focus 1); an open proposal touching a
// reached node is listed as "proposed, not followed" and never
// traversed.
func TestImpactUnknownBoundary(t *testing.T) {
	d := newDB(t)
	impactFixture(t, d)

	// A fresh repo of its own: no known edges, said out loud.
	idFresh := addRepo(t, d, t.TempDir(), "fresh", "fresh", map[string]string{"Dockerfile": "FROM x\n"})
	rs := loadRS(t, d)
	res := freshResolver(t, d)
	im, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idFresh, Path: "Dockerfile"}, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Downstream) != 0 || len(im.Upstream) != 0 {
		t.Fatalf("impact of the fresh repo = %+v, want no hops", im)
	}
	if len(im.Unknown) != 1 || im.Unknown[0] != "no known edges: unknown, not 'no impact'" {
		t.Fatalf("unknown = %v, want exactly the no-known-edges line", im.Unknown)
	}

	// An open proposal touching svc-b (its down end) and the
	// image's Dockerfile (its up end, reached at depth 1 of the
	// host's impact): listed, and not followed.
	up, err := edges.ParseEnd("image:Dockerfile:2", rs)
	if err != nil {
		t.Fatalf("ParseEnd up: %v", err)
	}
	down, err := edges.ParseEnd("svc-b:Dockerfile:1", rs)
	if err != nil {
		t.Fatalf("ParseEnd down: %v", err)
	}
	if _, err := review.ProposeEdge(d, rs, store.Config{}, "executor", edges.Edge{
		Up: up, Down: down, Relation: "setting",
		Note: "the base tag reaches svc-b too", SourceClass: "S3",
	}, now); err != nil {
		t.Fatalf("ProposeEdge: %v", err)
	}
	open, err := review.OpenEdges(d)
	if err != nil {
		t.Fatalf("OpenEdges: %v", err)
	}
	if len(open) != 1 || open[0].Key() != (edges.Edge{Up: up, Down: down, Relation: "setting"}).Key() {
		t.Fatalf("OpenEdges = %+v, want the one open proposal", open)
	}
	target, err := edges.ParseEnd("host:hosts/web.env#BASE_TAG", rs)
	if err != nil {
		t.Fatalf("ParseEnd target: %v", err)
	}
	im2, err := edges.ImpactOf(d, rs, res, target, open)
	if err != nil {
		t.Fatalf("ImpactOf (open): %v", err)
	}
	if len(im2.Downstream) != 4 {
		t.Fatalf("downstream = %d hops with the open proposal, want still 4 (the proposal is not traversed):\n%+v", len(im2.Downstream), im2.Downstream)
	}
	var listed int
	for _, u := range im2.Unknown {
		if strings.HasPrefix(u, "proposed, not followed:") && strings.Contains(u, "svc-b") {
			listed++
		}
	}
	if listed != 1 {
		t.Fatalf("unknown = %v, want the open proposal touching svc-b listed once", im2.Unknown)
	}
	for _, h := range im2.Downstream {
		if h.Edge.Key() == open[0].Key() {
			t.Fatalf("hop %+v traverses the open proposal: only verified edges are followed", h)
		}
	}
}

// TestImpactCycle: verified edges A -> B -> A: the traversal
// terminates (breadth-first, each node once) — the cycle's node is
// claimed once, at depth 1, and nothing is followed around the cycle
// (Review Focus 2).
func TestImpactCycle(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// The files differ: two repos with the same content committed in
	// the same second share their root commit — and with it their
	// repo id, and Save keeps the first name stored.
	addRepo(t, d, root, "cyc-a", "cyc-a", map[string]string{"f.txt": "A=1\n"})
	idB := addRepo(t, d, root, "cyc-b", "cyc-b", map[string]string{"f.txt": "A=2\n"})
	rs := loadRS(t, d)
	if _, err := addEnds(t, d, rs, "cyc-a:f.txt#A", "cyc-b:f.txt#A", "setting", "b uses a's setting"); err != nil {
		t.Fatalf("first edge: %v", err)
	}
	if _, err := addEnds(t, d, rs, "cyc-b:f.txt#A", "cyc-a:f.txt#A", "setting", "a uses b's setting"); err != nil {
		t.Fatalf("second edge: %v", err)
	}
	res := freshResolver(t, d)
	target, err := edges.ParseEnd("cyc-a:f.txt#A", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v (the cycle must not loop)", err)
	}
	if len(im.Downstream) != 1 || len(im.Upstream) != 0 {
		t.Fatalf("cycle impact = %d downstream, %d upstream hops, want 1 and 0 (each node once: the back edge reaches the node the down edge claimed):\n%+v",
			len(im.Downstream), len(im.Upstream), im)
	}
	if im.Downstream[0].To.Repo != idB || im.Downstream[0].To.Path != "f.txt" || im.Downstream[0].Depth != 1 {
		t.Fatalf("cycle hop = %+v, want cyc-b:f.txt at depth 1", im.Downstream[0])
	}
	for _, h := range append(im.Downstream, im.Upstream...) {
		if h.Depth > 1 {
			t.Fatalf("hop %+v at depth %d: the cycle was followed around (each node is visited once)", h, h.Depth)
		}
	}
}

// TestImpactDiamond: base feeds svc and site directly, and svc feeds
// site — the walk of base reaches site at depth 1 and svc at depth
// 1, and the verified hop svc -> site still shows, at depth 2: every
// verified edge leaving an expanded node is in the answer, not only
// the edges that first reach a node (the other side of a diamond is
// a dependency the change carries, not a repeat of it).
func TestImpactDiamond(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	addRepo(t, d, root, "dm-base", "dm-base", map[string]string{
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
		"Dockerfile":   "FROM scratch\n",
	})
	idSvc := addRepo(t, d, root, "dm-svc", "dm-svc", map[string]string{
		"Dockerfile":   "FROM reg.example/base:1.2\n",
		"compose.yaml": "services:\n  svc:\n    build: .\n    image: reg.example/svc\n",
	})
	idSite := addRepo(t, d, root, "dm-site", "dm-site", map[string]string{
		"Dockerfile": "FROM reg.example/base:1.2\nFROM reg.example/svc:1.2\n",
	})
	rs := loadRS(t, d)
	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("candidates = %d (%+v), want 3 (base->svc, base->site, svc->site)", len(cands), cands)
	}
	for i := range cands {
		cands[i].SourceClass = "S2"
		if _, err := edges.Add(d, rs, "user", cands[i], now); err != nil {
			t.Fatalf("Add candidate %d: %v", i, err)
		}
	}
	res := freshResolver(t, d)

	target, err := edges.ParseEnd("dm-base:compose.yaml", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Downstream) != 3 {
		t.Fatalf("downstream = %d hops, want 3 (every edge the walk's nodes carry):\n%+v", len(im.Downstream), im.Downstream)
	}
	var diamond *edges.Hop
	for i := range im.Downstream {
		h := &im.Downstream[i]
		if h.From.Repo == idSvc && h.To.Repo == idSite {
			diamond = h
		}
	}
	if diamond == nil {
		t.Fatalf("the svc->site hop is missing (site was reached at a smaller depth, and the edge was dropped):\n%+v", im.Downstream)
	}
	if diamond.Depth != 2 {
		t.Fatalf("svc->site hop depth = %d, want 2", diamond.Depth)
	}
	if diamond.To.Line != 2 {
		t.Fatalf("svc->site hop to = %+v, want site's FROM reg.example/svc line (line 2)", diamond.To)
	}
	if len(im.Upstream) != 0 {
		t.Fatalf("upstream = %+v, want none (base is a source)", im.Upstream)
	}
}

// TestImpactFlagsEvidenceState: every hop carries the resolved state
// of both ends, and Render flags them. A fresh edge follows with ok
// states; the edge is still followed once its up file has changed
// (the flag is the point — the agent decides), flagged "stale:
// evidence changed since <valid_from>, re-check"; once the down repo
// is not in the registry the down end is "unresolved: repo not
// found" (Review Focus 4).
func TestImpactFlagsEvidenceState(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// st-b differs: same-second identical commits share their root
	// commit (the repo id) — Save would keep the first name.
	addRepo(t, d, root, "st-a", "st-a", map[string]string{"f.txt": "A=1\n"})
	idB := addRepo(t, d, root, "st-b", "st-b", map[string]string{"f.txt": "A=2\n"})
	rs := loadRS(t, d)
	stored, err := addEnds(t, d, rs, "st-a:f.txt#A", "st-b:f.txt#A", "setting", "b uses a's setting")
	if err != nil {
		t.Fatalf("addEnds: %v", err)
	}
	res := freshResolver(t, d)
	target, err := edges.ParseEnd("st-a:f.txt#A", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}

	// Fresh: both ends ok, nothing flagged in the render.
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Downstream) != 1 {
		t.Fatalf("downstream = %d hops, want 1:\n%+v", len(im.Downstream), im.Downstream)
	}
	if im.Downstream[0].UpState != "ok" || im.Downstream[0].DownState != "ok" {
		t.Fatalf("fresh hop states = %q/%q, want ok/ok", im.Downstream[0].UpState, im.Downstream[0].DownState)
	}
	if out := im.Render(rs); strings.Contains(out, "stale") || strings.Contains(out, "unresolved") {
		t.Fatalf("fresh render flags a state:\n%s", out)
	}

	// The up file changed since the quote: the edge is still
	// followed, flagged stale with the valid_from date.
	if err := os.WriteFile(filepath.Join(root, "st-a", "f.txt"), []byte("A=2\n"), 0o644); err != nil {
		t.Fatalf("rewrite f.txt: %v", err)
	}
	im2, err := edges.ImpactOf(d, rs, freshResolver(t, d), target, nil)
	if err != nil {
		t.Fatalf("ImpactOf (changed): %v", err)
	}
	if len(im2.Downstream) != 1 {
		t.Fatalf("downstream = %d hops after the change, want 1 (the flag is the point, not a rejection):\n%+v", len(im2.Downstream), im2.Downstream)
	}
	if im2.Downstream[0].UpState != "stale" {
		t.Fatalf("changed up state = %q, want stale", im2.Downstream[0].UpState)
	}
	wantFlag := "stale: evidence changed since " + stored.ValidFrom + ", re-check"
	if out := im2.Render(rs); !strings.Contains(out, wantFlag) {
		t.Fatalf("render after the change lacks %q:\n%s", wantFlag, out)
	}

	// The down repo left the registry: the down end is unresolved —
	// the repo was not found, not the file.
	if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		// The audit Before carries the row as it stood.
		var name, role, path string
		if err := tx.QueryRow(`SELECT name, role, path FROM repos WHERE id=?`, idB).
			Scan(&name, &role, &path); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM repos WHERE id=?`, idB); err != nil {
			return nil, err
		}
		return []db.Event{{
			Actor: "test", Op: "hand-edit", Table: "repos", RecordID: idB,
			Before: `{"id":` + strconv.Quote(idB) + `,"name":` + strconv.Quote(name) +
				`,"role":` + strconv.Quote(role) + `,"path":` + strconv.Quote(path) + `}`,
		}}, nil
	}); err != nil {
		t.Fatalf("drop the down repo: %v", err)
	}
	rs = loadRS(t, d)
	im3, err := edges.ImpactOf(d, rs, freshResolver(t, d), target, nil)
	if err != nil {
		t.Fatalf("ImpactOf (gone): %v", err)
	}
	if len(im3.Downstream) != 1 {
		t.Fatalf("downstream = %d hops after the drop, want 1:\n%+v", len(im3.Downstream), im3.Downstream)
	}
	if im3.Downstream[0].DownState != "unresolved" {
		t.Fatalf("dropped down state = %q, want unresolved", im3.Downstream[0].DownState)
	}
	if out := im3.Render(rs); !strings.Contains(out, "unresolved: repo not found") {
		t.Fatalf("render after the drop lacks the unresolved flag:\n%s", out)
	}
}

// TestImpactNoSiblings: a change in a copy of a template does not
// affect its siblings — the other copies of the same template — and
// a sibling never appears anywhere in the answer, as a hop or in the
// unknown lines. The sibling leak was the single-queue walk: a node
// reached upstream (the template) was then expanded downstream,
// walking to the siblings. The walks are now pure in their
// direction: a node reached by one walk is never expanded by the
// other. From the template, both copies are downstream; from a
// copy, only the template is upstream.
func TestImpactNoSiblings(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// The contents differ: two repos committing identical content in
	// the same second share their root commit — and with it their
	// repo id, and Save keeps the first name stored.
	idT := addRepo(t, d, root, "nb-tmpl", "nb-tmpl", map[string]string{"X": "the template\n"})
	idA := addRepo(t, d, root, "nb-a", "nb-a", map[string]string{"X": "copy a\n"})
	idB := addRepo(t, d, root, "nb-b", "nb-b", map[string]string{"X": "copy b\n"})
	rs := loadRS(t, d)
	if _, err := addEnds(t, d, rs, "nb-tmpl:", "nb-a:", "template", "a copies the template and should follow it"); err != nil {
		t.Fatalf("template edge a: %v", err)
	}
	if _, err := addEnds(t, d, rs, "nb-tmpl:", "nb-b:", "template", "b copies the template and should follow it"); err != nil {
		t.Fatalf("template edge b: %v", err)
	}
	res := freshResolver(t, d)

	// Impact of a:X: upstream exactly one hop to the template's
	// same-path file (line 1), downstream none — a change in a does
	// not affect b — and no "no known edges" line (upstream exists).
	im, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idA, Path: "X"}, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Upstream) != 1 {
		t.Fatalf("upstream = %d hops, want exactly 1 (the template's same-path file):\n%+v", len(im.Upstream), im.Upstream)
	}
	h := im.Upstream[0]
	if h.From.Repo != idA || h.From.Path != "X" || h.To.Repo != idT || h.To.Path != "X" || h.To.Line != 1 || h.Depth != 1 || h.Edge.Relation != "template" {
		t.Fatalf("upstream hop = %+v, want a:X -> nb-tmpl:X:1 (template) depth 1", h)
	}
	if len(im.Downstream) != 0 {
		t.Fatalf("downstream = %+v, want none (a change in a does not affect its siblings)", im.Downstream)
	}
	if len(im.Unknown) != 0 {
		t.Fatalf("unknown = %v, want none (upstream exists, so no no-known-edges line)", im.Unknown)
	}

	// Impact of the whole repo a: only the template, nothing about
	// b anywhere.
	im2, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idA}, nil)
	if err != nil {
		t.Fatalf("ImpactOf (repo a): %v", err)
	}
	if len(im2.Upstream) != 1 || im2.Upstream[0].To.Repo != idT || im2.Upstream[0].To.Path != "" {
		t.Fatalf("upstream of repo a = %+v, want the one template hop to nb-tmpl:", im2.Upstream)
	}
	if len(im2.Downstream) != 0 {
		t.Fatalf("downstream of repo a = %+v, want none", im2.Downstream)
	}
	for _, hh := range im2.Upstream {
		if hh.From.Repo == idB || hh.To.Repo == idB {
			t.Fatalf("the impact of a mentions sibling b: %+v", hh)
		}
	}

	// Impact of tmpl:X: downstream both copies (the same path,
	// line 1), upstream none.
	im3, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idT, Path: "X"}, nil)
	if err != nil {
		t.Fatalf("ImpactOf (tmpl X): %v", err)
	}
	if len(im3.Downstream) != 2 || len(im3.Upstream) != 0 {
		t.Fatalf("impact of tmpl:X = %d downstream, %d upstream hops, want 2 and 0:\n%+v", len(im3.Downstream), len(im3.Upstream), im3)
	}
	seen := map[string]bool{}
	for _, hh := range im3.Downstream {
		if hh.To.Path != "X" || hh.To.Line != 1 || hh.Depth != 1 || hh.Edge.Relation != "template" {
			t.Fatalf("downstream hop = %+v, want a same-path copy (line 1) at depth 1", hh)
		}
		seen[hh.To.Repo] = true
	}
	if !seen[idA] || !seen[idB] {
		t.Fatalf("downstream hops = %+v, want both copies a:X:1 and b:X:1", im3.Downstream)
	}
}

// TestImpactParallelEdges: several verified edges between the same
// pair of files — a whole-repo template, a setting, an image — all
// show in the impact, in both directions: the parallel edges are the
// most precise ones (the exact lines), and hiding them behind the
// first-seen edge drops what the user bothered to state. A hop is
// emitted per edge, not per destination node: a hop is emitted also
// when its destination was already reached at the same or a greater
// depth, and no edge is emitted twice in one walk.
func TestImpactParallelEdges(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idT := addRepo(t, d, root, "pe-tmpl", "pe-tmpl", map[string]string{
		"Dockerfile": "ARG V=1.0\nFROM reg.example/base:1.2\n",
	})
	idS := addRepo(t, d, root, "pe-site", "pe-site", map[string]string{
		"Dockerfile": "ARG V=1.0\nFROM reg.example/site-base:1.2\n",
	})
	rs := loadRS(t, d)
	// The three edges between the same two Dockerfiles: the
	// whole-repo template, the setting (line 1), the image (line 2).
	if _, err := addEnds(t, d, rs, "pe-tmpl:", "pe-site:", "template", "site copies the starter template and should follow it"); err != nil {
		t.Fatalf("template edge: %v", err)
	}
	if _, err := addEnds(t, d, rs, "pe-tmpl:Dockerfile:1#V", "pe-site:Dockerfile:1#V", "setting", "site's V comes from the template"); err != nil {
		t.Fatalf("setting edge: %v", err)
	}
	if _, err := addEnds(t, d, rs, "pe-tmpl:Dockerfile:2", "pe-site:Dockerfile:2", "image", "site builds from the template's image"); err != nil {
		t.Fatalf("image edge: %v", err)
	}
	res := freshResolver(t, d)
	wantRelations := []string{"template", "setting", "image"}
	checkHops := func(im edges.Impact, dir string, fromRepo, toRepo string) {
		hops := im.Downstream
		if dir == "upstream" {
			hops = im.Upstream
		}
		if len(hops) != 3 {
			t.Fatalf("%s = %d hops, want 3 (every edge between the pair, not just the first):\n%+v", dir, len(hops), hops)
		}
		relations := map[string]bool{}
		for _, h := range hops {
			if h.From.Repo != fromRepo || h.From.Path != "Dockerfile" || h.To.Repo != toRepo || h.To.Path != "Dockerfile" || h.Depth != 1 {
				t.Fatalf("%s hop = %+v, want a Dockerfile-to-Dockerfile hop at depth 1", dir, h)
			}
			relations[h.Edge.Relation] = true
		}
		for _, r := range wantRelations {
			if !relations[r] {
				t.Fatalf("%s hops = %+v, want the %s edge among them", dir, hops, r)
			}
		}
	}

	// Impact of tmpl:Dockerfile: downstream all three hops to
	// site:Dockerfile (template line 1, setting line 1#V, image
	// line 2), upstream none.
	im, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idT, Path: "Dockerfile"}, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Upstream) != 0 {
		t.Fatalf("upstream = %+v, want none", im.Upstream)
	}
	checkHops(im, "downstream", idT, idS)

	// The same for the target carrying the setting: the first-hop
	// rule keeps edges whose leaving end carries that setting or
	// none — the template and the image edges carry none, and all
	// three still show.
	targetV, err := edges.ParseEnd("pe-tmpl:Dockerfile#V", rs)
	if err != nil {
		t.Fatalf("ParseEnd (#V): %v", err)
	}
	im2, err := edges.ImpactOf(d, rs, res, targetV, nil)
	if err != nil {
		t.Fatalf("ImpactOf (#V): %v", err)
	}
	if len(im2.Upstream) != 0 {
		t.Fatalf("upstream = %+v, want none", im2.Upstream)
	}
	checkHops(im2, "downstream", idT, idS)

	// Impact of site:Dockerfile: upstream the same three edges,
	// reversed.
	im3, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idS, Path: "Dockerfile"}, nil)
	if err != nil {
		t.Fatalf("ImpactOf (site): %v", err)
	}
	if len(im3.Downstream) != 0 {
		t.Fatalf("downstream = %+v, want none", im3.Downstream)
	}
	checkHops(im3, "upstream", idS, idT)
}

// TestImpactRenderRoleAndTarget: the render shows a cross-repo
// hop's destination role as [role: <role>] only when the role is
// known — an "unknown" role is not a fact worth printing — and names
// a whole-repo target with exactly one colon (impact of a:, not
// a::).
func TestImpactRenderRoleAndTarget(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// rr-b gets a role; rr-c keeps the default "unknown".
	idA := addRepo(t, d, root, "rr-a", "rr-a", map[string]string{"f.txt": "A=1\n"})
	addRepo(t, d, root, "rr-b", "rr-b", map[string]string{"f.txt": "A=2\n"})
	addRepo(t, d, root, "rr-c", "rr-c", map[string]string{"g.txt": "C=1\n"})
	if err := repos.SetRole(d, "test", filepath.Join(root, "rr-b"), "service"); err != nil {
		t.Fatalf("SetRole: %v", err)
	}
	rs := loadRS(t, d)
	if _, err := addEnds(t, d, rs, "rr-a:f.txt#A", "rr-b:f.txt#A", "setting", "b uses a's setting"); err != nil {
		t.Fatalf("edge to b: %v", err)
	}
	if _, err := addEnds(t, d, rs, "rr-a:f.txt#A", "rr-c:g.txt#C", "setting", "c uses a's setting"); err != nil {
		t.Fatalf("edge to c: %v", err)
	}
	res := freshResolver(t, d)
	target, err := edges.ParseEnd("rr-a:f.txt#A", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	out := im.Render(rs)
	foundB, foundC := false, false
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "rr-b:") {
			foundB = true
			if !strings.Contains(line, "[role: service]") {
				t.Fatalf("the hop to the known-role repo lacks its role tag:\n%s", out)
			}
		}
		if strings.Contains(line, "rr-c:") {
			foundC = true
			if strings.Contains(line, "[role:") || strings.Contains(line, "[to:") {
				t.Fatalf("the hop to the unknown-role repo carries a role tag:\n%s", out)
			}
		}
	}
	if !foundB || !foundC {
		t.Fatalf("render lacks a hop to rr-b (found %v) or rr-c (found %v):\n%s", foundB, foundC, out)
	}
	// A whole-repo target renders with exactly one colon.
	im2, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idA}, nil)
	if err != nil {
		t.Fatalf("ImpactOf (repo): %v", err)
	}
	out2 := im2.Render(rs)
	if !strings.HasPrefix(out2, "impact of rr-a:\n") {
		t.Fatalf("render for a repo target = %q, want the prefix \"impact of rr-a:\\n\" (exactly one colon)", out2)
	}
}

// addLesson stores a lesson (S1, the user's statement as evidence
// unless r carries its own) with the given subjects — already
// canonical, the way the CLI and the MCP server store them — and
// returns it.
func addLesson(t *testing.T, d *db.DB, key, scope string, subjects []string, r records.Record) records.Record {
	t.Helper()
	r.Kind = "lesson"
	r.Key = key
	r.Scope = scope
	r.SourceClass = "S1"
	r.Subjects = subjects
	if r.Evidence == nil {
		r.Evidence = []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user at the CLI"}}
	}
	_, _, err := records.Add(d, "user", r, now)
	if err != nil {
		t.Fatalf("lesson %s: %v", key, err)
	}
	return r
}

// hasLesson reports whether the impact's lesson lines carry the
// lesson key (the line is "lesson <key>: ...").
func hasLesson(im edges.Impact, key string) bool {
	for _, l := range im.Lessons {
		if strings.HasPrefix(l, "lesson "+key+": ") {
			return true
		}
	}
	return false
}

// TestImpactShowsLessons (phase 5, task 5): the impact's lessons
// section lists the current lessons whose subjects or repo evidence
// point at a node of the answer — the target, or a node either walk
// reached: the line carries the outcome, the reason and the
// conditions; a lesson on a file that is not a node of the answer
// does not, and a superseded lesson does not either, its replacement
// does.
func TestImpactShowsLessons(t *testing.T) {
	d := newDB(t)
	ids := impactFixture(t, d)
	res := freshResolver(t, d)
	rs := loadRS(t, d)

	// A lesson on svc-b's Dockerfile — a node the walk reaches —
	// with every field, and one on svc-a's compose file: tracked in
	// the repo, but not a node of this answer (the walk reaches
	// svc-a through its Dockerfile).
	addLesson(t, d, "base-tag-pitfall", "global",
		[]string{ids["svcb"] + ":Dockerfile"},
		records.Record{
			Text: "bump the base tag", Outcome: "svc-b broke",
			Reason:     "the tag is not a version",
			Conditions: "when the base image gains a new arg",
		})
	addLesson(t, d, "unrelated", "global",
		[]string{ids["svca"] + ":compose.yaml"},
		records.Record{Text: "changed the compose", Outcome: "nothing"})
	// A superseded lesson on svc-b's Dockerfile and its replacement:
	// only the current row is the answer.
	addLesson(t, d, "old-lesson", "global",
		[]string{ids["svcb"] + ":Dockerfile"},
		records.Record{Text: "the old account", Outcome: "old outcome"})
	addLesson(t, d, "old-lesson", "global",
		[]string{ids["svcb"] + ":Dockerfile"},
		records.Record{Text: "the new account", Outcome: "new outcome",
			WhyChanged: "re-learned it"})

	target, err := edges.ParseEnd("image:Dockerfile", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if !hasLesson(im, "base-tag-pitfall") {
		t.Fatalf("lessons = %v, want the lesson on the reached svc-b:Dockerfile", im.Lessons)
	}
	for _, l := range im.Lessons {
		if !strings.HasPrefix(l, "lesson base-tag-pitfall: ") {
			continue
		}
		for _, want := range []string{"bump the base tag", "svc-b broke", "the tag is not a version", "when the base image gains a new arg"} {
			if !strings.Contains(l, want) {
				t.Fatalf("lesson line %q lacks %q", l, want)
			}
		}
	}
	if hasLesson(im, "unrelated") {
		t.Fatalf("lessons = %v, want no lesson on a file that is not a node of the answer", im.Lessons)
	}
	if hasLesson(im, "old-lesson") {
		// The key renders once, for the current row: the superseded
		// row's text must not be in the answer at all.
		for _, l := range im.Lessons {
			if strings.Contains(l, "the old account") || strings.Contains(l, "old outcome") {
				t.Fatalf("the superseded lesson's text is in the answer: %q", l)
			}
		}
		for _, l := range im.Lessons {
			if strings.HasPrefix(l, "lesson old-lesson: ") && !strings.Contains(l, "the new account") {
				t.Fatalf("the replacement lesson is not the one shown: %q", l)
			}
		}
	} else {
		t.Fatalf("lessons = %v, want the replacement of the superseded lesson", im.Lessons)
	}
	// The render carries the section.
	if out := im.Render(rs); !strings.Contains(out, "lessons:\n") || !strings.Contains(out, "base-tag-pitfall") {
		t.Fatalf("render lacks the lessons section:\n%s", out)
	}
}

// TestImpactLessonSettingAware (phase 5, task 5, re-ruled by fix L):
// each node carries its own setting context, and a subject with a
// setting matches a node only when that node's context is the whole
// file or contains the setting. For a target with a setting, the
// target's own node holds only that setting: a subject on the same
// file with another setting is left out (a change to A does not
// touch B), a subject without a setting is shown (a whole-file
// change touches every setting in it); for a target without a
// setting its own node is the whole file, so both are shown there.
// A node a setting hop reached carries the setting on the hop's
// arriving end — a subject's setting matches such a node when the
// arriving end carried it, even when the target names no setting.
func TestImpactLessonSettingAware(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// Different content in the two repos: same content and same
	// commit second would give them the same root commit and the
	// same identity, so one name would never be stored.
	idA := addRepo(t, d, root, "la-a", "la-a", map[string]string{"f.txt": "A=1\nB=2\n"})
	idB := addRepo(t, d, root, "la-b", "la-b", map[string]string{"f.txt": "A=3\nB=4\n"})
	rs := loadRS(t, d)
	// Two edges from a to the same file of b: one on A, one on B —
	// for a target on A, both leave (the B edge's leaving end
	// carries no setting), and the B hop's arriving end carries B.
	if _, err := addEnds(t, d, rs, "la-a:f.txt#A", "la-b:f.txt#A", "setting", "b uses a's A"); err != nil {
		t.Fatalf("edge on A: %v", err)
	}
	if _, err := addEnds(t, d, rs, "la-a:f.txt:1", "la-b:f.txt#B", "setting", "b uses a's B"); err != nil {
		t.Fatalf("edge on B: %v", err)
	}
	res := freshResolver(t, d)
	addLesson(t, d, "on-a", "global", []string{idA + ":f.txt#A"},
		records.Record{Text: "change A", Outcome: "fine"})
	addLesson(t, d, "on-b", "global", []string{idA + ":f.txt#B"},
		records.Record{Text: "change B", Outcome: "broke"})
	addLesson(t, d, "bare", "global", []string{idA + ":f.txt"},
		records.Record{Text: "any change", Outcome: "ok"})
	addLesson(t, d, "b-on-b", "global", []string{idB + ":f.txt#B"},
		records.Record{Text: "b's B", Outcome: "b broke b"})
	addLesson(t, d, "b-on-c", "global", []string{idB + ":f.txt#C"},
		records.Record{Text: "b's C", Outcome: "never set"})

	check := func(targetStr string, want, absent []string) {
		target, err := edges.ParseEnd(targetStr, rs)
		if err != nil {
			t.Fatalf("ParseEnd(%s): %v", targetStr, err)
		}
		im, err := edges.ImpactOf(d, rs, res, target, nil)
		if err != nil {
			t.Fatalf("ImpactOf(%s): %v", targetStr, err)
		}
		for _, k := range want {
			if !hasLesson(im, k) {
				t.Fatalf("impact of %s: lessons = %v, want %s among them", targetStr, im.Lessons, k)
			}
		}
		for _, k := range absent {
			if hasLesson(im, k) {
				t.Fatalf("impact of %s: lessons = %v, want %s left out", targetStr, im.Lessons, k)
			}
		}
	}
	// Target with setting A: the lesson on #B of the same file is
	// left out; the one on #A and the one without a setting are
	// shown; the lesson on b's file matches through the hop whose
	// arriving end carries B, the one on #C does not.
	check("la-a:f.txt#A",
		[]string{"on-a", "bare", "b-on-b"},
		[]string{"on-b", "b-on-c"})
	// Target without a setting: its own node is the whole file, so
	// every lesson on a's file is shown; the node the hops reached
	// carries only the settings the hops arrived with (A and B),
	// not the whole file — b's lesson on a setting the hops never
	// carried (C) stays out.
	check("la-a:f.txt",
		[]string{"on-a", "on-b", "bare", "b-on-b"},
		[]string{"b-on-c"})
}

// TestImpactLessonSettingPerNode (phase 5, fix L): every node the
// walks reach gets its own setting context, and a subject with a
// setting matches a node only when that node's context is the whole
// file or contains the setting — the target's setting narrows only
// the target's own node, never the hops' destinations. The target's
// context is its own setting (or the whole file when it has none);
// a node reached by a hop gets, per arriving hop, the setting on its
// arriving end (a setting hop), the context of the node the hop left
// (a template hop), or nothing (an image hop).
func TestImpactLessonSettingPerNode(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// Scenario A: a setting hop carries RUNTIME_BASE onto the
	// image's Dockerfile — GO_VERSION is the target's setting, not
	// the Dockerfile's.
	addRepo(t, d, root, "sp-host", "sp-host", map[string]string{
		"hosts/host.env": "GO_VERSION=1.23\n",
	})
	idImg := addRepo(t, d, root, "sp-img", "sp-img", map[string]string{
		"Dockerfile": "ARG RUNTIME_BASE=reg.example/rb\nFROM $RUNTIME_BASE\n",
	})
	// Scenarios B and C: a whole-repo template edge — the site's
	// Dockerfile gets whatever context the template node left.
	addRepo(t, d, root, "sp-tmpl", "sp-tmpl", map[string]string{
		"Dockerfile": "COPY tmpl /app\n",
	})
	idSite := addRepo(t, d, root, "sp-site", "sp-site", map[string]string{
		"Dockerfile": "COPY site /app\n",
	})
	rs := loadRS(t, d)
	if _, err := addEnds(t, d, rs, "sp-host:hosts/host.env#GO_VERSION", "sp-img:Dockerfile#RUNTIME_BASE", "setting", "the image's base comes from host's env"); err != nil {
		t.Fatalf("setting edge: %v", err)
	}
	if _, err := addEnds(t, d, rs, "sp-tmpl:", "sp-site:", "template", "the site copies the template"); err != nil {
		t.Fatalf("template edge: %v", err)
	}
	res := freshResolver(t, d)
	addLesson(t, d, "on-go", "global", []string{idImg + ":Dockerfile#GO_VERSION"},
		records.Record{Text: "change GO_VERSION in the image", Outcome: "mismatch"})
	addLesson(t, d, "on-runtime", "global", []string{idImg + ":Dockerfile#RUNTIME_BASE"},
		records.Record{Text: "change RUNTIME_BASE in the image", Outcome: "the base moved"})
	addLesson(t, d, "site-v", "global", []string{idSite + ":Dockerfile#V"},
		records.Record{Text: "change V in the site", Outcome: "fine"})
	addLesson(t, d, "site-w", "global", []string{idSite + ":Dockerfile#W"},
		records.Record{Text: "change W in the site", Outcome: "broke"})

	check := func(targetStr string, want, absent []string) {
		target, err := edges.ParseEnd(targetStr, rs)
		if err != nil {
			t.Fatalf("ParseEnd(%s): %v", targetStr, err)
		}
		im, err := edges.ImpactOf(d, rs, res, target, nil)
		if err != nil {
			t.Fatalf("ImpactOf(%s): %v", targetStr, err)
		}
		for _, k := range want {
			if !hasLesson(im, k) {
				t.Fatalf("impact of %s: lessons = %v, want %s among them", targetStr, im.Lessons, k)
			}
		}
		for _, k := range absent {
			if hasLesson(im, k) {
				t.Fatalf("impact of %s: lessons = %v, want %s left out", targetStr, im.Lessons, k)
			}
		}
	}
	// Scenario A: the Dockerfile's context is the setting its hop
	// arrived with (RUNTIME_BASE) — the target's own setting
	// (GO_VERSION) does not reach it: the lesson on #GO_VERSION of
	// the Dockerfile is left out, the one on #RUNTIME_BASE shows.
	// The template's files are not reached from this target.
	check("sp-host:hosts/host.env#GO_VERSION",
		[]string{"on-runtime"},
		[]string{"on-go", "site-v", "site-w"})
	// Scenario B: the target names a setting, the template hop
	// carries exactly that context over: #V shows, #W does not.
	check("sp-tmpl:Dockerfile#V",
		[]string{"site-v"},
		[]string{"site-w", "on-go", "on-runtime"})
	// Scenario C: the target names no setting — its node is the
	// whole file, the template hop carries the whole over: both
	// settings' lessons show.
	check("sp-tmpl:Dockerfile",
		[]string{"site-v", "site-w"},
		[]string{"on-go", "on-runtime"})
}

// TestImpactLessonFromEvidence (phase 5, task 5): a lesson with no
// subjects still matches by its evidence: a repo_file evidence with
// the node's repo and path, and a repo_commit evidence with the
// node's repo — a commit has no path, so it is repo-level. That is
// the path of the mined lessons (the revert candidates carry
// repo_commit evidence): what makes lessons appear on day one. The
// render shows the evidence's repo by its logical name, never the
// identity, with the evidence's resolved state.
func TestImpactLessonFromEvidence(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	fileContent := "ARG V=1\nFROM reg.example/base\n"
	idA := addRepo(t, d, root, "le-a", "le-a", map[string]string{"Dockerfile": fileContent})
	addRepo(t, d, root, "le-b", "le-b", map[string]string{"Dockerfile": "FROM reg.example/base:1\n"})
	// A second, empty commit: in a single-commit repo the HEAD sha is
	// the repo's identity, and the render shows the identity as the
	// logical name — the commit sha has to differ from it for this
	// assertion to say what it says. The empty commit leaves the
	// Dockerfile's fingerprint (and the edge evidence) untouched.
	git(t, filepath.Join(root, "le-a"), "commit", "--allow-empty", "-m", "second")
	rs := loadRS(t, d)
	if _, err := addEnds(t, d, rs, "le-a:Dockerfile:2", "le-b:Dockerfile:1", "image", "b builds from a's image"); err != nil {
		t.Fatalf("image edge: %v", err)
	}
	res := freshResolver(t, d)
	nowStr := now.UTC().Format(time.RFC3339)
	// A repo_file evidence on le-a's Dockerfile, no subjects: the
	// fingerprint is the file's, so the state resolves ok.
	fp := sha256.Sum256([]byte(fileContent))
	addLesson(t, d, "file-evidence", "global", nil, records.Record{
		Text: "bumped V", Outcome: "b broke",
		Evidence: []facts.Evidence{{
			SourceClass: "S2", Kind: "repo_file", RepoID: idA, RelPath: "Dockerfile",
			LineStart: 1, LineEnd: 1, Fingerprint: hex.EncodeToString(fp[:]),
			ObservedAt: nowStr, Summary: "line 1 of Dockerfile (repo " + idA + ")",
			Quote: "ARG V=1",
		}},
	})
	// A revert-style lesson with only repo_commit evidence in le-a:
	// the repo's HEAD commit, so the state resolves ok.
	sha := git(t, filepath.Join(root, "le-a"), "rev-parse", "HEAD")
	addLesson(t, d, "revert-evidence", "repo:"+idA, nil, records.Record{
		Text: "the reverted change", Outcome: "reverted", Reason: "it broke the build",
		Evidence: []facts.Evidence{{
			SourceClass: "S2", Kind: "repo_commit", RepoID: idA,
			Fingerprint: sha, ObservedAt: nowStr,
			Summary: "commit " + sha + " was reverted", Quote: "the reverted change",
		}},
	})

	target, err := edges.ParseEnd("le-a:Dockerfile", rs)
	if err != nil {
		t.Fatalf("ParseEnd: %v", err)
	}
	im, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if !hasLesson(im, "file-evidence") {
		t.Fatalf("lessons = %v, want the lesson linked by repo_file evidence on le-a:Dockerfile", im.Lessons)
	}
	if !hasLesson(im, "revert-evidence") {
		t.Fatalf("lessons = %v, want the revert lesson linked by repo_commit evidence in le-a", im.Lessons)
	}
	out := im.Render(rs)
	if strings.Contains(out, idA) {
		t.Fatalf("the lesson render carries the repo identity %s, want the logical name:\n%s", idA, out)
	}
	// The evidence state is printed only when it is not ok — the
	// default, like recall: ok lines read without the noise.
	if !strings.Contains(out, "evidence: line 1 of Dockerfile (repo le-a)\n") {
		t.Fatalf("render lacks the repo_file evidence line with the repo name:\n%s", out)
	}
	if !strings.Contains(out, "evidence: commit "+sha+" was reverted\n") {
		t.Fatalf("render lacks the repo_commit evidence line:\n%s", out)
	}
	if strings.Contains(out, "(ok)") {
		t.Fatalf("render prints an ok evidence state, want the state only when it is not:\n%s", out)
	}
	// The same answer after a file change: the repo_file evidence
	// goes stale and its state is printed, the commit evidence
	// stays clean (no state).
	if err := os.WriteFile(filepath.Join(root, "le-a", "Dockerfile"),
		[]byte("ARG V=9\nFROM reg.example/base\n"), 0o644); err != nil {
		t.Fatalf("rewrite Dockerfile: %v", err)
	}
	im2, err := edges.ImpactOf(d, rs, res, target, nil)
	if err != nil {
		t.Fatalf("ImpactOf (stale file): %v", err)
	}
	out2 := im2.Render(rs)
	if !strings.Contains(out2, "evidence: line 1 of Dockerfile (repo le-a) (stale)") {
		t.Fatalf("stale render lacks the repo_file evidence line with its state:\n%s", out2)
	}
	if !strings.Contains(out2, "evidence: commit "+sha+" was reverted\n") {
		t.Fatalf("stale render lost the commit evidence line without a state:\n%s", out2)
	}
}

// TestImpactInheritedEnvValueCleaned: a credential under eight-char
// noise in the whitespace form (ENV DB_PASSWORD <value>) survives
// neither the stored evidence quote nor the impact's inherited
// lines: the value is dropped, the key stays, and the hop is still
// followed with its inherited settings.
func TestImpactInheritedEnvValueCleaned(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	// Built at runtime by concatenation: the committed source must
	// not carry a credential-shaped literal.
	canary := "hunter2" + "hunter2"
	addRepo(t, d, root, "ie-a", "ie-a", map[string]string{
		"Dockerfile": "ARG BASE=1.2\nENV DB_PASSWORD " + canary + "\nFROM $BASE\n",
	})
	idB := addRepo(t, d, root, "ie-b", "ie-b", map[string]string{
		"Dockerfile": "FROM reg.example/ie-a\n",
	})
	rs := loadRS(t, d)
	if _, err := addEnds(t, d, rs, "ie-a:Dockerfile:2", "ie-b:Dockerfile:1", "image", "b builds from a"); err != nil {
		t.Fatalf("image edge: %v", err)
	}
	res := freshResolver(t, d)

	// The stored evidence quote of the ENV line is cleaned at
	// capture time.
	cur, err := edges.Current(d)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if len(cur) != 1 || strings.Contains(cur[0].Evidence[0].Quote, canary) {
		t.Fatalf("stored quote = %v, want the cleaned ENV line without the canary", cur[0].Evidence)
	}

	im, err := edges.ImpactOf(d, rs, res, edges.End{Repo: idB, Path: "Dockerfile"}, nil)
	if err != nil {
		t.Fatalf("ImpactOf: %v", err)
	}
	if len(im.Upstream) != 1 {
		t.Fatalf("upstream = %d hops, want 1:\n%+v", len(im.Upstream), im.Upstream)
	}
	var envLine string
	for _, l := range im.Upstream[0].Inherited {
		if strings.Contains(l, "ENV DB_PASSWORD") {
			envLine = l
		}
		if strings.Contains(l, canary) {
			t.Fatalf("inherited line carries the canary: %q", l)
		}
	}
	if envLine == "" {
		t.Fatalf("inherited = %v, want the ENV line (the key stays, the value goes)", im.Upstream[0].Inherited)
	}
}
