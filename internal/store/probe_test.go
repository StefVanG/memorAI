// The config's probe allowlist (phase 2, task 6, design §4): the
// syntax is checked at config read and every error names the fact;
// whether the exec exists is not checked at load, so a config from
// another machine still loads.
package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// probeConfig initialises a home and writes a config.json carrying
// the single probe entry.
func probeConfig(t *testing.T, entry string) string {
	t.Helper()
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"probes\": ["+entry+"]\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	return home
}

// TestConfigRejectsBadProbe: a probe entry whose syntax is bad — a
// relative exec, a pattern without the value group v, a pattern that
// does not compile, a timeout outside 1-30 — is a config error that
// names the fact.
func TestConfigRejectsBadProbe(t *testing.T) {
	cases := []struct {
		name   string
		entry  string
		assert string
	}{
		{"relative exec",
			`{"fact":"x.version","exec":"bin/x","args":[],"pattern":"x (?P<v>[0-9]+)","timeout_seconds":5}`,
			"absolute"},
		{"no group v",
			`{"fact":"x.version","exec":"/usr/bin/x","args":[],"pattern":"x ([0-9]+)","timeout_seconds":5}`,
			"group v"},
		{"bad pattern",
			`{"fact":"x.version","exec":"/usr/bin/x","args":[],"pattern":"x (?P<v","timeout_seconds":5}`,
			"pattern"},
		{"timeout 0",
			`{"fact":"x.version","exec":"/usr/bin/x","args":[],"pattern":"x (?P<v>[0-9]+)","timeout_seconds":0}`,
			"timeout_seconds"},
		{"timeout 31",
			`{"fact":"x.version","exec":"/usr/bin/x","args":[],"pattern":"x (?P<v>[0-9]+)","timeout_seconds":31}`,
			"timeout_seconds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := probeConfig(t, tc.entry)
			_, err := LoadConfig(home)
			if err == nil {
				t.Fatalf("LoadConfig accepted %s; want a config error", tc.name)
			}
			if !strings.Contains(err.Error(), "x.version") {
				t.Errorf("error %q does not name the fact", err)
			}
			if !strings.Contains(err.Error(), tc.assert) {
				t.Errorf("error %q does not name the problem (%s)", err, tc.assert)
			}
		})
	}
}

// TestConfigWithMissingExecLoads: whether the exec exists is not
// checked at config read — a config written on another machine
// carries probes whose executables this machine does not have, and
// it must still load; verify and the restore report say what is
// missing.
func TestConfigWithMissingExecLoads(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "never-installed")
	home := probeConfig(t, `{"fact":"x.version","exec":"`+missing+
		`","args":["version"],"pattern":"x (?P<v>[0-9]+)","timeout_seconds":10}`)
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig with a missing exec: %v (a config from another machine must load)", err)
	}
	if len(cfg.Probes) != 1 || cfg.Probes[0].Exec != missing {
		t.Fatalf("Probes = %+v; want the entry kept", cfg.Probes)
	}
}

// TestConfigMachineKindsDefault: machine_kinds defaults to version,
// port and path — the kinds the restore demotes on a new machine
// (design §8) — and a config that lists kinds keeps exactly those.
func TestConfigMachineKindsDefault(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	want := []string{"version", "port", "path"}
	if len(cfg.MachineKinds) != len(want) {
		t.Fatalf("MachineKinds = %v, want %v", cfg.MachineKinds, want)
	}
	for i := range want {
		if cfg.MachineKinds[i] != want[i] {
			t.Errorf("MachineKinds[%d] = %q, want %q", i, cfg.MachineKinds[i], want[i])
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"machine_kinds\": [\"version\"]\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (machine_kinds): %v", err)
	}
	if len(cfg.MachineKinds) != 1 || cfg.MachineKinds[0] != "version" {
		t.Fatalf("MachineKinds = %v, want [version]", cfg.MachineKinds)
	}
}
