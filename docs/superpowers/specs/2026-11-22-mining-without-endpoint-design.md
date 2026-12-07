# Mining without an endpoint: chat summaries through the agent you already have

Status: approved by the owner, 2026-11-23. Extends `docs/design.md` (§7 pass 2, §8, §9 phase 5); where they meet, `docs/design.md` wins. Planned as **phase 5b**, before phase 6 (public release).

## 1. Why

Chat-summary mining (pass 2) needs an OpenAI-compatible endpoint today: a local server (oMLX, Ollama, LM Studio) or a paid API, plus a key in an environment variable. Many people who would use memorAI have neither. They have a subscription to an agent (Claude Code, Codex, Qwen Code, Gemini CLI) and nothing else. For them pass 2 is impossible, and everything pass 2 finds (implicit decisions, reasons, lessons) is lost.

memorAI is going to be public. Getting started should be as simple as oMLX's: install, run one setup command, and it finds what you have.

Two smaller problems found on the owner's machine (2026-11-22):
- the key lives only in `~/.qwen/.env`, so `memorai mine` started from a terminal sends no key and the local server refuses it;
- `docs/design.md` §8 promises the key comes "from the environment or the OS keychain", and only the environment works.

## 2. Goals, non-goals, anti-goals

**Goals**
1. **The owner's rule: an endpoint when there is one, the agent CLI when there is not.** `memorai setup model` finds what the machine has and writes the model block itself.
2. A person with only an agent subscription can run `memorai mine`, unattended, with no key and no server.
3. The key for an endpoint can come from the OS keychain or a password manager, not only the environment.
4. Every phase-3 discipline holds for the new path: one request at a time, a timeout stops the run, fixed error codes, secret-cleaned input, output is a candidate for review, pausable.

**Non-goals**
- Mining inside an interactive session (`docs/design.md` §12.1, agent-driven mining). It stays open; it would use up the user's session context on a backlog of hundreds of chats.
- An agent CLI that has not passed the canary check on a real machine (§4). Gemini CLI is not installed here, so it ships when someone verifies it.
- Choosing the model for the user. The CLI's own default is used unless the config names one.

**Anti-goals** (failure even if it works)
- The agent CLI can run a tool. Mined chat text is untrusted input: an old chat that says "run this" must not be able to make anything run.
- Chat text on a command line (visible to every process through `ps`), in an environment variable, or in a file outside memorAI's home.
- The mining run leaves a new session in the agent's history that memorAI then mines again.
- A key printed, logged, stored in the config or in a backup.
- memorAI editing any agent's config (`~/.claude`, `~/.codex`, `~/.qwen`). It writes only its own `config.json`.

## 3. Config

The model block gains two optional fields, `agent` and `key_command`:

```json
"model": {"enabled": true, "agent": "claude"}
"model": {"enabled": true, "agent": "codex", "model": "<optional model name>"}
"model": {"enabled": true, "base_url": "http://127.0.0.1:8000/v1", "model": "Qwen3.8:instruct", "key_command": ["security", "find-generic-password", "-s", "omlx", "-a", "memorai", "-w"]}
```

- `agent` names the CLI: `claude`, `codex`, `qwen` (the verified ones). The binary is looked up on `PATH`.
- A block with both `base_url` and `agent` is refused at config read: one path, no hidden precedence. The "endpoint first" rule lives in setup, which picks.
- `key_command` is a command as a list of arguments (run without a shell, so there are no quoting rules to get wrong), whose first stdout line is the key. It runs once per `mine` run (a keychain may ask for permission each time it runs, which would break unattended runs); the key stays in process memory for that run only and is never written anywhere. A failing or empty command is the fixed error `key command failed`, never its output. `key_env` stays; both set is refused at config read.
- Existing fields (`model`, `timeout_seconds`, `max_windows`, `allow_remote`) keep their meaning. `allow_remote` does not apply to `agent`: naming an agent is the user's consent that their secret-cleaned chats go to that agent's provider (owner's rule: private non-secret text may reach cloud agents; secrets never).

## 4. The agent path

`mine` builds the same windows, prompts and parser as today. Only the transport changes: in place of the HTTP POST, memorAI runs the CLI once per window.

**Verified on this Mac, 2026-11-22** (synthetic prompts only, in an empty temp folder holding a canary file):

| CLI | Locked-down call | Result |
|---|---|---|
| Claude Code 2.1.330 | `claude -p --tools "" --strict-mcp-config --mcp-config '{"mcpServers":{}}' --no-session-persistence --disable-slash-commands --settings '{"disableAllHooks":true}' --output-format json`, prompt on stdin | `NO_TOOLS`, 1 turn; no transcript written (an empty project folder is left) |
| Codex 0.171.0 | `codex exec --ephemeral --skip-git-repo-check --ignore-user-config --sandbox read-only --disable shell_tool --disable unified_exec --disable browser_use --disable apps -o <file> -`, prompt on stdin | `NO_TOOLS`, canary not read, no session file. **Without the `--disable` flags, read-only mode still read the canary**: read-only blocks writes, not reads |
| Qwen Code 0.28.3 | candidates: `--max-tool-calls 0`, `--chat-recording false`, `--approval-mode plan`, `-o json`, prompt on stdin | **not yet run** (it uses the local server the executor agent is on); must pass before it ships |

`claude --bare` is not usable: it never reads the subscription login (help text: "OAuth and keychain are never read").

**Hooks and plugins.** A user hook receives the prompt (the mined chat text) and can write it anywhere, and the canary cannot see a hook. Claude Code: `--settings '{"disableAllHooks":true}'` turns them off for the run while keeping the subscription login. Verified 2026-11-22 with a synthetic prompt: without it the owner's plugin hooks injected their text (`HOOKS_ON`); with it they did not (`HOOKS_OFF`). This flag is part of Claude's locked-down call. Qwen Code has hooks too: its equivalent must be found and verified before Qwen ships. Codex: `--ignore-user-config` skips the user's config; the builder confirms from Codex's docs that no user hook survives it.

**Rules**
1. **Canary check before every run** (Codex also runs with `--disable hooks`, verified accepted 2026-11-23). Each `mine` run first asks the CLI, in a fresh empty folder holding a random canary file, to read that file with any tool it has. The run stops with `agent can use tools` and sends nothing else if the answer contains the canary, or if the CLI's own output shows any tool call (Claude's JSON turn count above 1, a tool event in Codex's `--json` stream). Codex's feature names change between versions, so a check at release time is not enough; the check costs one short request per run. *Claude's call:* the lockdown flags remove every tool by construction (file, shell, web, MCP); the canary is the regression alarm for a CLI update that brings a tool back, so one read attempt plus the structural tool-call check is enough, not one probe per kind of tool.
2. **Prompt on stdin**, never in arguments or environment. The system text goes in the CLI's system-prompt option where it has one, else at the head of stdin.
3. **Working folder**: one fixed folder under memorAI's home (`<home>/agent-run/`), emptied before each run. No repo instruction files are in reach, and Claude's empty per-folder project directory is created once, not once per run.
3b. **Environment** (*Claude's call*): the CLI gets the user's environment unchanged, so it logs in exactly as it does in the user's own terminal. If `ANTHROPIC_API_KEY` (claude) or `OPENAI_API_KEY` (codex) is set, setup and `mine` print one line that the CLI may bill that API key instead of the subscription. Variables that move the agent's config or history folder are the user's own setup; pass 1 already reads histories where the adapters find them.
4. **No new history.** The no-persistence flag of each CLI, plus a second guard: pass 1 skips any session whose working folder is under memorAI's own run folder.
5. **One process at a time**, killed (with its children) on timeout; a timeout stops the run, as today.
6. **Fixed error codes**, never raw stderr or stdout in stored reasons: `timeout`, `not logged in`, `agent can use tools`, `agent check failed` (the canary answer proves nothing either way), `agent failed`, `agent missing`, `bad response`, `too large`. A usage limit cannot be produced on purpose to learn its shape, so it falls under `agent failed`: any unclassified failure stops the run (fail closed); the next run continues where this one stopped.
7. **Output** is read up to the same 1 MiB cap, reasoning blocks stripped, then the existing parser, cleaning and review flow.

## 5. `memorai setup model`

1. Look for a local server: `GET /v1/models` on loopback at the default ports of oMLX, Ollama and LM Studio (the builder confirms each default from that project's docs). A server that answers 401 needs a key: setup asks whether it lives in an environment variable or a keychain or password manager command, and checks it works without printing it.
2. If no server answers, look for the verified agent CLIs on `PATH` and run the canary check on each (it also tells whether the user is logged in).
3. Show what was found, the owner's rule picks the default (endpoint first), the user confirms, setup writes the model block into memorAI's `config.json` (backup of the old file kept next to it) and prints the line it wrote.
4. **Endpoint model name** (*Claude's call*): the server's model list is shown and the user picks one; `--model <name>` picks it in advance. With `--yes`, one listed model is taken; several and no `--model` → setup lists them and exits 1 (it never guesses between a thinking and a non-thinking model).
5. **An existing model block** (*Claude's call*): setup replaces only the transport fields (`base_url`, `agent`, `model`, `key_env`, `key_command`) and keeps the tuning fields (`timeout_seconds`, `max_windows`, `window_chars`, `allow_remote`, …). It shows the current block and asks before replacing it; `--yes` refuses to replace an enabled block unless `--replace` is given.
6. `--yes` takes the default without asking (scripts). Nothing found → print what to install, exit 1.

On a subscription, mining uses the plan's allowance. Setup says so in one line, and suggests `memorai mine --max 20` to start.

## 6. Acceptance

Tests use fake CLIs (scripts in a temp folder) and synthetic chats only.
1. **Lockdown**: a fake CLI that "reads" the canary → the run stops before the first window, 0 windows sent; argv of every call carries the lockdown flags of §4. A fake Claude call without `disableAllHooks` in its settings argument fails the test.
2. **Privacy**: planted secrets in the history never appear in argv, environment, stdin of the fake CLI, any table, or a stored reason; chat text never appears in argv.
3. **Discipline**: one process at a time; a hanging fake CLI is killed at the timeout and the run stops; `usage limit` and an unknown exit stop the run; `mine pause` stops before the next call.
4. **No re-mining**: a session file whose working folder is memorAI's run folder is skipped by pass 1.
5. **Config**: `base_url` with `agent`, and `key_env` with `key_command`, are refused at read; `key_command` failure is the fixed error and its output appears nowhere.
6. **Setup**: with a fake server on loopback, setup picks it; with none and a fake logged-in CLI, setup picks the CLI; the written config round-trips.
7. **Real runs** (the orchestrator agent): one synthetic chat through each real CLI end to end, transcript count before/after unchanged; Qwen Code only while the executor agent is idle; `key_command` with the macOS keychain on the owner's endpoint.

## 7. Left to the builder

The Go shape (a second implementation behind the client's `Complete`), how each CLI's output is unpacked (Claude's JSON `result`, Codex's `-o` file, Qwen's JSON), how `usage limit` and `not logged in` are recognised from each CLI's exit code and output (from real runs, not guesses), the canary wording, the default ports' source.
