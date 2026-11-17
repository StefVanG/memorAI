// Package probe runs the allowlisted machine commands of the
// config's probes list and reads one value from their output (phase
// 2, task 6, design §4): the exact executable and args from the
// config, no shell, a fixed environment (PATH and HOME only), a
// timeout, stdout and stderr capped together, and the output
// secret-cleaned before the pattern reads it. It never runs
// anything that is not in the config.
package probe

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// outputCap is the most a probe may print to stdout and stderr
// together: a runaway probe must not fill memory or the terminal.
const outputCap = 64 << 10

// Run executes p — the config's allowlisted command, exactly as
// listed (design §4) — and returns group v of the first match of
// p.Pattern in the output. The output goes through secrets.Clean
// first, so a secret the command printed is dropped and counted,
// never returned (design §8); a timeout or a non-zero exit is an
// error, and an output the pattern does not match is one too: the
// caller leaves the fact as it is.
func Run(p store.Probe) (string, error) {
	re, err := regexp.Compile(p.Pattern)
	if err != nil {
		return "", fmt.Errorf("memorai: probe %s: pattern: %v", p.Fact, err)
	}
	vIdx := 0
	found := false
	for i, name := range re.SubexpNames() {
		if name == "v" {
			vIdx, found = i, true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("memorai: probe %s: the pattern has no group v", p.Fact)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(p.TimeoutSeconds)*time.Second)
	defer cancel()
	cmd := exec.Command(p.Exec, p.Args...)
	// The fixed environment (design §4): PATH and HOME only —
	// nothing the machine's shell carries.
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.Getenv("HOME")
	}
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home}
	var out cappedWriter
	cmd.Stdout = &out
	cmd.Stderr = &out
	// The probe's script may spawn children, and the timeout must
	// kill them with it: the script runs in its own process group,
	// and the deadline kills the whole group. A child that outlived
	// the script would hold the output pipes and make the wait run
	// far past the deadline — a child in its own process group
	// (set -m) even beats the group-kill — so the pipe wait is
	// bounded: WaitDelay caps how long the wait can outlive the
	// process, whatever the children do (Codex fix A.5).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("memorai: probe %s: %v", p.Fact, err)
	}
	pgid := cmd.Process.Pid
	go func() {
		<-ctx.Done()
		syscall.Kill(-pgid, syscall.SIGKILL)
	}()
	runErr := cmd.Wait()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return "", fmt.Errorf("memorai: probe %s: %s timed out after %ds", p.Fact, filepath.Base(p.Exec), p.TimeoutSeconds)
	case runErr != nil:
		return "", fmt.Errorf("memorai: probe %s: %v", p.Fact, runErr)
	}
	cleaned, _ := secrets.Clean(out.String())
	m := re.FindStringSubmatchIndex(cleaned)
	if m == nil || m[2*vIdx] < 0 {
		return "", fmt.Errorf("memorai: probe %s: the output has no match for the pattern", p.Fact)
	}
	return cleaned[m[2*vIdx]:m[2*vIdx+1]], nil
}

// cappedWriter is a bytes.Buffer with a hard cap on its total size:
// it is shared by the probe's stdout and stderr (the cap is on the
// two together), and past the cap it keeps accepting — and dropping
// — bytes, so a writer that does not check lengths never blocks.
type cappedWriter struct {
	buf    bytes.Buffer
	capped bool
}

// Write implements io.Writer.
func (w *cappedWriter) Write(b []byte) (int, error) {
	if w.capped {
		return len(b), nil
	}
	if space := outputCap - w.buf.Len(); len(b) >= space {
		w.buf.Write(b[:space])
		w.capped = true
		return len(b), nil
	}
	return w.buf.Write(b)
}

func (w *cappedWriter) String() string { return w.buf.String() }
