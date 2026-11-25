// The verify command (phase 2, task 6, design §4): the config's
// allowlisted probes check the machine facts. An equal value
// verifies the current row (an audited metadata change, no new
// row); a different one disputes it and proposes the observed value
// as a fact review item (proposer memorai-probe, routed like the
// mined items); a missing exec or a failed probe leaves the fact as
// it is. Approving the probe's item stores the observed value with
// status verified — the one approval path that verifies; every
// other approval stores stated-unverified.
package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
	"github.com/StefVanG/memorai/internal/facts"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// probeEnv builds a data home with one configured probe — the
// script printing "fixture <printed>" — and stores the fact
// fixture.version with the stored value (stated-unverified). It
// returns the home, the script path and the pinned now.
func probeEnv(t *testing.T, printed, stored string) (home, script string, now time.Time) {
	t.Helper()
	setTestIdentity(t)
	base := t.TempDir()
	home = filepath.Join(base, "home")
	if err := store.Init(home); err != nil {
		t.Fatalf("init: %v", err)
	}
	t.Setenv("MEMORAI_HOME", home)
	script = filepath.Join(base, "probe.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"fixture "+printed+"\"\n"), 0o755); err != nil {
		t.Fatalf("write the probe script: %v", err)
	}
	writeConfigFile(t, home, store.Config{
		Probes: []store.Probe{{
			Fact: "fixture.version", Exec: script,
			Pattern: `fixture (?P<v>[\d.]+)`, TimeoutSeconds: 5,
		}},
	})
	now = time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	if rc := cli.Run([]string{"fact", "set", "fixture.version", stored,
		"--kind", "version", "--evidence", "stated by the user"}, &out, &out, now); rc != 0 {
		t.Fatalf("fact set: exit %d: %s", rc, out.String())
	}
	return home, script, now
}

// verifyRun runs the memorai CLI with the pinned now and returns the
// combined output and the exit code.
func verifyRun(t *testing.T, now time.Time, args ...string) (string, int) {
	t.Helper()
	var out, errOut bytes.Buffer
	rc := cli.Run(append([]string{"verify"}, args...), &out, &errOut, now)
	return out.String() + errOut.String(), rc
}

// TestVerifyEqualVerifies: the probe prints the value the fact
// carries — the current row is set to verified with
// last_checked = now: an audited metadata change, no new row.
func TestVerifyEqualVerifies(t *testing.T) {
	home, _, now := probeEnv(t, "1.2.3", "1.2.3")
	out, rc := verifyRun(t, now)
	if rc != 0 {
		t.Fatalf("verify exited %d: %s", rc, out)
	}
	if !strings.Contains(out, "verified: fixture.version = 1.2.3") {
		t.Fatalf("verify does not report the verification:\n%s", out)
	}
	d := openDB(t, home)
	f, err := facts.Get(d, "fixture.version")
	if err != nil {
		t.Fatalf("get the fact: %v", err)
	}
	if f.Status != "verified" {
		t.Fatalf("status = %q, want verified", f.Status)
	}
	wantChecked := now.UTC().Format(time.RFC3339)
	if f.LastChecked != wantChecked {
		t.Fatalf("last_checked = %q, want %q", f.LastChecked, wantChecked)
	}
	if f.Value != "1.2.3" {
		t.Fatalf("value = %q, want 1.2.3 (verified in place, no new row)", f.Value)
	}
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM facts WHERE key='fixture.version'`).Scan(&n); err != nil {
		t.Fatalf("count the fact rows: %v", err)
	}
	if n != 1 {
		t.Fatalf("the fact has %d rows, want 1 (a verify changes the row, it does not supersede)", n)
	}
}

// TestVerifyDifferentDisputesAndProposes: the probe prints a value
// the fact does not carry — the current row is set to disputed (the
// value is kept, so an old-machine value can never mark a copy
// stale), and the observed value is proposed as a fact review item
// for the user: proposer memorai-probe, evidence kind statement,
// source class S2. A re-run proposes nothing new.
func TestVerifyDifferentDisputesAndProposes(t *testing.T) {
	home, script, now := probeEnv(t, "9.9.9", "1.2.3")
	out, rc := verifyRun(t, now)
	if rc != 0 {
		t.Fatalf("verify exited %d: %s", rc, out)
	}
	if !strings.Contains(out, "disputed: fixture.version = 1.2.3 (the probe printed 9.9.9)") {
		t.Fatalf("verify does not report the dispute:\n%s", out)
	}
	if !strings.Contains(out, "proposed as fact-") {
		t.Fatalf("verify did not propose the observed value:\n%s", out)
	}
	d := openDB(t, home)
	f, err := facts.Get(d, "fixture.version")
	if err != nil {
		t.Fatalf("get the fact: %v", err)
	}
	if f.Status != "disputed" {
		t.Fatalf("status = %q, want disputed", f.Status)
	}
	if f.Value != "1.2.3" {
		t.Fatalf("value = %q, want 1.2.3 (a dispute keeps the value)", f.Value)
	}
	items, err := review.Open(d)
	if err != nil {
		t.Fatalf("open items: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open items = %d, want 1", len(items))
	}
	it := items[0]
	if it.Target != "fact" || it.FactKey != "fixture.version" {
		t.Fatalf("item = (%s, %s), want (fact, fixture.version)", it.Target, it.FactKey)
	}
	if it.Proposer != "memorai-probe" {
		t.Fatalf("proposer = %q, want memorai-probe", it.Proposer)
	}
	if it.Proposal.Value != "9.9.9" {
		t.Fatalf("proposal value = %q, want 9.9.9", it.Proposal.Value)
	}
	if len(it.Proposal.Evidence) != 1 {
		t.Fatalf("evidence = %d entries, want 1", len(it.Proposal.Evidence))
	}
	ev := it.Proposal.Evidence[0]
	if ev.Kind != "statement" || ev.SourceClass != "S2" {
		t.Fatalf("evidence = (%s, %s), want (statement, S2)", ev.Kind, ev.SourceClass)
	}
	wantSummary := "probe " + filepath.Base(script) + " printed 9.9.9"
	if ev.Summary != wantSummary {
		t.Fatalf("evidence summary = %q, want %q", ev.Summary, wantSummary)
	}
	// The re-run: the fact is still disputed, the proposal already
	// pending — nothing new is proposed.
	out, rc = verifyRun(t, now)
	if rc != 0 {
		t.Fatalf("second verify exited %d: %s", rc, out)
	}
	if !strings.Contains(out, "a proposal is already pending") {
		t.Fatalf("the second verify does not say the proposal is pending:\n%s", out)
	}
	items, err = review.Open(d)
	if err != nil {
		t.Fatalf("open items (second run): %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("open items after the second verify = %d, want 1 (no duplicate proposal)", len(items))
	}
}

// TestProbeApprovalVerifies: approving the probe's item stores the
// observed value with status verified and last_checked the probe's
// time, in the same decision write — the one approval path that
// verifies. Approving an item proposed by anyone else stores
// stated-unverified, as before.
func TestProbeApprovalVerifies(t *testing.T) {
	home, _, now := probeEnv(t, "9.9.9", "1.2.3")
	out, rc := verifyRun(t, now)
	if rc != 0 {
		t.Fatalf("verify exited %d: %s", rc, out)
	}
	d := openDB(t, home)
	items, err := review.Open(d)
	if err != nil || len(items) != 1 {
		t.Fatalf("open items = %d, %v; want 1", len(items), err)
	}
	id := "fact-" + strconv.FormatInt(items[0].ID, 10)
	var apprOut, apprErr bytes.Buffer
	if rc := cli.Run([]string{"approve", id}, &apprOut, &apprErr, now); rc != 0 {
		t.Fatalf("approve %s: exit %d: %s%s", id, rc, apprOut.String(), apprErr.String())
	}
	f, err := facts.Get(d, "fixture.version")
	if err != nil {
		t.Fatalf("get the fact: %v", err)
	}
	if f.Value != "9.9.9" {
		t.Fatalf("value = %q, want 9.9.9 (the observed value)", f.Value)
	}
	if f.Status != "verified" {
		t.Fatalf("status = %q, want verified (the probe's approval is the one that verifies)", f.Status)
	}
	wantChecked := now.UTC().Format(time.RFC3339)
	if f.LastChecked != wantChecked {
		t.Fatalf("last_checked = %q, want the probe's time %q", f.LastChecked, wantChecked)
	}
	hist, err := facts.History(d, "fixture.version")
	if err != nil {
		t.Fatalf("fact history: %v", err)
	}
	if len(hist) != 2 {
		t.Fatalf("the fact has %d rows, want 2 (the disputed row is superseded, never deleted)", len(hist))
	}
	if hist[1].Status != "superseded" || hist[1].Value != "1.2.3" {
		t.Fatalf("old row = (%q, %q), want (superseded, 1.2.3)", hist[1].Status, hist[1].Value)
	}
	// The contrast: an item proposed by anyone else, approved the
	// same way, stores stated-unverified.
	prop, err := review.Propose(d, store.Config{}, "other-agent", facts.Fact{
		Key: "fixture.two", Kind: "version", Value: "5.5.5", SourceClass: "S3",
		Evidence: []facts.Evidence{{SourceClass: "S3", Kind: "statement", Summary: "an agent said so"}},
	}, now)
	if err != nil {
		t.Fatalf("propose the other-agent item: %v", err)
	}
	var oOut, oErr bytes.Buffer
	if rc := cli.Run([]string{"approve", "fact-" + strconv.FormatInt(prop.ID, 10)}, &oOut, &oErr, now); rc != 0 {
		t.Fatalf("approve the other-agent item: exit %d: %s%s", rc, oOut.String(), oErr.String())
	}
	f2, err := facts.Get(d, "fixture.two")
	if err != nil {
		t.Fatalf("get fixture.two: %v", err)
	}
	if f2.Status != "stated-unverified" {
		t.Fatalf("status = %q, want stated-unverified (only the probe's approval verifies)", f2.Status)
	}
}
