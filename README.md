# memorAI

> **Design changed (2026-11-02).** The current direction is in
> [`docs/design.md`](docs/design.md): memorAI no longer writes or commits
> in your repos, it reports stale copies for your agent to fix, and its
> store moves to SQLite. The text below describes the phase-1 code as it
> is today; §10 of the design lists what changes.

A local memory and awareness layer for coding agents (Claude Code, Codex, Qwen Code).
Facts have one owner and propagate to every registered copy across your repos;
shared "how we work" rules are rendered into each agent's instruction files;
a trust ledger learns, per kind of change, when a change can be committed without asking.

One Go binary: CLI, MCP server (stdio) and a session-start command. Fully offline.
All state lives in a private local git repo (`$MEMORAI_HOME`, default `~/.memorai`)
that is never pushed.

## Install

From a source checkout, with Go 1.27 or newer:

```sh
go build -o memorai ./cmd/memorai
# put memorai on your PATH
```

memorAI never runs `git push`: the data home has no remote, and target
repos keep their remotes untouched. Git hooks you configured (for example
a `post-commit` hook that pushes) still run on memorAI's commits.

## Quick start

```sh
export MEMORAI_HOME=~/code/memorai-home   # or leave unset: ~/.memorai
memorai init
```

`init` creates the data home and a default `config.json`. Edit
`config.json` and point `roots` at the folders that hold your repos
(the path is walked literally, so use an absolute path, not `~`):

```json
{
  "roots": ["/home/you/code"]
}
```

Then discover the repos, tag one with a role, and register a fact with
a copy to keep in sync:

```sh
memorai repos scan        # prints every repo found, with the path to use next
memorai repos role /home/you/code/my-repo docs
memorai fact set app.port 8080 --kind service --evidence "docs at my-repo"
memorai use add app.port /home/you/code/my-repo notes.txt 'port is (?P<v>[0-9]+)'
memorai check             # prints every drifted copy, exits 1 while any drift exists
```

`repos role` and `use add` take the repo path exactly as `repos scan`
printed it. The pattern is a Go regexp (RE2) with exactly one named
group, `v`.

`memorai fact set` stores the value and propagates it immediately: each
registered copy is decided by the trust ledger — applied and committed in
place when the class has graduated, or queued for you otherwise
(`memorai pending`, then `memorai approve <id>` / `reject <id>` /
`edited <id>`).

## The approval model

Every change carries a label class — kind, origin, target, shape, repo
role — and the trust ledger decides per class. A class **graduates** when
at least `graduation_threshold` (default 10) distinct clean human
approvals of that class follow its most recent edit, rejection or revert.
Graduated changes apply automatically (inside the quiet window: a file
edited in the last `quiet_minutes`, default 10, is left alone and queued).

Hard floors keep the decision human no matter how long the streak:

- the target is live config or CI,
- the fact's origin is `inferred`,
- the path is a credential path,
- the change deletes content (empty new text),
- a label value the ledger does not understand,
- a threshold below 1.

Agents work through the MCP server: a `stated` proposal stores the fact
and **queues** every copy (agent-stated never auto-applies, however clean
the streak); an `inferred` proposal only queues the value itself as a fact
proposal (`memorai approve fact-<id>` stores it with origin `inferred`,
whose copies are then queued per the floor above). Approvals are
human-only at the server: the MCP server has no approve, reject or edited
tool, so an agent cannot approve its own work through it.

## Limits

The no-self-approval guarantee is a property of the MCP server, not of
the machine. The server exposes no approve, reject or edited tool, so an
agent cannot approve through it — but any process with a shell can run
`memorai approve`, and the CLI does not ask who is calling: the trust
ledger records the outcome, not the identity of whoever typed the
command. If you run agents with shell access, tell them not to approve
(a shared rule in the data home is the natural place), and read the
ledger as an audit of *what* happened, not *who* did it.

## Rules

Shared rules live in the data home (`memorai rules render` writes them);
they are rendered into marked sections of each agent's instruction files
(the `repo_rule_files` and `global_rule_files` config), and rule changes
go through the same ledger and queue.

## Secrets

Values matching a secret pattern (PEM keys, cloud and platform tokens,
URL credentials, `key = value` assignments) are refused at the boundary:
in a fact's value, kind, owner or evidence; in an agent's proposed fact
(value, kind or evidence); and in a rule's rendered text, which would
otherwise be written into an agent's instruction files. None of it can
be stored, proposed or written through the CLI or the MCP server.

Every agent-facing and session surface hides matching text as
`[hidden]` — check drift output, pending and fact proposals,
`fact get` and `fact list`, commit messages and MCP output — and the
fact search skips any fact that carries a secret: the search filters,
it never reveals.

## MCP server

The server speaks MCP on stdin/stdout and exposes exactly six tools:
`memorai_session_start`, `memorai_fact_get`, `memorai_fact_search`,
`memorai_fact_propose`, `memorai_find`, `memorai_pending`.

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

`memorai session-start` reports the auto commits since the last session,
the pending queue (including fact proposals an agent queued) and drift,
in at most 40 lines. It never fails a session: any error is one line on
stdout and the exit code stays 0, so register it as a session-start hook
as plain stdout.

## Publishing guard

Before a repo is made public, scan its tracked files for material that
must not leave the machine:

```sh
memorai guard ~/code/my-repo
```

The guard reports `file:line: <rule>` for secret-pattern matches (the
rule name only — never the secret text) and `file:line: <term>` for
private terms, and exits 1 on any finding. It scans tracked files only,
skips binary files, and looks for every fact value, every tracked repo's
base name and the config's `private_terms` (terms under 4 chars are
ignored). `scripts/pre-push` wraps the guard in push mode: at push time it scans
the commits the push would upload — their messages and file contents,
not just the worktree — so a secret anywhere in the pushed history is
refused. Install it per repo; first check that the repo has no pre-push
hook, and if it does, call memorai from that hook instead of replacing
it:

```sh
cp /path/to/memorai/scripts/pre-push .git/hooks/pre-push   # in the repo
chmod +x .git/hooks/pre-push
```

## Data home and configuration

All state lives in `$MEMORAI_HOME` (default `~/.memorai`): a local git
repo with `facts/`, `rules/`, `pending/` (queued changes),
`pending-facts/` (queued fact proposals), `ledger/` (outcomes) and
`config.json`. `config.json` fields: `roots` (where `repos scan` and
`find` look), `live_config_dirs`, `quiet_minutes` (default 10),
`graduation_threshold` (default 10), `global_rule_files`,
`repo_rule_files` and `private_terms`. The home is locked per write
(flock) and every write is atomic; it is never pushed.

Status: phase 1 in development. License: AGPL-3.0 (see `LICENSE` and `NOTICE`).
