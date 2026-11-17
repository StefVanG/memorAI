// The restore's machine-fact demotion (phase 2, task 6, design §8):
// backup.Restore demotes the machine facts once, right after it
// installs the store — every current fact whose kind is in
// machine_kinds and whose status is verified becomes
// stated-unverified, keeping last_checked — so an old-machine value
// can never mark a copy stale, and a probe re-verifies it on the new
// machine. restore --check (Reconcile) never demotes: a fact
// verified again on the new machine stays verified through every
// later restore --check. The restore report lists the demoted facts
// (re-check: …) and the probe executables missing on this machine.
package backup_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/backup"
	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/store"
)

// restoreProbeEnv builds machine A with two verified facts — a
// machine kind (omlx.version, kind version) checked at checked, and a
// non-machine kind (build.tool, kind tool) — backs it up with a
// throwaway passphrase, and creates machine B as an empty home with
// its own config: a probe whose exec is missing on this machine. It
// returns B's home, the backup path and checked.
func restoreProbeEnv(t *testing.T, base string) (homeB, backupPath string, checked time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
	checked = time.Date(2026, 11, 12, 10, 30, 0, 0, time.UTC)

	homeA := filepath.Join(base, "A", "home")
	if err := store.Init(homeA); err != nil {
		t.Fatalf("init A: %v", err)
	}
	d, err := db.Open(filepath.Join(homeA, "memorai.db"))
	if err != nil {
		t.Fatalf("open A: %v", err)
	}
	ev := []facts.Evidence{{SourceClass: "S1", Kind: "statement", Summary: "stated by the user"}}
	for _, f := range []facts.Fact{
		{Key: "omlx.version", Kind: "version", Value: "1.0", SourceClass: "S1", Evidence: ev},
		{Key: "build.tool", Kind: "tool", Value: "go", SourceClass: "S1", Evidence: ev},
	} {
		if _, err := facts.Set(d, "test", f, now); err != nil {
			t.Fatalf("set %s: %v", f.Key, err)
		}
		if _, err := facts.MarkStatus(d, "verify", f.Key, "verified", checked); err != nil {
			t.Fatalf("verify %s: %v", f.Key, err)
		}
	}
	d.Close()

	backupPath = filepath.Join(base, "A", "backup.age")
	if err := backup.Write(homeA, backupPath, testPass); err != nil {
		t.Fatalf("backup A: %v", err)
	}

	// Machine B: an empty home with its own config — kept over the
	// backup's — carrying a probe whose exec is missing on this
	// machine.
	homeB = filepath.Join(base, "B", "home")
	if err := os.MkdirAll(homeB, 0o700); err != nil {
		t.Fatalf("mkdir B: %v", err)
	}
	cfg := store.Config{
		Probes: []store.Probe{{
			Fact:           "fixture.version",
			Exec:           filepath.Join(base, "B", "never-installed"),
			Pattern:        `fixture (?P<v>[\d.]+)`,
			TimeoutSeconds: 5,
		}},
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal B's config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeB, "config.json"), data, 0o600); err != nil {
		t.Fatalf("write B's config: %v", err)
	}
	return homeB, backupPath, checked
}

// TestRestoreResetsMachineFacts: the restore into B demotes the
// verified machine-kind fact to stated-unverified (keeping
// last_checked), leaves the verified non-machine fact verified, and
// reports both the re-check line and the missing probe exec.
func TestRestoreResetsMachineFacts(t *testing.T) {
	base := t.TempDir()
	homeB, backupPath, checked := restoreProbeEnv(t, base)
	rep, err := backup.Restore(backupPath, homeB, testPass, false)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	found := false
	for _, line := range rep.Recheck {
		if line == "re-check: omlx.version (last verified "+checked.Format("2006-01-02")+" on the previous machine)" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the report does not list the demoted machine fact:\n%v", rep.Recheck)
	}
	for _, line := range rep.Recheck {
		if strings.Contains(line, "build.tool") {
			t.Fatalf("the report demotes a non-machine fact:\n%v", rep.Recheck)
		}
	}
	wantProbe := "probe fixture.version: " + filepath.Join(base, "B", "never-installed") + " not found on this machine"
	if len(rep.ProbeProblems) != 1 || rep.ProbeProblems[0] != wantProbe {
		t.Fatalf("ProbeProblems = %v, want [%q]", rep.ProbeProblems, wantProbe)
	}
	d, err := db.Open(filepath.Join(homeB, "memorai.db"))
	if err != nil {
		t.Fatalf("open B: %v", err)
	}
	defer d.Close()
	f, err := facts.Get(d, "omlx.version")
	if err != nil {
		t.Fatalf("get omlx.version: %v", err)
	}
	if f.Status != "stated-unverified" {
		t.Fatalf("omlx.version status = %q, want stated-unverified (a probe must re-verify it)", f.Status)
	}
	if f.LastChecked != checked.UTC().Format(time.RFC3339) {
		t.Fatalf("omlx.version last_checked = %q, want it kept (%q)", f.LastChecked, checked.UTC().Format(time.RFC3339))
	}
	if f.Value != "1.0" {
		t.Fatalf("omlx.version value = %q, want 1.0 (the demotion keeps the value)", f.Value)
	}
	tf, err := facts.Get(d, "build.tool")
	if err != nil {
		t.Fatalf("get build.tool: %v", err)
	}
	if tf.Status != "verified" {
		t.Fatalf("build.tool status = %q, want verified (only machine kinds are demoted)", tf.Status)
	}
}

// TestRestoreCheckDoesNotDemoteAgain: after the restore has demoted
// the machine fact, a probe re-verifies it on this machine — and
// restore --check (the Reconcile path) runs twice without demoting
// it again: a fact verified on the new machine stays verified.
func TestRestoreCheckDoesNotDemoteAgain(t *testing.T) {
	base := t.TempDir()
	homeB, backupPath, _ := restoreProbeEnv(t, base)
	if _, err := backup.Restore(backupPath, homeB, testPass, false); err != nil {
		t.Fatalf("restore: %v", err)
	}
	d, err := db.Open(filepath.Join(homeB, "memorai.db"))
	if err != nil {
		t.Fatalf("open B: %v", err)
	}
	defer d.Close()
	// The probe re-verifies the fact on this machine.
	rechecked := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	if _, err := facts.MarkStatus(d, "verify", "omlx.version", "verified", rechecked); err != nil {
		t.Fatalf("re-verify: %v", err)
	}
	for i := 1; i <= 2; i++ {
		rep, err := backup.Reconcile(d, homeB)
		if err != nil {
			t.Fatalf("restore --check %d: %v", i, err)
		}
		if len(rep.Recheck) != 0 {
			t.Fatalf("restore --check %d demotes facts: %v", i, rep.Recheck)
		}
		f, err := facts.Get(d, "omlx.version")
		if err != nil {
			t.Fatalf("get omlx.version: %v", err)
		}
		if f.Status != "verified" {
			t.Fatalf("after restore --check %d: status = %q, want verified (the demotion is the restore's, once)", i, f.Status)
		}
	}
}
