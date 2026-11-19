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
