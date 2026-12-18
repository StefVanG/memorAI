package cli_test

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/cli"
)

// TestVersionCommand: `version` and `--version` print the build
// version and nothing else: they need no initialized home, and an
// empty home stays empty — the command must not create a config or a
// database in it.
func TestVersionCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)

	cli.Version = "v9.9.9-test"
	defer func() { cli.Version = "dev" }()

	for _, args := range [][]string{{"version"}, {"--version"}} {
		var out, errOut bytes.Buffer
		if rc := cli.Run(args, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("%v exited %d: %s", args, rc, errOut.String())
		}
		if got := out.String(); got != "memorai v9.9.9-test\n" {
			t.Fatalf("%v stdout is %q, want %q", args, got, "memorai v9.9.9-test\n")
		}
		if entries, err := os.ReadDir(home); err != nil {
			t.Fatalf("read home: %v", err)
		} else if len(entries) != 0 {
			t.Fatalf("home not empty after %v: %v", args, entries)
		}
	}
}
