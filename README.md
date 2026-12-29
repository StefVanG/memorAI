<p align="center">
  <img src="docs/images/logo.svg" alt="memorAI" width="120">
</p>

<h1 align="center">memorAI</h1>
<p align="center"><b><i>You only say it once!</i></b><br><b>Local memory for coding agents that you govern</b><br>Claude Code, Codex, Qwen Code, OpenCode, Pi and Mistral Vibe share one reviewed memory. One Go binary, offline core.</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-AGPL--3.0--or--later-blue" alt="License: AGPL-3.0-or-later"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/go-1.27.3%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27.3+"></a>
  <a href="https://github.com/StefVanG/memorAI/actions/workflows/ci.yml"><img src="https://github.com/StefVanG/memorAI/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/StefVanG/memorAI/tags"><img src="https://img.shields.io/github/v/tag/StefVanG/memorAI?label=release" alt="Release"></a>
  <img src="https://img.shields.io/badge/platform-macOS%20%7C%20Linux-lightgrey" alt="Platform: macOS | Linux">
  <img src="https://img.shields.io/badge/offline%20core-no%20telemetry-brightgreen" alt="Offline core, no telemetry">
</p>

<p align="center">
  <a href="#why-memorai-when-there-are-plenty-of-free-memory-projects">Why memorAI</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#install">Install</a> ·
  <a href="#quick-start">Quick start</a> ·
  <a href="#documentation">Docs</a> ·
  <a href="#contributing">Contributing</a>
</p>

---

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
6. **Offline and private by construction.** No telemetry, no network in the core, and no listener except the local page you open yourself (`memorai ui`, `127.0.0.1` only). The data home is `0700`, outside every repo; known secret patterns are refused at write time and hidden on every output. Mining your chat histories with a model is optional, off by default, and only ever produces review candidates.

What it is not: not a team or cloud service (one person, one machine — portable with an encrypted backup), and not a vector search engine (exact keys and full-text search, deliberately).

## How it works

**A memory's journey.** Nothing an agent proposes becomes memory without a decision:

```mermaid
flowchart LR
  A["Agent proposes<br/>note · decision · lesson · rule"] --> Q["Review queue<br/>with memorAI's own evidence"]
  Q --> Y["You decide"]
  Q -.->|"while you are away"| R["Your named<br/>reviewer agent"]
  Q -.->|"category earned autonomy"| X["Applied alone,<br/>reported, undoable"]
  Y --> S[("Store<br/>new version + audit event")]
  R --> S
  X --> S
  S --> B["Every agent's next<br/>session brief"]
```

**What talks to what.** One local binary between your agents and one private database; no server, no always-on listener:

```mermaid
flowchart LR
  subgraph agents["Your agents"]
    C["Claude Code"]
    X["Codex"]
    Q["Qwen Code"]
  end
  agents <-->|"MCP (stdio)"| M["memorai<br/>one Go binary"]
  U["You (CLI)"] --> M
  M <--> D[("~/.memorai<br/>SQLite, mode 0700")]
  M -.->|"reads"| R["Your repos"]
  M -.->|"reads"| H["Chat histories"]
```

**Drift check.** A fact bound to its copies in your files; `memorai check` prints the copies that disagree:

```mermaid
flowchart LR
  F[("fact api.port = 8080")] --> A["site/.env:3<br/>8080 ✓"]
  F --> B["docs/setup.md:41<br/>8080 ✓"]
  F --> C["infra/compose.yml:12<br/>8000 ✗"]
  C --> K["memorai check<br/>reports repo:file:line"]
```

## Install

With Homebrew (macOS or Linux):

```sh
brew install StefVanG/memorai/memorai
memorai version
```

Or download from the [latest release](https://github.com/StefVanG/memorAI/releases/latest) the archive for your system, `memorai_<version>_<os>_<arch>.tar.gz` (`darwin` or `linux`, `arm64` or `amd64`), and `SHA256SUMS`. In the download folder:

```sh
f=memorai_0.2.0_darwin_arm64.tar.gz                  # the archive you downloaded
grep " $f\$" SHA256SUMS | shasum -a 256 -c - &&
  tar -xzf "$f" && mkdir -p ~/.local/bin && mv memorai ~/.local/bin/
```

On macOS a browser download is quarantined (the binary is not signed); clear it once with `xattr -d com.apple.quarantine ~/.local/bin/memorai`.

Or build it with Go 1.27.3 or newer:

```sh
git clone https://github.com/StefVanG/memorAI && cd memorAI
go build -o memorai ./cmd/memorai
mkdir -p ~/.local/bin && mv memorai ~/.local/bin/     # anywhere on your PATH
```

## Quick start

```sh
memorai init                       # creates ~/.memorai (or $MEMORAI_HOME) and asks which folders
                                   # hold your repos; it shows the repos it finds and registers them
memorai init --roots ~/code,~/work # the same without asking (non-interactive): stores the folders
                                   # as the config's "roots" and registers the repos it finds
```

The config stays a plain file a power user may edit: `~/.memorai/config.json`.

Connect your agents. `memorai connect` detects which of Claude Code, Codex, Qwen Code, OpenCode, Pi and Mistral Vibe are installed, shows exactly what it would change — the MCP registration and the way each tool gets your rules at session start (a hook, the MCP instructions, or one fixed line in the tool's own instruction file), plus a `memorai` skill for the first three — and writes only after you confirm:

```sh
memorai connect            # preview; on a terminal it asks, otherwise rerun with --yes
memorai connect --yes      # apply: register the MCP server, install the session-start hook and the skill
memorai connect --status   # connected, receiving the rules, the skill, and the tool calls of the last 7 days
memorai connect --undo     # remove only memorAI's entries; your later edits stay
```

memorAI writes outside its data home only when you confirm a `memorai connect`, plus the backup file you name: agent tool configs, a tool's `skills/memorai/SKILL.md` and a tool's global instruction file, never into your repos. Every file connect edits is backed up in the data home before the edit. `memorai setup <agent>` still prints the registration and the startup snippet for a manual setup; it never writes anything.

From then on every session starts with the current rules, decisions and lessons for that repo, and the agents can record what you tell them.

### Is it working?

- In your agent's session you see it call `memorai_*` tools: `memorai_brief` at the start, `memorai_query` before it answers from memory, `memorai_picture` before it reads code.
- `memorai connect --status` shows, for each tool, whether it is connected and receiving the rules, whether its skill is current, and which memorAI tools it called in the last 7 days:

```
claude-code  connected ✓ 2026-12-14 10:02 (repo webshop) · receiving ✓ 2026-12-14 10:02 (repo webshop)
             skill ✓ · used: 41 calls in 7 days (brief 12, query 11, picture 9, note 5, impact 4) · never: decision, lesson, rule, find
```

- A tool under `never` is one your agent does not use yet. That is not an error, just where to look if you expected it to. memorAI counts only how many calls, per tool and day, kept 90 days: never what was asked or answered.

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

Prefer a page? `memorai ui` opens the same review and memory in your browser: local only (127.0.0.1, a one-time link), no JavaScript, nothing it can do that the CLI cannot. See [`docs/reference.md`](docs/reference.md#the-page-memorai-ui).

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

## Documentation

| Document | What it is for |
|---|---|
| [`docs/reference.md`](docs/reference.md) | Every command, MCP tool and configuration key |
| [`docs/example-config.json`](docs/example-config.json) | A starting configuration (keys it leaves out keep their defaults) |
| [`docs/design.md`](docs/design.md) | The design and its rationale |
| [`docs/history-formats.md`](docs/history-formats.md) | The agent chat-history formats the miner reads |
| [`SECURITY.md`](SECURITY.md) | What memorAI protects, what touches the disk and the network, how to report a vulnerability |
| [`CHANGELOG.md`](CHANGELOG.md) | What changed in each release |
| [`CONTRIBUTING.md`](CONTRIBUTING.md) | How to contribute |

## Contributing

Issues and pull requests are welcome. Before a pull request:

```sh
gofmt -l .            # must print nothing
go vet ./...
go build ./...
go test ./... -race
```

A bug fix comes with a test that fails before it; tests use synthetic data only; new dependencies are discussed in an issue first. The full rules are in [`CONTRIBUTING.md`](CONTRIBUTING.md); vulnerabilities go through [`SECURITY.md`](SECURITY.md), never a public issue.

## Acknowledgments

memorAI stands on these open-source libraries:

- [age](https://github.com/FiloSottile/age) — the encryption of `memorai backup`
- [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) — the MCP server every agent talks to
- [modernc.org/sqlite](https://gitlab.com/cznic/sqlite) — SQLite in pure Go, no C toolchain needed
- [jsonschema-go](https://github.com/google/jsonschema-go) — the schemas of the MCP tools
- [klauspost/compress](https://github.com/klauspost/compress) — zstd, to read compressed Codex histories
- [golang.org/x/term](https://pkg.go.dev/golang.org/x/term) — the passphrase prompt

## License

AGPL-3.0-or-later. See [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
