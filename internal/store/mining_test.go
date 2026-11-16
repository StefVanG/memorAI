// The mining config keys (phase 2, task 3): mining_markers,
// mining_max_turn_chars, mining_skip_prefixes and mining_queue_max
// are accepted by the strict key list, absent from the default config
// (zero: the extractor applies its defaults at read time) and
// validated — a negative cap, an unknown marker kind, or an empty
// phrase or prefix is a config error naming the key.
package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadConfigMiningDefaults: the four mining keys are absent from
// the default config (zero values: the defaults apply where the
// values are used, not in the config) and LoadConfig reads a config
// without them.
func TestLoadConfigMiningDefaults(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.MiningMarkers) != 0 {
		t.Errorf("MiningMarkers = %v, want empty by default", cfg.MiningMarkers)
	}
	if cfg.MiningMaxTurnChars != 0 {
		t.Errorf("MiningMaxTurnChars = %d, want 0 by default (the extractor applies its default)", cfg.MiningMaxTurnChars)
	}
	if len(cfg.MiningSkipPrefixes) != 0 {
		t.Errorf("MiningSkipPrefixes = %v, want empty by default", cfg.MiningSkipPrefixes)
	}
	if cfg.MiningQueueMax != 0 {
		t.Errorf("MiningQueueMax = %d, want 0 by default (the backfill applies its default)", cfg.MiningQueueMax)
	}
}

// TestLoadConfigMiningKeys: a config that carries the four mining
// keys reads them back unchanged.
func TestLoadConfigMiningKeys(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte("{\n"+
			"  \"mining_markers\": {\"note\": [\"keep in mind\", \"ricorda\"]},\n"+
			"  \"mining_max_turn_chars\": 500,\n"+
			"  \"mining_skip_prefixes\": [\"autofix-pr\"],\n"+
			"  \"mining_queue_max\": 50\n"+
			"}\n"), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	cfg, err := LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	want := []string{"keep in mind", "ricorda"}
	got := cfg.MiningMarkers["note"]
	if len(got) != len(want) {
		t.Fatalf("MiningMarkers[note] = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("MiningMarkers[note][%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if len(cfg.MiningMarkers) != 1 {
		t.Errorf("MiningMarkers has %d kinds, want 1: %v", len(cfg.MiningMarkers), cfg.MiningMarkers)
	}
	if cfg.MiningMaxTurnChars != 500 {
		t.Errorf("MiningMaxTurnChars = %d, want 500", cfg.MiningMaxTurnChars)
	}
	if len(cfg.MiningSkipPrefixes) != 1 || cfg.MiningSkipPrefixes[0] != "autofix-pr" {
		t.Errorf("MiningSkipPrefixes = %v, want [autofix-pr]", cfg.MiningSkipPrefixes)
	}
	if cfg.MiningQueueMax != 50 {
		t.Errorf("MiningQueueMax = %d, want 50", cfg.MiningQueueMax)
	}
}

// TestLoadConfigMiningValidation: a negative mining_max_turn_chars or
// mining_queue_max is a config error naming the key; a marker kind the
// extractor does not know is a config error naming the kind; an empty
// phrase or an empty skip prefix is a config error naming the key.
func TestLoadConfigMiningValidation(t *testing.T) {
	home := t.TempDir()
	if err := Init(home); err != nil {
		t.Fatalf("Init: %v", err)
	}
	cases := []struct {
		name string
		body string
		want string
	}{
		{"negative mining_max_turn_chars", `{"mining_max_turn_chars": -1}`, "mining_max_turn_chars"},
		{"negative mining_queue_max", `{"mining_queue_max": -5}`, "mining_queue_max"},
		{"unknown marker kind", `{"mining_markers": {"nope": ["x"]}}`, "nope"},
		{"empty marker phrase", `{"mining_markers": {"note": [""]}}`, "mining_markers"},
		{"empty skip prefix", `{"mining_skip_prefixes": [""]}`, "mining_skip_prefixes"},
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
