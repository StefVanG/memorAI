# Changelog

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
