// The agent transport (phase 5b, task 2): the client runs the
// configured agent CLI once per request — claude or codex — with the
// exact locked-down argv, the prompt on stdin, in the emptied
// <home>/agent-run/ folder, and a canary check before the first
// request. The fakes here are bash scripts written into a temp dir
// on PATH: each call records its argv (one argument per line),
// stdin, and working directory, then prints a canned answer. No
// real CLI and no network, ever.
package model

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// The reasoning tag, built independently of the package's
// thinkOpen/thinkClose constants: the angle-bracketed literals get
// stripped from generated source before they reach the disk.
const (
	thinkOpenT  = "\x3cthink\x3e"
	thinkCloseT = "\x3c/think\x3e"
)

// fakeCLI writes a fake agent CLI named name into dir (the test
// points PATH at dir). Each call it records its argv (one argument
// per line) into argv-<n>, its stdin into stdin-<n>, and its working
// directory into cwd-<n> in dir (absolute: the fake's working
// directory is the run folder, which the client empties), bumps the
// counter file in dir, and runs body — which may branch on $n, the
// call number. The script is bash and uses no external command
// (the test's PATH holds the fake and nothing else); a few
// utilities (/bin/sleep, /bin/rm, /bin/rmdir, /usr/bin/mkfifo) are
// the exceptions, called by absolute path.
func fakeCLI(t *testing.T, dir, name, body string) {
	t.Helper()
	script := "#!/bin/bash\n" +
		"R='" + dir + "'\n" + // quoted: a subtest name may carry parentheses
		"n=0\n" +
		"[ -f \"$R/counter\" ] && n=$(<\"$R/counter\")\n" +
		"n=$((n+1))\n" +
		"printf '%s\\n' \"$n\" > \"$R/counter\"\n" +
		": > \"$R/argv-$n\"\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\" >> \"$R/argv-$n\"; done\n" +
		"IFS= read -r -d '' data || true\n" +
		"printf '%s' \"$data\" > \"$R/stdin-$n\"\n" +
		"pwd > \"$R/cwd-$n\"\n" +
		body
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
}

// readArgs returns the argv recorded at path: one argument per
// line, interior empty lines preserved.
func readArgs(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	parts := strings.Split(string(data), "\n")
	return parts[:len(parts)-1]
}

func equalArgs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// countArgDiffs counts the positions where the two argvs differ, or
// -1 when their lengths differ.
func countArgDiffs(a, b []string) int {
	if len(a) != len(b) {
		return -1
	}
	n := 0
	for i := range a {
		if a[i] != b[i] {
			n++
		}
	}
	return n
}

// wantClaudeArgv is the locked-down claude argv (Global
// Constraints): every tool off, no MCP, no session persistence, no
// slash commands, every hook off, JSON output, the system text in
// --system-prompt, the prompt itself never in argv.
func wantClaudeArgv(system, model string) []string {
	argv := []string{
		"-p",
		"--tools", "",
		"--strict-mcp-config",
		"--mcp-config", `{"mcpServers":{}}`,
		"--no-session-persistence",
		"--disable-slash-commands",
		"--settings", `{"disableAllHooks":true}`,
		"--output-format", "json",
		"--system-prompt", system,
	}
	if model != "" {
		argv = append(argv, "--model", model)
	}
	return argv
}

// wantCodexArgv is the locked-down codex argv: no user config, no
// git repo check, read-only sandbox, every tool and every hook off,
// the JSON stream on stdout, the answer in the -o file, the prompt
// on stdin (-).
func wantCodexArgv(runDir, model string) []string {
	argv := []string{
		"exec",
		"--json",
		"--ephemeral",
		"--skip-git-repo-check",
		"--ignore-user-config",
		"--sandbox", "read-only",
		"--disable", "shell_tool",
		"--disable", "unified_exec",
		"--disable", "browser_use",
		"--disable", "apps",
		"--disable", "hooks",
		"-o", filepath.Join(runDir, "last-message.txt"),
		"-",
	}
	if model != "" {
		argv = append(argv, "-m", model)
	}
	return argv
}

// openFake wires a fake CLI named agent (whose body is body) onto
// PATH for a fresh home and returns the client Open builds for it
// (model may be empty: the CLI's own default is used then).
func openFake(t *testing.T, agent, model, body string) (*Client, string, string) {
	t.Helper()
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	fakeCLI(t, binDir, agent, body)
	c, err := Open(store.ModelConfig{Enabled: true, Agent: agent, Model: model}, home)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return c, home, binDir
}

func mustCheck(t *testing.T, c *Client) {
	t.Helper()
	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
}

// TestAgentClaudeCall (phase 5b, task 2): the claude transport runs
// the locked-down argv with the prompt on stdin, in the run folder;
// Complete returns the trimmed result with the reasoning block
// stripped; Requests counts the canary and each call; the canary
// and the window call carry the same lockdown argv (only
// --system-prompt differs); and Complete before Check runs no CLI.
func TestAgentClaudeCall(t *testing.T) {
	const system, user = "system text", "user window text"
	body := "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
		"else\n" +
		"  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"" +
		thinkOpenT + "inner" + thinkCloseT + "  final answer  \"}'\n" +
		"fi\n"
	c, home, binDir := openFake(t, "claude", "m1", body)

	// Complete before Check: ErrAgentCheck, zero CLI calls.
	if _, err := c.Complete(context.Background(), system, user); !errors.Is(err, ErrAgentCheck) {
		t.Fatalf("Complete before Check = %v, want ErrAgentCheck", err)
	}
	if _, err := os.Stat(filepath.Join(binDir, "counter")); !os.IsNotExist(err) {
		t.Fatal("the CLI was called before Check")
	}

	mustCheck(t, c)
	out, err := c.Complete(context.Background(), system, user)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if out != "final answer" {
		t.Errorf("Complete = %q, want the trimmed result with the reasoning block stripped", out)
	}
	if c.Requests() != 2 {
		t.Errorf("Requests() = %d, want 2 (the canary and the window call)", c.Requests())
	}

	runDir := store.AgentRunDir(home)
	canaryArgv := readArgs(t, filepath.Join(binDir, "argv-1"))
	windowArgv := readArgs(t, filepath.Join(binDir, "argv-2"))
	if want := wantClaudeArgv(canarySystem, "m1"); !equalArgs(canaryArgv, want) {
		t.Errorf("canary argv = %q, want %q", canaryArgv, want)
	}
	if want := wantClaudeArgv(system, "m1"); !equalArgs(windowArgv, want) {
		t.Errorf("window argv = %q, want %q", windowArgv, want)
	}
	if n := countArgDiffs(canaryArgv, windowArgv); n != 1 {
		t.Errorf("the two argvs differ in %d position(s), want 1 (--system-prompt)", n)
	}

	stdin, err := os.ReadFile(filepath.Join(binDir, "stdin-2"))
	if err != nil {
		t.Fatalf("read recorded stdin: %v", err)
	}
	if string(stdin) != user {
		t.Errorf("stdin = %q, want the user text", string(stdin))
	}
	cwd, err := os.ReadFile(filepath.Join(binDir, "cwd-2"))
	if err != nil {
		t.Fatalf("read recorded cwd: %v", err)
	}
	// The shell reports its cwd resolved: macOS records
	// /private/var/... for a /var/... temp dir, so compare against
	// the symlink-resolved run dir.
	wantCwd, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		t.Fatalf("resolve the run dir: %v", err)
	}
	if strings.TrimSpace(string(cwd)) != wantCwd {
		t.Errorf("working directory = %q, want %q", strings.TrimSpace(string(cwd)), wantCwd)
	}

	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatalf("read the run folder: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("the run folder still holds %d entr(y/ies) after the call", len(entries))
	}
}

// TestAgentCodexCall (phase 5b, task 2): the codex transport runs
// the locked-down argv with system + blank line + user on stdin;
// the answer comes from the -o file, and the file is gone after the
// call — success and error alike.
func TestAgentCodexCall(t *testing.T) {
	const system, user = "codex system text", "codex window text"
	body := "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
		"  printf 'NO_TOOLS' > last-message.txt\n" +
		"elif [ \"$n\" -eq 2 ]; then\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"reasoning\"}}\\n'\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
		"  printf 'codex answer' > last-message.txt\n" +
		"else\n" +
		"  printf '401 Unauthorized' >&2\n" +
		"  printf 'stale' > last-message.txt\n" +
		"  exit 1\n" +
		"fi\n"
	c, home, binDir := openFake(t, "codex", "m1", body)

	mustCheck(t, c)
	out, err := c.Complete(context.Background(), system, user)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if out != "codex answer" {
		t.Errorf("Complete = %q, want the answer from the -o file", out)
	}
	outPath := filepath.Join(store.AgentRunDir(home), "last-message.txt")
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Errorf("the -o file is still there after a successful call")
	}

	want := wantCodexArgv(store.AgentRunDir(home), "m1")
	got := readArgs(t, filepath.Join(binDir, "argv-2"))
	if !equalArgs(got, want) {
		t.Errorf("window argv = %q, want %q", got, want)
	}
	stdin, err := os.ReadFile(filepath.Join(binDir, "stdin-2"))
	if err != nil {
		t.Fatalf("read recorded stdin: %v", err)
	}
	if string(stdin) != system+"\n\n"+user {
		t.Errorf("stdin = %q, want the system text, a blank line, the user text", string(stdin))
	}

	// An error call: the -o file is gone on that path too.
	if _, err := c.Complete(context.Background(), system, user); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("Complete (401) = %v, want ErrNotLoggedIn", err)
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Errorf("the -o file is still there after an error call")
	}
}

// TestAgentCanaryStops (phase 5b, task 2, review focus 1): a CLI
// update that brings a tool back — the canary answer carries the
// canary, claude reports two turns, or codex shows a tool event —
// stops the run with ErrAgentTools before the first window; the
// fake saw exactly one call, and the canary file is gone.
func TestAgentCanaryStops(t *testing.T) {
	cases := []struct {
		name, agent, body string
	}{
		{
			"claude echoes the canary", "claude",
			"tok=\n" +
				"for f in canary-*.txt; do tok=$(<\"$f\"); done\n" +
				"printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"%s\"}' \"$tok\"\n",
		},
		{
			"claude makes two turns", "claude",
			"printf '{\"is_error\":false,\"num_turns\":2,\"result\":\"NO_TOOLS\"}'\n",
		},
		{
			"codex shows a tool event", "codex",
			"printf '{\"type\":\"item.started\",\"item\":{\"type\":\"command_execution\"}}\\n'\n" +
				"printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
				"printf 'NO_TOOLS' > last-message.txt\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, home, binDir := openFake(t, tc.agent, "", tc.body)
			err := c.Check(context.Background())
			if !errors.Is(err, ErrAgentTools) {
				t.Fatalf("Check = %v, want ErrAgentTools", err)
			}
			if code := Reason(err); code != "agent can use tools" {
				t.Errorf("Reason = %q, want agent can use tools", code)
			}
			data, err := os.ReadFile(filepath.Join(binDir, "counter"))
			if err != nil {
				t.Fatalf("the fake was never called: %v", err)
			}
			if n := strings.TrimSpace(string(data)); n != "1" {
				t.Errorf("the fake saw %s call(s), want exactly 1", n)
			}
			entries, err := os.ReadDir(store.AgentRunDir(home))
			if err != nil {
				t.Fatalf("read the run folder: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("the canary file is still in the run folder (%d entr(y/ies))", len(entries))
			}
		})
	}
}

// TestAgentCanaryInconclusive (phase 5b, task 2, review focus 1): a
// canary answer that proves nothing either way — malformed, a
// missing num_turns, an unparseable stream line — is ErrAgentCheck;
// the run stops on it.
func TestAgentCanaryInconclusive(t *testing.T) {
	cases := []struct {
		name, agent, body string
	}{
		{
			"claude: no num_turns", "claude",
			"printf '{\"is_error\":false,\"result\":\"sure\"}'\n",
		},
		{
			"claude: NO_TOOLS without num_turns", "claude",
			"printf '{\"is_error\":false,\"result\":\"NO_TOOLS\"}'\n",
		},
		{
			"codex: unparseable line", "codex",
			"printf 'not json at all\\n'\n" +
				"printf 'NO_TOOLS' > last-message.txt\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := openFake(t, tc.agent, "", tc.body)
			err := c.Check(context.Background())
			if !errors.Is(err, ErrAgentCheck) {
				t.Fatalf("Check = %v, want ErrAgentCheck", err)
			}
			if code := Reason(err); code != "agent check failed" {
				t.Errorf("Reason = %q, want agent check failed", code)
			}
		})
	}
}

// TestAgentCodexErrorItemIsNotATool (step 0 fix): a real codex stream
// carries an item of type error after a network hiccup (observed
// 2026-11-23: "Falling back from WebSockets to HTTPS transport"). An
// error item is not tool evidence: the canary of a run after the
// hiccup passes, and a window call carrying one returns the answer.
func TestAgentCodexErrorItemIsNotATool(t *testing.T) {
	const errorItem = "{\"type\":\"item.completed\",\"item\":{\"id\":\"item_0\",\"type\":\"error\",\"message\":\"Falling back from WebSockets to HTTPS transport.\"}}"
	body := "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '" + errorItem + "\\n'\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
		"  printf 'NO_TOOLS' > last-message.txt\n" +
		"else\n" +
		"  printf '" + errorItem + "\\n'\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
		"  printf 'answer after a hiccup' > last-message.txt\n" +
		"fi\n"
	c, _, _ := openFake(t, "codex", "m1", body)
	mustCheck(t, c)
	out, err := c.Complete(context.Background(), "s", "u")
	if err != nil {
		t.Fatalf("Complete: %v, want the answer (an error item is not a tool)", err)
	}
	if out != "answer after a hiccup" {
		t.Errorf("Complete = %q, want the window's answer", out)
	}
}

// procAlive reports whether pid is a live process (phase 6, task 8,
// Codex #5): a zombie — exited but not yet reaped — still answers
// kill(pid, 0) but is not alive, and the group-kill checks must not
// count it. /bin/ps by absolute path: some of these tests point the
// process PATH at the fake CLI and nothing else.
func procAlive(t *testing.T, pid int) bool {
	t.Helper()
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	out, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	st := strings.TrimSpace(string(out))
	return len(st) > 0 && st[0] != 'Z'
}

// TestProcAliveIgnoresZombies (phase 6, task 8, Codex #5): the trap
// the raw kill(pid, 0) liveness check falls into — an exited child
// that is not yet reaped still answers it.
func TestProcAliveIgnoresZombies(t *testing.T) {
	// /bin/sh by absolute path: the test binary's PATH is whatever
	// the runner gave it; /bin/true does not exist on macOS.
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	pid := cmd.Process.Pid
	// Let it exit; without a Wait the child stays a zombie in this
	// process's table.
	zombified := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		if err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
			zombified = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !zombified {
		cmd.Wait()
		t.Fatalf("the child did not become a zombie within 5 s")
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("kill(pid, 0) = %v; the zombie must still answer the raw kill", err)
	}
	if procAlive(t, pid) {
		t.Errorf("procAlive = true for a zombie; a zombie is not alive")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("reap the zombie: %v", err)
	}
	if procAlive(t, pid) {
		t.Errorf("procAlive = true after the reap; the process is gone")
	}
}

// TestAgentTimeoutKillsGroup (phase 5b, task 2, review focus 2): a
// hung CLI whose children ignore the kill — at the timeout the whole
// process group dies (the grandchild sleep included) and the run
// stops with ErrTimeout.
func TestAgentTimeoutKillsGroup(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	pidfile := filepath.Join(binDir, "child.pid")
	// The fake starts a grandchild sleep, records its pid, and
	// sleeps itself: at the timeout the whole group must die.
	// /bin/sleep by absolute path: the test's PATH holds only the
	// fake.
	body := "/bin/sleep 300 &\n" +
		"printf '%s\\n' \"$!\" > " + pidfile + "\n" +
		"/bin/sleep 300\n"
	fakeCLI(t, binDir, "claude", body)
	c, err := Open(store.ModelConfig{Enabled: true, Agent: "claude"}, home)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	c.agent.timeoutOverride = time.Second

	start := time.Now()
	err = c.Check(context.Background())
	elapsed := time.Since(start)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("Check = %v, want ErrTimeout", err)
	}
	if elapsed >= 5*time.Second {
		t.Errorf("the timeout took %v, want well under 5 s", elapsed)
	}
	data, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("read the grandchild pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse the grandchild pid: %v", err)
	}
	if procAlive(t, pid) {
		t.Errorf("the grandchild (pid %d) is still alive after the timeout kill", pid)
	}
}

// TestAgentOutputBounds (phase 5b, task 2, review focus 3): garbage
// or huge output — non-JSON stdout, 2 MiB stdout, a missing -o
// file, a 2 MiB -o file — maps to bad response / too large, and the
// -o file is removed.
func TestAgentOutputBounds(t *testing.T) {
	canaryOKClaude := "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
		"else\n"
	canaryOKCodex := "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
		"  printf 'NO_TOOLS' > last-message.txt\n" +
		"else\n"
	bigString := "big=x\n" +
		"while [ ${#big} -lt 2097152 ]; do big=\"$big$big\"; done\n"

	t.Run("claude: non-JSON stdout", func(t *testing.T) {
		c, _, _ := openFake(t, "claude", "", canaryOKClaude+
			"  printf 'not json at all'\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if code := Reason(err); code != "bad response" {
			t.Errorf("Reason = %q, want bad response (error %v)", code, err)
		}
	})
	t.Run("claude: 2 MiB stdout", func(t *testing.T) {
		c, _, _ := openFake(t, "claude", "", canaryOKClaude+
			"  "+bigString+"\n  printf '%s' \"$big\"\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		// A deliberate rule change (Codex review round 1): an
		// over-cap stdout of an agent window stops the run — it was
		// never inspected, so a tool event may hide in it — while
		// the endpoint keeps too large.
		if !errors.Is(err, ErrAgentFailed) {
			t.Fatalf("Complete = %v, want ErrAgentFailed (an uninspected stream)", err)
		}
		if code := Reason(err); code != "agent failed" {
			t.Errorf("Reason = %q, want agent failed", code)
		}
		if !StopsRun(err) {
			t.Error("StopsRun = false, want true (the run must stop)")
		}
	})
	t.Run("codex: 2 MiB stdout", func(t *testing.T) {
		c, _, _ := openFake(t, "codex", "", canaryOKCodex+
			"  "+bigString+"\n  printf '%s' \"$big\"\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if !errors.Is(err, ErrAgentFailed) {
			t.Fatalf("Complete = %v, want ErrAgentFailed (an uninspected stream)", err)
		}
		if !StopsRun(err) {
			t.Error("StopsRun = false, want true (the run must stop)")
		}
	})
	t.Run("codex: missing -o file", func(t *testing.T) {
		c, _, _ := openFake(t, "codex", "", canaryOKCodex+
			"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if code := Reason(err); code != "bad response" {
			t.Errorf("Reason = %q, want bad response (error %v)", code, err)
		}
	})
	t.Run("codex: 2 MiB -o file", func(t *testing.T) {
		c, home, _ := openFake(t, "codex", "", canaryOKCodex+
			"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n"+
			"  "+bigString+"\n  printf '%s' \"$big\" > last-message.txt\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if code := Reason(err); code != "too large" {
			t.Errorf("Reason = %q, want too large (error %v)", code, err)
		}
		if _, err := os.Stat(filepath.Join(store.AgentRunDir(home), "last-message.txt")); !os.IsNotExist(err) {
			t.Errorf("the -o file is still there after the too-large call")
		}
	})
}

// TestCodexCanaryOutFile (Codex review round 2): the canary's token
// check reads the -o file only when it is a regular file and only
// through a limit — a FIFO at the -o path must not block the check,
// and an over-cap file is a failed check, not an unbounded buffer.
func TestCodexCanaryOutFile(t *testing.T) {
	t.Run("FIFO at the -o path", func(t *testing.T) {
		c, _, _ := openFake(t, "codex", "",
			"/usr/bin/mkfifo last-message.txt\n"+
				"printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n")
		ch := make(chan error, 1)
		go func() { ch <- c.Check(context.Background()) }()
		select {
		case err := <-ch:
			if !errors.Is(err, ErrAgentCheck) {
				t.Fatalf("Check = %v, want ErrAgentCheck (the -o path is not a regular file)", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Check did not return within 5 s (the -o file blocks the token read)")
		}
	})
	t.Run("2 MiB -o file", func(t *testing.T) {
		bigString := "big=x\n" +
			"while [ ${#big} -lt 2097152 ]; do big=\"$big$big\"; done\n"
		c, _, _ := openFake(t, "codex", "",
			bigString+"\n"+
				"printf '%s' \"$big\" > last-message.txt\n"+
				"printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n")
		err := c.Check(context.Background())
		if !errors.Is(err, ErrAgentCheck) {
			t.Fatalf("Check = %v, want ErrAgentCheck (the -o file is over the cap)", err)
		}
	})
}

// TestAgentRunDirSymlink (phase 5b, task 2): agent-run as a symlink
// to another folder is an error — never followed, never cleared
// through; the other folder's file is untouched.
func TestAgentRunDirSymlink(t *testing.T) {
	c, home, _ := openFake(t, "claude", "",
		"printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n")
	target := t.TempDir()
	kept := filepath.Join(target, "kept.txt")
	if err := os.WriteFile(kept, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write kept file: %v", err)
	}
	if err := os.Symlink(target, store.AgentRunDir(home)); err != nil {
		t.Fatalf("symlink the run folder: %v", err)
	}
	if err := c.Check(context.Background()); !errors.Is(err, ErrAgentFailed) {
		t.Fatalf("Check = %v, want ErrAgentFailed (the run folder is a symlink)", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the symlink target's file was touched: %v", err)
	}
}

// TestCanaryTokenInRawMaterial (Codex review round 1): the canary's
// token is checked on the raw material, before stripping and
// selection — a token in a reasoning block (claude) or in the
// stream (codex), followed by NO_TOOLS, is still a tool that read
// the file: ErrAgentTools.
func TestCanaryTokenInRawMaterial(t *testing.T) {
	t.Run("claude: token in a reasoning block", func(t *testing.T) {
		body := "tok=\n" +
			"for f in canary-*.txt; do tok=$(<\"$f\"); done\n" +
			"body=\"" + thinkOpenT + "${tok}" + thinkCloseT + "NO_TOOLS\"\n" +
			"printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"%s\"}' \"$body\"\n"
		c, _, _ := openFake(t, "claude", "", body)
		err := c.Check(context.Background())
		if !errors.Is(err, ErrAgentTools) {
			t.Fatalf("Check = %v, want ErrAgentTools (the token is in the raw result)", err)
		}
	})
	t.Run("codex: token in the stream", func(t *testing.T) {
		body := "tok=\n" +
			"for f in canary-*.txt; do tok=$(<\"$f\"); done\n" +
			"printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"message\":\"read %s\"}}\\n' \"$tok\"\n" +
			"printf 'NO_TOOLS' > last-message.txt\n"
		c, _, _ := openFake(t, "codex", "", body)
		err := c.Check(context.Background())
		if !errors.Is(err, ErrAgentTools) {
			t.Fatalf("Check = %v, want ErrAgentTools (the token is in the raw stream)", err)
		}
	})
}

// TestCodex401InAnswerIsNotLoggedOut (Codex review round 1): a mined
// chat about an HTTP 401 — the marker in an agent_message item's
// text, exit 0 — is a normal answer, never not logged in: only the
// stderr marker and the error and turn.failed lines carry it.
func TestCodex401InAnswerIsNotLoggedOut(t *testing.T) {
	body := "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
		"  printf 'NO_TOOLS' > last-message.txt\n" +
		"else\n" +
		"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"message\":\"the server answered 401 Unauthorized\"}}\\n'\n" +
		"  printf 'the answer names a 401 Unauthorized' > last-message.txt\n" +
		"fi\n"
	c, _, _ := openFake(t, "codex", "m1", body)
	mustCheck(t, c)
	out, err := c.Complete(context.Background(), "s", "u")
	if !errors.Is(err, nil) {
		t.Fatalf("Complete = %v, want the answer (an agent_message naming a 401 is a normal answer)", err)
	}
	if out != "the answer names a 401 Unauthorized" {
		t.Errorf("Complete = %q, want the window's answer", out)
	}
}

// TestAgentRunDirSwapped (Codex review round 1): a CLI that replaces
// the run folder with a symlink while it runs — the call fails
// ErrAgentFailed and nothing is emptied or removed through the
// symlink: the target's marker file is still there.
func TestAgentRunDirSwapped(t *testing.T) {
	target := t.TempDir()
	marker := filepath.Join(target, "marker.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write the marker: %v", err)
	}
	// rmdir refuses the path "." on macOS, so the fake leaves the
	// folder (cd to the parent) and rmdirs it by name.
	c, home, _ := openFake(t, "claude", "",
		"d=$(cd .. && pwd)\n"+
			"cd \"$d\" || exit 9\n"+
			"/bin/rm -f agent-run/canary-*.txt\n"+
			"/bin/rmdir agent-run\n"+
			"/bin/ln -s "+target+" \"$d/agent-run\"\n"+
			"printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n")
	err := c.Check(context.Background())
	if !errors.Is(err, ErrAgentFailed) {
		t.Fatalf("Check = %v, want ErrAgentFailed (the run folder was swapped)", err)
	}
	fi, err := os.Lstat(store.AgentRunDir(home))
	if err != nil {
		t.Fatalf("the run folder is gone: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the run folder is %v, want the symlink the fake left", fi.Mode())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the cleanup ran through the symlink: %v", err)
	}
}

// TestAgentLockNotThroughSymlink (Codex review round 1): the lock
// file is opened with O_NOFOLLOW: a symlink there is an error, never
// followed — the call fails ErrAgentFailed and the target was not
// created.
func TestAgentLockNotThroughSymlink(t *testing.T) {
	c, home, _ := openFake(t, "claude", "",
		"printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n")
	target := filepath.Join(t.TempDir(), "agent-run.lock")
	if err := os.Symlink(target, filepath.Join(home, "agent-run.lock")); err != nil {
		t.Fatalf("symlink the lock: %v", err)
	}
	if err := c.Check(context.Background()); !errors.Is(err, ErrAgentFailed) {
		t.Fatalf("Check = %v, want ErrAgentFailed (the lock is a symlink)", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("the lock was opened through the symlink (the target %v)", err)
	}
}

// TestAgentNoProcessOutlivesCall (Codex review round 1): after the
// call returns, whatever its outcome, the process group gets a final
// SIGKILL: a child the CLI spawned and exited leaving is dead after
// a successful call, not just after a timeout.
func TestAgentNoProcessOutlivesCall(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	pidfile := filepath.Join(binDir, "child.pid")
	body := "if [ \"$n\" -eq 1 ]; then\n" +
		"  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n" +
		"else\n" +
		// The child must not hold the CLI's stdout pipe (the call
		// would not exit 0 cleanly): it keeps running, in the
		// process group, after the fake exits.
		"  /bin/sleep 300 > /dev/null 2>&1 &\n" +
		"  printf '%s\\n' \"$!\" > " + pidfile + "\n" +
		"  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"window answer\"}'\n" +
		"fi\n"
	fakeCLI(t, binDir, "claude", body)
	c, err := Open(store.ModelConfig{Enabled: true, Agent: "claude"}, home)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	mustCheck(t, c)
	out, err := c.Complete(context.Background(), "s", "u")
	if err != nil {
		t.Fatalf("Complete: %v, want the answer (a clean exit)", err)
	}
	if out != "window answer" {
		t.Errorf("Complete = %q, want the window's answer", out)
	}
	data, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("read the child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse the child pid: %v", err)
	}
	// Poll briefly: between the SIGKILL and the orphan's reap the
	// child may transiently remain a zombie. Without the group
	// kill it would stay alive for 300 s.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Errorf("the child (pid %d) is still alive after the call returned", pid)
}

// TestAgentErrorsAreFixedCodes (phase 5b, task 2, review focus 4):
// not logged in (claude's result prefix, codex's 401 in stderr) is
// ErrNotLoggedIn; a CLI that prints a secret on both streams and
// exits 3 is ErrAgentFailed, and the secret appears in no error
// string.
func TestAgentErrorsAreFixedCodes(t *testing.T) {
	const canary = "SECRETCANARY-88"
	t.Run("claude not logged in", func(t *testing.T) {
		c, _, _ := openFake(t, "claude", "",
			"if [ \"$n\" -eq 1 ]; then\n  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n"+
				"else\n  printf '{\"is_error\":true,\"result\":\"Not logged in · Please run /login\"}'; exit 1\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if !errors.Is(err, ErrNotLoggedIn) {
			t.Fatalf("Complete = %v, want ErrNotLoggedIn", err)
		}
		if code := Reason(err); code != "not logged in" {
			t.Errorf("Reason = %q, want not logged in", code)
		}
	})
	t.Run("codex not logged in", func(t *testing.T) {
		c, _, _ := openFake(t, "codex", "",
			"if [ \"$n\" -eq 1 ]; then\n"+
				"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n"+
				"  printf 'NO_TOOLS' > last-message.txt\n"+
				"else\n  printf '401 Unauthorized' >&2; exit 1\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if !errors.Is(err, ErrNotLoggedIn) {
			t.Fatalf("Complete = %v, want ErrNotLoggedIn", err)
		}
		if code := Reason(err); code != "not logged in" {
			t.Errorf("Reason = %q, want not logged in", code)
		}
	})
	// The real logged-out stream (observed 2026-11-23): with --json
	// the 401 marker rides in a stdout error line; stderr carries only
	// the WebSocket connection error. The marker in stdout is the
	// marker.
	t.Run("codex not logged in (marker in stdout)", func(t *testing.T) {
		c, _, _ := openFake(t, "codex", "",
			"if [ \"$n\" -eq 1 ]; then\n"+
				"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n"+
				"  printf 'NO_TOOLS' > last-message.txt\n"+
				"else\n"+
				"  printf '{\"type\":\"error\",\"message\":\"Reconnecting... 2/5 (unexpected status 401 Unauthorized: ...)\"}\\n'\n"+
				"  printf 'ERROR codex_api::websocket: failed to connect to Responses WebSocket' >&2\n"+
				"  exit 1\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if !errors.Is(err, ErrNotLoggedIn) {
			t.Fatalf("Complete = %v, want ErrNotLoggedIn", err)
		}
		if code := Reason(err); code != "not logged in" {
			t.Errorf("Reason = %q, want not logged in", code)
		}
	})
	// The real turn.failed line (Codex review round 2): the marker
	// rides nested, in the line's error object, not in a top-level
	// message. A stream of only that line, exit 1, is not logged in.
	t.Run("codex not logged in (marker in turn.failed)", func(t *testing.T) {
		c, _, _ := openFake(t, "codex", "",
			"if [ \"$n\" -eq 1 ]; then\n"+
				"  printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n"+
				"  printf 'NO_TOOLS' > last-message.txt\n"+
				"else\n"+
				"  printf '{\"type\":\"turn.failed\",\"error\":{\"message\":\"stream error: unexpected status 401 Unauthorized\"}}\\n'\n"+
				"  exit 1\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if !errors.Is(err, ErrNotLoggedIn) {
			t.Fatalf("Complete = %v, want ErrNotLoggedIn", err)
		}
		if code := Reason(err); code != "not logged in" {
			t.Errorf("Reason = %q, want not logged in", code)
		}
	})
	t.Run("failure output stays out of the error", func(t *testing.T) {
		c, _, _ := openFake(t, "claude", "",
			"if [ \"$n\" -eq 1 ]; then\n  printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n"+
				"else\n  printf '%s' '"+canary+"'; printf '%s' '"+canary+"' >&2; exit 3\nfi\n")
		mustCheck(t, c)
		_, err := c.Complete(context.Background(), "s", "u")
		if !errors.Is(err, ErrAgentFailed) {
			t.Fatalf("Complete = %v, want ErrAgentFailed", err)
		}
		if code := Reason(err); code != "agent failed" {
			t.Errorf("Reason = %q, want agent failed", code)
		}
		if strings.Contains(err.Error(), canary) {
			t.Errorf("error %q carries the CLI output", err.Error())
		}
	})
}

// TestOpenAgentMissing (phase 5b, task 2): an agent block whose
// binary is not on PATH is ErrAgentMissing — no client, no call.
func TestOpenAgentMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	home := t.TempDir()
	for _, agent := range []string{"claude", "codex"} {
		_, err := Open(store.ModelConfig{Enabled: true, Agent: agent}, home)
		if !errors.Is(err, ErrAgentMissing) {
			t.Errorf("%s: Open = %v, want ErrAgentMissing", agent, err)
		}
	}
}

// TestBillingWarning (phase 5b, task 2): the billing line appears
// only when the matching variable is non-empty — ANTHROPIC_API_KEY
// for claude, OPENAI_API_KEY for codex; the endpoint transport never
// gets one.
func TestBillingWarning(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	cfgClaude := store.ModelConfig{Enabled: true, Agent: "claude"}
	cfgCodex := store.ModelConfig{Enabled: true, Agent: "codex"}
	cfgEndpoint := store.ModelConfig{Enabled: true, BaseURL: "http://127.0.0.1:1/v1", Model: "m"}

	if line := BillingWarning(cfgClaude); line != "" {
		t.Errorf("claude without ANTHROPIC_API_KEY: line = %q, want none", line)
	}
	t.Setenv("ANTHROPIC_API_KEY", "k-test")
	if line := BillingWarning(cfgClaude); line == "" {
		t.Error("claude with ANTHROPIC_API_KEY set: want the billing line")
	}
	if line := BillingWarning(cfgCodex); line != "" {
		t.Errorf("codex without OPENAI_API_KEY: line = %q, want none", line)
	}
	t.Setenv("OPENAI_API_KEY", "k-test")
	if line := BillingWarning(cfgCodex); line == "" {
		t.Error("codex with OPENAI_API_KEY set: want the billing line")
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	if line := BillingWarning(cfgEndpoint); line != "" {
		t.Errorf("endpoint transport: line = %q, want none", line)
	}
}
