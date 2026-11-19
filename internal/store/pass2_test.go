// The pass-2 agent markers config key (phase 3, task 2):
// pass2_agent_markers defaults to the built-in lowercase phrases, an
// explicit list replaces the default (a null keeps it), and an empty
// or non-lowercase phrase is a config error naming the key.
package store

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// wantPass2Markers is the brief's default marker list, as a test-side
// expectation independent of the config code.
var wantPass2Markers = []string{
	"decided", "decision", "instead", "because", "the reason",
	"failed", "fails", "doesn't work", "does not work", "didn't work",
	"reverted", "revert", "wrong", "mistake", "root cause", "fixed by",
	"abbiamo deciso", "perché", "non funziona", "sbagliato",
}

func TestLoadConfigPass2AgentMarkers(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !reflect.DeepEqual(cfg.Pass2AgentMarkers, wantPass2Markers) {
		t.Fatalf("Pass2AgentMarkers = %v, want the built-in list %v", cfg.Pass2AgentMarkers, wantPass2Markers)
	}

	// An explicit list replaces the default.
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"pass2_agent_markers\": [\"we decided\", \"usiamo \"]\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (explicit): %v", err)
	}
	if got := cfg.Pass2AgentMarkers; !reflect.DeepEqual(got, []string{"we decided", "usiamo "}) {
		t.Fatalf("Pass2AgentMarkers = %v, want the explicit list", got)
	}

	// A JSON null keeps the built-in list.
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n  \"pass2_agent_markers\": null\n}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (null): %v", err)
	}
	if !reflect.DeepEqual(cfg.Pass2AgentMarkers, wantPass2Markers) {
		t.Fatalf("Pass2AgentMarkers = %v after null, want the built-in list", cfg.Pass2AgentMarkers)
	}

	cases := []struct {
		name string
		body string
		want string
	}{
		{"empty phrase", `{"pass2_agent_markers": ["decided", ""]}`, "pass2_agent_markers"},
		{"non-lowercase phrase", `{"pass2_agent_markers": ["Decided"]}`, "Decided"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(tc.body+"\n"), 0o600); err != nil {
				t.Fatalf("write config.json: %v", err)
			}
			_, err := LoadConfig(home)
			if err == nil {
				t.Fatalf("LoadConfig accepted %s; want a config error", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err.Error(), tc.want)
			}
		})
	}
}

// TestLoadConfigPass2Quality (phase 3, task 5): pass2_min_decided and
// pass2_max_reject_rate resolve to their defaults (10, 0.3) when
// absent or zero, an explicit value is used as written, and a
// negative value or a rate outside (0,1] is a config error naming the
// key.
func TestLoadConfigPass2Quality(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	// Absent: the zero config values resolve to the defaults.
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Pass2MinDecided != 0 || cfg.Pass2MaxRejectRate != 0 {
		t.Fatalf("defaults = (%d, %v), want zero config values (Pass2Quality applies the defaults)",
			cfg.Pass2MinDecided, cfg.Pass2MaxRejectRate)
	}
	if min, rate := cfg.Pass2Quality(); min != 10 || rate != 0.3 {
		t.Fatalf("Pass2Quality = (%d, %v), want (10, 0.3)", min, rate)
	}

	// An explicit value is used as written.
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte(`{"pass2_min_decided": 5, "pass2_max_reject_rate": 0.5}`+"\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err = LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig (explicit): %v", err)
	}
	if min, rate := cfg.Pass2Quality(); min != 5 || rate != 0.5 {
		t.Fatalf("Pass2Quality = (%d, %v), want (5, 0.5)", min, rate)
	}

	cases := []struct {
		name string
		body string
		min  int
		rate float64
		want string
	}{
		{"zero keeps the defaults", `{"pass2_min_decided": 0, "pass2_max_reject_rate": 0}`, 10, 0.3, ""},
		{"rate 1 is allowed", `{"pass2_max_reject_rate": 1}`, 10, 1, ""},
		{"negative min refused", `{"pass2_min_decided": -1}`, 0, 0, "pass2_min_decided"},
		{"rate above 1 refused", `{"pass2_max_reject_rate": 1.5}`, 0, 0, "pass2_max_reject_rate"},
		{"negative rate refused", `{"pass2_max_reject_rate": -0.1}`, 0, 0, "pass2_max_reject_rate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(tc.body+"\n"), 0o600); err != nil {
				t.Fatalf("write config.json: %v", err)
			}
			cfg, err := LoadConfig(home)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("LoadConfig: %v", err)
				}
				if min, rate := cfg.Pass2Quality(); min != tc.min || rate != tc.rate {
					t.Fatalf("Pass2Quality = (%d, %v), want (%d, %v)", min, rate, tc.min, tc.rate)
				}
			} else if err == nil {
				t.Fatalf("LoadConfig accepted %s; want a config error", tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name %s", err.Error(), tc.want)
			}
		})
	}
}
