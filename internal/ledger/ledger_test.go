package ledger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

func labelsWith(role string) Labels {
	return Labels{Kind: "rename", Origin: "file", Target: "code", Shape: "small", RepoRole: role}
}

func approvals(l Labels, n int, at time.Time) []Outcome {
	var out []Outcome
	for i := 0; i < n; i++ {
		out = append(out, Outcome{
			ChangeID: fmt.Sprintf("chg-%03d", i),
			Labels:   l,
			Decision: "approved",
			By:       "human",
			At:       at,
			Repo:     "r1",
			Commit:   "abc123",
		})
	}
	return out
}

func TestGraduatesAfterThreshold(t *testing.T) {
	l := labelsWith("site")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	for n := 0; n < 10; n++ {
		auto, why := Decide(approvals(l, n, base), l, "new text", "src/x.go", 10)
		if auto {
			t.Fatalf("auto after %d clean approvals, want false: %s", n, why)
		}
	}
	auto, why := Decide(approvals(l, 10, base), l, "new text", "src/x.go", 10)
	if !auto {
		t.Fatalf("not auto after 10 clean approvals: %s", why)
	}
	if !strings.Contains(why, "10 clean approvals since 2026-11-02") {
		t.Errorf("why = %q, want it to name the streak and its start date", why)
	}
}

func TestResetOnEditRejectRevert(t *testing.T) {
	l := labelsWith("site")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	outs := approvals(l, 10, base)
	outs = append(outs, Outcome{
		ChangeID: "chg-900", Labels: l, Decision: "reverted", By: "human",
		At: base.Add(time.Hour), Repo: "r1", Commit: "abc900",
	})
	if auto, why := Decide(outs, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("auto after a revert, want false: %s", why)
	}
	outs = append(outs, Outcome{
		ChangeID: "chg-901", Labels: l, Decision: "approved", By: "human",
		At: base.Add(2 * time.Hour), Repo: "r1", Commit: "abc901",
	})
	if auto, why := Decide(outs, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("streak not reset by the revert: %s", why)
	}
}

func TestKeysAreIndependent(t *testing.T) {
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	outs := approvals(labelsWith("docs"), 10, base)
	auto, why := Decide(outs, labelsWith("host-config"), "new text", "src/x.go", 10)
	if auto {
		t.Fatalf("approvals for one key graduated another key: %s", why)
	}
}

func TestHardFloor(t *testing.T) {
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		labels  Labels
		path    string
		newText string
		want    string
	}{
		{
			name:   "live_config target",
			labels: Labels{Kind: "rename", Origin: "explicit", Target: "live_config", Shape: "small", RepoRole: "host-config"},
			path:   "src/x.go", newText: "new text",
			want: "live_config",
		},
		{
			name:   "ci target",
			labels: Labels{Kind: "rename", Origin: "explicit", Target: "ci", Shape: "small", RepoRole: "site"},
			path:   ".github/workflows/ci.yml", newText: "new text",
			want: "ci",
		},
		{
			name:   "inferred origin",
			labels: Labels{Kind: "rename", Origin: "inferred", Target: "code", Shape: "small", RepoRole: "site"},
			path:   "src/x.go", newText: "new text",
			want: "inferred",
		},
		{
			name:   "credential path",
			labels: labelsWith("site"),
			path:   ".env.prod", newText: "new text",
			want: "credential",
		},
		{
			name:   "empty new text",
			labels: labelsWith("site"),
			path:   "src/x.go", newText: "",
			want: "empty",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			outs := approvals(c.labels, 50, base)
			auto, why := Decide(outs, c.labels, c.newText, c.path, 10)
			if auto {
				t.Fatalf("auto despite hard floor %s: %s", c.name, why)
			}
			if !strings.Contains(why, c.want) {
				t.Errorf("why = %q, want it to name the %s rule", why, c.name)
			}
		})
	}
}

func TestThresholdBelowOneNeverAuto(t *testing.T) {
	l := labelsWith("site")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	outs := approvals(l, 50, base)
	for _, threshold := range []int{0, -3} {
		if auto, why := Decide(outs, l, "new text", "src/x.go", threshold); auto {
			t.Errorf("auto with threshold %d, want never: %s", threshold, why)
		}
	}
}

func TestIsCredentialPath(t *testing.T) {
	for _, want := range []string{
		".env", ".env.prod", "prod/.env.local",
		"certs/server.pem", "keys/id.key", "AUTH.JSON",
		"config/secrets.json", "deploy/credentials.yaml", "SECRET_VALUE",
		"secrets/token.json", "./secrets/token.json",
	} {
		if !IsCredentialPath(want) {
			t.Errorf("IsCredentialPath(%q) = false, want true", want)
		}
	}
	for _, want := range []string{
		"src/app.go", "settings.json", "mykey.txt", "env.example",
	} {
		if IsCredentialPath(want) {
			t.Errorf("IsCredentialPath(%q) = true, want false", want)
		}
	}
}

func TestAppendLoadRoundTrip(t *testing.T) {
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	if got, err := Load(home); err != nil || len(got) != 0 {
		t.Fatalf("Load on fresh home = %d outcomes, err %v; want 0, nil", len(got), err)
	}
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	a := Outcome{ChangeID: "c1", Labels: labelsWith("site"), Decision: "approved", By: "human", At: base, Repo: "r1", Commit: "abc"}
	b := Outcome{ChangeID: "c2", Labels: labelsWith("docs"), Decision: "reverted", By: "human", At: base.Add(time.Hour), Repo: "r1", Commit: "def"}
	if err := Append(home, a); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := Append(home, b); err != nil {
		t.Fatalf("Append: %v", err)
	}
	got, err := Load(home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Load returned %d outcomes, want 2", len(got))
	}
	if got[0].ChangeID != "c1" || got[1].ChangeID != "c2" {
		t.Fatalf("Load order = %q, %q; want append order c1, c2", got[0].ChangeID, got[1].ChangeID)
	}
	if got[0].At != a.At || got[1].Decision != "reverted" {
		t.Errorf("Load round trip lost data: %+v %+v", got[0], got[1])
	}
}

func TestAppendHeldDoesNotLock(t *testing.T) {
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	// The caller of AppendHeld holds the home lock already; if
	// AppendHeld took it again it would deadlock (flock is per open
	// file), so it must return quickly.
	unlock, err := store.Lock(home)
	if err != nil {
		t.Fatalf("store.Lock: %v", err)
	}
	defer unlock()
	done := make(chan error, 1)
	go func() {
		done <- AppendHeld(home, Outcome{ChangeID: "c1", Labels: labelsWith("site"), Decision: "auto", By: "policy"})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("AppendHeld: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AppendHeld did not return within 1 s while the lock was held; it must not lock")
	}
	got, err := Load(home)
	if err != nil || len(got) != 1 || got[0].ChangeID != "c1" {
		t.Fatalf("Load after AppendHeld = %d outcomes, err %v; want the one outcome c1", len(got), err)
	}
}

func TestLoadNamesCorruptLine(t *testing.T) {
	home := t.TempDir()
	if err := store.Init(home); err != nil {
		t.Fatalf("store.Init: %v", err)
	}
	path := filepath.Join(home, "ledger", "outcomes.jsonl")
	line1, _ := jsonLine(t, Outcome{ChangeID: "c1", Labels: labelsWith("site"), Decision: "approved", By: "human", Repo: "r1"})
	// jsonLine ends its line with "\n", so the corrupt line is line 2.
	if err := os.WriteFile(path, []byte(line1+"{not json}\n"), 0o644); err != nil {
		t.Fatalf("write ledger: %v", err)
	}
	if _, err := Load(home); err == nil || !strings.Contains(err.Error(), "2") {
		t.Fatalf("Load err = %v, want an error naming line 2", err)
	}
}

func jsonLine(t *testing.T, o Outcome) (string, error) {
	t.Helper()
	var b strings.Builder
	if err := json.NewEncoder(&b).Encode(o); err != nil {
		return "", err
	}
	return b.String(), nil
}

func TestLabelsKey(t *testing.T) {
	got := Labels{Kind: "rename", Origin: "explicit", Target: "code", Shape: "small", RepoRole: "site"}.Key()
	if got != "rename|explicit|code|small|site" {
		t.Errorf("Key = %q, want the five values joined by |", got)
	}
}

func TestClassifyTargetKinds(t *testing.T) {
	repo := t.TempDir()
	liveDir := filepath.Join(repo, "livecfg")
	if err := os.MkdirAll(liveDir, 0o755); err != nil {
		t.Fatalf("mkdir livecfg: %v", err)
	}
	cases := []struct {
		rel  string
		live []string
		want string
	}{
		{".github/workflows/ci.yml", nil, "ci"},
		{".gitlab-ci.yml", nil, "ci"},
		{".circleci/config.yml", nil, "ci"},
		{"Jenkinsfile", nil, "ci"},
		{".woodpecker.yml", nil, "ci"},
		{".buildkite/pipeline.yml", nil, "ci"},
		{"azure-pipelines.yml", nil, "ci"},
		{".drone.yml", nil, "ci"},
		{"bitbucket-pipelines.yml", nil, "ci"},
		{".travis.yml", nil, "ci"},
		{".gitea/workflows/build.yml", nil, "ci"},
		{".forgejo/workflows/build.yml", nil, "ci"},
		{".gitlab/ci.yml", nil, "ci"},
		{"docs/readme.md", nil, "doc"},
		{"notes.txt", nil, "doc"},
		{"doc.rst", nil, "doc"},
		{"guide.adoc", nil, "doc"},
		{"config.json", nil, "config"},
		{"app.toml", nil, "config"},
		{"settings.yaml", nil, "config"},
		{"site.yml", nil, "config"},
		{"app.ini", nil, "config"},
		{"nginx.conf", nil, "config"},
		{"app.env", nil, "config"},
		{".env", nil, "config"},
		{"Dockerfile", nil, "config"},
		{"Dockerfile.prod", nil, "config"},
		{"docker-compose.yml", nil, "config"},
		{"compose.yaml", nil, "config"},
		{"src/main.go", nil, "code"},
		{"go.mod", nil, "code"},
		{"livecfg/settings.json", []string{liveDir}, "live_config"},
	}
	for _, c := range cases {
		if got := ClassifyTarget(repo, c.rel, c.live); got != c.want {
			t.Errorf("ClassifyTarget(%q) = %q, want %q", c.rel, got, c.want)
		}
	}

	// /repo2 is not inside /repo: a target that resolves to a sibling
	// dir whose name extends the repo dir name must be live_config,
	// not silently treated as inside the repo.
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo")
	repoB := filepath.Join(tmp, "repo2")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatalf("mkdir repo2: %v", err)
	}
	if err := os.Symlink(repoB, filepath.Join(repoA, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if got := ClassifyTarget(repoA, "link/settings.json", nil); got != "live_config" {
		t.Errorf("ClassifyTarget into sibling repo2 = %q, want live_config", got)
	}
}

func TestClassifySymlinkLeavingRepo(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "references"), 0o755); err != nil {
		t.Fatalf("mkdir references: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "references", "app")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if got := ClassifyTarget(repo, "references/app/settings.json", nil); got != "live_config" {
		t.Errorf("ClassifyTarget through a dir symlink leaving the repo = %q, want live_config", got)
	}
}

func TestClassifyUnresolvableRepoRoot(t *testing.T) {
	// The repo root does not exist: nothing can be verified inside it,
	// so the classification must fail closed to live_config.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if got := ClassifyTarget(missing, "src/main.go", nil); got != "live_config" {
		t.Errorf("ClassifyTarget with a missing repo root = %q, want live_config", got)
	}
}

func TestClassifyNormalizesPath(t *testing.T) {
	repo := t.TempDir()
	// Dotted and redundant prefixes must classify exactly like the
	// clean path: "./.github/..." is ci, not config.
	for _, rel := range []string{
		"./.github/workflows/build.yml",
		"a/../.github/workflows/build.yml",
		".circleci//config.yml",
	} {
		if got := ClassifyTarget(repo, rel, nil); got != "ci" {
			t.Errorf("ClassifyTarget(%q) = %q, want ci", rel, got)
		}
	}
}

func TestUnknownLabelsNeverGraduate(t *testing.T) {
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		labels Labels
	}{
		{"both empty", Labels{Kind: "rename", Origin: "", Target: "", Shape: "small", RepoRole: "site"}},
		{"unknown target", Labels{Kind: "rename", Origin: "file", Target: "script", Shape: "small", RepoRole: "site"}},
		{"unknown origin", Labels{Kind: "rename", Origin: "explicit", Target: "code", Shape: "small", RepoRole: "site"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			auto, why := Decide(approvals(c.labels, 10, base), c.labels, "new text", "src/x.go", 10)
			if auto {
				t.Fatalf("auto with unknown labels %+v: %s", c.labels, why)
			}
			if !strings.Contains(why, "unknown label") {
				t.Errorf("why = %q, want it to name the unknown label", why)
			}
		})
	}
}

func TestWhitespaceOnlyNewTextIsDeletion(t *testing.T) {
	l := labelsWith("site")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	outs := approvals(l, 10, base)
	for _, ws := range []string{"\n", "   ", "\t\n"} {
		auto, why := Decide(outs, l, ws, "src/x.go", 10)
		if auto {
			t.Fatalf("auto with whitespace-only new text %q: %s", ws, why)
		}
		if !strings.Contains(why, "deletion") {
			t.Errorf("why = %q, want the deletion rule for %q", why, ws)
		}
	}
}

func TestDuplicateApprovalsCountOnce(t *testing.T) {
	l := labelsWith("site")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	one := Outcome{ChangeID: "chg-000", Labels: l, Decision: "approved", By: "human", At: base, Repo: "r1", Commit: "abc123"}
	var dup []Outcome
	for i := 0; i < 10; i++ {
		dup = append(dup, one)
	}
	if auto, why := Decide(dup, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("auto with the same approval appended 10 times: %s", why)
	}
	var empty []Outcome
	for i := 0; i < 10; i++ {
		empty = append(empty, Outcome{ChangeID: "", Labels: l, Decision: "approved", By: "human", At: base, Repo: "r1", Commit: "abc"})
	}
	if auto, why := Decide(empty, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("auto with empty change IDs: %s", why)
	}
	if auto, why := Decide(approvals(l, 10, base), l, "new text", "src/x.go", 10); !auto {
		t.Fatalf("10 distinct approvals no longer graduate: %s", why)
	}
}

func TestClassifyUnreadableDirFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: chmod 0 does not block access")
	}
	repo := t.TempDir()
	blocked := filepath.Join(repo, "blocked")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatalf("mkdir blocked: %v", err)
	}
	if err := os.Chmod(blocked, 0); err != nil {
		t.Fatalf("chmod blocked: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
	if got := ClassifyTarget(repo, "blocked/file.go", nil); got != "live_config" {
		t.Errorf("ClassifyTarget through an unreadable dir = %q, want live_config", got)
	}
}

func TestResetOnEdited(t *testing.T) {
	l := labelsWith("site")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	outs := approvals(l, 10, base)
	outs = append(outs, Outcome{
		ChangeID: "chg-900", Labels: l, Decision: "edited", By: "human",
		At: base.Add(time.Hour), Repo: "r1", Commit: "abc900",
	})
	if auto, why := Decide(outs, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("auto after an edited outcome, want false: %s", why)
	}
	outs = append(outs, Outcome{
		ChangeID: "chg-901", Labels: l, Decision: "approved", By: "human",
		At: base.Add(2 * time.Hour), Repo: "r1", Commit: "abc901",
	})
	if auto, why := Decide(outs, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("streak not reset by the edited outcome: %s", why)
	}
}

func TestResetOnRejected(t *testing.T) {
	l := labelsWith("site")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	outs := approvals(l, 10, base)
	outs = append(outs, Outcome{
		ChangeID: "chg-900", Labels: l, Decision: "rejected", By: "human",
		At: base.Add(time.Hour), Repo: "r1", Commit: "abc900",
	})
	if auto, why := Decide(outs, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("auto after a rejected outcome, want false: %s", why)
	}
	outs = append(outs, Outcome{
		ChangeID: "chg-901", Labels: l, Decision: "approved", By: "human",
		At: base.Add(2 * time.Hour), Repo: "r1", Commit: "abc901",
	})
	if auto, why := Decide(outs, l, "new text", "src/x.go", 10); auto {
		t.Fatalf("streak not reset by the rejected outcome: %s", why)
	}
}

func TestIsCredentialTarget(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "secrets"), 0o755); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "secrets", "token.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("write token.json: %v", err)
	}
	// A symlink into the secrets directory: the path itself is not a
	// credential path, the resolved target is.
	if err := os.MkdirAll(filepath.Join(repo, "config"), 0o755); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	if err := os.Symlink("../secrets/token.json", filepath.Join(repo, "config", "token.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	cases := []struct {
		rel  string
		want bool
	}{
		{"secrets/token.json", true},
		{"config/token.json", true}, // symlink to secrets/token.json
		{"secrets/new.json", true},  // missing tail under secrets/
		{"src/app.go", false},
		{"config.json", false},
	}
	for _, c := range cases {
		if got := IsCredentialTarget(repo, c.rel); got != c.want {
			t.Errorf("IsCredentialTarget(%q) = %v, want %v", c.rel, got, c.want)
		}
	}
	// A missing repo root fails closed.
	missing := filepath.Join(t.TempDir(), "nope")
	if !IsCredentialTarget(missing, "src/app.go") {
		t.Error("IsCredentialTarget with a missing repo root = false, want true (fail closed)")
	}
}
