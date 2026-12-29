# Changelog

## Unreleased

- `memorai connect` also connects OpenCode, Pi and Mistral Vibe, each checked in real sessions on a local oMLX model: OpenCode through its MCP config (it passes memorAI's instructions to the model), Pi with its tools listed directly and one fixed start line in its `AGENTS.md`, Mistral Vibe with a session-start hook (`memorai session-start --format vibe`). Preview, backups, `--status` and `--undo` work as for the first three.
- `memorai ui`: a local page to review what waits for you (approve, reject, edit then approve, undo) and to see your memory per repo (counts, search, the exact session-start text, drift, connected agents). Loopback only, a one-time link, no JavaScript, nothing stored by the page; every action is the same operation as the CLI's.

## v0.2.0 — connect your agents without editing config

- Install without Go: `brew install StefVanG/memorai/memorai`, or a prebuilt archive for macOS and Linux (arm64, amd64) with `SHA256SUMS` and an SBOM on each release. `memorai version` prints the build version.
- `memorai connect` registers memorAI with Claude Code, Codex and Qwen Code. It shows a preview, asks before it writes, backs up every file it changes, and `--undo` removes only memorAI's own entries. It writes only to the agent tools' own config folders, never into your projects.
- `connect` also installs a short `memorai` skill for each tool, so agents know when to call memorAI without being told. A skill you wrote yourself at that path is never overwritten.
- `memorai connect --status` shows, per tool, whether it reached memorAI, whether a session received your repo's rules, whether the skill is installed, and which memorAI tools it called in the last 7 days.
- The MCP server counts its tool calls per client, repo, tool and day: names and numbers only, never arguments or results; days older than 90 are dropped at the next count; local like everything else.
- `memorai init` asks which folders hold your repos and registers the repos it finds.
- `memorai approve --edit` lets you correct a proposal before it is stored; your edit becomes your own record and can be undone.
- The shared-picture tools take an optional `repo` (a checkout's absolute path) for files of another repo than the one the session started in, such as a nested repo; an untracked-file error now names the checkout it checked.
- Fixes: a session-start report that could not be read or written no longer counts as delivered; shared-picture hints for agents outside briefed repos; undo of your own edit starts no cooldown.

## v0.1.0 — first public release

- Local SQLite store with a transactional audit trail: every change is a new version, nothing is deleted.
- Facts, notes, decisions, lessons and rules from the CLI and over MCP (Claude Code, Codex, Qwen Code); an agent's own idea waits for review (or, in a category that earned autonomy, is applied and reported as done alone, undoable), and a rule an agent attributes to you waits for your confirmation.
- Recall: `query`, `brief`, rules in the MCP server's instructions, a session-start hook; `summary` of what changed and what was decided for you.
- Drift detection over registered copies of a fact (`use`, `check`), allowlisted probes (`verify`).
- Code awareness: verified edges between repo files and `impact` (what a change affects downstream and inherits upstream, with the lessons about those files).
- A shared picture of each repo for agents (`picture`).
- Autonomy ledger: categories of changes earn "reviewer decides" and "applied alone" after clean approvals; `undo` reverses any approval.
- History backfill from Claude Code, Codex and Qwen Code into reviewed candidates; optional model mining (local endpoint or a logged-in agent CLI) with batch-quality holds.
- Age-encrypted `backup` and `restore` across machines; restore refuses while the store is open elsewhere.
- Secret refusal and redaction everywhere; `guard` and a pre-push hook for publishing.
