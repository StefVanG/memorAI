// connect_cli_test.go: the memorai connect CLI on the hermetic seam
// — no TTY and no --yes prints the plan and changes nothing.
package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/connect"
)

// TestCLIConnectNoTTYNoYes: without a TTY and without --yes, connect
// prints the planned actions and exits 0 without writing any file.
func TestCLIConnectNoTTYNoYes(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	fhome := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "QWEN_HOME"} {
		t.Setenv(k, "")
	}
	oldEnv, oldTTY := connectBuildEnv, connectTTY
	connectBuildEnv = func() (connect.Env, error) {
		return connect.Env{
			Home:     fhome,
			DataHome: home,
			Bin:      "/opt/memorai",
			LookPath: func(string) (string, error) { return "/usr/bin/tool", nil },
			Run:      func(string, ...string) ([]byte, error) { return nil, errors.New("no such server") },
		}, nil
	}
	connectTTY = func(io.Reader) bool { return false }
	defer func() { connectBuildEnv, connectTTY = oldEnv, oldTTY }()

	if rc := Run([]string{"connect"}, &out, &errOut, now); rc != 0 {
		t.Fatalf("connect exited %d, want 0 (no TTY, no --yes): %s%s", rc, out.String(), errOut.String())
	}
	s := out.String()
	for _, want := range []string{
		"claude-code:",
		"codex:",
		"qwen-code:",
		"settings.json",
		"nothing changed (run again with --yes to apply)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("connect output lacks %q:\n%s", want, s)
		}
	}
	// No file of any tool was written or created.
	for _, p := range []string{
		filepath.Join(fhome, ".claude", "settings.json"),
		filepath.Join(fhome, ".codex", "hooks.json"),
		filepath.Join(fhome, ".qwen", "settings.json"),
		filepath.Join(fhome, ".claude"),
		filepath.Join(fhome, ".codex"),
		filepath.Join(fhome, ".qwen"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("connect (no TTY, no --yes) created %s", p)
		}
	}
}
