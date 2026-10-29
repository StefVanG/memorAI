# memorAI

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

memorAI never pushes anything: the data home has no remote, and target
repos keep their remotes untouched. Your repos' own git hooks (pre-push,
pre-commit, ...) run exactly as you configure them.

## Quick start

```sh
export MEMORAI_HOME=~/code/memorai-home   # or leave unset: ~/.memorai
memorai init
memorai fact set app.port 8080 --kind service --evidence "docs at ~/code/my-repo"
memorai use add app.port ~/code/my-repo notes.txt 'port is (?P<v>\d+)'
memorai check      # prints every drifted copy, exits 1 while any drift exists
```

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
human-only: the MCP server has no approve, reject or edited tool, so an
agent can never approve its own work.

## Rules

Shared rules live in the data home (`memorai rules render` writes them);
they are rendered into marked sections of each agent's instruction files
(the `repo_rule_files` and `global_rule_files` config), and rule changes
go through the same ledger and queue.

## Secrets

Values matching a secret pattern (PEM keys, cloud and platform tokens,
URL credentials, `key = value` assignments) are refused at the boundary —
they cannot be stored, proposed or written. Every agent-facing and
session surface hides matching text as `[hidden]`, and the fact search
skips any fact that carries a secret: the search filters, it never
reveals.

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
ignored). `scripts/pre-push` wraps the guard as a git pre-push hook;
install it per repo if you want the check at push time:

```sh
git config core.hooksPath scripts   # in the repo you push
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
