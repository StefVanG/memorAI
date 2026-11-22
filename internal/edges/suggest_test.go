// The image parser (phase 5, task 3): the deterministic pass that
// reads the tracked Dockerfiles and compose files of every tracked
// repo and suggests the image edges it finds — producer (a compose
// service with both build: and image:) to consumer (a FROM, or a
// compose image: without build:) of the same image name, in
// different repos only. Unresolvable references (a variable the file
// never gave a value to, an earlier stage, scratch) yield no
// candidate: a missing edge is unknown, never a guess (design §4).
// Temp git repos in t.TempDir, synthetic data only.
package edges_test

import (
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/edges"
)

// baseProducer adds the base repo of the image-chain fixture: it
// produces reg.example/base through a compose service with both
// build: (the context ".", the default Dockerfile) and image: — the
// image: line is line 4 of compose.yaml, and the tracked Dockerfile
// is what the Via keeps.
func baseProducer(t *testing.T, d *db.DB, root string) string {
	t.Helper()
	return addRepo(t, d, root, "base", "base", map[string]string{
		"compose.yaml": "services:\n  base:\n    build: .\n    image: reg.example/base\n",
		"Dockerfile":   "FROM scratch\n",
	})
}

// TestNormalizeImage: the variable forms Docker builds resolve —
// ${V:-d} and ${V-d} take the default, ${V} and $V take the ARG
// default from the same file — and the tag and digest are stripped
// and the name lowercased. scratch and a variable the file never
// gave a value to are unresolvable: false.
func TestNormalizeImage(t *testing.T) {
	cases := []struct {
		ref, want string
		args      map[string]string
		ok        bool
	}{
		{"${R:-reg}/x:1", "reg/x", map[string]string{}, true},
		{"${R-reg}/x:1", "reg/x", map[string]string{}, true},
		{"img@sha256:ab", "img", map[string]string{}, true},
		{"${RUNTIME_BASE}", "", map[string]string{}, false},
		{"${RUNTIME_BASE}", "reg/y", map[string]string{"RUNTIME_BASE": "reg/y:2"}, true},
		{"$REG/base", "reg.example/base", map[string]string{"REG": "reg.example"}, true},
		{"scratch", "", map[string]string{}, false},
		{"Reg/X:Tag", "reg/x", map[string]string{}, true},
		{"reg:5000/img", "reg:5000/img", map[string]string{}, true},
		{"${R:-reg}/x", "other/x", map[string]string{"R": "other"}, true},
		{"${UNSET}/x", "", map[string]string{}, false},
	}
	for _, c := range cases {
		got, ok := edges.NormalizeImage(c.ref, c.args)
		if ok != c.ok || got != c.want {
			t.Fatalf("NormalizeImage(%q, %v) = %q, %v; want %q, %v", c.ref, c.args, got, ok, c.want, c.ok)
		}
	}
}

// TestSuggestFindsImageChain: over the three-repo chain — base
// produces reg.example/base, svc consumes it (ARG REG=reg.example,
// FROM ${REG}/base:1.2) and produces reg.example/svc, site runs
// reg.example/svc:latest — the candidates are exactly base->svc and
// svc->site, with the producer's image: line as up end (and the
// Dockerfile its compose service builds as UpVia), the consumer's
// FROM/image: line as down end, and no evidence built (ProposeEdges
// builds it).
func TestSuggestFindsImageChain(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idBase := baseProducer(t, d, root)
	idSvc := addRepo(t, d, root, "svc", "svc", map[string]string{
		"Dockerfile":   "ARG REG=reg.example\nFROM ${REG}/base:1.2\n",
		"compose.yaml": "services:\n  svc:\n    build: .\n    image: reg.example/svc\n",
	})
	idSite := addRepo(t, d, root, "site", "site", map[string]string{
		"compose.yaml": "services:\n  site:\n    image: reg.example/svc:latest\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates = %d (%+v), want 2", len(cands), cands)
	}
	var baseToSvc, svcToSite *edges.Edge
	for i := range cands {
		c := &cands[i]
		if c.Up.Repo == idBase && c.Down.Repo == idSvc {
			baseToSvc = c
		}
		if c.Up.Repo == idSvc && c.Down.Repo == idSite {
			svcToSite = c
		}
	}
	if baseToSvc == nil || svcToSite == nil {
		t.Fatalf("candidates %+v, want base->svc and svc->site", cands)
	}
	if baseToSvc.Up.Path != "compose.yaml" || baseToSvc.Up.Line != 4 || baseToSvc.UpVia != "Dockerfile" {
		t.Fatalf("base->svc up = %+v (via %q), want compose.yaml:4 with UpVia Dockerfile", baseToSvc.Up, baseToSvc.UpVia)
	}
	if baseToSvc.Down.Path != "Dockerfile" || baseToSvc.Down.Line != 2 {
		t.Fatalf("base->svc down = %+v, want the FROM line (Dockerfile:2)", baseToSvc.Down)
	}
	if baseToSvc.Relation != "image" || len(baseToSvc.Evidence) != 0 || baseToSvc.Status != "" {
		t.Fatalf("base->svc = %+v, want an image edge with no evidence and no status (pure)", baseToSvc)
	}
	if svcToSite.Up.Path != "compose.yaml" || svcToSite.Up.Line != 4 || svcToSite.UpVia != "Dockerfile" {
		t.Fatalf("svc->site up = %+v (via %q), want compose.yaml:4 with UpVia Dockerfile", svcToSite.Up, svcToSite.UpVia)
	}
	if svcToSite.Down.Path != "compose.yaml" || svcToSite.Down.Line != 3 {
		t.Fatalf("svc->site down = %+v, want site's image: line (compose.yaml:3)", svcToSite.Down)
	}
}

// TestSuggestSkipsUnresolvable: in a consumer repo that also holds a
// valid FROM of the produced name (the positive control), the
// unresolvable references — ${UNSET} with no ARG default, an earlier
// stage (FROM build AS x, then FROM x), scratch — and the
// same-repo producer/consumer pair all yield no candidate: only the
// control is proposed. The produced image x makes the test able to
// fail: without the stage-alias guard, the consumer's FROM x would
// become a second candidate against the xp producer.
func TestSuggestSkipsUnresolvable(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idBase := baseProducer(t, d, root)
	addRepo(t, d, root, "xp", "xp", map[string]string{
		"compose.yaml": "services:\n  x:\n    build: .\n    image: x\n",
		"Dockerfile":   "FROM scratch\n",
	})
	idU := addRepo(t, d, root, "u", "u", map[string]string{
		"Dockerfile": "FROM reg.example/base\n" +
			"FROM ${UNSET}\n" +
			"FROM build AS x\n" +
			"FROM x\n" +
			"FROM scratch\n" +
			"FROM reg.example/self\n",
		"compose.yaml": "services:\n  self:\n    build: .\n    image: reg.example/self\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d (%+v), want only the control", len(cands), cands)
	}
	c := cands[0]
	if c.Up.Repo != idBase || c.Up.Path != "compose.yaml" || c.Up.Line != 4 {
		t.Fatalf("control up = %+v, want the base producer's image: line", c.Up)
	}
	if c.Down.Repo != idU || c.Down.Path != "Dockerfile" || c.Down.Line != 1 {
		t.Fatalf("control down = %+v, want the valid FROM line (Dockerfile:1)", c.Down)
	}
	if c.Relation != "image" {
		t.Fatalf("control relation = %q, want image", c.Relation)
	}
}

// TestComposeQuotedImage: a compose image: value in a matching quote
// pair resolves to the bare name — the trim and the dequote must not
// fight, so the quoted value matches the unquoted FROM it consumes
// the same image with.
func TestComposeQuotedImage(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idBase := baseProducer(t, d, root)
	idC := addRepo(t, d, root, "cq-c", "cq-c", map[string]string{
		"compose.yaml": "services:\n  c:\n    image: \"reg.example/base:1\"\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d (%+v), want 1 (the quoted image resolves to the produced name)", len(cands), cands)
	}
	c := cands[0]
	if c.Up.Repo != idBase || c.Up.Path != "compose.yaml" || c.Up.Line != 4 {
		t.Fatalf("up = %+v, want the base producer's image: line", c.Up)
	}
	if c.Down.Repo != idC || c.Down.Path != "compose.yaml" || c.Down.Line != 3 {
		t.Fatalf("down = %+v, want the consumer's image: line (compose.yaml:3)", c.Down)
	}
}

// TestComposeContextThenDockerfile: in a build map, context: and
// dockerfile: are read in any order — the old parser stopped reading
// once context: had filled the build, and a dockerfile: after it
// was lost (the Via pointed at the default Dockerfile, or nowhere).
func TestComposeContextThenDockerfile(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	addRepo(t, d, root, "ctd-p", "ctd-p", map[string]string{
		"compose.yaml":     "services:\n  p:\n    build:\n      context: .\n      dockerfile: Build.Dockerfile\n    image: reg.example/p\n",
		"Build.Dockerfile": "FROM scratch\n",
	})
	addRepo(t, d, root, "ctd-c", "ctd-c", map[string]string{
		"Dockerfile": "FROM reg.example/p:1\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d (%+v), want 1", len(cands), cands)
	}
	if cands[0].UpVia != "Build.Dockerfile" {
		t.Fatalf("UpVia = %q, want Build.Dockerfile (the dockerfile: after the context: must still be read)", cands[0].UpVia)
	}
}

// TestComposeSiblingMapNotBuild (Codex re-review): a key at the
// service level other than build ends the build map — a sibling
// environment: map that holds a dockerfile: key is its own
// substructure, not the build map's, so the dockerfile stays the
// default (both Dockerfiles are tracked, so the wrong read would be
// visible in the Via).
func TestComposeSiblingMapNotBuild(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idP := addRepo(t, d, root, "sb-p", "sb-p", map[string]string{
		"compose.yaml":     "services:\n  p:\n    build:\n      context: .\n    environment:\n      dockerfile: Wrong.Dockerfile\n    image: reg.example/sb\n",
		"Dockerfile":       "FROM scratch\n",
		"Wrong.Dockerfile": "FROM scratch\n",
	})
	addRepo(t, d, root, "sb-c", "sb-c", map[string]string{
		"Dockerfile": "FROM reg.example/sb:1\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d (%+v), want 1", len(cands), cands)
	}
	if cands[0].Up.Repo != idP {
		t.Fatalf("up repo = %s, want the producer", cands[0].Up.Repo)
	}
	if cands[0].UpVia != "Dockerfile" {
		t.Fatalf("UpVia = %q, want the default Dockerfile (the sibling environment: map is not the build map)", cands[0].UpVia)
	}
}

// TestComposeBuildComment (Codex re-review): a build: line whose
// value is only a comment (build: # local) has no inline value —
// the nested map below it is the build map (context: .), not
// substructure the parser skips: the Via is the default Dockerfile,
// not the comment read as a context.
func TestComposeBuildComment(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idP := addRepo(t, d, root, "bc-p", "bc-p", map[string]string{
		"compose.yaml": "services:\n  p:\n    build: # local\n      context: .\n    image: reg.example/bc\n",
		"Dockerfile":   "FROM scratch\n",
	})
	addRepo(t, d, root, "bc-c", "bc-c", map[string]string{
		"Dockerfile": "FROM reg.example/bc:1\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d (%+v), want 1", len(cands), cands)
	}
	if cands[0].Up.Repo != idP {
		t.Fatalf("up repo = %s, want the producer", cands[0].Up.Repo)
	}
	if cands[0].UpVia != "Dockerfile" {
		t.Fatalf("UpVia = %q, want the default Dockerfile (a comment-only value is empty, so the nested map is the build map)", cands[0].UpVia)
	}
}

// TestComposeAbsoluteContext (Codex re-review): an absolute build
// context points outside the checkout: the Via is empty, not a
// repo-relative file (a naive join would fold /outside into
// outside/Dockerfile, which is tracked and would stand in for a file
// the service never builds).
func TestComposeAbsoluteContext(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idP := addRepo(t, d, root, "ac-p", "ac-p", map[string]string{
		"compose.yaml":       "services:\n  p:\n    build: /outside\n    image: reg.example/ac\n",
		"outside/Dockerfile": "FROM scratch\n",
	})
	addRepo(t, d, root, "ac-c", "ac-c", map[string]string{
		"Dockerfile": "FROM reg.example/ac:1\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidates = %d (%+v), want 1 (an absolute context only empties the Via)", len(cands), cands)
	}
	if cands[0].Up.Repo != idP {
		t.Fatalf("up repo = %s, want the producer", cands[0].Up.Repo)
	}
	if cands[0].UpVia != "" {
		t.Fatalf("UpVia = %q, want empty (an absolute context leaves the checkout: the Via is refused)", cands[0].UpVia)
	}
}

// TestComposeContextRelativeToFile: the build context is relative to
// the compose file's directory, not the repo root — stack/compose.yaml
// with context: .. reaches the repo root, with context: . stays in
// stack/; a context that still leaves the repo is refused (the Via
// is empty, not an escaping path).
func TestComposeContextRelativeToFile(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idP1 := addRepo(t, d, root, "crc-p1", "crc-p1", map[string]string{
		"stack/compose.yaml":      "services:\n  a:\n    build:\n      context: ..\n      dockerfile: .docker/site/Dockerfile\n    image: reg.example/p1\n",
		".docker/site/Dockerfile": "FROM scratch\n",
	})
	idP2 := addRepo(t, d, root, "crc-p2", "crc-p2", map[string]string{
		"stack/compose.yaml": "services:\n  a:\n    build:\n      context: .\n    image: reg.example/p2\n",
		"stack/Dockerfile":   "FROM scratch\n",
	})
	idP3 := addRepo(t, d, root, "crc-p3", "crc-p3", map[string]string{
		"stack/compose.yaml": "services:\n  a:\n    build:\n      context: ../..\n      dockerfile: Dockerfile\n    image: reg.example/p3\n",
		"Dockerfile":         "FROM scratch\n",
	})
	addRepo(t, d, root, "crc-c", "crc-c", map[string]string{
		"Dockerfile": "FROM reg.example/p1:1\nFROM reg.example/p2:1\nFROM reg.example/p3:1\n",
	})
	rs := loadRS(t, d)

	cands, err := edges.Candidates(rs)
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("candidates = %d (%+v), want 3 (one per producer; the escaping context only empties the Via)", len(cands), cands)
	}
	byRepo := map[string]edges.Edge{}
	for _, c := range cands {
		byRepo[c.Up.Repo] = c
	}
	if c := byRepo[idP1]; c.UpVia != ".docker/site/Dockerfile" {
		t.Fatalf("p1 UpVia = %q, want .docker/site/Dockerfile (context .. from stack/)", c.UpVia)
	}
	if c := byRepo[idP2]; c.UpVia != "stack/Dockerfile" {
		t.Fatalf("p2 UpVia = %q, want stack/Dockerfile (context . from stack/)", c.UpVia)
	}
	if c := byRepo[idP3]; c.UpVia != "" {
		t.Fatalf("p3 UpVia = %q, want empty (context ../.. leaves the repo: the Via is refused)", c.UpVia)
	}
	for _, c := range cands {
		if c.UpVia == ".." || strings.HasPrefix(c.UpVia, "../") {
			t.Fatalf("UpVia %q leaves the repo: %+v", c.UpVia, c)
		}
	}
}

// TestConsumedFromUsesGlobalArgsOnly: an ARG set before the first
// FROM is a global build arg, the only form a FROM may use; an ARG
// set after a FROM is stage-local — it names a value for that
// stage's instructions, not for a FROM — so the later FROM resolves
// the name from the global default alone (reg/a), not the
// stage-local re-set (reg/b).
func TestConsumedFromUsesGlobalArgsOnly(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	id := addRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile": "ARG BASE=reg/a\nFROM x AS build\nARG BASE=reg/b\nFROM ${BASE}\n",
	})
	rs := loadRS(t, d)
	re, ok := rs[id]
	if !ok {
		t.Fatalf("repo %s not loaded", id)
	}
	refs, err := edges.Consumed(re)
	if err != nil {
		t.Fatalf("Consumed: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("consumed refs = %d (%+v), want 2 (both FROMs are image references)", len(refs), refs)
	}
	if refs[0].Line != 2 || refs[0].Name != "x" {
		t.Fatalf("ref 0 = %+v, want the first FROM (x on line 2)", refs[0])
	}
	if refs[1].Line != 4 || refs[1].Name != "reg/a" {
		t.Fatalf("ref 1 = %+v, want the global default reg/a on line 4 (the stage-local ARG BASE=reg/b is not a FROM value)", refs[1])
	}
}

// TestConsumedBareArgKeepsDefault: a stage re-declares a global arg
// with a bare "ARG V" (no =) to bring the value into the stage — the
// re-declaration is not a set, so the earlier default still resolves
// the second FROM: both lines are consumed references of the same
// image.
func TestConsumedBareArgKeepsDefault(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	id := addRepo(t, d, root, "a", "a", map[string]string{
		"Dockerfile": "ARG V=1.2\nFROM img/${V}:a\nARG V\nFROM img/${V}:b\n",
	})
	rs := loadRS(t, d)
	re, ok := rs[id]
	if !ok {
		t.Fatalf("repo %s not loaded", id)
	}
	refs, err := edges.Consumed(re)
	if err != nil {
		t.Fatalf("Consumed: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("consumed refs = %d (%+v), want 2 (the bare ARG V keeps the earlier default)", len(refs), refs)
	}
	for i, wantLine := range []int{2, 4} {
		if refs[i].Name != "img/1.2" || refs[i].Line != wantLine {
			t.Fatalf("consumed ref %d = %+v, want img/1.2 on line %d", i, refs[i], wantLine)
		}
	}
}
