// tools.go: the tool specs connect supports, from the v1 survey
// (.ai/survey-v1.md, checked against each tool's docs and a real
// install): the MCP registration (a CLI command or a file patch),
// the session-start channel (hook file, instruction block or TOML
// hook block), the client names that identify the tools' sessions,
// and the one trust step only the user can take.
package connect

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// serverName is the MCP server name memorAI registers under in each
// tool.
const serverName = "memorai"

// toolSpecs is the list behind Tools(): the six tools connect
// supports, the first three being the ids memorai setup uses.
var toolSpecs = []Tool{
	{
		ID:                  "claude-code",
		Binary:              "claude",
		ClientNames:         []string{"claude-code"},
		InjectsInstructions: true,
		Actions: func(env Env) ([]Action, error) {
			// The user config dir: $CLAUDE_CONFIG_DIR when set,
			// else ~/.claude (the survey's path, resolved from the
			// env's home so the tests stay in temp dirs).
			dir := agentConfigDir(env, "CLAUDE_CONFIG_DIR", ".claude")
			return []Action{
				// claude mcp add rewrites .claude.json itself.
				commandAction("claude-code",
					"register memorai with claude: claude mcp add -s user memorai -- "+env.Bin+" mcp",
					[]string{"claude", "mcp", "add", "-s", "user", serverName, "--", env.Bin, "mcp"},
					[]string{"claude", "mcp", "remove", serverName, "-s", "user"},
					[]string{claudeJSONPath(env)}),
				hookAction("claude-code", filepath.Join(dir, "settings.json"), "startup", "claude-code", env),
				skillAction("claude-code", filepath.Join(dir, "skills", "memorai", "SKILL.md")),
			}, nil
		},
	},
	{
		ID:          "codex",
		Binary:      "codex",
		ClientNames: []string{"codex-mcp-client"},
		TrustStep:   "open Codex and approve the memorai hook in /hooks (Codex skips new hooks until you do)",
		Actions: func(env Env) ([]Action, error) {
			// The config dir: $CODEX_HOME when set, else ~/.codex.
			// The MCP entry goes through codex mcp add (TOML); the
			// hooks file is JSON.
			dir := agentConfigDir(env, "CODEX_HOME", ".codex")
			return []Action{
				// codex mcp add rewrites config.toml itself.
				commandAction("codex",
					"register memorai with codex: codex mcp add memorai -- "+env.Bin+" mcp",
					[]string{"codex", "mcp", "add", serverName, "--", env.Bin, "mcp"},
					[]string{"codex", "mcp", "remove", serverName},
					[]string{filepath.Join(dir, "config.toml")}),
				hookAction("codex", filepath.Join(dir, "hooks.json"), "startup|resume", "codex", env),
				skillAction("codex", filepath.Join(dir, "skills", "memorai", "SKILL.md")),
			}, nil
		},
	},
	{
		ID:                  "qwen-code",
		Binary:              "qwen",
		ClientNames:         []string{"qwen-cli-mcp-client-memorai"},
		InjectsInstructions: true,
		TrustStep:           "Qwen Code loads MCP servers only in folders you trust",
		Actions: func(env Env) ([]Action, error) {
			// The config dir: $QWEN_HOME when set, else ~/.qwen.
			dir := agentConfigDir(env, "QWEN_HOME", ".qwen")
			return []Action{
				// qwen mcp add rewrites the same settings.json the
				// hook patches: one backup holds the pre-registration
				// state, never overwritten by the hook's step.
				commandAction("qwen-code",
					"register memorai with qwen: qwen mcp add memorai "+env.Bin+" mcp",
					[]string{"qwen", "mcp", "add", serverName, env.Bin, "mcp"},
					[]string{"qwen", "mcp", "remove", serverName},
					[]string{filepath.Join(dir, "settings.json")}),
				hookAction("qwen-code", filepath.Join(dir, "settings.json"), "startup", "qwen-code", env),
				skillAction("qwen-code", filepath.Join(dir, "skills", "memorai", "SKILL.md")),
			}, nil
		},
	},
	{
		// OpenCode registers by a file patch, not a CLI call: it has
		// no remove command, and a patch gives a symmetric undo. It
		// passes the MCP server instructions to the model, so a
		// connected sighting also proves receiving.
		ID:                  "opencode",
		Binary:              "opencode",
		ClientNames:         []string{"opencode"},
		InjectsInstructions: true,
		Actions: func(env Env) ([]Action, error) {
			// The config dir: $OPENCODE_CONFIG_DIR when set, else
			// <home>/.config/opencode (XDG-style, not a plain
			// <home>/.opencode).
			dir := agentConfigDir(env, "OPENCODE_CONFIG_DIR",
				filepath.Join(".config", "opencode"))
			file := filepath.Join(dir, "opencode.json")
			if cur, err := readExistingFile(file); err != nil {
				return nil, err
			} else if cur == nil {
				// A .jsonc holds comments the JSON edit cannot keep:
				// refuse with the file named, never write a second
				// config. An opencode.json already present is the
				// user's and is patched regardless of a .jsonc.
				if jsonc := filepath.Join(dir, "opencode.jsonc"); fileExists(jsonc) {
					return nil, fmt.Errorf("not edited: %s: opencode.json is missing and a .jsonc cannot keep comments memorAI would write; add memorai by hand or rename it to opencode.json", jsonc)
				}
			}
			// The entry the tool's own `opencode mcp add --global`
			// writes, under mcp.servers.
			patch, unpatch := jsonEntryPatch(file, []string{"mcp", "servers", serverName},
				func() jval {
					return &jobj{pairs: []jkv{
						{key: "type", v: jstr{s: "local"}},
						{key: "command", v: &jarr{items: []jval{
							jstr{s: env.Bin}, jstr{s: "mcp"},
						}}},
					}}
				})
			return []Action{{
				Tool:     "opencode",
				Describe: "register memorai with opencode: write mcp.servers.memorai to " + file,
				File:     file,
				Patch:    patch,
				Unpatch:  unpatch,
			}}, nil
		},
	},
	{
		// Pi has no session-start hook: the rules arrive through the
		// instruction block in its global AGENTS.md, read at session
		// start. The agent's memorai_session_start call records the
		// receiving sighting.
		ID:          "pi",
		Binary:      "pi",
		ClientNames: []string{"pi"},
		TrustStep:   "Pi asks once per folder whether to trust it",
		Actions: func(env Env) ([]Action, error) {
			// The agent dir: $PI_CODING_AGENT_DIR when set, else
			// <home>/.pi/agent.
			dir := agentConfigDir(env, "PI_CODING_AGENT_DIR",
				filepath.Join(".pi", "agent"))
			agentsFile := filepath.Join(dir, "AGENTS.md")
			instruction, uninstruction := InstructionBlock()
			// A refusal names the file, like every other patch's.
			named := func(f func([]byte) ([]byte, error)) func([]byte) ([]byte, error) {
				return func(b []byte) ([]byte, error) {
					out, err := f(b)
					if err != nil {
						return nil, fmt.Errorf("not edited: %s: %v", agentsFile, err)
					}
					return out, nil
				}
			}
			return []Action{
				// pi mcp add rewrites mcp.json itself.
				// Direct exposure and a description in the system
				// prompt: in a real session (2026-12-29, Pi 1.11) the
				// model called memorai_session_start only with both —
				// Pi's default code mode hides the tools behind a
				// meta tool, and the AGENTS.md line alone was not
				// enough.
				commandAction("pi",
					"register memorai with pi: pi mcp add memorai --exposure direct --description \""+piDescription+"\" -- "+env.Bin+" mcp",
					[]string{"pi", "mcp", "add", serverName, "--exposure", "direct",
						"--description", piDescription, "--", env.Bin, "mcp"},
					[]string{"pi", "mcp", "remove", serverName},
					[]string{filepath.Join(dir, "mcp.json")}),
				{
					Tool:     "pi",
					Describe: "write the memorai instruction block to " + filepath.Join(dir, "AGENTS.md"),
					File:     filepath.Join(dir, "AGENTS.md"),
					Patch:    named(instruction),
					Unpatch:  named(uninstruction),
				},
			}, nil
		},
	},
	{
		// Mistral Vibe starts the MCP server in the repo and runs its
		// session_start hook there: the hook's stdout must be the
		// JSON Vibe's hooks speak, hence --format vibe.
		ID:          "mistral-vibe",
		Binary:      "vibe",
		ClientNames: []string{"mistral-vibe"},
		TrustStep:   "Mistral Vibe asks once per folder whether to trust it",
		Actions: func(env Env) ([]Action, error) {
			// The home: $VIBE_HOME when set, else <home>/.vibe.
			dir := agentConfigDir(env, "VIBE_HOME", ".vibe")
			hookFile := filepath.Join(dir, "hooks.toml")
			// The command is a TOML basic string: escape backslash
			// and double quote in it.
			// The data home is pinned in the hook too, the same one
			// the MCP registration passes: the hook and the server
			// read one store even when connect ran with a
			// MEMORAI_HOME the later Vibe launch does not have.
			command := tomlBasicString("env MEMORAI_HOME=" + shellWord(env.DataHome) + " " +
				shellWord(env.Bin) + " session-start --client mistral-vibe --format vibe")

			block := "[[hooks]]\nname = \"memorai\"\ntype = \"session_start\"\ncommand = \"" + command + "\""
			blockPatch, unpatch := tomlBlockPatch(hookFile, block)
			// Hooks defined inline (hooks = [...]) cannot take an
			// appended [[hooks]] table — the file would not parse. The
			// check is on the bytes the patch reads, so the preview and
			// the apply both refuse; the undo (unpatch) is not blocked.
			patch := func(old []byte) ([]byte, error) {
				if inlineHooks(old) {
					return nil, fmt.Errorf("not edited: %s: hooks are defined inline (hooks = [...]); add the memorai hook by hand", hookFile)
				}
				return blockPatch(old)
			}
			return []Action{
				// vibe mcp add rewrites config.toml itself.
				// The data home goes in explicitly: Vibe starts MCP
				// servers with a reduced environment (HOME, PATH,
				// USER, …; no MEMORAI_HOME — seen in a real session
				// 2026-12-29), so a data home set by MEMORAI_HOME
				// would otherwise be missed.
				commandAction("mistral-vibe",
					"register memorai with mistral-vibe: vibe mcp add memorai --transport stdio --command "+env.Bin+" --arg mcp --env MEMORAI_HOME="+env.DataHome,
					[]string{"vibe", "mcp", "add", serverName, "--transport", "stdio", "--command", env.Bin, "--arg", "mcp",
						"--env", "MEMORAI_HOME=" + env.DataHome},
					[]string{"vibe", "mcp", "remove", serverName},
					[]string{filepath.Join(dir, "config.toml")}),
				{
					Tool:     "mistral-vibe",
					Describe: "write the memorai session_start hook block to " + hookFile,
					File:     hookFile,
					Patch:    patch,
					Unpatch:  unpatch,
				},
			}, nil
		},
	},
}

// piDescription is the server description Pi shows in its system
// prompt: one fixed line telling the agent to load memorAI first,
// never the rules themselves.
const piDescription = "memorAI, the user's shared memory: before your first reply in every session, call memorai_session_start and follow the rules it returns."

// inlineHooks reports whether a hooks.toml defines its hooks as an
// inline key (hooks = [...]) rather than [[hooks]] tables.
func inlineHooks(data []byte) bool {
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if key, _, ok := strings.Cut(line, "="); ok {
			k := strings.Trim(strings.TrimSpace(key), `"'`)
			if k == "hooks" {
				return true
			}
		}
	}
	return false
}

// fileExists reports whether path exists and is not a symlink: the
// opencode .jsonc check only needs the file's presence, but a link
// would be edited through, so it counts as present and refuses too.
func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// tomlBasicString is one value of a TOML basic (double-quoted)
// string: backslash, double quote and the control characters are
// escaped, so any path stays valid TOML.
func tomlBasicString(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// agentConfigDir resolves a tool's config directory from the env's
// user home and the tool's own override variable, so the real run
// and the tests both live in their own folders and never touch the
// machine's real home.
func agentConfigDir(env Env, override, base string) string {
	if o := os.Getenv(override); o != "" {
		return o
	}
	return filepath.Join(env.Home, base)
}

// commandAction is the MCP registration of one tool: the add call,
// its reversal, and the config file the tool's own add command
// rewrites (touches), which apply and undo back up like any edited
// file.
func commandAction(tool, describe string, add, remove, touches []string) Action {
	return Action{
		Tool:     tool,
		Describe: describe,
		Command:  add,
		UndoCmd:  remove,
		Touches:  touches,
	}
}

// hookAction is the session-start hook entry of one tool's config
// file: the shell-quoted <bin> session-start --client <client>, so
// the hook records a receiving sighting under the client that
// identifies the tool. The describe shows the exact command the user
// is about to get.
func hookAction(tool, file, matcher, client string, env Env) Action {
	command := shellWord(env.Bin) + " session-start --client " + client
	patch, unpatch, restore := sessionStartPatch(file, matcher,
		command, "session-start --client "+client)
	return Action{
		Tool:        tool,
		Describe:    "add SessionStart hook (matcher " + matcher + ") to " + file + ": " + command,
		File:        file,
		Patch:       patch,
		Unpatch:     unpatch,
		Restore:     restore,
		HookCommand: command,
	}
}

// skillAction is the tool's memorai skill: a whole-file action at
// <config dir>/skills/memorai/SKILL.md — the same config dir the hook
// uses, so the tool's own override (CLAUDE_CONFIG_DIR, CODEX_HOME,
// QWEN_HOME) moves it with the rest of the connection. Plan decides
// install, update or the refusal of a foreign skill; Apply writes the
// skill text; Undo removes it or restores the older memorAI text.
func skillAction(tool, file string) Action {
	return Action{
		Tool:     tool,
		Describe: "install the memorai skill: " + file,
		File:     file,
		Skill:    true,
	}
}
