// tools.go: the three tool specs connect supports, from the v1
// survey (.ai/survey-v1.md, checked against each tool's docs and a
// real install): the MCP registration commands, the session-start
// hook files, the client names that identify the tools' sessions,
// and the one trust step only the user can take.
package connect

import (
	"os"
	"path/filepath"
)

// serverName is the MCP server name memorAI registers under in each
// tool.
const serverName = "memorai"

// toolSpecs is the list behind Tools(): claude-code, codex and
// qwen-code, with the ids memorai setup uses.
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
