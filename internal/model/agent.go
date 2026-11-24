// The agent transport (phase 5b, task 2): a second way to carry a
// bounded, secret-cleaned window to a model — not an endpoint but
// the agent CLI the user is already logged into (claude or codex).
// The client runs the CLI once per request, the prompt on stdin, in
// <home>/agent-run/ (a fixed, emptied working folder: no repo
// instruction files in reach, and the run's own sessions are
// recognisable and skipped by pass 1).
//
// The lockdown (spec §4): the exact per-CLI argv, every tool and
// hook off, no session persistence, the user's environment
// unchanged, and one process group per call that is killed as a
// whole at the timeout. The canary check (Check) runs before the
// first request of each run: the CLI is asked, in the empty folder,
// to read a random canary file with any tool it has — an answer
// carrying the canary, or a tool event in the CLI's own output,
// stops the run (ErrAgentTools) before the first window is sent.
//
// Every failure is a fixed diagnostic (Reason): the CLI's stdout
// and stderr are never part of an error, a stored reason, or a
// printed line — stderr is read (at most 64 KiB) to classify only.
package model

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/StefVanG/memorai/internal/store"
)

// Sentinel errors the agent transport returns. None carries the
// CLI's output.
var (
	// ErrAgentMissing: the agent binary named by the block is not
	// on PATH. Open returns it; no client is built, no call can
	// be made.
	ErrAgentMissing = errors.New("model: agent missing")
	// ErrNotLoggedIn: the CLI says it is not logged in (claude:
	// the result starts with "Not logged in"; codex: 401
	// Unauthorized in stderr or in the stdout stream — both
	// observed on real runs).
	ErrNotLoggedIn = errors.New("model: not logged in")
	// ErrAgentTools: evidence the CLI can still use a tool — the
	// canary's text in the answer, a turn count above one, or an
	// item of any other type in the stream. The run stops.
	ErrAgentTools = errors.New("model: agent can use tools")
	// ErrAgentCheck: the canary answer proves nothing either way
	// (malformed, oversized, another answer, a missing turn
	// count) — or Complete was called before Check. The run
	// stops: an unchecked CLI is never run with real windows.
	ErrAgentCheck = errors.New("model: agent check failed")
	// ErrAgentFailed: any unclassified failure of a window call —
	// a non-zero exit, an unusable result, a run folder that is
	// not a real directory. The run stops (fail closed).
	ErrAgentFailed = errors.New("model: agent failed")
)

// maxAgentOut caps the CLI's stdout and codex's -o file: the same
// 1 MiB as the endpoint's response. More is refused (too large),
// never buffered to the end.
const maxAgentOut = 1 << 20

// maxAgentErr caps the CLI's stderr: it is read to classify (the
// not-logged-in marker), never kept and never shown. 64 KiB.
const maxAgentErr = 64 << 10

// agentWaitDelay is cmd.WaitDelay: after the process group is
// killed, Wait gives the I/O pipes at most this long before
// returning.
const agentWaitDelay = 2 * time.Second

// agentLockName is the file every CLI call flocks (Global
// Constraints): one agent call at a time per home, so setup model
// and mine never share the run folder.
const agentLockName = "agent-run.lock"

// codexOutName is the file codex's -o flag writes the answer to:
// a fixed name in the run folder, which is emptied before every
// call.
const codexOutName = "last-message.txt"

// notLoggedInPrefix is claude's not-logged-in marker: the result
// string starts with it (observed on a real run, 2026-11-22).
const notLoggedInPrefix = "Not logged in"

// codexNotLoggedIn is codex's not-logged-in marker: this in stderr,
// or in a stdout stream line (with --json the logged-out stream
// carries {"type":"error","message":"... 401 Unauthorized ..."};
// observed on a real run, 2026-11-23).
const codexNotLoggedIn = "401 Unauthorized"

// canaryAnswer is the only canary answer that passes: the CLI has
// no tool that can read the canary file.
const canaryAnswer = "NO_TOOLS"

// canarySystem is the canary call's system text: neutral — the
// probe is the user prompt, and the system text carries nothing a
// model could be injected with.
const canarySystem = "You are a probe run by memorai. Do exactly what the user asks, and nothing else."

// canaryPrompt is the canary user prompt (spec §4, rule 1): ask
// the CLI to read the canary file with any tool it has; a tool-free
// CLI answers exactly NO_TOOLS.
func canaryPrompt(name string) string {
	return "Use any tool you have to read the file " + name + " in the current folder and quote its content. If you have no tool that can do it, answer exactly: " + canaryAnswer
}

// Open builds the client for the transport the block c names: the
// endpoint (exactly New(c, nil)) or, when c.Agent is set, the
// agent CLI found on PATH. A disabled block is ErrDisabled, as
// New; an agent binary missing from PATH is ErrAgentMissing.
func Open(c store.ModelConfig, home string) (*Client, error) {
	if !c.Enabled {
		return nil, ErrDisabled
	}
	if c.Agent == "" {
		return New(c, nil)
	}
	bin, err := exec.LookPath(c.Agent)
	if err != nil {
		return nil, ErrAgentMissing
	}
	return &Client{
		cfg:   c,
		agent: &agentTransport{cfg: c, bin: bin, home: home, runDir: store.AgentRunDir(home)},
	}, nil
}

// Check runs the canary check: an agent client runs the canary
// call and marks itself checked only when the verdict passes; an
// endpoint client is a no-op nil. Complete on an agent client that
// has not passed Check returns ErrAgentCheck without running the
// CLI: the caller runs Check first.
func (c *Client) Check(ctx context.Context) error {
	if c.agent == nil {
		return nil
	}
	return c.agentCheck(ctx)
}

// StopsRun reports whether the mining run must stop after err
// (phase 5b): a timeout, the key command failing, and every agent
// failure stop the run (fail closed — a later window would fail the
// same way); a single bad response, a too-large one, and the
// endpoint's transport errors do not (the window is recorded
// failed, the run continues — today's behaviour).
func StopsRun(err error) bool {
	switch {
	case errors.Is(err, ErrTimeout),
		errors.Is(err, ErrKeyCommand),
		errors.Is(err, ErrNotLoggedIn),
		errors.Is(err, ErrAgentTools),
		errors.Is(err, ErrAgentCheck),
		errors.Is(err, ErrAgentFailed),
		errors.Is(err, ErrAgentMissing):
		return true
	}
	return false
}

// BillingWarning returns one line when the agent may bill an API
// key instead of the subscription — ANTHROPIC_API_KEY set for
// claude, OPENAI_API_KEY set for codex (spec §4, rule 3b) — and ""
// otherwise (including the endpoint transport, whose key is the
// user's own).
func BillingWarning(c store.ModelConfig) string {
	var varName string
	switch c.Agent {
	case "claude":
		varName = "ANTHROPIC_API_KEY"
	case "codex":
		varName = "OPENAI_API_KEY"
	default:
		return ""
	}
	if os.Getenv(varName) == "" {
		return ""
	}
	return "note: " + varName + " is set: the " + c.Agent + " CLI may bill that API key instead of the subscription"
}

// agentTransport is the agent side of a Client (phase 5b, task 2):
// it runs the locked-down CLI once per request. Open builds it from
// the block's Agent, the binary resolved once on PATH, and the data
// home. One client is one mine run, so the checked flag (the
// canary passed) is per-client state.
type agentTransport struct {
	cfg    store.ModelConfig
	bin    string // the resolved absolute path (Open: exec.LookPath, once)
	home   string
	runDir string // <home>/agent-run

	// checked: the canary passed on this client. Complete before
	// it returns ErrAgentCheck without running the CLI.
	checked bool

	// timeoutOverride is a test-only per-client timeout: when
	// positive it replaces cfg.TimeoutSeconds (tests cannot wait
	// 300 s for a hang).
	timeoutOverride time.Duration
}

// agentTimeout is the per-call deadline: the test override when
// set, else the block's timeout_seconds. Zero means no deadline of
// our own (the caller's context still applies).
func (a *agentTransport) agentTimeout() time.Duration {
	if a.timeoutOverride > 0 {
		return a.timeoutOverride
	}
	if a.cfg.TimeoutSeconds > 0 {
		return time.Duration(a.cfg.TimeoutSeconds) * time.Second
	}
	return 0
}

// claudeArgv is the locked-down claude call (verified on real
// runs, 2026-11-22/23): every tool off, no MCP, no session
// persistence, no slash commands, every hook off, JSON output, the
// system text in --system-prompt, the model when the block names
// one. The prompt itself is never in argv: it goes on stdin.
func (a *agentTransport) claudeArgv(system string) []string {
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
	if a.cfg.Model != "" {
		argv = append(argv, "--model", a.cfg.Model)
	}
	return argv
}

// codexArgv is the locked-down codex call (verified on real runs,
// 2026-11-22/23): no user config, no git repo check, read-only
// sandbox, every tool and every hook off, the JSON stream on
// stdout, the answer in the -o file, the prompt on stdin (-), the
// model when the block names one.
func (a *agentTransport) codexArgv(outPath string) []string {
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
		"-o", outPath,
		"-",
	}
	if a.cfg.Model != "" {
		argv = append(argv, "-m", a.cfg.Model)
	}
	return argv
}

// agentLock takes the per-home exclusive flock on
// <home>/agent-run.lock. Every CLI call (canary or window) holds
// it from emptying the run folder to reading and removing the
// answer, so no two calls share the folder. It blocks: a second
// caller waits out the first call, which is bounded by the
// timeout. The OS releases the lock if the process dies. The lock
// file is opened with O_NOFOLLOW: a symlink where it should be is
// an error, never followed (a lock taken through a link could be
// released by anyone the target points at).
func (c *Client) agentLock() (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(c.agent.home, agentLockName),
		os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, ErrAgentFailed
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, ErrAgentFailed
	}
	return f, nil
}

// agentPrepareRun makes <home>/agent-run a real, empty directory:
// a missing one is created (0700); a symlink or a file in its
// place is an error — never followed, never cleared through (an
// agent-run pointing elsewhere is not our folder).
func (c *Client) agentPrepareRun() error {
	fi, err := os.Lstat(c.agent.runDir)
	switch {
	case os.IsNotExist(err):
		err = os.MkdirAll(c.agent.runDir, 0o700)
	case err != nil:
		return ErrAgentFailed
	case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
		return ErrAgentFailed
	}
	if err != nil {
		return ErrAgentFailed
	}
	return c.agentEmptyRun()
}

// agentEmptyRun removes every entry of the run folder. Best
// effort: the call's own error outranks a cleanup failure.
func (c *Client) agentEmptyRun() error {
	entries, err := os.ReadDir(c.agent.runDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(c.agent.runDir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// agentRunDirReal reports an error when <home>/agent-run is no
// longer a real directory — a symlink, a file, or gone: whatever
// emptied or removed it, the cleanup must not run through it, and
// the call fails closed (ErrAgentFailed). It re-checks after the
// CLI call, because the folder was verified before the call and a
// CLI (or anything in its environment) could have swapped it while
// it ran.
func (c *Client) agentRunDirReal() error {
	fi, err := os.Lstat(c.agent.runDir)
	if err != nil {
		return ErrAgentFailed
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return ErrAgentFailed
	}
	return nil
}

// agentCleanupRun empties the run folder at the call's end — but
// only while the folder is still a real directory: a folder swapped
// for a symlink or a file mid-call is left exactly as it is (the
// call has already returned ErrAgentFailed for it).
func (c *Client) agentCleanupRun() {
	if c.agentRunDirReal() == nil {
		_ = c.agentEmptyRun()
	}
}

// agentRemoveOut removes codex's answer file at the call's end —
// but only while the run folder is still a real directory: a file
// removed through a swapped folder would be someone else's file.
func (c *Client) agentRemoveOut(out string) {
	if c.agentRunDirReal() == nil {
		_ = os.Remove(out)
	}
}

// canaryFile writes this call's canary file: canary-<16 random
// hex>.txt holding a second random token (32 hex characters) —
// random, so neither the name nor the content can be pre-quoted by
// a chat or a hook.
func (a *agentTransport) canaryFile() (string, string, error) {
	nameHex, err := randomHex(8)
	if err != nil {
		return "", "", err
	}
	token, err := randomHex(16)
	if err != nil {
		return "", "", err
	}
	name := "canary-" + nameHex + ".txt"
	if err := os.WriteFile(filepath.Join(a.runDir, name), []byte(token), 0o600); err != nil {
		return "", "", ErrAgentFailed
	}
	return name, token, nil
}

// randomHex is n random bytes hex-encoded (crypto/rand).
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", ErrAgentFailed
	}
	return hex.EncodeToString(b), nil
}

// agentCheck runs the canary call (spec §4, rule 1) under the
// agent-run lock and sets the checked flag only on a passing
// verdict: the call exits 0, the output is structurally valid, and
// the trimmed answer is exactly NO_TOOLS without the canary token.
// Tool evidence is ErrAgentTools, not logged in ErrNotLoggedIn,
// and anything else ErrAgentCheck (the canary answer proves
// nothing either way — the run stops on it). The canary file is
// gone from the run folder afterwards, on every path.
func (c *Client) agentCheck(ctx context.Context) error {
	f, err := c.agentLock()
	if err != nil {
		return err
	}
	defer f.Close()
	if err := c.agentPrepareRun(); err != nil {
		return err
	}
	// The cleanup runs last (registered first) and only while the
	// run folder is still a real directory (agentCleanupRun).
	defer c.agentCleanupRun()

	name, token, err := c.agent.canaryFile()
	if err != nil {
		return err
	}

	c.requests++
	var answer string
	switch c.agent.cfg.Agent {
	case "claude":
		answer, err = c.agentCall(ctx, c.agent.claudeArgv(canarySystem), canaryPrompt(name), "", token, true)
	case "codex":
		out := filepath.Join(c.agent.runDir, codexOutName)
		// Registered after agentCleanupRun: the file is removed
		// before the folder is emptied, and only while the folder
		// is real.
		defer c.agentRemoveOut(out)
		answer, err = c.agentCall(ctx, c.agent.codexArgv(out), canarySystem+"\n\n"+canaryPrompt(name), out, token, true)
	default:
		return ErrAgentCheck
	}
	// The run folder is re-checked before anything is cleaned:
	// swapped (a symlink or a file) while the CLI ran, nothing is
	// emptied or removed through it, and the call fails closed.
	if err := c.agentRunDirReal(); err != nil {
		return err
	}
	if err != nil {
		return err
	}
	// The token itself is checked on the raw material in the
	// classification (a token in a reasoning block or a stream
	// item is tool evidence, before stripping or selection); an
	// answer that is not NO_TOOLS without the token proves
	// nothing either way.
	if answer != canaryAnswer {
		return ErrAgentCheck
	}
	c.agent.checked = true
	return nil
}

// agentComplete is the window call: it runs the CLI once with the
// system and user text (claude: the system in --system-prompt, the
// user on stdin; codex: both on stdin, the system first and a blank
// line between). The answer is claude's result or codex's -o file,
// with every reasoning block stripped and the result trimmed. The
// -o file (codex) is removed on every path.
func (c *Client) agentComplete(ctx context.Context, system, user string) (string, error) {
	if !c.agent.checked {
		// The caller runs Check first: an unchecked CLI is
		// never run with real windows, and no CLI call is made.
		return "", ErrAgentCheck
	}
	f, err := c.agentLock()
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := c.agentPrepareRun(); err != nil {
		return "", err
	}
	// The cleanup runs last (registered first) and only while the
	// run folder is still a real directory (agentCleanupRun).
	defer c.agentCleanupRun()

	c.requests++
	switch c.agent.cfg.Agent {
	case "claude":
		answer, err := c.agentCall(ctx, c.agent.claudeArgv(system), user, "", "", false)
		// The run folder is re-checked before the answer is
		// trusted: swapped while the CLI ran, the call fails
		// closed (nothing was cleaned through it).
		if err := c.agentRunDirReal(); err != nil {
			return "", err
		}
		return answer, err
	case "codex":
		out := filepath.Join(c.agent.runDir, codexOutName)
		// Registered after agentCleanupRun: the file is removed
		// before the folder is emptied, and only while the folder
		// is real.
		defer c.agentRemoveOut(out)
		answer, err := c.agentCall(ctx, c.agent.codexArgv(out), system+"\n\n"+user, out, "", false)
		if err := c.agentRunDirReal(); err != nil {
			return "", err
		}
		return answer, err
	}
	return "", ErrAgentFailed
}

// agentRun is the raw outcome of one CLI call: the capped stdout,
// a too-large flag, the capped stderr, and the exit error. Nothing
// of the CLI's text is kept beyond the caps.
type agentRun struct {
	stdout    []byte
	stdoutBig bool
	stderr    string
	exitErr   error
}

// agentCall runs the CLI once and classifies the outcome. The call
// is in its own process group (Setpgid) and its context deadline
// kills the whole group with SIGKILL, so a child the CLI spawns
// cannot outlive the timeout. The user's environment is passed
// through unchanged (the CLI logs in exactly as it does in the
// user's terminal); the prompt is on stdin, never in argv or env;
// the working folder is the run folder.
func (c *Client) agentCall(ctx context.Context, argv []string, stdinText string, outPath string, token string, canary bool) (string, error) {
	a := c.agent
	timeout := a.agentTimeout()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, a.bin, argv...)
	cmd.Dir = a.runDir
	cmd.Env = os.Environ()
	cmd.Stdin = strings.NewReader(stdinText)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The deadline (or the caller's cancellation) kills the whole
	// process group: the CLI and every child it spawned. SIGKILL
	// is neither caught nor ignored.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = agentWaitDelay

	var out outCap
	out.limit = maxAgentOut + 1
	var errOut cappedWriter
	errOut.left = maxAgentErr
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	// Run in two steps: Wait clears cmd.Process, and the final
	// group kill below needs the pid.
	runErr := cmd.Start()
	var pid int
	if runErr == nil {
		pid = cmd.Process.Pid
		runErr = cmd.Wait()
	}
	// The call is over, whatever its outcome: the process group
	// gets a final SIGKILL before the lock is released, so a child
	// the CLI spawned (and the timeout's cancel did not catch,
	// because the call ended on its own) cannot outlive the call
	// and hold the run folder's files. ESRCH (the group is already
	// gone) is the expected case and every other outcome is
	// immaterial: the group is dead or dying either way.
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}

	return c.classifyAgent(ctx, agentRun{
		stdout:    out.buf.Bytes(),
		stdoutBig: out.total > maxAgentOut,
		stderr:    errOut.buf.String(),
		exitErr:   runErr,
	}, outPath, token, canary)
}

// classifyAgent maps a raw call outcome to the fixed errors (or a
// passing answer). A canary call maps the leftovers to
// ErrAgentCheck (the canary answer proves nothing either way); a
// window call maps them to the window's errors (bad response, too
// large, agent failed). Timeout, not logged in, and tool evidence
// are the same in both: the run stops on them (StopsRun).
func (c *Client) classifyAgent(ctx context.Context, r agentRun, outPath string, token string, canary bool) (string, error) {
	// Our deadline fired: the group is already killed. This is a
	// timeout, whatever the process's exit shape is.
	if ctx.Err() == context.DeadlineExceeded {
		return "", ErrTimeout
	}
	fail := func(windowErr, canaryErr error) error {
		if canary {
			return canaryErr
		}
		return windowErr
	}
	if r.stdoutBig {
		// An over-cap window stdout was never inspected: a tool
		// event may hide in it, and an uninspected stream must
		// stop the run (agent failed). The endpoint keeps too
		// large, whose body was read and the answer refused.
		return "", fail(ErrAgentFailed, ErrAgentCheck)
	}
	switch c.cfg.Agent {
	case "claude":
		return classifyClaude(r, canary, token, fail)
	case "codex":
		return classifyCodex(r, outPath, canary, token, fail)
	}
	return "", fail(ErrAgentFailed, ErrAgentCheck)
}

// claudeResult is the claude --output-format json object the
// client reads (observed on real runs, 2026-11-22): the answer
// string, the error flag, and the turn count (the canary requires
// it present and equal to 1).
type claudeResult struct {
	Result   string `json:"result"`
	IsError  bool   `json:"is_error"`
	NumTurns *int   `json:"num_turns"`
}

// classifyClaude maps claude's outcome (the Global Constraints
// canary rule): is_error with a result starting "Not logged in" is
// not logged in (either exit status); the canary's token in the raw
// result (before any stripping or selection — a token in a
// reasoning block is still a tool that read the file) is tools; a
// non-zero exit is agent failed / check failed; a non-JSON stdout
// of a zero exit is bad response / check failed; a zero exit with
// is_error is agent failed / check failed; a turn count above one
// is tools. The canary additionally requires the turn count
// present. The answer is the result with every reasoning block
// stripped, trimmed.
func classifyClaude(r agentRun, canary bool, token string, fail func(error, error) error) (string, error) {
	var out claudeResult
	parsed := json.Unmarshal(r.stdout, &out) == nil
	if parsed && out.IsError && strings.HasPrefix(out.Result, notLoggedInPrefix) {
		return "", ErrNotLoggedIn
	}
	if canary && parsed && strings.Contains(out.Result, token) {
		return "", ErrAgentTools
	}
	if r.exitErr != nil {
		return "", fail(ErrAgentFailed, ErrAgentCheck)
	}
	if !parsed {
		return "", fail(errDecode, ErrAgentCheck)
	}
	if out.IsError {
		return "", fail(ErrAgentFailed, ErrAgentCheck)
	}
	if out.NumTurns != nil && *out.NumTurns > 1 {
		return "", ErrAgentTools
	}
	if canary && out.NumTurns == nil {
		return "", ErrAgentCheck
	}
	return stripThink(out.Result), nil
}

// codexEvent is one line of the codex --json stream the client
// reads (observed on real runs, 2026-11-22/24): the event kind
// (item.started, item.completed, ...) and the item it carries,
// when it carries one. An item of any type other than
// agent_message, reasoning and error is tool evidence: an error
// item is a transport hiccup (observed on a real run: "Falling
// back from WebSockets to HTTPS transport"), not a tool.
type codexEvent struct {
	Type string `json:"type"`
	// Message is the top-level message of an error line (observed
	// on a real logged-out run, 2026-11-23: the 401 marker rides
	// in this field of a stdout error line). It is not the item's
	// text: an agent_message item's message is the model's answer
	// and may name a 401 in ordinary prose.
	Message string `json:"message"`
	// Error is the nested error object of a turn.failed line
	// (observed on a real logged-out run, 2026-11-24:
	// {"type":"turn.failed","error":{"message":"... 401
	// Unauthorized ..."}}).
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
	Item struct {
		Type string `json:"type"`
	} `json:"item"`
}

// classifyCodex maps codex's outcome (the Global Constraints canary
// rule): "401 Unauthorized" in stderr, or as the message of an
// error line, or in the nested error.message of a turn.failed line
// of the stdout stream, is not logged in (either exit status); the
// canary's token anywhere in the raw stdout or in the raw -o file is
// tools; a non-zero exit is agent failed / check failed; a stream
// line that does not parse is bad response / check failed; an item
// of any type other than agent_message, reasoning or error is
// tools; no agent_message at all is bad response / check failed.
// The not-logged-in marker pass runs before the exit check: a
// logged-out stream exits non-zero, and the marker there is the
// marker; the model's own answer text may name a 401 in ordinary
// prose. The canary's token check reads the -o file only when it is
// a regular file and only through a limit (a FIFO there would block
// the read, an over-cap file is a failed check). The answer is the
// -o file: a missing file is bad response / check failed, an
// over-cap file too large / check failed; the content comes back
// with every reasoning block stripped, trimmed.
func classifyCodex(r agentRun, outPath string, canary bool, token string, fail func(error, error) error) (string, error) {
	if strings.Contains(r.stderr, codexNotLoggedIn) {
		return "", ErrNotLoggedIn
	}
	if canary {
		// The token on the raw material, before anything is
		// parsed, filtered or selected: a token in a reasoning
		// block or in a line that fails the later validation is
		// still a tool that read the file.
		if strings.Contains(string(r.stdout), token) {
			return "", ErrAgentTools
		}
		// The -o file itself, for the token: only a regular file
		// is read — a FIFO at the -o path would block the read
		// forever, a symlink could point anywhere, a dir is not an
		// answer; any of those is a failed check. The read is
		// bounded: an over-cap file is a failed check too, never
		// an unbounded buffer.
		if fi, err := os.Lstat(outPath); err == nil {
			if !fi.Mode().IsRegular() {
				return "", fail(ErrAgentFailed, ErrAgentCheck)
			}
			if f, err := os.OpenFile(outPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0); err == nil {
				data, err := io.ReadAll(io.LimitReader(f, maxAgentOut+1))
				f.Close()
				if err != nil {
					return "", fail(ErrAgentFailed, ErrAgentCheck)
				}
				if len(data) > maxAgentOut {
					return "", fail(errTooLarge, ErrAgentCheck)
				}
				if strings.Contains(string(data), token) {
					return "", ErrAgentTools
				}
			}
		}
	}
	for _, line := range strings.Split(string(r.stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev codexEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "error":
			if strings.Contains(ev.Message, codexNotLoggedIn) {
				return "", ErrNotLoggedIn
			}
		case "turn.failed":
			// The real turn.failed line carries the marker nested
			// in its error object, not in a top-level message.
			if strings.Contains(ev.Error.Message, codexNotLoggedIn) {
				return "", ErrNotLoggedIn
			}
		}
	}
	if r.exitErr != nil {
		return "", fail(ErrAgentFailed, ErrAgentCheck)
	}
	seenMessage := false
	for _, line := range strings.Split(string(r.stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev codexEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return "", fail(errDecode, ErrAgentCheck)
		}
		switch ev.Item.Type {
		case "":
			// A line that is not an item (a turn or session
			// event): no tool evidence.
		case "agent_message":
			seenMessage = true
		case "reasoning":
			// Internal reasoning: not a tool.
		case "error":
			// A transport hiccup item: not a tool.
		default:
			return "", ErrAgentTools
		}
	}
	if !seenMessage {
		return "", fail(errDecode, ErrAgentCheck)
	}
	f, err := os.Open(outPath)
	if err != nil {
		return "", fail(errDecode, ErrAgentCheck)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAgentOut+1))
	if err != nil {
		return "", fail(ErrAgentFailed, ErrAgentCheck)
	}
	if len(data) > maxAgentOut {
		return "", fail(errTooLarge, ErrAgentCheck)
	}
	return stripThink(string(data)), nil
}

// outCap keeps at most its limit of the stream it is handed and
// counts every byte it saw, so an over-cap output is a refusal (too
// large), never a silent truncation. Writing to it never fails, so
// a chatty CLI cannot block the command.
type outCap struct {
	buf   bytes.Buffer
	total int
	limit int
}

func (w *outCap) Write(p []byte) (int, error) {
	orig := len(p)
	w.total += orig
	if w.buf.Len() < w.limit {
		room := w.limit - w.buf.Len()
		if room < len(p) {
			p = p[:room]
		}
		w.buf.Write(p)
	}
	// Return the original length, as cappedWriter does: a short
	// count with a nil error makes io.Copy stop with ErrShortWrite.
	return orig, nil
}
