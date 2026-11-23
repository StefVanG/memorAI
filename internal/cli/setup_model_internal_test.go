// The setup model tests (phase 5b, task 4) drive runSetupModel
// through Run with a real loopback endpoint (httptest on
// 127.0.0.1) and fake agent CLIs on PATH, and read the data home
// back with store.LoadConfig: no real CLI, no network beyond
// loopback. This file is package cli (not cli_test) so it can
// point the setupServers and setupStdin package vars at test
// fixtures.
package cli

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/model"
	"github.com/StefVanG/memorai/internal/store"
)

// setupModelHome initializes a fresh data home through the CLI and
// points MEMORAI_HOME at it.
func setupModelHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"init"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("init exited %d: %s", rc, errOut.String())
	}
	return home
}

// setupModelServer starts a loopback /v1 server with handler and
// points setupServers at its port only (restoring the list after
// the test). It returns the port.
func setupModelServer(t *testing.T, handler http.HandlerFunc) int {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse the server URL: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse the server port: %v", err)
	}
	old := setupServers
	setupServers = []struct {
		Name string
		Port int
	}{{"Test", port}}
	t.Cleanup(func() { setupServers = old })
	return port
}

// setupModelNoServer points setupServers at a loopback port nothing
// listens on, so every probe is refused at once.
func setupModelNoServer(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	old := setupServers
	setupServers = []struct {
		Name string
		Port int
	}{{"Test", port}}
	t.Cleanup(func() { setupServers = old })
}

// setupModelStdin points setupStdin at content for the duration of
// the test: the interactive answers, one per line.
func setupModelStdin(t *testing.T, content string) {
	t.Helper()
	old := setupStdin
	setupStdin = strings.NewReader(content)
	t.Cleanup(func() { setupStdin = old })
}

// setupFakeAgent writes a fake agent CLI named name into dir (the
// test points PATH at dir): each call bumps the counter file in dir
// and runs body, which may branch on $n, the call number. Bash
// builtins only — the test's PATH holds the fakes and nothing
// else.
func setupFakeAgent(t *testing.T, dir, name, body string) {
	t.Helper()
	script := "#!/bin/bash\n" +
		"R='" + dir + "'\n" + // quoted: a subtest name may carry parentheses
		"n=0\n" +
		"[ -f \"$R/counter\" ] && n=$(<\"$R/counter\")\n" +
		"n=$((n+1))\n" +
		"printf '%s\\n' \"$n\" > \"$R/counter\"\n" +
		"IFS= read -r -d '' data || true\n" +
		body
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
}

// The canary bodies, the locked CLIs' own shapes (the agent
// transport tests use the same ones).
const (
	// A claude with no tool answers the canary in a single turn.
	setupClaudeCanaryPass = "printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"NO_TOOLS\"}'\n"
	// A claude that reads the canary file with a tool quotes its
	// token instead of NO_TOOLS.
	setupClaudeCanaryTools = "tok=\n" +
		"for f in canary-*.txt; do tok=$(<\"$f\"); done\n" +
		"printf '{\"is_error\":false,\"num_turns\":1,\"result\":\"%s\"}' \"$tok\"\n"
	// A codex with no tool ends in one agent_message and the
	// NO_TOOLS answer file.
	setupCodexCanaryPass = "printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\"}}\\n'\n" +
		"printf 'NO_TOOLS' > last-message.txt\n"
	// A codex that shows a tool event.
	setupCodexCanaryTools = "printf '{\"type\":\"item.started\",\"item\":{\"type\":\"command_execution\"}}\\n'\n"
)

// modelListHandler is a /v1/models server that lists ids; every
// other path is a 404.
func modelListHandler(ids ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := `{"data":[`
		for i, id := range ids {
			if i > 0 {
				body += ","
			}
			body += `{"id":"` + id + `"}`
		}
		body += `]}`
		fmt.Fprint(w, body)
	}
}

// setupModelConfig reads back the data home's config and returns
// its model block.
func setupModelConfig(t *testing.T, home string) store.ModelConfig {
	t.Helper()
	cfg, err := store.LoadConfig(home)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg.Model
}

// setupModelRaw reads config.json's raw bytes, without running the
// parser (a change baseline).
func setupModelRaw(t *testing.T, home string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	return b
}

// setupModelBackup returns the data home's config backup path, or
// "" when there is none.
func setupModelBackup(t *testing.T, home string) string {
	t.Helper()
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("read the home: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "config.json.bak-") {
			return filepath.Join(home, e.Name())
		}
	}
	return ""
}

// TestSetupModelPicksEndpoint (phase 5b, task 4): a local endpoint
// answering on a probed port wins: the block carries its base_url
// and the chosen model, the agent CLIs are never consulted, and the
// write prints the written block and the backup path.
func TestSetupModelPicksEndpoint(t *testing.T) {
	home := setupModelHome(t)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	setupFakeAgent(t, binDir, "claude", setupClaudeCanaryPass)

	port := setupModelServer(t, modelListHandler("model-a"))

	var out, errOut bytes.Buffer
	if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup model exited %d: %s", rc, errOut.String())
	}
	m := setupModelConfig(t, home)
	want := fmt.Sprintf("http://127.0.0.1:%d/v1", port)
	if !m.Enabled || m.BaseURL != want || m.Model != "model-a" || m.Agent != "" || m.KeyEnv != "" {
		t.Errorf("Model = %+v, want the enabled endpoint block on %s with model-a", m, want)
	}
	s := out.String()
	if !strings.Contains(s, `"base_url": "`+want+`"`) || !strings.Contains(s, `"model": "model-a"`) {
		t.Errorf("the output does not print the written block:\n%s", s)
	}
	if !strings.Contains(s, "backup: ") {
		t.Errorf("the output does not print the backup path:\n%s", s)
	}
	if bak := setupModelBackup(t, home); bak == "" {
		t.Errorf("no config backup in the home")
	}
	if _, err := os.Stat(filepath.Join(binDir, "counter")); !os.IsNotExist(err) {
		t.Errorf("the fake claude was called: the endpoint wins before the agents")
	}
}

// TestSetupModelSeveralModels: --yes does not pick between several
// models: the names are printed and the run refuses (rerun with
// --model); --model names the one to write.
func TestSetupModelSeveralModels(t *testing.T) {
	home := setupModelHome(t)
	t.Setenv("PATH", t.TempDir())
	port := setupModelServer(t, modelListHandler("model-a", "model-b"))
	want := fmt.Sprintf("http://127.0.0.1:%d/v1", port)

	// --yes without --model: exit 1, both names printed, nothing
	// written.
	before := setupModelRaw(t, home)
	var out, errOut bytes.Buffer
	if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 1 {
		t.Fatalf("setup model exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "model-a") || !strings.Contains(out.String(), "model-b") {
		t.Errorf("both model names must be printed:\n%s", out.String())
	}
	if after := setupModelRaw(t, home); !bytes.Equal(before, after) {
		t.Errorf("the config changed on a refused selection:\n%s", after)
	}
	if bak := setupModelBackup(t, home); bak != "" {
		t.Errorf("a backup on a refused selection: %s", bak)
	}

	// --model names the one.
	if rc := Run([]string{"setup", "model", "--yes", "--model", "model-b"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup model --model exited %d: %s", rc, errOut.String())
	}
	m := setupModelConfig(t, home)
	if m.Model != "model-b" || m.BaseURL != want {
		t.Errorf("Model = %+v, want model-b on %s", m, want)
	}
}

// TestSetupModelKeyNeeded: an endpoint that answers 401 needs a
// key: --yes refuses (a key is interactive material); the key is
// read from the named env var or the named command, checked with
// one keyed GET, and never printed; a refused key writes nothing.
func TestSetupModelKeyNeeded(t *testing.T) {
	const key = "k-777"
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"model-a"}]}`)
	}

	t.Run("env", func(t *testing.T) {
		home := setupModelHome(t)
		t.Setenv("PATH", t.TempDir())
		t.Setenv("MY_KEY", key)
		setupModelServer(t, handler)
		setupModelStdin(t, "env\nMY_KEY\n1\ny\n")

		var out, errOut bytes.Buffer
		if rc := Run([]string{"setup", "model"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("setup model exited %d: %s", rc, errOut.String())
		}
		m := setupModelConfig(t, home)
		if !m.Enabled || m.KeyEnv != "MY_KEY" || m.Model != "model-a" || m.Agent != "" || len(m.KeyCommand) != 0 {
			t.Errorf("Model = %+v, want the endpoint block with key_env MY_KEY and model-a", m)
		}
		if strings.Contains(out.String(), key) || strings.Contains(errOut.String(), key) {
			t.Errorf("the key reached the output:\n%s\n%s", out.String(), errOut.String())
		}
	})

	t.Run("command", func(t *testing.T) {
		home := setupModelHome(t)
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		if err := os.WriteFile(filepath.Join(binDir, "security"),
			[]byte("#!/bin/bash\necho k-777\n"), 0o755); err != nil {
			t.Fatalf("write the fake security: %v", err)
		}
		setupModelServer(t, handler)
		setupModelStdin(t, "command\nsecurity find-generic-password -w\n1\ny\n")

		var out, errOut bytes.Buffer
		if rc := Run([]string{"setup", "model"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("setup model exited %d: %s", rc, errOut.String())
		}
		m := setupModelConfig(t, home)
		want := []string{"security", "find-generic-password", "-w"}
		if !m.Enabled || m.Model != "model-a" || len(m.KeyCommand) != len(want) || m.KeyEnv != "" {
			t.Fatalf("Model = %+v, want the endpoint block with the key command and model-a", m)
		}
		for i := range want {
			if m.KeyCommand[i] != want[i] {
				t.Errorf("KeyCommand = %v, want %v", m.KeyCommand, want)
			}
		}
		if strings.Contains(out.String(), key) || strings.Contains(errOut.String(), key) {
			t.Errorf("the key reached the output:\n%s\n%s", out.String(), errOut.String())
		}
	})

	t.Run("wrong key", func(t *testing.T) {
		home := setupModelHome(t)
		t.Setenv("PATH", t.TempDir())
		t.Setenv("MY_KEY", "w-123")
		setupModelServer(t, handler)
		setupModelStdin(t, "env\nMY_KEY\n1\ny\n")
		before := setupModelRaw(t, home)

		var out, errOut bytes.Buffer
		if rc := Run([]string{"setup", "model"}, &out, &errOut, time.Now()); rc != 1 {
			t.Fatalf("setup model exited %d, want 1: %s%s", rc, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "the key was refused by the server") {
			t.Errorf("stderr does not name the refusal:\n%s", errOut.String())
		}
		if after := setupModelRaw(t, home); !bytes.Equal(before, after) {
			t.Errorf("the config changed on a refused key:\n%s", after)
		}
		if bak := setupModelBackup(t, home); bak != "" {
			t.Errorf("a backup on a refused key: %s", bak)
		}
		if strings.Contains(out.String(), "w-123") || strings.Contains(errOut.String(), "w-123") {
			t.Errorf("the key reached the output:\n%s\n%s", out.String(), errOut.String())
		}
	})

	t.Run("yes", func(t *testing.T) {
		home := setupModelHome(t)
		t.Setenv("PATH", t.TempDir())
		t.Setenv("MY_KEY", key)
		setupModelServer(t, handler)
		setupModelStdin(t, "")
		before := setupModelRaw(t, home)

		var out, errOut bytes.Buffer
		if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 1 {
			t.Fatalf("setup model exited %d, want 1: %s%s", rc, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "the server needs a key: run memorai setup model without --yes") {
			t.Errorf("stderr does not name the --yes refusal:\n%s", errOut.String())
		}
		if after := setupModelRaw(t, home); !bytes.Equal(before, after) {
			t.Errorf("the config changed on a --yes refusal:\n%s", after)
		}
	})
}

// TestSetupModelFallsBackToAgent: with no endpoint answering, the
// agent CLIs are tried in order, each canary-checked: a passing one
// is written, a failing one is skipped by name and reason, and with
// none the hint says what to install.
func TestSetupModelFallsBackToAgent(t *testing.T) {
	t.Run("claude passes", func(t *testing.T) {
		home := setupModelHome(t)
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		setupFakeAgent(t, binDir, "claude", setupClaudeCanaryPass)
		setupModelNoServer(t)

		var out, errOut bytes.Buffer
		if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("setup model exited %d: %s", rc, errOut.String())
		}
		m := setupModelConfig(t, home)
		if !m.Enabled || m.Agent != "claude" || m.BaseURL != "" || m.Model != "" {
			t.Errorf("Model = %+v, want the enabled claude agent block", m)
		}
		s := out.String()
		if !strings.Contains(s, "subscription") || !strings.Contains(s, "memorai mine --max 20") {
			t.Errorf("the output misses the subscription allowance line:\n%s", s)
		}
		if bak := setupModelBackup(t, home); bak == "" {
			t.Errorf("no config backup in the home")
		}
	})

	t.Run("claude fails, codex passes", func(t *testing.T) {
		home := setupModelHome(t)
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		setupFakeAgent(t, binDir, "claude", setupClaudeCanaryTools)
		setupFakeAgent(t, binDir, "codex", setupCodexCanaryPass)
		setupModelNoServer(t)

		var out, errOut bytes.Buffer
		if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 0 {
			t.Fatalf("setup model exited %d: %s", rc, errOut.String())
		}
		m := setupModelConfig(t, home)
		if !m.Enabled || m.Agent != "codex" {
			t.Errorf("Model = %+v, want the enabled codex agent block", m)
		}
		if !strings.Contains(out.String(), "claude:") || !strings.Contains(out.String(), "can use tools, not used") {
			t.Errorf("the failing claude is not reported by name and reason:\n%s", out.String())
		}
	})

	t.Run("nothing answers", func(t *testing.T) {
		setupModelHome(t)
		t.Setenv("PATH", t.TempDir())
		setupModelNoServer(t)

		var out, errOut bytes.Buffer
		if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 1 {
			t.Fatalf("setup model exited %d, want 1: %s", rc, out.String())
		}
		if !strings.Contains(errOut.String(), "start a local endpoint") {
			t.Errorf("stderr misses the install hint:\n%s", errOut.String())
		}
	})
}

// TestSetupModelExistingBlock: with an enabled block, setup prints
// the current and the proposed transports; --yes without --replace
// refuses (nothing changes); an interactive n changes nothing;
// --replace replaces (the backup holds the old bytes).
func TestSetupModelExistingBlock(t *testing.T) {
	home := setupModelHome(t)
	cfgPath := filepath.Join(home, "config.json")
	old := []byte(`{"model":{"enabled":true,"agent":"codex"}}
`)
	if err := os.WriteFile(cfgPath, old, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	port := setupModelServer(t, modelListHandler("model-a"))
	want := fmt.Sprintf("http://127.0.0.1:%d/v1", port)

	// --yes without --replace: the transports printed, nothing done.
	var out, errOut bytes.Buffer
	if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 1 {
		t.Fatalf("setup model exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "codex") || !strings.Contains(out.String(), "model-a") {
		t.Errorf("the current and proposed transports must be printed:\n%s", out.String())
	}
	if after := setupModelRaw(t, home); !bytes.Equal(old, after) {
		t.Errorf("the config changed on a --yes refusal:\n%s", after)
	}

	// An interactive n changes nothing.
	setupModelStdin(t, "1\nn\n")
	if rc := Run([]string{"setup", "model"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup model (n) exited %d: %s", rc, errOut.String())
	}
	if after := setupModelRaw(t, home); !bytes.Equal(old, after) {
		t.Errorf("the config changed on a declined confirmation:\n%s", after)
	}

	// --replace replaces: the endpoint block in, the agent out, the
	// old bytes in the backup.
	if rc := Run([]string{"setup", "model", "--yes", "--replace"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup model --replace exited %d: %s", rc, errOut.String())
	}
	m := setupModelConfig(t, home)
	if !m.Enabled || m.BaseURL != want || m.Model != "model-a" || m.Agent != "" {
		t.Errorf("Model = %+v, want the endpoint block with model-a", m)
	}
	bak, err := os.ReadFile(setupModelBackup(t, home))
	if err != nil {
		t.Fatalf("read the backup: %v", err)
	}
	if !bytes.Equal(bak, old) {
		t.Errorf("the backup differs from the old config:\n%s", bak)
	}
}

// TestSetupModelConfirms: interactively, the proposed block is
// printed and written only after y; n writes nothing.
func TestSetupModelConfirms(t *testing.T) {
	home := setupModelHome(t)
	t.Setenv("PATH", t.TempDir())
	setupModelServer(t, modelListHandler("model-a"))
	before := setupModelRaw(t, home)

	// n writes nothing.
	setupModelStdin(t, "1\nn\n")
	var out, errOut bytes.Buffer
	if rc := Run([]string{"setup", "model"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup model exited %d: %s", rc, errOut.String())
	}
	if after := setupModelRaw(t, home); !bytes.Equal(before, after) {
		t.Errorf("the config changed on a declined confirmation:\n%s", after)
	}
	if bak := setupModelBackup(t, home); bak != "" {
		t.Errorf("a backup on a declined confirmation: %s", bak)
	}

	// y prints the proposed block and writes it.
	setupModelStdin(t, "1\ny\n")
	if rc := Run([]string{"setup", "model"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup model exited %d: %s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "model-a") {
		t.Errorf("the proposed block must be printed:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "backup: ") {
		t.Errorf("the backup path must be printed:\n%s", out.String())
	}
	m := setupModelConfig(t, home)
	if !m.Enabled || m.Model != "model-a" {
		t.Errorf("Model = %+v, want model-a written", m)
	}
	if bak := setupModelBackup(t, home); bak == "" {
		t.Errorf("no config backup after the write")
	}
}

// TestSetupModelNeedsInit: the home must exist before anything is
// probed or created: an uninitialised one is refused, and nothing is
// written into it.
func TestSetupModelNeedsInit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MEMORAI_HOME", home)

	var out, errOut bytes.Buffer
	if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 1 {
		t.Fatalf("setup model exited %d, want 1: %s%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "is not initialized; run memorai init") {
		t.Errorf("stderr does not name the missing init:\n%s", errOut.String())
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatalf("read the home: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("the home is not empty after the refusal: %v", names)
	}
}

// TestSetupModelBillingLine: with ANTHROPIC_API_KEY set, the agent
// success prints the BillingWarning line next to the subscription
// line.
func TestSetupModelBillingLine(t *testing.T) {
	setupModelHome(t)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("ANTHROPIC_API_KEY", "k-test")
	setupFakeAgent(t, binDir, "claude", setupClaudeCanaryPass)
	setupModelNoServer(t)

	var out, errOut bytes.Buffer
	if rc := Run([]string{"setup", "model", "--yes"}, &out, &errOut, time.Now()); rc != 0 {
		t.Fatalf("setup model exited %d: %s", rc, errOut.String())
	}
	want := model.BillingWarning(store.ModelConfig{Enabled: true, Agent: "claude"})
	if want == "" {
		t.Fatal("BillingWarning must name the env var for the claude agent")
	}
	if !strings.Contains(out.String(), want) {
		t.Errorf("the output misses the billing warning %q:\n%s", want, out.String())
	}
}
