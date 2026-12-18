package main

import (
	"runtime/debug"
	"testing"
)

func buildInfo(version string) *debug.BuildInfo {
	return &debug.BuildInfo{Main: debug.Module{Path: "github.com/StefVanG/memorai", Version: version}}
}

// TestResolveVersion: the ldflags value (set by the release build)
// wins whenever it is not the "dev" placeholder; otherwise a
// go install …@vX.Y.Z build reports its version from the build
// info, while a plain go build ("(devel)") and a missing build
// info keep "dev".
func TestResolveVersion(t *testing.T) {
	cases := []struct {
		name   string
		ldflag string
		info   *debug.BuildInfo
		ok     bool
		want   string
	}{
		{"ldflags value wins over build info", "v1.2.3", buildInfo("v9.9.9"), true, "v1.2.3"},
		{"build info replaces dev", "dev", buildInfo("v0.2.0"), true, "v0.2.0"},
		{"devel build stays dev", "dev", buildInfo("(devel)"), true, "dev"},
		{"no build info stays dev", "dev", nil, false, "dev"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveVersion(tc.ldflag, tc.info, tc.ok); got != tc.want {
				t.Fatalf("resolveVersion(%q, build info %v) = %q; want %q",
					tc.ldflag, tc.ok, got, tc.want)
			}
		})
	}
}
