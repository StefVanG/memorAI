# memorAI

A local memory and awareness layer for coding agents (Claude Code,
Codex, Qwen Code). You state a fact once; memorAI keeps it in a
private local database, reports every registered copy that has
drifted from it, and lets you (not an agent) decide what to do with
agent-proposed values.

**Status: phase 1 of [`docs/design.md`](docs/design.md)** — the
store is SQLite with a transactional audit, the read-only history
adapters report on agent sessions (docs/history-formats.md), records
— notes, decisions, lessons and rules — are written from the CLI and
the MCP server, with review routing: an agent's own idea is queued
for a second party, never stored on its own word. Recall is in too:
`query` and `brief` answer from the store (CLI and MCP), the rules
ride in the MCP server's `instructions`, and `summary` reports what
changed and what has been waiting. The memory is portable too:
`backup` writes an age-encrypted bundle of the whole data home, and
`restore` installs it on another machine, re-resolving the repos and
the evidence against the new paths.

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
memorai query <text> [--repo <path>]
memorai brief [--repo <path>]
memorai summary [--days N]
memorai session-start
memorai mcp
memorai setup <agent>
memorai guard <repo>
memorai history survey
memorai backup <file>
memorai restore <file> [--force]
memorai restore --check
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
  `rule-<n>` — and an id with the wrong prefix is refused. `show`
  prints the item's full detail: the header line, every field of the
  proposal, every evidence entry, and the current version it would
  replace rendered the same way (or `replaces: nothing (new)`); the
  output is redacted. `approve` and `reject` are human-only at the
  CLI.
- `query` answers a question from the stored memory: an exact key
  match over facts and records first, then the full-text records
  search and the fact keys and values (case-insensitive), at most 10
  answers. `--repo <path>` scopes the answer to that repo plus global
  (without it: the repo of the current directory when you are inside
  one, otherwise global). Decisions and lessons also print their
  chain of earlier versions, each with the reason the row that
  replaced it recorded — a decision without a reason prints
  `reason: not recorded`, never an invented one.
- `brief` prints the standing memory of the scope: the current rules,
  then the current decisions (newest first, at most 20) and lessons
  (at most 10), each as `- <key>: <text> [<evidence citation>]` — a
  lesson's line is `- <key>: <tried> → <outcome> [<citation>]` — plus
  the pending review count. It is bounded in bytes (8192 by default);
  a brief that does not fit ends with `… more: run memorai query`.
- `summary [--days N]` (default 7) reports the memory changes of the
  window — one line per fact set and per record set or supersede,
  from the audit table — and, under `Needs your eye:`, the open
  review items older than `review_max_age_days`: a queue that has
  been waiting gets your attention instead of piling up silently.
- `setup <agent>` (claude-code, codex or qwen-code) prints the MCP
  registration for that agent — the `mcp add` command with the
  absolute path of the running binary, symlinks resolved — and the
  startup snippet for its global instruction file (`~/.claude/CLAUDE.md`,
  `~/.codex/AGENTS.md` or `~/.qwen/QWEN.md`): the same preamble the
  server sends in its initialize response, the fallback for agents
  that ignore server instructions. It prints, never writes: you (or
  your own tooling) put both in place.
- `history survey` reads the configured agent-history roots
  (read-only: no database, and turn text never reaches the output)
  and reports per root the sessions found, parsed, incomplete,
  failed and skipped, the parsed turns per kind and the parsed
  sessions per origin (`interactive`, `delegated`, `subagent`), plus
  one line per failed session (file name and reason, at most 20).
  A missing root is a line, not an error: the agent may not be
  installed.
- `backup <file>` writes the whole data home (store and config) to
  `<file>` as an age-encrypted archive — the one write memorAI makes
  outside the home. The file is mode `0600` and is never overwritten.
  In a terminal the passphrase is asked twice and must match; when
  stdin is not a terminal it is read from `MEMORAI_PASSPHRASE`
  instead. An empty passphrase is refused, and the passphrase never
  appears in any output. There is no recovery: lose the passphrase,
  lose the backup.
- `restore <file>` decrypts the bundle into a staging directory
  (removed afterwards, in every case), refuses a bundle that carries
  values matching secret patterns, and installs the store into the
  data home. A home that already has a store is refused without
  `--force`; with it, the old store is first checkpointed (its WAL
  folded into the main file) and moved to `replaced-<UTC
  timestamp>/` in the home — kept, never deleted. Close every agent
  session that has the store open first. The home's `config.json`
  wins over the bundle's, and the report lists the differing keys.
  After the install the repos of the config roots are re-scanned and
  saved by identity at their new paths, and every stored evidence is
  resolved: the report prints the repos found (new path), the repos
  the scan did not find, and the evidence that cannot be resolved.
- `restore --check` takes no file and no passphrase: it re-runs the
  reconcile on the current store and exits 1 while a repo is missing
  or an evidence is unresolved — the state of the memory after a
  machine change, in one command.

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

## Recall

The memory must be found again. `memorai query <text>` and
`memorai brief` (above, and the MCP tools `memorai_query` and
`memorai_brief`) answer from the store in the session's scope:
global, plus the repo of the working directory when the session runs
inside one.

- **Query** is three passes, de-duplicated, at most 10 answers: an
  exact key match over current facts and records, the records'
  full-text search, and a case-insensitive match over fact keys and
  values. Every pass filters by scope before it limits, so an
  out-of-scope row can never take a slot. Each answer is rendered as
  the record's fields, its evidence (flagged `(agent's account)` when
  the agent wrote it down), and — for a decision or lesson — its
  chain of earlier versions: `before <valid_to>: <text> — changed
  because: <why-changed of the row that replaced it>`. Supersede,
  never delete, keeps "what was it before, and why did it change"
  answerable.
- **Brief** is the standing memory: the current in-scope rules first
  (only current, scoped rules — never a superseded one), then the
  current decisions (newest first, at most 20) and lessons (at most
  10), each line carrying its first evidence summary in brackets as
  the citation, then the pending review count. It is capped in bytes;
  what the cap cut stays reachable through `memorai query`.
- **Rules in the MCP instructions.** The MCP server's initialize
  response carries a fixed preamble — call `memorai_brief` at the
  start of a session and `memorai_query` before answering from
  memory, record what the user tells you through the record tools —
  plus the current in-scope rules with their citation, capped at
  4096 bytes. A rule that does not fit is left out, never truncated;
  `memorai_brief` carries the rest.
- **Summary.** `memorai summary` (default: the last 7 days) reports
  what changed in the window, one line per change from the audit
  table, then the open review items older than
  `review_max_age_days` under `Needs your eye:`.

Every line these surfaces print goes through the secret redaction:
a hand-edited store cannot leak through them.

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
files — after a forced restore, the `replaced-<UTC timestamp>/`
directory keeping the previous store is the only addition:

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
| `review_max_age_days` | The age at which an open review item moves to the `summary`'s `Needs your eye:` list (default 7; 0 disables the aging). |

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

The server speaks MCP on stdin/stdout and exposes fifteen tools:
`memorai_session_start`, `memorai_fact_get`, `memorai_fact_search`,
`memorai_fact_propose`, `memorai_find`, `memorai_pending`, the four
record tools `memorai_note`, `memorai_decision`, `memorai_lesson`,
`memorai_rule`, the three review tools `memorai_review_approve`,
`memorai_review_reject`, `memorai_review_show`, and the two recall
tools `memorai_query` and `memorai_brief`. `memorai_review_show`
prints a queued change in full — every field of the proposal, its
evidence, and the current version it would replace — read-only, open
to any client, redacted; it is how a decider sees what they approve.
The server records the client's initialize
name as its agent identity (the review rules apply to it), and
resolves the repo it runs in from its working directory once, at
start-up: the record tools' `scope "repo"`, the repo-local approval
rule and the recall scope (global plus that repo) all compare
against it. Its initialize response also carries the recall
instructions: the preamble plus the current in-scope rules with
their citation, so the rules reach the agent's context from the
first message.

`memorai setup <agent>` (claude-code, codex or qwen-code) prints
the registration for that agent — the `mcp add` command with the
absolute path of the running binary, symlinks resolved — and the
startup snippet for its global instruction file; it prints, never
writes. For example, for Qwen Code:

```sh
qwen mcp add -s user memorai /path/to/memorai mcp
```

## Session-start hook

`memorai session-start` reports the brief for the working
directory's scopes (the current rules, decisions and lessons, the
pending count), then the open review items and the drift count, in
at most 40 lines. It never fails a session: any error is one line
on stdout and the exit code stays 0, so register it as a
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
