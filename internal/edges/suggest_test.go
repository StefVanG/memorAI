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
// control is proposed.
func TestSuggestSkipsUnresolvable(t *testing.T) {
	d := newDB(t)
	root := t.TempDir()
	idBase := baseProducer(t, d, root)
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
