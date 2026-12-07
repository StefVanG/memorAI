// Package probe tests: the allowlisted machine commands (phase 2,
// task 6, design §4): exactly the config's exec and args, no shell,
// a bare environment (PATH and HOME only), the timeout, the 64 KiB
// output cap, and the secret cleaning of the output before the
// pattern reads it.
package probe

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// fixtureScript writes an executable shell script at dir/name and
// returns its path.
func fixtureScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

// TestProbeRunsOnlyConfigured: Run executes exactly the config's
// exec with its args — no shell (an arg carrying shell metacharacters
// arrives untouched) — with the fixed environment (PATH and HOME
// only), and returns group v of the pattern's first match.
func TestProbeRunsOnlyConfigured(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	script := fixtureScript(t, dir, "value.sh",
		"echo \"fixture 1.2.3\"\necho \"env PATH=$PATH HOME=$HOME\"\n")
	// 30 s, not 5: a /bin/sh spawn has hit 5 s under a cold, loaded -race CI run; these cases assert values, not timing.
	if got, err := Run(store.Probe{Fact: "fixture.version", Exec: script,
		Pattern: `fixture (?P<v>[\d.]+)`, TimeoutSeconds: 30}); err != nil || got != "1.2.3" {
		t.Fatalf("Run = %q, %v; want 1.2.3", got, err)
	}
	// The fixed environment: PATH and HOME only, with the values
	// the contract names — nothing the machine's shell carries.
	if got, err := Run(store.Probe{Fact: "fixture.path", Exec: script,
		Pattern: `PATH=(?P<v>[^ ]+)`, TimeoutSeconds: 30}); err != nil || got != "/usr/bin:/bin" {
		t.Fatalf("PATH = %q, %v; want /usr/bin:/bin", got, err)
	}
	if got, err := Run(store.Probe{Fact: "fixture.home", Exec: script,
		Pattern: `HOME=(?P<v>[^\n]+)`, TimeoutSeconds: 30}); err != nil || got != home {
		t.Fatalf("HOME = %q, %v; want %q", got, err, home)
	}
	// No shell: an arg with shell metacharacters arrives as one
	// literal argument.
	argScript := fixtureScript(t, dir, "arg.sh", `printf 'arg:%s\n' "$1"`)
	arg := "a$b `c`"
	got, err := Run(store.Probe{Fact: "fixture.arg", Exec: argScript,
		Args: []string{arg}, Pattern: `arg:(?P<v>[^\n]+)`, TimeoutSeconds: 30})
	if err != nil || got != arg {
		t.Fatalf("Run with a metacharacter arg = %q, %v; want the arg as is (%q)", got, err, arg)
	}
}

// TestProbeTimeoutAndCap: a probe that runs past its timeout is
// killed and reported; stdout and stderr are capped together at
// 64 KiB — a value printed before the flood is still found, a value
// printed after it is gone, so the pattern finds no match.
func TestProbeTimeoutAndCap(t *testing.T) {
	dir := t.TempDir()
	sleep := fixtureScript(t, dir, "sleep.sh", "sleep 30")
	start := time.Now()
	_, err := Run(store.Probe{Fact: "fixture.slow", Exec: sleep,
		Pattern: `(?P<v>x)`, TimeoutSeconds: 1})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Run of a 30 s probe with a 1 s timeout succeeded; want a timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout error = %q; want it to name the timeout", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("the timeout took %s; the probe must be killed at its deadline", elapsed)
	}
	// The cap: a value printed before a 256 KiB flood is still in
	// the first 64 KiB and is found.
	floodValue := fixtureScript(t, dir, "flood1.sh",
		"echo \"fixture 4.5.6\"\ndd if=/dev/zero bs=1024 count=256 2>/dev/null | tr '\\0' x\n")
	if got, err := Run(store.Probe{Fact: "fixture.flood", Exec: floodValue,
		Pattern: `fixture (?P<v>[\d.]+)`, TimeoutSeconds: 10}); err != nil || got != "4.5.6" {
		t.Fatalf("Run over a 256 KiB flood = %q, %v; want 4.5.6 from the capped output", got, err)
	}
	// A value printed after the flood is past the cap and dropped:
	// the pattern finds no match.
	valueFlood := fixtureScript(t, dir, "flood2.sh",
		"dd if=/dev/zero bs=1024 count=256 2>/dev/null | tr '\\0' x\necho \"fixture 7.8.9\"\n")
	_, err = Run(store.Probe{Fact: "fixture.flood", Exec: valueFlood,
		Pattern: `fixture (?P<v>[\d.]+)`, TimeoutSeconds: 10})
	if err == nil || !strings.Contains(err.Error(), "no match") {
		t.Fatalf("Run of a value past the 64 KiB cap = %v; want a no-match error (the cap keeps the first 64 KiB and drops the rest)", err)
	}
}

// TestProbeDetachedChildDoesNotHang (Codex fix A.5): a probe script
// that starts a child in its own process group (set -m) must not
// hold the wait past the deadline: the deadline's group-kill misses
// the detached child, which keeps the output pipes open — without a
// bounded pipe wait (WaitDelay) Run would block until the child
// dies. The run returns at its deadline plus the bound, with the
// timeout error.
func TestProbeDetachedChildDoesNotHang(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "child.pid")
	script := fixtureScript(t, dir, "detach.sh",
		"set -m\nsleep 30 &\necho $! > "+pidfile+"\necho \"fixture 9.9.9\"\n")
	// The detached child outlives the run; kill it on the way out.
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidfile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	start := time.Now()
	got, err := Run(store.Probe{Fact: "fixture.detach", Exec: script,
		Pattern: `fixture (?P<v>[\d.]+)`, TimeoutSeconds: 1})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Run = %q, %v; want a timeout error", got, err)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("Run took %s; a detached child must not hold the wait past the deadline + the bound", elapsed)
	}
}

// TestProbeOutputSecretDropped: the probe's output goes through
// secrets.Clean before the pattern reads it — a secret the command
// printed is dropped and counted, never returned: the clean value
// comes out, and a pattern aimed at the secret matches nothing.
func TestProbeOutputSecretDropped(t *testing.T) {
	// Built at runtime: the canary must not be a literal in the
	// repo (it goes public).
	canary := "sk-" + strings.Repeat("Zz9", 10)
	dir := t.TempDir()
	script := fixtureScript(t, dir, "secret.sh",
		"echo \"token: $1 and fixture 2.0.1\"")
	base := store.Probe{Fact: "fixture.secret", Exec: script,
		Args: []string{canary}, Pattern: `fixture (?P<v>[\d.]+)`, TimeoutSeconds: 5}
	got, err := Run(base)
	if err != nil || got != "2.0.1" {
		t.Fatalf("Run = %q, %v; want the clean value 2.0.1", got, err)
	}
	if strings.Contains(got, "sk-") {
		t.Fatalf("the returned value carries the secret span")
	}
	_, err = Run(store.Probe{Fact: "fixture.secret", Exec: script,
		Args: []string{canary}, Pattern: `(?P<v>sk-[A-Za-z0-9]{20,})`, TimeoutSeconds: 5})
	if err == nil || !strings.Contains(err.Error(), "no match") {
		t.Fatalf("Run of a pattern aimed at the secret = %v; want a no-match error (the secret is dropped, not returned)", err)
	}
}
