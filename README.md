# memorAI

A local memory and awareness layer for coding agents (Claude Code,
Codex, Qwen Code). You state a fact once; memorAI keeps it in a
private local database, reports every registered copy that has
drifted from it, and lets you (not an agent) decide what to do with
agent-proposed values.

**Status: phase 1 of [`docs/design.md`](docs/design.md)** — the
store is SQLite with a transactional audit, the read-only history
adapters report on agent sessions (docs/history-formats.md), and
records — notes, decisions, lessons and rules — are written from the
CLI and the MCP server, with review routing: an agent's own idea is
queued for a second party, never stored on its own word. Later
phases add `brief`, `query` and `backup` / `restore`.

## Principles

- **Read-only over the world.** memorAI never writes, commits or
  pushes anything outside its data home — not a repo, not an agent
  config file. A changed fact is stored, and its stale copies or
  possible conflicts are *reported* with the exact location; only a
  verified value marks a copy stale, an unverified one lists the
  conflict with both sources. You or your agent fix them.
- **Supersede, never delete.** A changed fact is a new row; the old
  row is kept as `superseded`. Every change and its audit event commit
  in one transaction.
- **Private by construction.** The data home is a directory with mode
  `0700`, files `0600`, outside every repo, never synced, never
  pushed. Secrets matching known patterns are refused at write time
  and hidden as `[hidden]` on every output.
- **Offline, one binary.** CLI, MCP server (stdio) and session-start
  hook in a single Go binary. No listener, no telemetry.

## Install

From a source checkout, with Go 1.27 or newer:

```sh
go build -o memorai ./cmd/memorai
# put memorai on your PATH
```

## Quick start

```sh
export MEMORAI_HOME=~/memorai-home   # or leave unset: ~/.memorai
memorai init
```

`init` creates the data home and a default `config.json`. It refuses,
with an explicit error, a home that sits inside a git work tree (the
data home must live outside every repo) and a home that still carries
the phase-1 layout (`.git/`, `facts/`).

Point `roots` at the folders that hold your repos:

```sh
memorai init && $EDITOR $MEMORAI_HOME/config.json
```

```json
{
  "roots": ["~/code"]
}
```

Paths in `roots`, `live_config_dirs` and the `history` roots may start
with `~` (or be a bare `~`); they are expanded at read time against
your home directory, so the stored config stays portable to a machine
with a different home path. `~user/` is left as is.

Then discover the repos, register a fact and a copy to watch:

```sh
memorai repos scan        # prints every repo found: <role> <path> (<id>)
memorai repos role ~/code/my-repo docs
memorai fact set app.port 8080 --kind service --evidence "phase 0 smoke"
memorai use add app.port ~/code/my-repo notes.txt 'port is (?P<v>[0-9]+)'
memorai check             # prints every drifted copy, exits 1 while any drift exists
```

`repos role` and `use add` take the repo path exactly as `repos scan`
printed it. The pattern is a Go regexp (RE2) with exactly one named
group, `v`.

## Commands

```
memorai init
memorai repos scan
memorai repos role <path> <role>
memorai fact set <id> <value> --kind K --evidence E [--origin stated|file|inferred]
memorai fact get <id>
memorai fact list
memorai fact history <id>
memorai use add <id> <repo-path> <file> <pattern>
memorai find <literal>
memorai check
memorai note <key> <text> [--repo <path>] [--evidence <text>]
memorai decision <key> --question Q --choice C [--reason R] [--why-changed W] [--repo <path>] [--evidence <text>]
memorai lesson <key> --tried T --outcome O [--reason R] [--conditions C] [--why-changed W] [--repo <path>] [--evidence <text>]
memorai rule <key> <text> [--repo <path>] [--evidence <text>]
memorai record history <kind> <key> [--repo <path>]
memorai pending
memorai show <id>
memorai approve <id>
memorai reject <id>
memorai session-start
memorai mcp
memorai guard <repo>
memorai history survey
```

- `fact set` stores the value (superseding any previous one) and
  reports the copies that drifted from it, one line each: a stale
  line (`stale: <repo>:<path>:<line>: <old> -> <new>`) for a verified
  value, a possible-conflict line (`conflict: ...`) while the value
  is unverified. `--origin` is `stated` (you said it), `file` (read
  from a file) or `inferred` (a guess).
- `fact history` prints the fact's whole chain, newest first.
- `note`, `decision`, `lesson` and `rule` store a record as you,
  directly (S1). `--repo <path>` scopes the record to that repo's
  root commit (without it: global). A decision or lesson that
  replaces an earlier one needs `--why-changed`. `record history`
  prints the record's chain, newest first: one line
  `<valid_from> <status> <text>` per row.
- `check` prints every drifted copy and every lost pattern; exit 1
  while anything needs attention.
- `pending` lists the fact and record proposals queued for a
  decision; `show`, `approve` and `reject` take the item's id —
  `fact-<n>`, `note-<n>`, `decision-<n>`, `lesson-<n>` or
  `rule-<n>` — and an id with the wrong prefix is refused. `approve`
  and `reject` are human-only at the CLI.
- `history survey` reads the configured agent-history roots
  (read-only: no database, and turn text never reaches the output)
  and reports per root the sessions found, parsed, incomplete,
  failed and skipped, the parsed turns per kind and the parsed
  sessions per origin (`interactive`, `delegated`, `subagent`), plus
  one line per failed session (file name and reason, at most 20).
  A missing root is a line, not an error: the agent may not be
  installed.

## Writing memory

Records are the four kinds of memory a session can hold: notes,
decisions (a question and the choice made), lessons (what was tried,
what happened) and rules. You store them directly at the CLI (above).
An agent stores them through the MCP record tools —
`memorai_note`, `memorai_decision`, `memorai_lesson`,
`memorai_rule` — naming who spoke:

- `said_by "user"` — you said it in the session — is stored
  directly (S1), with the evidence flagged as the agent's account:
  the record says you said it, the flag says the agent wrote it
  down.
- `said_by "agent"` — the agent's own idea — is **never stored**: it
  is queued for review (S3) as `queued for review: <kind>-<n>`.

The queue is decided the way fact proposals are: by you at the CLI
(`memorai approve|reject <id>`), or by a second party in the item's
scope through `memorai_review_approve` / `memorai_review_reject` —
never by the proposer (see the approval model).

## The approval model

Every queued change is decided by a second party, never by its
proposer. A `stated` fact proposal stores the fact and reports its
stale copies or possible conflicts; an `inferred` fact proposal and
every record an agent came up with itself are only queued.
`memorai pending` lists the queue by id (`fact-<n>`, `note-<n>`,
`decision-<n>`, `lesson-<n>`, `rule-<n>`); an id with the wrong
target prefix is refused.

The server's review tools decide too, under a scope rule: a
repo-scoped item only from a server session running inside that repo;
a global item only from the client named in `reviewer_agent` (empty:
no MCP client may decide it, only you through the CLI). Approving
also needs a `checked` note — what was actually checked. The
proposer's client name is recorded on every item, and the proposer is
refused in every path, even from a second session with the same
name: identity is recorded, not authenticated.

The no-self-approval guarantee is a property of the recorded
identity, not of the machine: any process with a shell can run
`memorai approve`, and the CLI does not ask who is calling. If you
run agents with shell access, tell them not to approve.

## Data home and configuration

All state lives in `$MEMORAI_HOME` (default `~/.memorai`). The
directory has mode `0700`, every file `0600`, and holds exactly two
files:

- `config.json` — the configuration below;
- `memorai.db` — the SQLite database (plus its `-wal`/`-shm`
  sidecars), holding every fact, copy, repo record and audit event.

The data home is not a git repo and has no lock file: SQLite's WAL
mode serialises the writers. It is never pushed.

`config.json` keys (an unknown key is an error — the phase-1 keys
`quiet_minutes`, `global_rule_files` and `repo_rule_files` are gone):

| Key | Meaning |
|---|---|
| `roots` | Folders `repos scan` and `find` walk. `~` allowed. |
| `live_config_dirs` | Folders treated as live configuration (a hard floor for any future autonomy). `~` allowed. |
| `graduation_threshold` | Approvals a class needs before it may act without asking (default 10). |
| `private_terms` | Strings the publishing guard must not find in a repo being made public. |
| `history` | The agent-history roots `history survey` reads: a list of `{ "adapter", "root" }`. Default: `claude-code` at `~/.claude/projects`, `codex` at `~/.codex/sessions` and `~/.codex/archived_sessions`, `qwen-code` at `~/.qwen/projects`. `~` allowed; the adapter must be one of `claude-code`, `codex`, `qwen-code`. |
| `reviewer_agent` | The MCP client name allowed to approve global review items; empty (default) means only you, through the CLI, approve them. |

A phase-1 data home (a git repo with `facts/`) is refused by `init`:
move it away and run `init` again — there is no migration, the new
store has no history to migrate (docs/design.md §10).

## Secrets

Values matching a secret pattern (PEM keys, cloud and platform
tokens, URL credentials, `key = value` assignments) are refused at
the boundary: in a fact's value, kind, scope and evidence (summary,
quote and locator), in a registered copy's repo, path and pattern,
and in an agent's proposed fact. Repo remotes are stripped of their
userinfo, query and fragment before they are stored, and a remote
that still matches a secret pattern is refused. None of it can be
stored or proposed through the CLI or the MCP server.

Every agent-facing and CLI surface hides matching text as
`[hidden]` — drift output, pending and fact proposals, `fact get` and
`fact list`, and MCP output.

## MCP server

The server speaks MCP on stdin/stdout and exposes twelve tools:
`memorai_session_start`, `memorai_fact_get`, `memorai_fact_search`,
`memorai_fact_propose`, `memorai_find`, `memorai_pending`, the four
record tools `memorai_note`, `memorai_decision`, `memorai_lesson`,
`memorai_rule`, and the two review tools `memorai_review_approve`,
`memorai_review_reject`. The server records the client's initialize
name as its agent identity (the review rules apply to it), and
resolves the repo it runs in from its working directory once, at
start-up: the record tools' `scope "repo"` and the repo-local
approval rule compare against it.

Claude Code:

```sh
claude mcp add memorai -- memorai mcp
```

Codex — in `~/.codex/config.toml`:

```toml
[mcp_servers.memorai]
command = "memorai"
args = ["mcp"]
```

Qwen Code — in `settings.json`:

```json
"mcpServers": {
  "memorai": { "command": "memorai", "args": ["mcp"] }
}
```

## Session-start hook

`memorai session-start` reports the open fact proposals and the drift
count, in at most 40 lines. It never fails a session: any error is one
line on stdout and the exit code stays 0, so register it as a
session-start hook as plain stdout.

## Publishing guard

Before a repo is made public, scan it for material that must not leave
the machine:

```sh
memorai guard ~/code/my-repo
```

The guard reports `file:line: <rule>` for secret-pattern matches (the
rule name only — never the secret text) and `file:line: <term>` for
private terms, and exits 1 on any finding. It scans tracked files
only, skips binary files, and looks for every fact value, every
tracked repo's base name and the config's `private_terms` (terms under
4 chars are ignored). `scripts/pre-push` wraps the guard in push mode:
at push time it scans the commits the push would upload — their
messages and file contents, not just the worktree — so a secret
anywhere in the pushed history is refused. Install it per repo; first
check that the repo has no pre-push hook, and if it does, call
memorai from that hook instead of replacing it:

```sh
cp /path/to/memorai/scripts/pre-push .git/hooks/pre-push   # in the repo
chmod +x .git/hooks/pre-push
```

License: AGPL-3.0 (see `LICENSE` and `NOTICE`).
