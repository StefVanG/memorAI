# memorAI

A local memory and awareness layer for coding agents (Claude Code, Codex, Qwen Code).
Facts have one owner and propagate to every registered copy across your repos;
shared "how we work" rules are rendered into each agent's instruction files;
a trust ledger learns, per kind of change, when a change can be committed without asking.

One Go binary: CLI, MCP server (stdio) and a session-start command. Fully offline.
All state lives in a private local git repo (`$MEMORAI_HOME`, default `~/.memorai`) that is never pushed.

Status: phase 1 in development. License: AGPL-3.0 (see `LICENSE` and `NOTICE`).
