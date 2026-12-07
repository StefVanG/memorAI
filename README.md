# memorAI

Local memory for coding agents — Claude Code, Codex and Qwen Code — that you govern.

You state a fact, a decision, a lesson or a rule once. memorAI keeps it in a private local database, serves it to every agent at the start of each session, tells you where a copy of it has drifted in your repos, and never lets an agent's own idea become memory without a decision. One Go binary, offline, no model required.

## Why memorAI, when there are plenty of free memory projects?

Most open-source agent memories store what a model *says*: an LLM extracts "facts" from conversations and saves them automatically, or a tool builds a snapshot of your code to query instead of grep. memorAI stores what someone *decided*, with memorAI's own proof attached, and keeps checking that proof against your code.

| | What it is | What memorAI does that it does not |
|---|---|---|
| **mem0** | An LLM extracts facts from conversations and stores them automatically; needs a model; some features in its hosted platform only | No approval step before storing; no check that a stored value still matches its copies in your files |
| **Graphify** | A knowledge graph of a project (code parsed locally, plus docs, PDFs and images) to query instead of grepping; rationale written in code comments and ADRs becomes graph nodes | No reviewed decisions, lessons or rules of its own, no history of who changed what and why. A complement rather than a competitor: its graph could feed memorAI's code picture |
| **agentmemory** | A local server capturing agent session events, with versioning and supersession | Lifecycle is automatic (expiry, eviction); no human gate; citations are not re-checked against the current checkout |
| **DiffMem** | Conversational memory as markdown files in git, per user | Per-person conversation memory, not project memory; no drift checks, no code-aware impact |

*Facts about other projects checked against their READMEs on 2026-12-07. Corrections welcome.*

What only memorAI does, among them:

1. **An agent's idea becomes memory only through a decision.** It waits in a review queue for you — or, while you are away, for the one reviewer agent you named, never on its own proposals — unless its category has earned autonomy (point 5), in which case it is applied and reported as done alone. A rule an agent says *you* stated always waits for your own confirmation. `memorai summary` reports what was decided for you, and `memorai undo` reverses an approval as long as its change is still the current one.
2. **Evidence is memorAI's own observation.** A line cited from a repo file is quoted by memorAI itself (secret-cleaned) with a fingerprint of the file, and re-checked when you read it: `ok`, `stale`, `unresolved` or `source-gone`. A line cited from a chat session keeps memorAI's own quote of that session, never the agent's words. Freshness and truth are kept apart.
3. **Drift detection.** Bind a fact to its copies in files; `memorai check` prints every copy that disagrees, with `repo:file:line`.
4. **Supersede, never delete.** Every change is a new version with an audit event in the same transaction: what it was before, why it changed, who decided.
5. **Earned autonomy.** A category of changes moves from "ask" to "the reviewer decides" to "applied alone" only after enough clean, aged approvals; deletions and protected files always ask, and rules ask by default.
6. **Offline and private by construction.** No listener, no telemetry, no network in the core. The data home is `0700`, outside every repo; known secret patterns are refused at write time and hidden on every output. Mining your chat histories with a model is optional, off by default, and only ever produces review candidates.

What it is not: not a team or cloud service (one person, one machine — portable with an encrypted backup), and not a vector search engine (exact keys and full-text search, deliberately).

## Install

With Go 1.27.3 or newer:

```sh
git clone https://github.com/StefVanG/memorAI && cd memorAI
go build -o memorai ./cmd/memorai
mkdir -p ~/.local/bin && mv memorai ~/.local/bin/     # anywhere on your PATH
```

## Quick start

```sh
memorai init                       # creates ~/.memorai (or $MEMORAI_HOME) with a default config.json
$EDITOR ~/.memorai/config.json     # set "roots" to the folders holding your repos: ["~/code"]
memorai repos scan                 # registers the repos it finds
```

Connect your agents. `memorai setup <agent>` prints the registration command and a startup snippet for the agent's instruction file; it never writes anything:

```sh
memorai setup claude-code
memorai setup codex
memorai setup qwen-code
```

From then on every session starts with the current rules, decisions and lessons for that repo, and the agents can record what you tell them.

## The daily loop

```sh
memorai rule tests.race "Run the race tests before every commit."   # you, directly
memorai brief                     # what every agent sees at session start
memorai pending                   # what agents proposed, waiting for you
memorai show note-12              # one proposal in full, with its evidence
memorai approve note-12           # or: memorai reject note-12
memorai summary                   # what changed, what was decided for you, what still waits
memorai undo decision-40 --reason "wrong repo"
memorai impact Dockerfile         # before a change: what it affects and inherits, and the lessons about it
```

An example configuration is in [`docs/example-config.json`](docs/example-config.json); keys it leaves out keep their defaults. Every command and configuration key is described in [`docs/reference.md`](docs/reference.md).

## Optional: mine your chat histories

`memorai backfill` reads your Claude Code, Codex and Qwen Code histories (read-only) into review candidates and registers their sessions. Then, with a model configured — a local OpenAI-compatible server, or the agent CLI you are already logged into — `memorai mine` sends each session's secret-cleaned windows to it, one request at a time, and turns the answers into candidates: a session summary plus the decisions, lessons and notes it found, each with memorAI's own quote of the cited lines. Candidates wait in the review queue; nothing becomes memory without a decision. See [`docs/reference.md`](docs/reference.md#model-optional).

## Backup and other machines

`memorai backup <file>` writes an age-encrypted bundle of the store and its configuration; `memorai restore <file>` installs it on another machine and re-resolves repos and evidence against the new paths. There is no recovery without the passphrase.

## Before you publish a repo

`memorai guard <repo>` scans a repo — and, as a git pre-push hook, exactly the commits, tag annotations and names a push would send to its destination — for secret patterns and your own private terms. See [`docs/reference.md`](docs/reference.md#publishing-guard).

## Honest limits

- The agent identity is the name an MCP client declares: a trust assumption for cooperating local agents, not authentication. Anything that runs as you can also open the database file.
- Secret detection is pattern-based; it catches known shapes, not every secret.
- One maintainer, young project (first commits October 2026). Design and rationale: [`docs/design.md`](docs/design.md).

## License

AGPL-3.0. See [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
