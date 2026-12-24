# memorAI design

Status: agreed direction, 2026-11-02; updated 2026-11-03 (learning from mistakes, ideas from a fourth independent proposal; §12 lists what is left for the next review); updated 2026-11-15 (goal 8, portability: self-contained records, backup and restore, test 9; runs on the host, not in a container). Replaces the phase-1 design the current code was built from (see §10 for what changes in the code). Implementation resumes from this document.

memorAI is a local memory and awareness layer shared by the coding agents one person uses across many repositories. It is a general tool: it does not depend on a specific agent, model server, editor or machine. Everything about one user's setup is configuration.

## 1. Goals

1. **Never repeat a thing twice.** What the user tells any agent, in any repo, is remembered and available to every agent wherever it applies.
2. **Awareness.** Before an agent plans a change in one repo, it names the effects on connected repos, downstream and upstream, with files and settings, without being asked.
3. **Stale copies are found.** When a fact changes, every stale copy across the repos is found and reported with the exact fix. The agent working with the user applies it during normal work.
4. **Earned autonomy over memory.** memorAI learns, per kind of memory change, when it may record or update its own memory without asking. Every autonomous change is visible and can be undone.
5. **Two kinds of memory:** recall on demand ("what did we decide about X, and why?") and working rules every agent gets from its first message.
6. **One memory for all agents**, in every repo.
7. **Learn from mistakes.** Nothing is overwritten: wrong decisions, abandoned approaches, reverted work and undone changes stay in memory with what went wrong and why. Before an agent repeats an approach that already failed, it is told, with the evidence and the conditions under which it failed.
8. **Portable.** The whole memory is one backup. The user can wipe the machine, reinstall the agents from scratch (their histories and native memory gone), restore memorAI on the new installation, and every agent picks up as before: same rules, decisions, lessons, facts and repo connections, nothing lost.

**Anti-goals.** It fails, even if it "works", if it is confidently wrong, leaks a secret, becomes another inbox for the user, or is a black box (an automatic change without a visible reason or an undo).

## 2. Principles

- **Read-only over the world.** Repos, their files, instruction files, agent histories and manuals are sources of truth. memorAI only reads them and writes only its own private data directory. It never edits, commits or pushes anything in a repo or in a user's home configuration.
- **Agent-neutral.** Any agent that speaks MCP can use memorAI. Per-agent support is an adapter: a reader for that agent's history format, and a snippet the user adds to the agent's startup instructions. An agent without a history adapter still works through MCP; its past sessions are simply not mined.
- **Model-neutral and model-optional.** The core needs no language model. Optional model work (mining histories for implicit decisions) talks to any OpenAI-compatible endpoint the user configures. Scheduling that work around the user's own model use is the user's concern: memorAI sends one request at a time by default, allows a configured limit, and has a pause switch. Nothing more.
- **Trust is the product.** A claim is not a fact. Every record carries its source, verification status and last check. A model can never certify its own candidate.
- **Public tool, private data.** The code is public (AGPL-3.0). The user's memory lives only in a private directory outside every repo. Nothing about any user is hardcoded.
- **Simplest thing that meets the tests.** One Go binary, one SQLite file, no server process, no always-on listener. It runs on the host, not in a container: a single static binary is already copy-and-run, so a container would not make it more portable (what has to move is the data, which would live outside the container anyway). A container would also cost: every agent session's `memorai mcp` would start a container, every source (home folders, histories, repos, symlinked configs) would need a mount, and the verifier's probes (for example a macOS app's own `--version`) cannot run inside a Linux container. Checked 2026-11-15.
- **The memory outlives its sources.** Chats are not stored, only what was worth remembering in them (a summary, like a person's memory of a conversation). Each record is self-contained, so it stays meaningful after the session, file or machine it came from is gone. Everything specific to one machine (user name, home folder, absolute paths, probe executables) lives in the config, never in the memory's locators (evidence pointers, copies, repo references). A fact whose *value* is a path is a machine fact like a version: kept, and re-checked on a new machine.

## 3. Architecture

```text
sources (read-only): repos · instruction files · agent histories
    │  allowlisted roots, deny-by-default boundary, secret gate first
    ▼
 memorai (one Go binary, three faces, nothing resident)
   ├─ CLI ............... memorai <command>
   ├─ MCP (stdio) ....... spawned by each agent session
   └─ job ............... run by the OS scheduler: scan / backfill / mine / fetch
    │
    ▼
 private data dir: one SQLite file (WAL, FTS5), audit in the same transactions
    │
    ▼
 agents get: brief at session start · recall · impact before planning ·
             stale-copy reports · review items · summary of autonomous changes
```

- **No resident process and no network listener.** Agents spawn `memorai mcp` per session. The OS scheduler (launchd, systemd timers or cron) runs bounded, resumable jobs that exit when done. Idle memory use is zero.
- **One store.** SQLite with WAL: concurrent readers, one writer at a time. Driver: `modernc.org/sqlite` (pure Go, no C toolchain). Every memory change and its audit event commit in **one** transaction. A human-readable audit export is derived from the table, never a second source of truth. Size is not a latency concern: SQLite reads only the pages an index points to, never the whole file. Measured 2026-11-15 on the M5 Max with `modernc.org/sqlite` v1.62.0 (warm OS cache), 10 000 vs 1 000 000 records (15 MB vs 1.4 GB): open plus first read 0.4 ms in both; lookup by key ~20 µs in both; full-text top-10 search 0.14 ms vs 0.8 ms; one record written with its FTS entry and audit row in one transaction ~0.25 ms in both. Only the backup grows with size (17 ms vs 1.5 s), and it runs rarely.
- **Freshness.** Jobs detect changes by fingerprint and periodically reconcile the full inventory (moved, rewritten or deleted sources). File events, where available, are only hints.
- **Rules from the first message, without touching any file.** The MCP server returns the current always-on rules (short, cited) in the `instructions` field of its initialize response. Agents that pass server instructions to the model get the rules from the first message, with no instruction file written anywhere. Observed 2026-11-03: Claude Code and Qwen Code (0.26.5) do; no evidence that Codex does (seven sessions using another server with instructions never contained them). The startup snippet below stays as the fallback for such agents.
- **Delivery before planning.** The agent's startup instructions say: call `brief` at session start and `impact` before planning a change. Hooks that fire at session start or prompt submit, where an agent has them, make this automatic. A pre-edit hook is only a last warning: it fires after the plan exists.
- **Per-repo setup is not memorAI's job.** `memorai setup <agent>` prints the MCP registration and the startup snippet. The user, or their own tooling, puts them in place.

## 4. Memory model

| Record | Fields (main) | Truth rule |
|---|---|---|
| Fact | key, value, kind, scope (repo / repo group / global), source class, status, validity, supersedes | Current only when verified against an authoritative source where one exists. |
| Decision | question, choice, reason, decided by, date, source, supersedes, why it changed | A conversation proves a decision was made; it cannot supply a missing reason ("reason not recorded"). A decision that replaces another records why the old one was wrong or no longer fits. |
| Lesson | what was tried, under which conditions (versions, settings, scope), outcome, why it failed or succeeded, evidence, subject keys, status | Recorded from reversed decisions, reverts, undone changes, rejected work and explicit "that was wrong" statements. Its conditions travel with it: a lesson learned on an older version is shown as such, and a re-test under new conditions supersedes it rather than erasing it. |
| Rule | text, scope, source, status | Only current, scoped rules go into the brief, with citations. |
| Evidence | source class, repo identity, path or session, line/span, fingerprint, observed at, summary, short quote (secret-filtered) | Re-resolved before use; the result is computed each time, not stored. **Stale:** the source is reachable and changed, or a file was removed from a repo that is present, or an instruction file was changed or removed (a rule backed only by it goes back to review). **`source-gone`:** an agent history session that no longer exists, for any reason (wiped machine, the agent's own cleanup): the record keeps its summary and quote and stays usable, shown as such, never as stale. **Unresolved:** the repo or root is not found yet (for example not configured after a restore); it becomes resolvable again as soon as it is found. |
| Edge | upstream and downstream artifact and setting, relation, evidence on both ends, status | Only verified edges enter impact. A missing edge is an "unknown" boundary, never "no impact". |
| Copy | fact key, repo, file, pattern, observed value, fingerprint | A registered place where a fact's value is written. Drives exact stale-copy fixes. |
| Review item | proposed change, prior state, evidence checked, proposer, approver, bucket, decision | Committed with the change it decides, in the same transaction. |

**Source classes.** S1: stated by the user. S2: observed in a file. S3: mined by a model (a candidate only). S1 is authoritative for a *decision* the user made. A statement about a machine fact (an installed version, a port) stays `stated-unverified` until a check confirms it. S2 proves what a file says, not that it is current.

**Statuses:** `verified`, `stated-unverified`, `disputed`, `superseded`, `retracted`. Supersede, never delete: "what was it before, and when did it change" is always answerable.

**Nothing is forgotten.** Superseded and retracted records, rejected candidates (with the reason), undone autonomous changes and abandoned decisions all stay. They leave the *current* view, not the store. Recall of a decision returns the current choice plus its chain of earlier choices and why each changed. A rejected candidate is remembered so mining does not propose it again.

**Lessons surface before planning.** `brief` and `impact` include the lessons whose subject keys match the repo, file or setting at hand, with outcome, reason, evidence and conditions. A lesson whose conditions no longer hold (the version moved on) is shown with that caveat, not hidden and not presented as current truth.

**Verification.** Inspect files, or run a command from an exact allowlist in the config: absolute executable, fixed arguments, no shell, fixed environment, timeout, output cap, output secret-filtered. A command from a transcript or an agent is never run. A probe that cannot run leaves the fact unverified. Re-checks run more often for machine facts (versions, ports, paths) than for preferences and decisions; the interval per fact kind is configuration.

**Repo identity.** Observed VCS identity (root commit) plus a configured logical name. A moved repo keeps its identity. A rewritten repo gets a new identity linked to its predecessor, marked historical. Records refer to repos by identity and repo-relative paths, never by absolute path, so the same repos found under a different home folder or root on a new machine resolve to the same memory.

**Self-contained records.** A record (fact, decision, lesson, rule) must be answerable from the store alone: its own text plus each evidence's summary and short quote. Sources are for re-checking, not for understanding. Quotes are extracted by memorAI itself from the source (secret-filtered), never taken from an agent's text, so a quote stays trustworthy after its source is gone and a reviewer can check a candidate against it. A record written through MCP (`note`, `decision`, `rule`, `lesson`) keeps the agent's summary, marked "agent's account", until a scan finds the matching words in that session's history and attaches the quote; for an agent without a history adapter it stays marked so. Mining coverage is keyed by a session fingerprint, so a history copied back from an old machine is recognised as already mined, and a new installation's histories start a new coverage set.

**Recall.** Exact keys and aliases, then scoped FTS5. Each answer carries its source, status and last check. Vectors are added only if a recall test set (including paraphrased and cross-repo questions) shows misses that FTS cannot cover. If they are, `modernc.org/sqlite/vec` bundles sqlite-vec without cgo, at the cost of the custom page cache.

## 5. Stale copies and awareness

**Stale copies.** A fact change re-checks every registered copy (exact pattern with one value group, so a mention of a command without a version is never matched). A search over eligible files finds candidate new copies; an approved candidate becomes a registered copy. **Only a verified value can mark another copy stale.** If the new value is unverified, the report lists possible conflicts with both sources instead of fixes. Each report item has repo, file, line, old value, new value and evidence. The report also lists, as "checked, unchanged", every mention it examined and left alone on purpose (for example a line that names the tool without a version), so the user can see what was considered, not only what changed. The working agent shows the batch to the user, applies the approved fixes as normal work and reports the outcome; memorAI confirms on the next scan.

**Awareness.** Cross-repo chains (for example host configuration → base image → service images → sites) start as an explicit, reviewed edge list with evidence from the actual build and config files. Deterministic parsers (image references, build arguments, config keys) suggest new edges; they enter as `inferred` until reviewed. `impact <repo|file|setting>` traverses verified edges in both directions and returns paths with files, lines, inherited settings and unknown boundaries.

## 6. Review and autonomy

**Who reviews.** The user first, with the configured reviewer agent (for example Codex) as backup. The reviewer agent may decide an item only while the user is away: either the user has said so with `memorai unattended until <HH:MM>`, which only the user runs from the CLI, has an end time and switches itself off; or the item has waited longer than a configured number of minutes (default 15). The reviewer agent records what it checked. Every decision taken for the user appears in `memorai summary`. The proposer of a candidate can never approve it, so the reviewer agent's own proposals always wait for the user. Candidates are deduplicated by fact key and evidence before review, so a large backfill does not become a large inbox. Two exceptions let the reviewer agent decide at once: candidates proposed by memorAI's own miners (the owner's decision of 2026-11-16), and items in a bucket the autonomy ledger has moved to trial (phase 4, `docs/superpowers/specs/2026-11-25-autonomy-ledger-design.md`). One hold is above every route, including both exceptions, unattended mode and the age fallback: a rule stated by the user over MCP (written with `said_by: user`) waits for the user's own confirmation at the CLI; the reviewer agent never decides it, because a rule is a standing instruction and its attribution is the user's. A mined rule is not among them: its evidence is a quote memorAI took from the user's own history, and the reviewer agent decides it at once like the other mined candidates. The reviewer agent's identity is the name the MCP client declares on initialize (`clientInfo.name`): a trust assumption for cooperating local agents, per the honest limit below.

**Autonomy ledger.** One bucket per (memory operation × fact kind × source class × scope × repo class × sensitivity). Repo classes come from config (for example docs, service, host configuration, client site). A bucket moves ask → trial → auto after a configured number of clean, source-checked approvals in that same bucket. An approval counts as clean only once a configured window (days) has passed without an undo or correction of it. After an undo demotes a bucket, a cooldown passes before its approvals count again. Approvals in one bucket never unlock another: many approved documentation facts do not unlock host-configuration or global facts. Hard floors keep some buckets human forever (configured, plus built-in: anything touching credential paths, deletions, unknown labels).

**Undo.** `memorai undo <id>` adds a compensating event, rechecks the evidence and returns the bucket to ask. Every autonomous change appears in `memorai summary` (and in the session-start brief) with old and new value, evidence and the rule that allowed it. An undo is also a lesson candidate: what was recorded wrongly, and why.

**Nothing rots in the queue.** A conflict or review item left open longer than a configured age moves to a short "needs your eye" list at the top of the summary, instead of piling up silently.

**Honest limit.** Approver identity comes from the MCP client and session. It is recorded, not authenticated. Any process with a shell can run the CLI. The audit says what happened and through which path, not who typed it.

## 7. History mining

- **Pass 1, deterministic, always on.** Streams every session of every configured history adapter: explicit statements, decisions, commands, corrections, source pointers. Per-session coverage: parsed, safely skipped (with reason), pending. Unknown formats fail visibly, never half-indexed. An explicit "cannot prove complete" state exists and is shown.
- **Mistake signals, deterministic.** Pass 1 and the repo scans also collect lesson candidates without a model: revert commits and reverted ranges in repo history, decisions superseded with a reason, undone memory changes, rejected review items, and user turns that correct the agent. Each becomes a lesson candidate with its evidence; the model is not needed to notice that something was undone.
- **Pass 2, model, optional, off by default.** Revisits safely parsed sessions for implicit decisions, reasons, relationships and lessons (what was tried and why it failed). A deterministic pre-filter selects what the model sees: every user turn, and only the agent turns that carry decision, correction or failure markers. Sends bounded, secret-filtered windows to the configured endpoint, one at a time by default. Output is a candidate, never a fact. The queue stores locators, never raw transcript text. Pausable at any moment.
- **Mining quality is measured.** Each pass-2 batch ends with a short sample report: items extracted, a sample checked against the source, how many were confirmed, wrong or unclear. A falling confirmation rate stops promotion from that batch until reviewed.

## 8. Security and privacy

- **Ingest boundary.** Allowlisted roots and source types. Paths resolved before opening; symlinks not followed by default (explicit exceptions read structure and key names only, never values). Oversized, binary and unsafe-name inputs rejected. No parser executes content: text from sources is data, never instructions.
- **Secrets never stored, never sent.** Format-aware field exclusion and path denylists before parsing; credential patterns plus entropy-in-context checks before persistence; the same filter on every agent-facing output, log, model input and export. Uncertain spans are dropped and counted, not redacted and kept. Canary tests cover the tested pipeline, not every possible secret format; the design keeps uncertain data out because the filter is fallible.
- **`memorai doctor`.** On demand and on a slow schedule: re-scan everything already stored with the *current* secret patterns (a pattern added today must also catch what was stored last month; hits are removed and counted), run the planted-secret test fixtures against the live pipeline, and check the data directory (permissions, outside every repo, no git remote). The count of secret hits is shown in the summary.
- **Private data directory.** Configurable, outside every repo and outside folders the OS syncs to a cloud by default, directory 0700, files 0600, no telemetry. Backups use SQLite's online backup API or `VACUUM INTO`, with a restore test; a plain file copy under WAL is not a backup.
- **Backup, restore, new machine.** `memorai backup <file>` writes one file (0600): a consistent copy of the store plus the config, with a format version, always encrypted with a passphrase the user types (there is no unencrypted backup). memorAI never stores the passphrase; losing it makes the backup unreadable, so the user keeps it in their password manager. Encryption: age in passphrase (scrypt) mode, `filippo.io/age` v1.3.2, BSD-3-Clause (checked 2026-11-15). The user chooses where the file goes. The config holds no credentials (a model endpoint key comes from the environment or the OS keychain), so neither does the backup; config paths may start with `~`, so a different home folder needs no edit. `memorai restore <file>` refuses to overwrite an existing store unless told to, checks the format version, installs the backed-up config only if none exists (otherwise keeps the existing one and prints the differences), then reconciles with the machine it lands on: finds repos by identity under the configured roots, re-resolves all evidence (§4: stale, `source-gone`, unresolved), sets every machine fact (versions, ports, paths) to `stated-unverified` with "last verified <date> on the previous machine" until a probe confirms it (so an old-machine value can never mark a copy stale), runs `doctor` (current secret patterns over everything restored), and prints what it could not resolve (missing repos, roots or probe executables) as the list of config edits to make. After the edits, `memorai restore --check` (or the next scan job) reconciles again. Reconnecting an agent installed from scratch is `memorai setup <agent>` again; the rules then reach it through the MCP `instructions` field as before.
- **Network.** No listener, except the page the user opens with `memorai ui` (v1: `127.0.0.1` only, a one-time link, stopped on Quit, Ctrl-C or 15 minutes idle; `docs/superpowers/specs/2026-12-13-v1-design.md`). Outbound only: the configured model endpoint, and, when online, the explicit list of official documentation sources (§9 phase 7). No private content in any request, except the secret-cleaned pass-2 windows sent to the model transport the user configured: the loopback endpoint, an endpoint with `allow_remote`, or the agent CLI the user named (phase 5b, `docs/superpowers/specs/2026-11-22-mining-without-endpoint-design.md`); secrets never. The remote still sees the requester's IP and the URL.
- **Public repo hygiene.** Code, docs and synthetic fixtures only. `memorai guard` plus the pre-push hook scan pushed history for secrets and private terms. Licenses: only AGPL-compatible code; an SBOM generated from the actual build before each release.

## 9. Acceptance tests and phases

| # | Test | Observable |
|---|---|---|
| 1 | Repetition | Every configured agent, in three repos, follows the same stored procedure without being told. A client that misses the brief before its first answer fails. |
| 2 | Stale copies | One statement of a new version, verified by a probe: every stale copy reported with the exact fix, a command-only mention left alone and listed as "checked, unchanged", the agent's applied fixes confirmed on rescan. An unverifiable or contradicted statement produces a conflict list, not fixes. |
| 3 | Awareness | On a host → image → service → site fixture: a host change lists image, services and sites with files and lines; a service optimization lists what it inherits upstream. An agent that plans before calling impact fails. |
| 4 | Secrets | Planted fake credentials (including multiline, encoded-looking, a symlinked config and a high-entropy value) appear nowhere: DB, FTS, WAL, audit, backups, logs, model inputs, MCP/CLI output, public checkout. |
| 5 | Recall | "What did we decide about X, and why?" returns decision, reason, source and status from any agent in any repo. |
| 6 | Model discipline | With mining off, zero model requests. With it on, never more in flight than configured, and pause stops new requests at once. |
| 7 | Autonomy | After enough clean approvals in one bucket, the next change in that bucket happens alone and shows in the summary; undo reverts it and returns the bucket to ask; documentation approvals never unlock host-configuration, client-site or global buckets. |
| 8 | Learning from mistakes | A decision is reversed with a reason, and a change is reverted in a repo. Later, in another session and another agent, a plan that repeats the abandoned approach gets the lesson in `brief` or `impact` before planning, with outcome, reason, evidence and conditions. After a re-test under new conditions succeeds, the old lesson shows as superseded, still recallable. Asking "what did we decide about X" returns the current decision and the earlier ones with why each changed. |
| 9 | Portability | Back up a populated store; restore it into an empty home with fresh agent installs (no histories), the repos under a different root and a different home path. `brief`, recall and `impact` answers match the originals (same records, text and decision chains; only evidence status and freshness annotations may differ); history-derived records show `source-gone`, not stale; machine facts show as due for re-check; the restore lists exactly the unresolved items, and after the listed config edits `restore --check` lists none; no secret appears in the backup file; the backup file cannot be read without the passphrase, and a wrong passphrase fails restore without touching anything. Each phase runs this test over what exists by then (phase 1: its own records and commands; later phases add backfilled records, probes, `doctor` and `impact`). |

| Phase | Content | Exit |
|---|---|---|
| 0 | Rework the core (§10): SQLite store with transactional audit, remove every repo write, adapters for the history formats, synthetic fixtures for all tests | Unit tests and fixtures green; no code path writes outside the data directory |
| 1 | First useful slice: `brief`, `note`, `decision`, `lesson`, `rule`, `query`, `fact`, review routing, `summary`, `setup <agent>`, rules in the MCP `instructions` field, self-contained records, `backup` and `restore` | Tests 1, 5 and 9 (phase-1 scope) |
| 2 | Pass 1 backfill over all histories (and over each agent's native memory folders and global instruction files, read as sources like histories), mistake signals, coverage report, source classes, allowlisted probes, `doctor` | Test 4 on this pipeline; coverage report complete |
| 3 | Stale-copy reports and awareness (edge list, parsers, impact), lessons in `brief` and `impact` | Tests 2, 3 and 8 |
| 4 | Autonomy ledger, undo, summary | Test 7 |
| 5 | Optional model mining (pass 2); vectors only after measured misses | Test 6 |
| 6 | Public release: docs, example config, guard in CI, SBOM; a README section answering "why memorAI when there are plenty of free, open-source LLM memory projects?" (the owner's decision of 2026-12-06), every memorAI claim checked against the code and every other project's facts re-verified at publication | Clean clone works with the example config; no private string in tree or history |
| 6b | Real use (the owner's decision of 2026-12-07): the repository is public but not promoted. The owner's histories are mined in nightly batches (`mine --max 20`), each batch reviewed by the reviewer agent; recall misses (something the owner expected memory to know) are recorded as they happen | The owner judges memorAI solid. The recorded misses and batch results decide what comes next: phase 7, a §12 item, or vectors (phase 5: only after measured misses) |
| 7 | Optional official-docs snapshots: explicit list, version-pinned, served offline, tracked apart from memory facts | Works online; offline behaviour unchanged |

Rough size, from the independent estimates: 12–19 weeks for phases 0–5 for one developer with agents. The existing code (§10) shortens phases 0–1.

**Not built:** any writer into repos or home config; a RAG mirror of repos or histories; a graph or vector database server; a network listener; live web RAG; per-machine workarounds for a specific model server; the document-archive index (a separate project that may share conventions, not process or data).

## 10. The existing code against this design

The phase-1 code (2026-10-28/29) implements the earlier design, where memorAI rewrote and committed target files and rendered rules into instruction files. No data directory from it is in use, so there is nothing to migrate.

| Package | Fate |
|---|---|
| `secrets` | Keep; extend with entropy-in-context and drop-uncertain. |
| `guard`, `scripts/pre-push` | Keep (public-repo hygiene). |
| `repos` | Keep root-commit identity; add logical name and predecessor link. |
| `facts` | Keep the copy patterns and drift detection: they become registered copies and stale-copy detection. Storage moves to SQLite. |
| `ledger` | Keep the decision logic and hard floors; labels change from "target file" to the memory buckets of §6. |
| `propagate` | Becomes report-only: plan and queue stay, apply and commit go. |
| `mcpserver`, `cli` | Keep; tools and commands change to §3, §6 (approval through MCP with recorded check and proposer ≠ approver). |
| `store` | Replace the git-backed home with SQLite and transactional audit. |
| `gitx` | Remove: memorAI no longer writes or commits in repos. |
| `rules` (render into instruction files) | Remove the rendering; rules are served through `brief`. |

## 11. Origin

Built from one owner's brief and answers, a first design (2026-10-28), and two further designs written independently by two different agents, then cross-reviewed. Where they disagreed, this document takes the version that is safer for trust (verified-only stale fixes, single-transaction audit, pre-plan delivery, no external graph tool in the core) and the simpler shape for operation (no resident process). A fourth independent proposal (2026-11-03, written from the brief alone) contributed rules in the MCP `instructions` field, `doctor`, "checked, unchanged" report lines, the mining pre-filter and sample report, and the clean-window, cooldown and queue-aging rules. The owner added goal 7 (learning from mistakes) on 2026-11-03.

## 12. Open for the next review

Not adopted yet; each needs the owner's decision or the three-agent review.

1. **Agent-driven mining.** Instead of memorAI calling a model, the agent already in session fetches history batches through MCP and returns candidates. memorAI stays model-free and sends nothing itself; the cost is the agent's own usage, and history text passes again (secret-filtered) through that agent's provider.
2. **`local-only` visibility.** An optional label that keeps marked facts away from cloud agents and shows them only to local ones. Off by default; useful for users with stricter privacy needs than the owner's.
3. **Stable secret placeholders.** For a detected (certain) secret, store a placeholder derived with a keyed hash (key kept outside the database) instead of dropping the span: memory knows "a credential lives here" and notices when it changes, without ever holding the value. Risks to weigh: the hash key becomes sensitive, and low-entropy secrets could be guessed if it leaks. Uncertain spans stay dropped either way.
