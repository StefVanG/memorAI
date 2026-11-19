# Agent history formats

Structure survey for the history adapters (design §2 "Agent-neutral", §7 pass 1). Recorded 2026-11-15 from one machine's histories, **structure only**: field names, value types and the values of enum-like fields (`type`, `role`, `subtype`). No content was read or recorded. The adapters' test fixtures are synthetic files written from this description.

Versions seen: Claude Code 2.1.x (2.1.325 installed), Codex CLI 0.119 to 0.169, Qwen Code 0.26.5 to 0.27.3.

A format moves with each agent release. An adapter fails a session visibly on a shape it does not know, instead of indexing half of it (design §7). When a new release adds an entry type, the adapter learns it explicitly: either it carries turns, or it is listed as ignored metadata.

## Turn kinds the adapters produce

| Kind | Meaning |
|---|---|
| `user` | Text the user typed. |
| `meta` | Text in a user turn that the harness injected (reminders, notifications, instruction files, environment blocks). Never treated as the user's words. |
| `assistant` | The agent's visible answer text. |
| `tool_call` | A tool the agent called (tool name only). |
| `tool_result` | A tool's result (error flag only). |
| `summary` | A compaction summary written by the agent harness. |

Reasoning/thinking blocks are skipped: they are not what was said.

## Claude Code

- Files: `~/.claude/projects/<project-dir>/<session-uuid>.jsonl`. Subagent sessions: `~/.claude/projects/<project-dir>/<session-uuid>/subagents/agent-<id>.jsonl` (their entries carry `agentId` and `isSidechain: true`, and the parent's `sessionId`). Other files in these folders (`.json`, `.md`, `.txt`, images) are not sessions.
- One JSON object per line. Envelope: `type`, `sessionId`, `uuid`, `parentUuid`, `timestamp`, `cwd`, `gitBranch`, `version`; subagents add `agentId`. Program-started sessions add `entrypoint` (seen: `cli`, `claude-desktop`, `sdk-py`, `sdk-cli`).
- Session identity: `sessionId`; a subagent file is `sessionId` + `/` + `agentId`.
- Entry `type`s carrying turns:
  - `user`: `message.role` = `user`; `message.content` is a string or an array of blocks. String content starting with one of `<system-reminder>`, `<task-notification>`, `<local-command-caveat>`, `<local-command-stdout>`, `<command-name>`, `<command-message>`, `<fork-boilerplate>` (a forked subagent's first user turn) is `meta`. `isMeta: true` is `meta`. `isCompactSummary: true` is `summary`. Array blocks: `text` (user, or meta by the same prefixes), `tool_result` (`tool_use_id`, `content`, `is_error`), `image`, `document`.
  - `assistant`: `message.role` = `assistant`, `message.content` array of blocks: `text`, `thinking` (skipped), `tool_use` (`id`, `name`, `input`), `tool_addition`.
- Entry `type`s ignored as metadata: `attachment`, `system`, `api-request`, `api-request-blob`, `api-request-shape`, `atis-latch`, `mode`, `permission-mode`, `last-prompt`, `session-owner`, `queue-operation`, `file-history-snapshot`, `file-history-delta`, `ai-title`, `agent-name`, `tools-used`, `pr-link`, `isolation-latch`, `bridge-session`, `cost-state`, `continued-in`, `history-suppression`, `summary`.

## Codex CLI

- Files: `~/.codex/sessions/YYYY/MM/DD/rollout-<timestamp>-<uuid>.jsonl`, most of them compressed as `.jsonl.zst` (zstd); also `~/.codex/archived_sessions/`.
- One JSON object per line: `timestamp`, `type`, `payload`.
- Session identity: the `session_meta` entry's `payload.id`; it also carries `cwd`, `cli_version`, `git.branch`, and the origin markers `source` (a string in most files — seen: `cli`, `exec` — and a JSON object in some) and `originator` (seen: `Claude Code`).
- Entry `type`s:
  - `response_item` with `payload.type`:
    - `message`: `payload.role` `user` (content blocks `input_text` with `text`, `input_image`), `assistant` (`output_text`), `developer` (system instructions: skipped). A user `input_text` starting with `# AGENTS.md instructions`, `<environment_context>`, `<recommended_plugins>`, `<guardian_tool_descriptions>`, `<subagent_notification>`, `<turn_aborted>`, `<skill>` or `<external_codex_apps_open_page>` is `meta`. (A `<task>` block is user text.)
    - `agent_message` (`payload.author`, `payload.recipient`; content blocks `input_text` with `text`, `encrypted_content`): a message between Codex agents. One `meta` turn per `input_text` block (another agent's text, never the user's); `encrypted_content` skipped.
    - `function_call`, `custom_tool_call` (`name`, `call_id`): `tool_call`. `function_call_output`, `custom_tool_call_output`: `tool_result`.
    - `web_search_call` (`action.type`, `action.query`/`queries`/`url`, `status`): `tool_call` with tool `web_search`. `tool_search_call` (`call_id`, `arguments`): `tool_call` with tool `tool_search`. `tool_search_output` (`call_id`, `tools`): `tool_result`.
    - `reasoning`: skipped.
  - `compacted`: `payload.message` (string: the compaction summary → `summary` turn; an empty message writes no turn), `payload.replacement_history[]` (repeats earlier turns: ignored), optional `window_id`.
  - Ignored as metadata: `session_meta` (after reading identity), `turn_context`, `event_msg` (progress events that repeat the response items: `item_completed`, `token_count`, `task_started`, `task_complete`, `thread_settings_applied`, …), `token_usage_record`, `world_state`, `inter_agent_communication_metadata`, `response_item`/`additional_tools` (tool definitions), `response_item`/`compaction` (`encrypted_content` only), `response_item`/`configuration_update` (a configuration change: `type`, `reasoning.effort` — metadata).

## Qwen Code

- Files: `~/.qwen/projects/<project-dir>/chats/<session-uuid>.jsonl`. Other files there (`*.runtime.json`, `*.worktree.json`, `meta.json`) are not sessions.
- One JSON object per line. Envelope: `type`, `sessionId`, `uuid`, `parentUuid`, `timestamp`, `cwd`, `gitBranch`, `version`.
- Session identity: `sessionId`.
- Entry `type`s:
  - `user`: `message.role` `user`, `message.parts[]` with `text`; top-level `provenance`: `real_user` (the person typed or pasted it → `user`) or `system` (harness text such as `<task-notification>` blocks → `meta`); any other value, or a missing `provenance`, fails the session (`unknown provenance "<v>"`).
  - `assistant`: `message.role` `model`, `message.parts[]` with `text` (a part with `thought: true` is skipped) or `functionCall` (`id`, `name`, `args`): `tool_call`.
  - `tool_result`: `message.parts[]` with `functionResponse` (`id`, `name`, `response`).
  - `system`: ignored (`subtype` `ui_telemetry`, `attribution_snapshot`, `file_history_snapshot`, `memory_catalog_snapshot`, `notification`, `chat_compression`).

## Session origin

A session started by a program (Codex via `codex exec` or the Claude Code plugin, Claude Code via its SDK) has "user" turns written by another agent, not by the person. Each adapter reports its sessions' origin — `interactive`, `delegated` or `subagent` — so pass 1 does not attribute those turns to the user.

- **Codex**, from the first `session_meta`: `payload.source` is a JSON object with a `subagent` key → `subagent`; `payload.source` == `"exec"` or `payload.originator` == `"Claude Code"` → `delegated`; otherwise → `interactive`. `source` is a string in most files and a JSON object in some.
- **Claude Code**: the session's entries carry `agentId` (subagent file) → `subagent`; the first `entrypoint` seen starts with `sdk-` → `delegated`; otherwise → `interactive`.
- **Qwen Code**: no origin marker; always `interactive`.
