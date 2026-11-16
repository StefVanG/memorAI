// TestPortability is design test 9 at phase-1 scope: the whole
// memory survives an encrypted backup and restore on another
// machine. Home A holds a repo under A/code plus a decision with a
// chain, a rule, a note and a fact (and a repo-scoped lesson whose
// evidence points at a repo file); the backup restores into an empty
// home B, whose config roots point at a copy of the repo under a
// different root and whose HOME is a different folder. Brief and
// query outputs equal A's — every evidence resolves, so no status
// annotations appear — the repo resolves by identity, and restore
// lists nothing unresolved. Then the repo copy is removed and the
// exact command memorai restore --check lists it as unresolved.
package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/store"
)

func TestPortability(t *testing.T) {
	setTestIdentity(t)
	base := t.TempDir()
	A := filepath.Join(base, "A")
	homeA := filepath.Join(A, "home")
	codeA := filepath.Join(A, "code")
	repoA := filepath.Join(codeA, "demo")
	newRepo(t, repoA, map[string]string{
		"src/main.go": "package main\n\nfunc main() {}\n",
	})
	if err := store.Init(homeA); err != nil {
		t.Fatalf("init A: %v", err)
	}
	writeConfigFile(t, homeA, store.Config{Roots: []string{codeA}})
	t.Setenv("MEMORAI_HOME", homeA)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := cli.Run(args, &out, &errOut, now); rc != 0 {
			t.Fatalf("memorai %v: exit %d\nstdout: %s\nstderr: %s", args, rc, out.String(), errOut.String())
		}
		return out.String()
	}
	// runRaw is for the steps whose exit code is part of the
	// assertion (restore --check with findings).
	runRaw := func(args ...string) (string, int) {
		t.Helper()
		var out, errOut bytes.Buffer
		rc := cli.Run(args, &out, &errOut, now)
		return out.String() + errOut.String(), rc
	}

	run("repos", "scan")
	run("note", "deploy.tz", "Europe/Amsterdam")
	run("decision", "db.driver", "--question", "which sqlite driver", "--choice", "modernc")
	run("decision", "db.driver", "--question", "which sqlite driver", "--choice", "libsql", "--why-changed", "vendor maintained")
	run("rule", "style.gofmt", "gofmt everything")
	run("fact", "set", "build.tool", "go", "--kind", "tool", "--evidence", "stated by the user")
	// A repo-scoped lesson whose evidence points at a repo file:
	// the reconcile after the restore must resolve it by repo
	// identity at its new path.
	d := openDB(t, homeA)
	rootID, err := repos.Identity(repoA, nil)
	if err != nil {
		t.Fatalf("root id: %v", err)
	}
	if _, _, err := records.Add(d, "test", records.Record{
		Kind: "lesson", Key: "deploy.order", Scope: "repo:" + rootID,
		Text: "deploy config after the service", Outcome: "deploys are clean",
		SourceClass: "S2",
		Evidence: []facts.Evidence{{
			SourceClass: "S2", Kind: "repo_file", RepoID: rootID,
			RelPath: "src/main.go", Summary: "the main.go in the demo repo",
		}},
	}, now); err != nil {
		t.Fatalf("add lesson: %v", err)
	}
	d.Close()

	briefA := run("brief", "--repo", repoA)
	querySqliteA := run("query", "sqlite", "--repo", repoA)
	queryDeployA := run("query", "deploy", "--repo", repoA)

	t.Setenv("MEMORAI_PASSPHRASE", "portability-backup-pass")
	backupPath := filepath.Join(A, "backup.age")
	run("backup", backupPath)

	// Machine B: a copy of the repo under a different root, a
	// different HOME (os.UserHomeDir reads $HOME), and its own
	// config but no store yet — the restore installs one and keeps
	// the config that is already there.
	B := filepath.Join(base, "B")
	homeB := filepath.Join(B, "home")
	codeB := filepath.Join(B, "code")
	repoB := filepath.Join(codeB, "demo")
	copyTree(t, repoA, repoB)
	t.Setenv("HOME", B)
	if err := os.MkdirAll(homeB, 0o700); err != nil {
		t.Fatalf("mkdir B: %v", err)
	}
	writeConfigFile(t, homeB, store.Config{Roots: []string{codeB}})
	t.Setenv("MEMORAI_HOME", homeB)

	out, rc := runRaw("restore", backupPath)
	if rc != 0 {
		t.Fatalf("restore: exit %d: %s", rc, out)
	}
	if strings.Contains(out, "unresolved") {
		t.Fatalf("restore lists unresolved evidence:\n%s", out)
	}
	if !strings.Contains(out, repoB) {
		t.Fatalf("restore does not list the repo at its new path:\n%s", out)
	}
	if !strings.Contains(out, "config: kept") || !strings.Contains(out, "roots") {
		t.Fatalf("restore does not report the config it kept and its differing keys:\n%s", out)
	}

	// The same memory, from B: brief and query equal A's — every
	// evidence resolved, so no status annotations anywhere.
	if got := run("brief", "--repo", repoB); got != briefA {
		t.Fatalf("brief differs between A and B:\nA:\n%s\nB:\n%s", briefA, got)
	}
	if got := run("query", "sqlite", "--repo", repoB); got != querySqliteA {
		t.Fatalf("query sqlite differs:\nA:\n%s\nB:\n%s", querySqliteA, got)
	}
	if got := run("query", "deploy", "--repo", repoB); got != queryDeployA {
		t.Fatalf("query deploy differs:\nA:\n%s\nB:\n%s", queryDeployA, got)
	}

	// The repo copy goes away: the exact command memorai restore
	// --check lists the repo and its evidence as unresolved. It
	// takes no passphrase: the environment var is cleared.
	if err := os.RemoveAll(repoB); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMORAI_PASSPHRASE", "")
	out, rc = runRaw("restore", "--check")
	if rc != 1 {
		t.Fatalf("restore --check: exit %d, want 1 (findings):\n%s", rc, out)
	}
	if !strings.Contains(out, "unresolved: lesson deploy.order src/main.go") {
		t.Fatalf("restore --check does not list the evidence as unresolved:\n%s", out)
	}
	if !strings.Contains(out, "repo missing:") {
		t.Fatalf("restore --check does not list the missing repo:\n%s", out)
	}
}
