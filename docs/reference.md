# memorAI reference

The complete reference: every command, the configuration keys, the approval model, mining, the MCP server and the publishing guard. For what memorAI is and a quick start, see the [README](../README.md); for the design and its rationale, [design.md](design.md).

## Principles

- **Read-only over the world, with one confirmed exception.**
  memorAI never writes, commits or pushes anything outside its data
  home — not a repo, not an agent config file — except when you
  confirm a `memorai connect`: it edits the agent tool configs and a
  tool's global instruction file, shows every change before asking,
  and backs up each file in the data home first. A changed fact is
  stored, and its stale copies or possible conflicts are *reported*
  with the exact location; only a verified value marks a copy stale,
  an unverified one lists the conflict with both sources. You or your
  agent fix them.
- **Supersede, never delete.** A changed fact is a new row; the old
  row is kept as `superseded`. Every change and its audit event commit
  in one transaction.
- **Private by construction.** The data home is a directory with mode
  `0700`, files `0600`, outside every repo, never synced, never
  pushed. Secrets matching known patterns are refused at write time
  and hidden as `[hidden]` on every output.
- **Offline, one binary.** CLI, MCP server (stdio) and session-start
  hook in a single Go binary. No telemetry, and no listener except
  the local page you open yourself (`memorai ui`, `127.0.0.1` only).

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

On a fresh home, `memorai init --roots <folder>,<folder>` (or the
questions `init` asks on a terminal) also stores the folders as
`roots` and registers the repos found in them. Every folder must
exist and be a real folder, not a symlink (the scan never follows
one; the error names the folder it points to); a relative folder is
stored as its absolute path. On an initialized home `--roots` is
refused and the roots stay as they are.

Point `roots` at the folders that hold your repos:

```sh
memorai init && $EDITOR $MEMORAI_HOME/config.json
```

```json
{
  "roots": ["~/code"]
}
```

Paths in `roots`, `skip`, `live_config_dirs` and the `history` roots
may start with `~` (or be a bare `~`); they are expanded at read time
against your home directory, so the stored config stays portable to a
machine with a different home path. `~user/` is left as is.

`skip` keeps `repos scan` out of the folders it should not enter — a
folder and everything below it:

```json
{
  "roots": ["~/code"],
  "skip": ["~/code/git-mirrors", "~/code/scratch"]
}
```

The match is on whole path components: `~/code/git-mirrors` skips
`~/code/git-mirrors/…` but not `~/code/git-mirrors-v2`.

`repo_names` gives a configured identity to projects that share a
first commit: the repo identity is the root commit, so two separate
projects that share it — for example `~/Sites/site-b`, started as a
copy of `~/Sites/site-a`, with no remote, the folder being the only
thing that tells them apart on disk — would leak memory into each
other. Name one of them and its identity becomes
`<root-commit>-<name>`; memory recorded in it stays in it:

```json
{
  "roots": ["~/Sites"],
  "repo_names": {
    "~/Sites/site-a": "site-a"
  }
}
```

`~` is allowed in the folder keys (expanded like `roots`); the name
must match `^[a-z0-9][a-z0-9._-]*$` (an invalid name is a config
error). Unnamed repos keep the plain root commit identity, so an
existing store keeps its ids. A scan that still finds two repos with
the same identity points at this key.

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
memorai verify [<fact key>]
memorai note <key> <text> [--repo <path>] [--evidence <text>]
memorai decision <key> --question Q --choice C [--reason R] [--why-changed W] [--repo <path>] [--evidence <text>]
memorai lesson <key> --tried T --outcome O [--reason R] [--conditions C] [--why-changed W] [--repo <path>] [--subject <end>] [--evidence <text>]
memorai rule <key> <text> [--repo <path>] [--evidence <text>]
memorai record history <kind> <key> [--repo <path>]
memorai pending [--mined]
memorai show <id>
memorai approve <id> [--edit [--from <file|->]]
memorai reject <id>
memorai undo <id> --reason <text>
memorai retract <kind> <key> --reason <text> [--repo <path>]
memorai query <text> [--repo <path>]
memorai brief [--repo <path>]
memorai picture [--repo <path>] [<path>...]
memorai picture update [--repo <path>]
memorai summary [--days N] [--all]
memorai ledger [--all]
memorai unattended [until <HH:MM> | off]
memorai session-start [--client <tool>] [--format text|vibe]
memorai mcp
memorai setup <agent>
memorai connect [claude-code|codex|qwen-code|opencode|pi|mistral-vibe]... [--yes] [--undo] [--status]
memorai ui [--no-open]
memorai guard <repo>
memorai history survey
memorai backfill [--max N]
memorai coverage
memorai mine [--max N] [--until HH:MM]
memorai mine pause
memorai mine resume
memorai mine report
memorai mine clear <id>
memorai doctor
memorai edge add <up> <down> --relation R [--note N]
memorai edge list
memorai edge retract <row> --reason <text>
memorai edge suggest
memorai impact <path[#SETTING]|repo:path[:line][#SETTING]|repo>
memorai backup <file>
memorai restore <file> [--force]
memorai restore --check
memorai version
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
  replaces an earlier one needs `--why-changed`. `lesson` takes
  `--subject <end>` (repeatable) — the files and settings the lesson
  is about, `<repo>:<path>[:<line>][#SETTING]` or `<repo>:` for the
  whole repo, each stored canonical (an unknown repo or an untracked
  file is refused) — so `impact` reaches the lesson from the files
  it applies to. `record history` prints the record's chain, newest
  first: one line `<valid_from> <status> <text>` per row.
- `check` prints every drifted copy and every lost pattern; exit 1
  while anything needs attention.
- `verify [<fact key>]` runs the allowlisted probes of the config's
  `probes` list and checks the machine facts (a key limits the run
  to that fact's probe): each probe is the exact executable and
  args from the config — no shell — with a fixed environment
  (`PATH` and `HOME` only), a timeout of `timeout_seconds`, and
  stdout and stderr capped together at 64 KiB; the output is
  secret-cleaned before the `pattern`'s group `v` is read from the
  first match, so a secret the command printed is never stored. An
  equal value sets the current row `verified` with
  `last_checked` = now (an audited metadata change — no new row),
  printed `verified: <key> = <value>`; a different value sets the
  row `disputed` — the value is kept, so an old-machine value can
  never mark a copy stale — and proposes the observed value as a
  fact review item (proposer `memorai-probe`, source class S2),
  routed like the mined items; a re-run while the proposal is open
  prints `a proposal is already pending` and proposes nothing new.
  Approving the probe's item is the one approval that verifies: the
  observed value is stored with status `verified` and
  `last_checked` the probe's time; every other approval stores
  `stated-unverified`. A probe whose exec is missing, or that fails
  or times out, leaves the fact as it is and is printed
  (`probe <key>: <exec> not found on this machine`); exit 1 when
  any probe could not run or no probe is configured for the given
  key.
- `pending` lists the fact, record and edge proposals an agent
  queued for a decision; `--mined` lists the machine candidates
  instead — the items the backfill, the model mining, the probes and
  the image parser proposed that wait for the configured reviewer
  agent. A repo-scoped item — a record, a fact or an edge proposal —
  names its repos by their logical names: you review names, not
  identities. `show`, `approve` and `reject` take the item's id —
  `fact-<n>`, `edge-<n>`, `note-<n>`, `decision-<n>`, `lesson-<n>`
  or `rule-<n>` — and an id with the wrong prefix is refused. `show`
  prints the item's full detail: the header line, every field of the
  proposal, every evidence entry, and the current version it would
  replace rendered the same way (or `replaces: nothing (new)`); the
  output is redacted. `approve` and `reject` are human-only at the
  CLI.
- `approve <id> --edit` approves with your own edit instead of the
  proposal: `--edit` opens the proposal's JSON in `$EDITOR` (fallback
  `vi`) in a private scratch file of the data home (`edit-<id>-*.json`,
  created `0600` under an unpredictable name), removed afterwards, or
  `--from <file|->` reads the edited JSON without an editor (a path,
  or `-` for stdin — for scripts and the page). The edit must be the
  proposal's JSON with only the content changed — a changed fact key,
  or record kind/key/scope, an edit that changes nothing (including
  one that touches only the fields the edit overwrites), an edit that
  matches what is already stored, or invalid JSON is refused, and
  edge items have no editable form; the edit is also refused when the
  fact or record moved on after the proposal, the same refusal as
  plain approve — a refusal commits nothing. The stored content is
  your own record (a fact stated, a record stated as you, S1), its
  single evidence linking back to the proposal it replaced, and the
  proposal closes as rejected, "replaced by your edit: <new-id>": a
  correction, not a clean approval — it does not count toward the
  proposer's earned autonomy. The success output names the way back:
  `memorai undo <id> --reason "<why>"` with the proposal's id removes
  your record (the undo of an edit queues no lesson).
- `undo <id> --reason <text>` reverses an approved change while it
  is still current: a new fact or record is retracted, a changed
  one is stored again at its previous row (value and evidence), an
  approved retraction is stored back to the retracted row, and an
  edge is retracted with the edge it superseded stored again. The
  compensation, the `undos` row and a lesson queued for review
  (proposer `memorai-undo`, floored — it never applies alone)
  commit in one transaction, and every restored row's evidence is
  printed with its resolved status. An item that `approve --edit`
  closed as "replaced by your edit" is undone the same way, with
  the proposal's id: the user's record is retracted or rolled back
  to the previous row, and no lesson is queued for it — the user
  undoes their own words, not an agent's. The reason is required,
  must not match a secret pattern, and is stored with the undo and
  the lesson; a refusal — not approved or an edit, already undone,
  changed nothing, or no longer current — commits nothing. The undo
  of an approval costs the item's ledger bucket its autonomy: the
  clean count resets and a cooldown of `cooldown_days` runs before
  its approvals count again (the **approval model** below). The
  undo of an edit starts no cooldown: the edit's rejection already
  reset the bucket.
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
  lesson's line is `- <key>: <tried> → <outcome> [<citation>]` — then,
  under `Done alone (memorai summary):`, the changes the ledger
  applied alone by policy in the last 7 days, each with its
  old -> new values and the rule that allowed it (capped at 20
  lines, the rest named by a pointer to `memorai summary --all`,
  which lifts summary's own cap), then what the reviewer agent
  decided for you in the last 7 days (the approval model, below;
  the mined ones reduced to a count line per decider), plus the
  two pending counts, each printed only when non-zero:
  `Pending review: <n>` for your queue and `Mined candidates with
  the reviewer agent: <n>` for the mined queue. It is bounded in
  bytes (8192 by default); a brief that does not fit ends with
  `… more: run memorai query` — or, when the cut dropped a
  Done-alone line, with the pointer to `memorai summary --all`,
  kept within the budget.
- `summary [--days N]` (default 7) reports the window, top to
  bottom: under `Needs your eye:`, one line per flagged mine batch
  (the hold from **Batch quality**, with the `mine clear` command
  to lift it) and the open review items older than
  `review_max_age_days` — a queue that has been waiting gets your
  attention instead of piling up silently; under `Done alone:`, the
  changes the ledger applied alone by policy in the window, each
  with its old -> new values and the rule that allowed it (capped
  at 20 lines, the rest named by a more line); then the memory that
  changed in the window — one line per fact set and per record set
  or supersede, from the audit table, newest first; then, under
  `Decided for you by the reviewer agent:`, the items the reviewer
  agent approved or rejected in the window (the decider, the
  decision time, the checked note; the ledger's own changes are the
  Done alone section, not the reviewer's), with the mined decisions
  reduced to a count line per decider (`mined: <a> approved,
  <r> rejected by <agent>`); when the section lists an approval it
  closes with the way to reverse one (`To reverse an approval:
  memorai undo <id> --reason "<why>"`). `--all` lifts the 20-line
  caps on the Done alone and decided sections. The report ends with
  the doctor's line (the store's last secret rescan).
- `ledger [--all]` prints the autonomy ledger (the approval model,
  below): one line per bucket with a decided item — the level
  (`ask`, `trial` or `auto`) and the bucket's clean approvals over
  what it still needs to graduate — plus, when set, the last reset,
  the cooldown end and the floor that holds the bucket at ask.
  `--all` lists every bucket with an item, the open ones included.
  A store with no decided buckets prints nothing.
- `unattended [until <HH:MM> | off]` switches unattended mode on or
  off: while it is on, the client named in `reviewer_agent` may
  decide review items (the approval model, below). `until 23:00`
  switches the mode on at the next 23:00 of your local zone —
  tomorrow, if it already passed today — and prints the end time;
  `off` switches it off; with no argument it prints the state (off
  when absent or expired). It is yours to switch: there is no MCP
  tool for it.
- `setup <agent>` (claude-code, codex or qwen-code) prints the MCP
  registration for that agent — the `mcp add` command with the
  absolute path of the running binary, symlinks resolved — and the
  startup snippet for its global instruction file (`~/.claude/CLAUDE.md`,
  `~/.codex/AGENTS.md` or `~/.qwen/QWEN.md`): the same preamble the
  server sends in its initialize response, the fallback for agents
  that ignore server instructions. For codex it also prints the
  `~/.codex/config.toml` entries that let `codex exec` approve the
  memorAI tools, and the `reviewer_agent` value
  (`codex-mcp-client`) for the data home's config. It prints, never
  writes: you (or your own tooling) put both in place.
- `history survey` reads the configured agent-history roots
  (read-only: no database, and turn text never reaches the output)
  and reports per root the sessions found, parsed, incomplete,
  failed and skipped, the parsed turns per kind and the parsed
  sessions per origin (`interactive`, `delegated`, `subagent`), plus
  one line per failed session (file name and reason, at most 20).
  A missing root is a line, not an error: the agent may not be
  installed.
- `backfill [--max N]` runs one bounded, resumable pass over the
  configured history roots (read-only over the world): every session
  is read and recorded as one coverage row under its fingerprint —
  `parsed` (its user turns become the mining units), `skipped`
  (reason `delegated` or `subagent`, by origin) or `failed` (the
  adapter's safe error, recorded under the session file's path). A
  source whose stored digest still matches and whose state is
  `parsed` or `skipped` is unchanged: it is not re-read and nothing
  is written, so a re-run over unchanged history records nothing,
  and a stop mid-run loses nothing. `--max N` caps the sources the
  run processes; the ones it stops at are recorded `pending` and
  re-read in full by the next run. A missing root is conclusively
  empty; a root that cannot be read is reported as a root error and
  the run continues.

  From this task on, `backfill` also mines: the marked user
  sentences of the `parsed` interactive sessions become candidates
  (the markers, below) and are proposed as review items for the
  reviewer agent (proposer `memorai-mining`), one transaction per
  candidate — the review item, its audit events and its `mined`
  row. Every candidate text passes the secret cleaning first: a
  candidate the cleaning empties, or of which it drops more than half
  the words, is dropped and counted, never stored. The same
  statement, re-mined, is a no-op (its hash is remembered, a
  rejection included); a statement that duplicates a current record
  in its scope is stored as a duplicate, not proposed. The mined
  queue is capped at `mining_queue_max` open items (default 200): at
  the cap the run stops proposing and the sources left to process
  are recorded `pending` (reason `queue full`), resumed by the next
  run — `memorai pending --mined` and `memorai coverage` show the
  queue and the remaining sources.

  After the sessions, `backfill` also reads the file sources: the
  instruction files you write (source class S2) and the agents'
  native memory files (source class S3 — written by a model, not
  you), listed in `instruction_files` and `memory_files` (the config
  table, below). Each file is one coverage row under
  `file:<path relative to your home>` with the file's SHA-256 digest
  under the units version (the `u2:` prefix — when the unit
  extraction changes, the version changes and every file is re-read
  once); a pattern that matches no file gets its own row `skipped`
  (reason `no match`) — a missing file is visible, never silently
  absent — and a file that appears later supersedes its pattern's
  no-match row. Opening is the ingest boundary: a symlink is skipped
  and counted, never read, credential paths (`.env*`, `*.pem`,
  `*.key`, …) are never opened, and a file over 1 MiB is skipped
  (`too large`). After the secret cleaning, an instruction file
  yields a unit per list item and per paragraph — the consecutive
  non-blank lines that are not a heading, a list item, a fence line
  or the snippet, joined with single spaces, at least 20 chars
  joined — and a list item carries its continuation lines, the
  following non-blank lines indented deeper than the marker, in
  every file; a memory file yields list items only. Fenced code
  blocks and memorAI's own startup snippet are skipped and counted.
  A unit's line is its first line, its evidence's `line_end` its
  last, its quote the joined text. A rule or decision marker on a
  unit gives that kind, any other unit a rule (instruction file) or
  a note (memory file); each unit goes through the mined path with
  its own `home_file` evidence — the relative path, the file's
  fingerprint, the unit's lines and the joined text as quote — so
  the same caps and the same idempotency apply: an unchanged file is
  not re-read, a unit already stored is never proposed again, and at
  `mining_queue_max` the remaining files stay `pending` (reason
  `queue full`).

  When a file changes or is removed, the current records backed only
  by it — every piece of evidence a `home_file` of that file — whose
  quoted unit is gone (neither a line of the file as it stands now
  nor a current unit's joined quote) are sent back to review as
  retractions
  (proposer `memorai-mining`, deduplicated like every mined item, so
  a rejection is remembered): the proposal carries the record with
  the retracted status and the reason naming the file. Approving it
  marks the current row `retracted`, supersede-style with
  `valid_to`: the record leaves the current view, not the store —
  `memorai query` still finds it, shown as retracted. A rejected
  retraction is kept as is: the record stays current until the next
  change of the file.
- `coverage` summarises the coverage table — the source count, the
  counts per kind, adapter, state and reason, and the totals of the
  dropped secret spans — and ends with the verdict: `coverage:
  complete`, or `coverage: cannot prove complete: <the reasons>` —
  no backfill has run yet, a root failed to read in the last run,
  sources failed to read, or sources are still pending (the last
  run stopped early at `--max`, or the mined queue is full — work
  the queue down with `memorai pending --mined` and run again). Run
  `backfill` again (perhaps
  without `--max`) and check again; the verdict is a proof, not a
  guess. While there is anything to show about pass 2 — a `mine`
  row, an eligible session it has not reached, or the pause — the
  summary also carries a `pass 2:` block: the rows by state
  (summarized, failed, skipped), their reasons, the models that
  produced the rows (when recorded), how many eligible sessions are
  not yet done, and `paused` while the pause is set.
- `mine` runs one pass of the chat-summary mining (pass 2) over the
  sessions `backfill` parsed (the **Model (optional)** section is
  the endpoint's rules): it is **off by default** — a disabled or
  incomplete `model` block prints
  `mining is off: set model.enabled, model.base_url and model.model in config.json`
  and exits 1, sending nothing. When enabled, it re-reads each
  eligible session, bounds its user turns into windows, sends each
  window — and one merge for a multi-window session — to the model
  (one request at a time, every model answer secret-cleaned and
  parsed back against the window's own lines), and hands the
  result to the candidate proposal. A session whose content has
  not changed since its last summarized or skipped row is not
  re-sent — except a session skipped as too long, which a raised
  `max_windows` re-sends; a session that grew is re-mined even
  without a new
  backfill (the coverage row stays the backfill's) — unless its
  summary is still open for review: a grown session with an open
  summary spends no request, waits for the decision, and is counted
  on the `mine: waiting for review <n>` line; a session with
  no user turns, or more windows than `max_windows`, is skipped
  with its reason, never cut. One run at a time across processes
  (a second run exits at once with `another mine run is active`),
  bounded by `--max N` (default 20 sessions), stoppable by
  `--until HH:MM` and by `memorai mine pause` from any shell — the
  pause is read from the database before every request. A window
  the model answers wrong fails that session only (reason
  recorded); three failed sessions in a row stop the run. The
  output is one line per counter and the stop reason — never chat
  text; `memorai coverage`'s `pass 2:` block shows the standing
  state. Exit 0 when the run finished or stopped on a planned
  reason (`--max`, `--until`, the pause, the queue full, a flagged
  batch); exit 1 when a session failed, the model stopped the
  run (a failed canary, a timeout, an agent failure, three
  failures in a row), or the pause flag could not be read (the run
  fails closed) — one line on stderr, `mine: <n> sessions
  failed`, `mine: stopped by a model failure`, or `mine: the
  pause flag could not be read`, with the other sessions'
  summaries stored either way. A flagged batch stops a new run with the stop message
  (**Batch quality**, below); `memorai mine report` reads the batch
  lines and `memorai mine clear <id>` lifts a flagged batch's hold.
  Schedule it when no executor uses the model: at night, the way
  `backfill` runs by day.
- Scheduling: `backfill` is a standing job, and it is idempotent and
  resumable, so a missed day or an overlapping run loses nothing —
  schedule it the way you keep the machine: cron
  (`0 4 * * * /path/to/memorai backfill`, once a day) or a launchd
  agent with a `StartCalendarInterval` (daily), both running the
  binary with the data home in the environment. Check the result
  with `memorai coverage`.
- What the mining picks up — the markers. The extractor reads only
  the user turns of interactive sessions: assistant, meta, tool and
  summary turns are never attributed to you, and delegated or
  subagent sessions (their "user" turns written by a program) are
  never mined. A turn longer than `mining_max_turn_chars` (default
  2000) is probably pasted and is skipped (`long_turn`); a turn
  starting with one of `mining_skip_prefixes` (default: none) is a
  program-driven prompt (`skip_prefix`); quoted material — fenced
  code blocks, `>` lines, role-labelled lines (`user:`, `claude:`,
  …), log-prefixed lines — is dropped and counted before any
  sentence is read. The kept sentences are matched
  case-insensitively as substrings, first kind wins in the order
  rule, decision, correction, note:
  - `rule`: `always `, `never `, `from now on`, `don't ever`,
    `do not ever`, `must `, `sempre `, `mai `, `d'ora in poi`
  - `decision`: `we decided`, `i decided`, `let's go with`,
    `we'll use`, `we use `, `decision:`, `abbiamo deciso`,
    `ho deciso`, `usiamo `
  - `correction`: `that's wrong`, `that is wrong`, `not what i
    asked`, `you shouldn't`, `you should not`, `wrong,`, `no, `,
    `non è corretto`, `sbagliato` — counted only when your turn
    follows an assistant turn (you are correcting the agent, whose
    first sentence becomes the lesson's "tried")
  - `note`: `remember`, `keep in mind`, `ricorda`, `tieni presente`
  Tune the phrases with `mining_markers` (a kind you list replaces
  that kind's built-in phrases; a kind you don't list keeps
  theirs), and the rest with `mining_max_turn_chars`,
  `mining_skip_prefixes` and `mining_queue_max` (the config table,
  below). A sentence that follows a candidate and starts with
  `because`/`perché` is joined to it: one candidate carries the
  reason.
- `doctor` re-checks the data home with the current rules, in
  three parts. The store scan runs the secret rules over every
  text column of every table (and config.json); a span found in
  the store is scrubbed in place — removed and counted, never
  kept — the FTS index is rebuilt, the WAL truncated and the
  database VACUUMed, so the old bytes leave the file. A config
  hit is a problem that names the key; the file is the user's and
  is not edited. The scrub's audit events name the table, row and
  column, never the value. The canary self-test runs the built-in
  canaries — one per class of the secret rules — through the
  mining path and requires each to come out dropped. The data
  folder check wants the home 0700 and every file in it 0600, no
  `.git` in the home, the home not inside a tracked repo or a
  configured root, and not under a cloud-sync folder. Exit 1 on
  any problem or canary failure; scrubs alone exit 0. The last
  run's time and scrub count are stored in settings, and
  `memorai summary` prints `doctor: last run <date>, <n> secret
  spans removed` (or `doctor: never run`).
- `edge add <up> <down> --relation R [--note N]` states an edge as
  you (S1, stored verified now): two ends, `<repo>:<path>[:<line>][#SETTING]`,
  or `<repo>:` for a whole repo — a template edge only, a note
  required — and the relation: `image` (down builds from or runs an
  image up produces), `template` (down copies up and should follow
  it) or `setting` (down uses a setting up defines). memorAI takes
  its own evidence on both ends before the row is written: for a
  line or a setting, the line as it stands at statement time,
  secret-cleaned, with the whole file's fingerprint; for a whole
  repo, the cleaned note. Prints `stored: edge <up> -> <down>
  (<relation>)`.
- `edge list` prints every verified edge, one line each:
  `#<row> <up> -> <down> (<relation>) [<source class>]` — the row
  number is the id `edge retract` takes.
- `edge retract <row> --reason <text>` takes an edge back with the
  reason on the row (supersede style): it leaves the walk, not the
  store.
- `edge suggest` runs the image parser over the tracked repos: a
  compose service that both builds and names an image in one repo,
  with the same image name consumed in another, becomes a review
  item (proposer `memorai-parser`, S2 on approval — approved only
  while the lines memorAI quoted at proposal time still hold, and
  never by the proposer). The report counts the run: `proposed <n>,
  already open <n>, previously rejected <n>, already verified <n>`.
  It finds nothing when no tracked compose service both builds and
  names an image — an image built in CI is not produced in any
  tracked repo — and the chain is then stated by hand with `edge
  add`: `template` between the repos that build the same image,
  `setting` for the values the image consumes.
- `impact <target>` answers "what does a change to this affect?"
  before it is planned: the target is a path in the current checkout
  (optionally `path#SETTING`), an end in the `<repo>:` form, or a
  tracked repo name (or identity, or unique id prefix) for the whole
  repo. It walks only the verified edges, in two pure directions:
  **downstream** — what a change to the target reaches — and
  **upstream** — what the target inherits — at most 8 hops deep. A
  node the upstream walk reached is never expanded downstream, so
  two services that share a base image are not each other's
  downstream, and a file two verified edges reach shows both hops.
  Every hop is `<depth>: <up> -> <down> (<relation>)`, with the
  destination repo's role when it is known and each end's evidence
  state when it is not ok — `stale: evidence changed since <date>,
  re-check`, `unresolved: repo not found`, `source-gone`; under an
  upstream hop into a Dockerfile, the parent's `ARG`/`ENV` lines as
  `inherits: <file>:<line>: <text>`. The answer also lists the
  unknown boundaries: every open edge proposal that touches a
  reached node (`proposed, not followed: <up> -> <down>
  (<relation>)` — proposals are shown, never followed), and, when
  nothing is reachable at all, `no known edges: unknown, not 'no
  impact'` — a missing edge is unknown, never "no impact". Under
  `lessons:` it lists the current lessons about the files at hand —
  matched by their subjects (the `--subject` ends, setting-aware) or
  by their `repo_file`/`repo_commit` evidence — as `lesson <key>:
  <tried> → <outcome>; why: <reason>[; conditions: <c>]; evidence:
  <summary> (<state>)`, with an unrecorded reason printed as
  `not recorded`, never an invented one. Repos render by their
  logical names, the whole answer passes the secret redaction like
  every other output, and the MCP tool `memorai_impact` returns the
  same text.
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
  timestamp>/` in the home — kept, never deleted. Every process that
  opens the store holds a shared lock on `store.lock` in the data
  home (`backup` included); a restore takes it exclusively before it
  looks at the home, so it refuses while an agent's MCP server or
  another memorai command has the store open: close those sessions
  first. The home's `config.json`
  wins over the bundle's, and the report lists the differing keys.
  After the install the repos of the config roots are re-scanned and
  saved by identity at their new paths, and every stored evidence is
  resolved: the report prints the repos found (new path), the repos
  the scan did not find, and the evidence that cannot be resolved.
  Right after the install the doctor's store scan and data folder
  checks run (the canary self-test stays with the doctor command):
  an uncertain secret in an older backup — the kind the
  before-install scan's certain-pattern check did not refuse — is
  scrubbed with the current rules, and the report prints
  `doctor: scrubbed <n> span(s) in <table>` per table and
  `doctor: <problem>` per data folder problem.
  The restore also resets the machine facts, once: every current
  fact whose kind is in `machine_kinds` and whose status is
  `verified` goes back to `stated-unverified`, keeping
  `last_checked` — the restore lands on a new machine, so a value
  verified on the previous one is not verified here until a probe
  confirms it (`memorai verify`); the report lists each demoted
  fact (`re-check: <key> (last verified <date> on the previous
  machine)`) and the probe executables missing on this machine
  (`probe <key>: <exec> not found on this machine`).
- `restore --check` takes no file and no passphrase: it re-runs the
  reconcile on the current store and exits 1 while a repo is missing
  or an evidence is unresolved — the state of the memory after a
  machine change, in one command. It never demotes: a fact re-verified
  on the new machine stays verified through every later
  `restore --check`.
- `version` (also `--version`) prints the build version —
  `memorai <version>` — and exits 0: the release binaries print
  their tag (`memorai v0.2.0`); otherwise the version Go embedded
  in the build (a `go install …@v0.2.0` build prints `v0.2.0`, a
  build from a checkout may print a pseudo-version); `dev` when
  there is none. It needs no initialized
  home and creates nothing.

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
  down. One exception: a **rule** you stated is never stored over
  MCP. It is queued as `queued: rule-<n> waits for your
  confirmation` and only you decide it, at the CLI (`memorai
  approve|reject rule-<n>`) — the reviewer agent never does, not
  even unattended, because a rule is a standing instruction and its
  attribution is yours.
- `said_by "agent"` — the agent's own idea — is **never stored**: it
  is queued for review (S3) as `queued for review: <kind>-<n>`.

The queue is decided the way fact proposals are: by you at the CLI
(`memorai approve|reject <id>`), at any time — or, while you are
away, by the client named in `reviewer_agent` through
`memorai_review_approve` / `memorai_review_reject` — never by the
proposer (see the approval model). A rule stated by the user is the
one item the reviewer agent never decides (above). The reviewer's
identity is the name the MCP client declares on initialize
(`clientInfo.name`): recorded, not authenticated — a trust
assumption for cooperating local agents (design §6).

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
  the citation, then, under `Done alone (memorai summary):`, the
  changes the ledger applied alone by policy in the last 7 days in
  the brief's own scopes (at most 20 lines, the rest named by a more
  line; quiet when there are none), then what the reviewer agent
  decided for you in the last 7 days (the approval model, below; the
  mined ones reduced to a count line per decider), then the two
  pending counts, each printed only when non-zero: `Pending review:
  <n>` and `Mined candidates with the reviewer agent: <n>`. It is
  capped in bytes; what the cap cut stays reachable through
  `memorai query`.
- **Rules in the MCP instructions.** The MCP server's initialize
  response carries a fixed preamble — call `memorai_brief` at the
  start of a session and `memorai_query` before answering from
  memory, record what the user tells you through the record tools —
  plus the current in-scope rules with their citation, capped at
  4096 bytes. A rule that does not fit is left out, never truncated;
  `memorai_brief` carries the rest.
- **Summary.** `memorai summary` (default: the last 7 days) reports,
  top to bottom: the flagged mine batches and the open review items
  older than `review_max_age_days` under `Needs your eye:`, the
  changes the ledger applied alone by policy under `Done alone:`
  (each with its old -> new values and the rule that allowed it),
  what changed in the window one line per change from the audit
  table, and the items the reviewer agent decided for you under
  `Decided for you by the reviewer agent:` — with the way to
  reverse one, `memorai undo <id> --reason "<why>"`. `--all` lifts
  the 20-line caps on the Done alone and decided sections.

Every line these surfaces print goes through the secret redaction:
a hand-edited store cannot leak through them.

## Awareness (`impact`)

Recall answers "what do we know?"; awareness answers "what does a
change affect?" before the change is planned. The unit is the
**edge**: a verified relationship between two files, the two ends
of an `<repo>:<path>[:<line>][#SETTING]` (a whole-repo end is
`<repo>:`), and one of the three fixed relations — `image` (down
builds from or runs an image up produces), `template` (down copies
up and should follow it) or `setting` (down uses a setting up
defines).

**Only verified edges are ever followed.** An edge comes into the
walk three ways, and every way ends in a decision you can see:

- **You state it** — `memorai edge add` or the MCP tool
  `memorai_edge` with `said_by "user"` — and it is stored verified
  now (S1).
- **The image parser proposes it** — `memorai edge suggest` runs
  over the tracked Dockerfiles and compose files and queues its
  candidates through the review queue (S2 on approval). Approval is
  re-checked against the code: an edge is approved only while the
  lines memorAI quoted at proposal time still hold, and never by
  the proposer.
- **An agent proposes it** — `memorai_edge` with `said_by
  "agent"` — and it waits in the queue like every other S3
  proposal, the same rules as the record tools.

Every edge carries memorAI's own evidence on **both ends**, taken
when the edge is written: for a line or a setting end, the line as
it stands then, secret-cleaned, with the whole file's fingerprint;
for a whole-repo end, the cleaned note. Nothing the agent says
about the line is stored — the quote is memorAI's. The evidence
states re-resolve at read time: `ok`, `stale` (the evidence
changed since the observation the edge names — re-check),
`unresolved` (the repo is not in the current roots — it re-appears
when the repo is back) and `source-gone`.

`memorai impact <target>` (and the MCP `memorai_impact`, which
returns the same text) walks the verified edges from the target —
a path in the current checkout, optionally `#SETTING`, an end in
the `<repo>:` form, or a tracked repo name — in two pure
directions, at most 8 hops deep:

- **downstream** — what a change to the target reaches. A node the
  upstream walk reached is never expanded downstream: two services
  that share a base image are siblings, not each other's impact,
  and a file two verified edges reach shows both hops.
- **upstream** — what the target inherits, with the parent
  Dockerfile's `ARG`/`ENV` lines under the hop as
  `inherits: <file>:<line>: <text>` — the settings a change to the
  parent moves into this file.

The answer is never empty and never guesses: a section with
nothing to show reads `(none)`; the **unknown boundaries** list
every open edge proposal that touches a reached node (`proposed,
not followed: <up> -> <down> (<relation>)` — proposals are shown,
never followed), and a target nothing is connected to answers
`no known edges: unknown, not 'no impact'` — a missing edge is
unknown, never "no impact".

Under `lessons:` the answer lists the current lessons **about the
files at hand** — matched by the record's subjects (the
`lesson --subject <end>` ends, setting-aware: a subject with a
setting matches a node reached by a hop that carried that setting
on its arriving end; a whole-repo subject matches every node of
its repo) or by its `repo_file`/`repo_commit` evidence — each as
`lesson <key>: <tried> → <outcome>; why: <reason>; evidence:
<summary> (<state>)`, redacted like every other line. A superseded
lesson leaves the impact the moment it is superseded; `memorai
query` keeps its chain.

The recall preamble says when to call it: the MCP `instructions`
name it with *Call memorai_impact before planning a change.*

## Shared picture

The picture is what an agent knows about the code once it has
finished orienting: a map memorAI computes from the checkout, plus
understanding sections the agents write about it. A fresh agent
session starts a task from the picture the previous tasks left, and
re-reads only the stale parts and the files it will edit. There is
one picture per repo, shared by every agent, and it is portable like
every other record (repos are referred to by identity, paths are
repo-relative).

It is two layers, served together:

- **The map** is computed on demand from the repo's current files
  (`git ls-files`, one `git log` pass, `go/parser` for Go files) and
  is never stored, so it is never stale: every tracked file (path,
  size, last commit), and for Go files the top-level types,
  functions, methods and test names with their signatures. Above 400
  files it serves a per-package summary instead of one line per
  file.
- **The sections** are written by the agent that has the picture —
  in practice the executor, at the end of each task, in the same
  session, while the code is still in its context. Each has a title
  (unique per repo, the key it is updated by), is bound to the files
  it describes, and records the content hash of each bound file, the
  writing agent, the time and the repo's `HEAD`. On an update a
  file's hash is refreshed **only if the writer says it read that
  file in this session**; the others keep their old hash, so a
  section the writer only partly re-read stays stale where it is
  partly stale.

**No review.** Sections bypass the review queue: they are re-checked
against the code every time they are used, and a wrong one costs a
re-read, not a wrong memory. They are working notes, never evidence —
they never enter the rules, the `brief` facts or the recall answers,
and they are always shown flagged `agent's account`, written by
`<agent>` on `<date>`. A section's bound files that have changed or
been removed are listed as `stale: <files> changed since <date>,
<commit>`, so the agent knows exactly what to re-read; a section
whose files are all gone is served as `files gone` and still counts
toward the cap until someone retires it.

**Limits** keep reading the picture far cheaper than reading the
code: section text at most 2,000 characters, title at most 80, at
most 60 current sections per repo (superseded and retired rows do not
count); the map caps as above. Over the limit the update is refused
with the reason, so the writer condenses or retires instead of
piling up. Sections are superseded, never deleted.

**The tools.** Agents get and give the picture through two MCP tools:

- `memorai_picture` (input `{paths?, repo?}`): the map — filtered to the
  paths you name and their packages — then each current section with
  its fresh/stale state, provenance and text. Call it at the start of
  a task with the files the task names; trust the fresh sections,
  re-read the stale files and every file you will edit.
- `memorai_picture_update` (input `{sections: [{title, text, files,
  read, retire?, reason?}], repo?}`): write, update or retire sections by
  title. Call it at the end of a task, for the code read or changed
  in it; `read` lists only the bound files read in this session. The
  text passes the secret filter before storage; dropped spans and
  unknown Go identifiers are reported back.

Both tools work on the repo the session started in. The MCP server
picks that repo once, at start-up, so an agent that `cd`s into a
nested repo (one with its own `.git` inside the start folder) still
reaches the start folder's repo. For those files give `repo`: the
nested checkout's absolute path. A relative path or a folder outside
every checkout is refused, and an untracked bound path names the
checkout it was checked against.

The recall preamble names both calls (*At the start of a task call
memorai_picture with the files it names, and at the end
memorai_picture_update for the code you read.*), and the
session-start report carries the picture line above: agents call the
tools their always-present instructions name, and without that line
the picture stayed unused in every repo whose task briefs did not ask
for it.

Both refuse outside a repo (`the picture is per repo`). The same two
operations are at the CLI for the orchestrator's scripts: `memorai
picture [--repo <path>] [<path>...]` prints the same text as the MCP
read, and `memorai picture update [--repo <path>]` reads the same
JSON from stdin, with the writer recorded as `cli`. Outside a repo
both exit 1.

## The approval model

You decide every item, at any time, at the CLI: `memorai
approve|reject <id>`. Approve something wrong? `memorai retract
<kind> <key> --reason <text>` takes the record back — retracted with
the reason, gone from the brief and the query, still in `memorai
record history` with why. The reviewer agent is your backup for when
you are away — not a colleague with standing approval.

An MCP client may decide an item only when both hold: its name —
the initialize `clientInfo.name`, recorded, not authenticated — is
the client named in `reviewer_agent`, and you are away: unattended
mode is on (`memorai unattended until <HH:MM>`, off with
`memorai unattended off`, on until its end time) or the item has
been open at least `review_fallback_minutes` (default 15; 0 turns
the age fallback off). Otherwise the tool refuses with `this item
waits for the user` — and, when `reviewer_agent` is set, tells you
the reviewer agent may decide it after the fallback minutes or
while you are away. Scope plays no part in deciding: a repo item
and a global item wait for the same user.

One class of item the reviewer agent decides even while you are
present: the mined candidates — the items proposed by a machine
proposer (`memorai-mining`, and `memorai-probe` from the probe task
on). Their text is your own, typed in an interactive session (S1),
and they reach memory only through a decision, so the queue is the
reviewer agent's to work: it may decide a mined item at once, no
age, no unattended mode — `memorai_review_next` is its batch entry
point. You still see it all: `memorai pending --mined` lists the
queue, `memorai summary` reports what it approved and rejected
(one count line per decider), and every decision is reversible the
same way.

One hold is above every route — both at-once classes, unattended
mode, the age fallback: a rule you stated over MCP is yours alone to
decide. A rule written with `said_by "user"` is queued, never
stored, and the reviewer agent never decides it, because a rule is a
standing instruction and its attribution is yours. A mined rule is
not among them: its evidence is a quote from your own history, and
the reviewer agent decides it at once like the other mined
candidates. `memorai approve|reject rule-<n>` at the CLI is the only
way a stated rule moves.

The autonomy ledger extends the at-once decision to any class of
change that has earned it, one bucket at a time (`memorai ledger`
shows every bucket and its level). A bucket at `ask` follows the
routing above. At `trial` (from N clean approvals, see
`graduation_threshold`), the reviewer agent may decide a new
proposal in the bucket at once — as with the mined candidates, and
never one of its own — and its approvals keep counting. At `auto`
(from 2N), a new proposal in the bucket is applied at once by the
decider `policy`, the rule that allowed it kept as the item's
checked note. A policy change is no secret: it is the `Done alone:`
section of `memorai summary` and of the session briefs, and
`memorai undo <id> --reason "<why>"` reverses it.

`reviewer_agent` is empty by default: with it empty, no MCP client
may decide anything — only you, through the CLI. For Codex the value
is `codex-mcp-client`, the MCP client name its `initialize` reports
— the name `memorai setup codex` prints for the data home's config.

The proposer is refused in every path, even from a second session
with the same name: the reviewer agent's own proposals always wait
for you. Approving also needs a `checked` note — what was actually
checked.

What the reviewer agent decides is not hidden from you: `memorai
summary` reports every item it approved or rejected in the window
under `Decided for you by the reviewer agent:` — the decider, the
decision time, the checked note — and, when the section lists an
approval, closes it with the way to reverse one: `To reverse an
approval: memorai undo <id> --reason "<why>"` (a section of
rejections alone has nothing to reverse). The session-start brief
carries the same section, inside its byte cap.

The no-self-approval guarantee is a property of the recorded
identity, not of the machine: any process with a shell can run
`memorai approve`, and the CLI does not ask who is calling. If you
run agents with shell access, tell them not to approve.

## Data home and configuration

All state lives in `$MEMORAI_HOME` (default `~/.memorai`). The
directory has mode `0700`, every file `0600`, and holds exactly two
files — `mine.lock`, created by the first `mine` run, joins the two
while a mine run is active, and after a forced restore the
`replaced-<UTC timestamp>/` directory keeping the previous store is
the only other addition:

- `config.json` — the configuration below;
- `memorai.db` — the SQLite database (plus its `-wal`/`-shm`
  sidecars), holding every fact, copy, repo record and audit event.

The data home is not a git repo and has no database lock file:
SQLite's WAL mode serialises the writers. `mine.lock` is not one —
it only keeps one `mine` run active at a time (the OS releases it
when the process dies); the database writes themselves are
serialised as always. It is never pushed.

`config.json` keys (an unknown key is an error — the phase-1 keys
`quiet_minutes`, `global_rule_files` and `repo_rule_files` are gone):

| Key | Meaning |
|---|---|
| `roots` | Folders `repos scan` and `find` walk. `~` allowed. |
| `skip` | Folders `repos scan` must not enter (the folder and everything below it); whole path components, so `~/code/vendor` keeps `~/code/ventures` in scope. `~` allowed. Default: empty. |
| `live_config_dirs` | Folders treated as live configuration: a change whose file-locating evidence (`repo_file` or `home_file`) points into one is protected, and its ledger bucket is floored at the ask level forever (the protected-path hard floor); evidence of any other kind does not locate a file. `~` allowed. |
| `graduation_threshold` | The N the autonomy ledger graduates on: a bucket is `ask` under N clean approvals, `trial` from N, `auto` from 2N (default 10; a value below 1 turns the ledger off). |
| `clean_window_days` | The minimum age of an approval for the ledger, and the time the row it wrote must stay current: it counts as clean only once it is at least this old and the row left the current view (a correction, or the undo that resets the bucket) no earlier than the end of the window (default 7; 0 counts an approval as clean at once; a negative value is a config error). |
| `cooldown_days` | How long a ledger bucket stays at the ask level after an undo of one of its approved changes — any such undo, whatever the decider (the undo of an `approve --edit` starts none): it resets the bucket and starts the cooldown, approvals made during it never count, even once mature, and the undo does not erase the bucket's history (default 7; 0 means no cooldown — approvals count from the reset at once; a negative value is a config error). |
| `autonomy_floors` | The ledger buckets that never reach auto: each entry is `field=value`, field one of the seven bucket fields (`op`, `kind`, `source`, `scope`, `repo_class`, `sensitivity`, `proposer`); a bucket matching any entry is held at ask. The built-in floors (deletions, model output, mined items, undo lessons, protected paths, unknown repo roles, unknown labels) need no entry. An entry without a `=value`, with an empty value or with a field outside the seven is a config error, named by index (default: `kind=rule` — a rule is never auto-approved; a list that is absent or `null` keeps the default). |
| `private_terms` | Strings the publishing guard must not find in a repo being made public. |
| `guard_ignore_terms` | The public words the guard's derived terms (fact values, tracked repo base names) must not become: a derived term equal to one of them (case-insensitive) is dropped. A word `private_terms` names is never dropped, whatever this list says. Default: empty. |
| `history` | The agent-history roots `history survey` and `backfill` read: a list of `{ "adapter", "root" }`. Default: `claude-code` at `~/.claude/projects`, `codex` at `~/.codex/sessions` and `~/.codex/archived_sessions`, `qwen-code` at `~/.qwen/projects`. `~` allowed; the adapter must be one of `claude-code`, `codex`, `qwen-code`. |
| `mining_markers` | The marker phrases per kind (`rule`, `decision`, `correction`, `note`) the backfill matches in your user turns — a map of kind to a list of phrases. A kind you list replaces that kind's built-in phrases (the defaults, above); a kind you don't list keeps its built-ins. An unknown kind or an empty phrase is refused at config read. |
| `mining_max_turn_chars` | The longest user turn the extractor reads; a longer turn is probably pasted and is skipped (`long_turn`, default 2000; 0 keeps the default). |
| `mining_skip_prefixes` | User-turn prefixes that are program-driven prompts (a slash command, an automation): a turn starting with one is skipped (`skip_prefix`). Default: empty. |
| `mining_queue_max` | The most mined items open at once before the backfill stops proposing and leaves the remaining sources pending (reason `queue full`), resumed by the next run (default 200; 0 keeps the default). |
| `pass2_agent_markers` | The lowercase phrases an agent turn must carry to be sent to the model alongside the user turns (chat-summary mining, pass 2). A list that is absent or `null` keeps the built-in phrases (the defaults below); an explicit list replaces them (an empty one sends no agent turn). An empty or non-lowercase phrase is refused at config read. Default: `decided`, `decision`, `instead`, `because`, `the reason`, `failed`, `fails`, `doesn't work`, `does not work`, `didn't work`, `reverted`, `revert`, `wrong`, `mistake`, `root cause`, `fixed by`, `abbiamo deciso`, `perché`, `non funziona`, `sbagliato`. |
| `pass2_min_decided` | The number of decided items (approved or rejected) a mine batch needs before its reject rate can flag it (design §7); below this many decisions the rate is too coarse to act on (default 10; 0 keeps the default; a negative value is a config error). See **Batch quality** below. |
| `pass2_max_reject_rate` | The reject rate above which a decided mine batch is flagged: its open items wait for you (the reviewer agent is refused) and `mine` refuses to start until you review it and run `memorai mine clear <id>` (default 0.3; 0 keeps the default; a value outside (0,1] is a config error). See **Batch quality** below. |
| `instruction_files` | The paths or globs of the instruction files you write (source class S2) that `backfill` reads as sources after the sessions: under your home, `~` allowed, `*` matching within one path component. A pattern matching no file is recorded `skipped` (reason `no match`), never silently absent. Default: `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, `~/.qwen/QWEN.md`. |
| `memory_files` | The paths or globs of the agents' native memory files (source class S3 — written by a model, not you), same syntax and rules as `instruction_files`. Default: `~/.claude/projects/*/memory/*.md`, `~/.codex/memories/MEMORY.md`, `~/.codex/memories/memory_summary.md`, `~/.codex/memories/raw_memories.md`, `~/.qwen/memories/*.md`, `~/.qwen/memories/*/*.md`. The codex rollout summaries are deliberately not a source: they are per-session summaries, read by the next phase. |
| `probes` | The allowlist of machine commands `memorai verify` may run: a list of `{ "fact", "exec", "args", "pattern", "timeout_seconds" }`. `exec` must be an absolute path (checked at config read, its existence is not — a config from another machine must still load); `pattern` is a Go regexp that must compile and carry the named group `v`; `timeout_seconds` must be 1–30. Every error names the fact. Default: empty. |
| `machine_kinds` | The fact kinds the restore demotes on a new machine: a `verified` fact whose kind is listed goes back to `stated-unverified` (keeping `last_checked`) when a backup is restored — an old-machine value must never mark a copy stale. A list that is absent or `null` keeps the default; an explicit `[]` demotes nothing. Default: `version`, `port`, `path`. |
| `reviewer_agent` | The MCP client name allowed to decide review items while you are away — unattended mode on, or the item open at least `review_fallback_minutes` — and, for the mined candidates, at once: a mined item waits only for this client. Empty (default) means no MCP client may decide, only you, through the CLI. For Codex: `codex-mcp-client` (Codex's MCP client name). |
| `review_fallback_minutes` | How long a review item must be open before the configured reviewer agent may decide it while you are present (default 15; 0 turns the age fallback off). Matters only with `reviewer_agent` set. |
| `review_max_age_days` | The age at which an open review item moves to the `summary`'s `Needs your eye:` list (default 7; 0 disables the aging). |
| `repo_names` | Maps a repo folder (`~` allowed) to a name that joins the repo's identity (`<root-commit>-<name>`): two projects sharing a first commit (a started-as-copy site) then keep separate memory. Default: empty; a name must match `^[a-z0-9][a-z0-9._-]*$`. |
| `model` | The optional block the chat-summary mining (pass 2) sends bounded, secret-cleaned windows to — exactly one transport: the local endpoint (`base_url` plus `model`) or the agent CLI (`agent`: `claude` or `codex`, the CLI you are already logged into — it takes no key). The endpoint's key comes from `key_env` (the environment variable holding it) or `key_command` (the command whose first stdout line is it) — one, never both; the key itself is never in the config. `enabled` (default false), `allow_remote` (default false), `timeout_seconds` (default 300; 10–1800), `window_chars` (default 24000; 4000–200000), `max_windows` (default 12; 1–100). Validated only when enabled — see the **Model (optional)** section below. |

A phase-1 data home (a git repo with `facts/`) is refused by `init`:
move it away and run `init` again — there is no migration, the new
store has no history to migrate (docs/design.md §10).

## Model (optional)

The `model` block of `config.json` names the transport the
chat-summary mining (pass 2) carries bounded, secret-cleaned windows
of your sessions to. It is **off by default**: with `enabled` false
— or the block absent — no command makes a model request, and a
disabled block is never a config error. The block carries exactly
one transport: the local, OpenAI-compatible **endpoint** (`base_url`
plus `model`) if you have one, or the **agent** CLI (`agent`, the
`claude` or `codex` you are already logged into) if you don't — the
two are mutually exclusive, and the agent takes no key of its own.

### The endpoint

- **What is sent.** One request at a time, each a POST to
  `<base_url>/chat/completions` with the model name, a system message
  and one user message — a bounded window of one of your own
  interactive sessions, secret-cleaned before it leaves — with
  `temperature` 0, non-streaming. The response is read to at most
  1 MiB, and the model's reasoning blocks are stripped from the
  answer.
- **Loopback only, unless you opt in.** A remote provider would
  receive your private chat content, so `base_url` must be `http` or
  `https` on a loopback host (`127.0.0.1`, `::1`, `localhost`)
  unless `allow_remote` is true; otherwise the config is refused,
  naming the rule. The client never follows a redirect, so a local
  endpoint cannot forward the text to another host.
- **The key is never in the config.** One of two ways, never both:
  `key_env` names the environment variable holding the key (read at
  request time, sent as a `Bearer` header), or `key_command` is an
  argument list run without a shell whose first stdout line is the
  key (run once per client, killed after 30 s; any failure — a
  missing binary, a non-zero exit, an empty first line — is the
  fixed error `key command failed`, never the command's output). An
  argument that looks like a credential is a config error: the key
  the command prints is not a key the config stores. The key is
  never in `config.json`, never stored, never printed — an error
  carries the HTTP status, never the response body.
- **Bounded.** `timeout_seconds` (default 300; 10–1800) is the
  deadline of each request; `window_chars` (default 24000; 4000–
  200000) caps the text of one window; `max_windows` (default 12;
  1–100) caps the windows one session may use — a longer session is
  skipped, counted and shown, never cut silently.

An oMLX endpoint on this machine (oMLX's default port), the key in
the keychain:

```json
{
  "model": {
    "enabled": true,
    "base_url": "http://127.0.0.1:8000/v1",
    "model": "qwen3.8-27b",
    "key_command": ["security", "find-generic-password", "-s", "omlx", "-a", "memorai", "-w"]
  }
}
```

### The agent (no endpoint)

`agent: "claude"` (or `"codex"`) carries the windows through the
agent CLI you are already logged into. `model` is optional: the
CLI's default model is used. `mine` looks the binary up on PATH and
exits 1 with `mining: the claude command is not on PATH` when it is
not there. The CLI's login is the subscription — the agent takes no
key (`key_env` and `key_command` belong to the endpoint; one set on
an agent block is a config error). But if `ANTHROPIC_API_KEY`
(claude) or `OPENAI_API_KEY` (codex) is set in your environment, the
CLI may bill that API key instead of the subscription, and `mine`
prints the note on stderr before the run.

Every call is locked down: every tool, every hook and every MCP
server off, no session persistence, no slash commands, a read-only
sandbox — the exact per-CLI flags are part of the transport, not
config. The prompt goes on stdin, never in argv or the environment,
and your environment is passed through unchanged (the CLI logs in
exactly as it does in your terminal). Each call runs in
`<data-home>/agent-run/`, a fixed folder emptied before every call:
no repo instruction files are in reach, and the run's own sessions
are recognisable and skipped by pass 1 (reason `memorai run`).

Before the first request of every run, a canary check: the CLI is
asked, in the empty folder, to read a random canary file with any
tool it has — only the exact answer `NO_TOOLS` in a single turn
passes. A tool reading the canary, or an answer that proves nothing,
stops the run before any real window is sent.

Failures are fixed diagnostics, not the CLI's text: the outcome
maps to a small set of codes — `timeout`, `not logged in`, `agent
can use tools`, `agent check failed`, `agent failed` — and the
CLI's stdout and stderr never appear in an error, a stored reason,
or a printed line (stderr is read, capped, to classify only). Every
agent failure stops the run: a later window would fail the same
way, and an unchecked CLI is never run with real windows.

Agent only — no endpoint, no key:

```json
{
  "model": {
    "enabled": true,
    "agent": "claude"
  }
}
```

`mine` is the only command that uses this block, and it is built for
the gap the executor leaves: schedule it for the night, and when an
executor takes the endpoint mid-run, `memorai mine pause` stops the
new requests from any shell (the job reads the pause from the
database before every request) — `memorai mine resume` continues.
One run at a time: the job holds `mine.lock` in the data home for
the whole run, and a concurrent `mine` exits at once with
`another mine run is active`. Every run's rows carry a batch number
(1 + the highest stored, for a run that sent at least one request),
so each batch's output can be traced in the pass-2 table.

**Batch quality.** A batch's output is measured over its review
items: `memorai mine report` prints one line per batch — proposed,
approved, rejected, open and the confirmed rate (`-` while the batch
has no decided item, so a fresh batch does not read as 0% confirmed),
`, model <name>` when the run that opened the batch recorded its
model (the configured model name, or `<agent>:<model>` /
`<agent>:default` for an agent transport — so a batch is never
attributed to its source history alone; the model is stored against
the batch number, so a re-mine of the session with another model
keeps the old batch's attribution), `FLAGGED` when the batch is
flagged — and `, cleared` after
`memorai mine clear <id>`: the flag is a fact about the batch, so the
mark stays on the report while the hold on its open items and on new
runs is lifted. A batch is **flagged** when it carries at least
`pass2_min_decided` decisions (default 10) and more than
`pass2_max_reject_rate` of them are rejected (default 0.3). A
flagged batch holds its output until you have looked at it (design
§7: a falling confirmation rate stops promotion from that batch
until reviewed): the reviewer agent is refused on its open items
(they wait for you), and `memorai mine` refuses to start with
`stopped: batch <id> flagged (<r>% rejected); review it, then
memorai mine clear <id>`, sending nothing. `memorai summary` lists
each flagged batch at the top of `Needs your eye:`. Review the
batch's candidates (`memorai pending --mined`, the quotes are
memorAI's own), then lift the hold with `memorai mine clear <id>` —
one audited write, an id that is not a stored batch is refused.

**Setup.** `memorai setup model` fills in this block for you: it
probes the known local endpoints in order (oMLX, Ollama and LM
Studio, on `127.0.0.1` ports `8000`, `11434` and `1234`, one `GET
/v1/models` within 2 s each, loopback only, no redirects), and
when none answers it falls back to the agent CLIs on PATH —
`claude` then `codex`, each canary-checked the way `mine` checks
it. An endpoint that needs a key asks for it interactively: the
key's source (an environment variable name, or a command whose
first line is the key — the key itself is only used in one keyed
`GET /v1/models` and is never stored or printed), then the
server's model list by number. The proposed block is printed and
written only after your `y`. The write keeps every other config
key and the block's tuning fields, saves the old `config.json`
beside it as `config.json.bak-<YYYYMMDD-HHMMSS>`, and replaces the
file atomically (temp file + rename). `--yes` writes without
asking (the endpoint must then need no key and list a single
model); `--model NAME` skips the numbered choice; over an existing
enabled block, `--replace` is required.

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

The server speaks MCP on stdin/stdout and exposes twenty tools:
`memorai_session_start`, `memorai_fact_get`, `memorai_fact_search`,
`memorai_fact_propose`, `memorai_find`, `memorai_pending`, the four
record tools `memorai_note`, `memorai_decision`, `memorai_lesson`
(with `subjects`, the lesson's files, repeatable) and
`memorai_rule`, the four review tools `memorai_review_approve`,
`memorai_review_reject`, `memorai_review_show`,
`memorai_review_next`, the two recall tools `memorai_query` and
`memorai_brief`, the two picture tools `memorai_picture` and
`memorai_picture_update` (the **Shared picture**, above), and the
two awareness tools `memorai_edge` and `memorai_impact` (the
**Awareness (`impact`)**, above): `memorai_edge` takes `up`,
`down`, `relation` and an optional `note` with `said_by` — user
stores the edge verified now, agent queues it for review — and
`memorai_impact` takes `target` in the same three forms the CLI
takes and returns the same rendered answer.
`memorai_review_show`
prints a queued change in full — every field of the proposal, its
evidence, and the current version it would replace — read-only, open
to any client, redacted; it is how a decider sees what they approve.
`memorai_review_next` is the reviewer agent's batch entry point:
the oldest open items the client may decide now, each in full
detail, capped at `limit` (default 20) — a proposal of memorAI's
machine proposers (session mining, the model, the probe, the image
parser, undo) or an item in a bucket that earned trial or auto may
be decided at once (a mined rule included: its quote is your own
history); other items wait for you unless you
are away (unattended mode on) or the item is open at least
`review_fallback_minutes`; the reviewer's own proposals and a rule
you stated over MCP (`said_by "user"`) never come to the reviewer —
the rule waits for your own confirmation only (see Writing memory,
above).
Point the reviewer agent at it:

```sh
codex exec "Review memorAI's queue: call memorai_review_next and judge each item against its own evidence. When the evidence is a session excerpt (marked [cut]), the quotes are cut from your own history — judge the proposal's core claim and do not reject only because a detail is beyond the excerpt. Approve with what you checked when the evidence supports the claim; reject only when the claim is unsupported or contradicted, is a transient status, or names a secret."
```

For that to work unattended, Codex's own config must approve the
memorAI tools it may call — without the entries, `codex exec`
refuses every MCP tool call (its approval policy is never). Add to
`~/.codex/config.toml` (`memorai setup codex` prints the same):

```toml
[mcp_servers.memorai.tools.memorai_brief]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_query]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_next]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_show]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_approve]
approval_mode = "approve"
[mcp_servers.memorai.tools.memorai_review_reject]
approval_mode = "approve"
```

and set `"reviewer_agent": "codex-mcp-client"` in
`<MEMORAI_HOME>/config.json` — that is the MCP client name Codex's
`initialize` reports.

The server records the client's initialize
name as its agent identity (the decision rule applies to it) —
recorded, not authenticated: a trust assumption for cooperating
local agents (design §6) — and resolves the repo it runs in from
its working directory once, at start-up: the record tools' `scope "repo"` and the recall scope
(global plus that repo) both compare against it. Its initialize
response also carries the recall
instructions: the preamble plus the current in-scope rules with
their citation, so the rules reach the agent's context from the
first message.

`memorai setup <agent>` (claude-code, codex or qwen-code) prints
the registration for that agent — the `mcp add` command with the
absolute path of the running binary, symlinks resolved — and the
startup snippet for its global instruction file; it prints, never
writes (for a manual setup — `memorai connect`, below, does the
same with a preview, confirmation, backup and undo). For example,
for Qwen Code:

```sh
qwen mcp add -s user memorai /path/to/memorai mcp
```

## Session-start hook

`memorai session-start` reports the brief for the working
directory's scopes (the current rules, decisions and lessons, what
the reviewer agent decided for you, the two pending counts), then,
inside a repo, one line on its shared picture (`picture: none yet for
this repo; …` or `picture: <n> sections, <m> stale; call
memorai_picture …`), then the drift count, in at most 40 lines: a
longer brief is cut with a `… <n> more: run memorai brief` line, the
picture and drift lines never are. It never fails a session: any
error is one line on stdout and the exit code stays 0, so register
it as a session-start hook as plain stdout. The `--client <name>`
flag records a receiving sighting for that client and the working
directory's repo once the report is printed (a failed report — the
brief could not be read, or the output could not be written — prints
its error line and records none); `memorai connect` registers the hook with the
right client for each tool, so the sighting says which agent's
session received the rules. `--format vibe` prints the same report as
the one line of JSON Mistral Vibe's session_start hook reads,
`{"hook_specific_output": {"additional_context": "<report>"}}`; an
error is still that JSON, the error line as the context, exit 0. An
unknown format prints the text report.

## Connect

`memorai connect` wires memorAI into the agent tools you run — the
one command that writes outside the data home, and only after
confirmation:

```sh
memorai connect [claude-code|codex|qwen-code|opencode|pi|mistral-vibe]... [--yes] [--undo] [--status]
```

Without tool names it detects which of the six supported tools are
installed (their CLI on PATH). For Claude Code, Codex and Qwen Code it
plans the changes below; OpenCode, Pi and Mistral Vibe are described
after them ("OpenCode, Pi and Mistral Vibe"). For each tool:

- the MCP registration, through the tool's own CLI: `claude mcp add
  -s user memorai -- <bin> mcp`, `codex mcp add memorai -- <bin>
  mcp` or `qwen mcp add memorai <bin> mcp` (`<bin>` is the running
  memorai binary; for connect only, the PATH name when it resolves
  to the running binary — a `/opt/homebrew/bin/memorai` survives a
  brew upgrade, the Cellar path it points at does not);
- a session-start hook in the tool's config file —
  `~/.claude/settings.json`, `~/.codex/hooks.json` or
  `~/.qwen/settings.json`, each under its own override
  `$CLAUDE_CONFIG_DIR`, `$CODEX_HOME` or `$QWEN_HOME` when set: a
  `hooks.SessionStart` entry running `<bin> session-start --client
  <tool>`, so every session of that tool records a receiving
  sighting. The preview shows the exact command the hook will run —
  `add SessionStart hook (matcher startup) to <file>: <command>` —
  and `<bin>` is quoted for the shell when it holds a character
  outside `A-Za-z0-9/._+-`; the registration commands pass argv and
  are never quoted.
- the tool's memorai skill: a whole file the tool loads from its own
  user skills folder — `~/.claude/skills/memorai/SKILL.md`,
  `~/.codex/skills/memorai/SKILL.md` or
  `~/.qwen/skills/memorai/SKILL.md`, each under the same override —
  teaching the agent when to call memorAI's tools, so they are used
  even in clients that ignore MCP server instructions. The preview
  says `install the memorai skill: <path>` for a missing file and
  `update the memorai skill: <path>` for an older memorAI one.
  memorAI recognises its own file by a marker comment it writes in
  the body, not the frontmatter: a `SKILL.md` at the path without the
  marker — one the user or the tool wrote — is refused, left
  byte-identical, and the plan fails for that tool, as with a
  foreign hook.

The preview starts nothing: whether a tool has the registration is
read from the tool's own config — for Claude Code `~/.claude.json`
(or `$CLAUDE_CONFIG_DIR/.claude.json` when set), for Qwen Code the
same `settings.json` the hook goes in, for Codex the read-only
`codex mcp get memorai` — instead of asking the tool CLI to start a
server. A missing file means not registered; a file that exists but
cannot be read or is not valid JSON is an error: the plan prints it
for that tool and plans nothing for it. Unreadable is not the same
as absent. For Codex a failed lookup is an error the same way,
except for its own missing-server message: a broken `config.toml` is
neither registered nor not registered, so the plan for Codex fails
instead of planning an add. The hook file is checked in the same
pass: one that exists but is not valid JSON, is a symlink, or
carries a `hooks` that is not an object or a `hooks.SessionStart`
that is not a list, is an error for that tool's plan — the plan
fails before anything runs, and a tool whose plan failed makes
connect exit 1 at the end (after applying the other tools' plans),
with `already connected: nothing to do` printed only when no plan
failed.

It shows the planned actions first. On a terminal it asks
`Apply these changes? [y/N]`; without a terminal and without
`--yes` it prints the plan and `nothing changed (run again with
--yes to apply)`. After confirmation it applies tool by tool: the
plan already refused the files it could not edit, and a file that
turns out unreadable or refused in the meantime is left
byte-identical, and the remaining tools still run. Before changing anything it backs up in
`$MEMORAI_HOME/connect-backups/<tool>/<utc timestamp>/` — every file
the connection changes, the hook file and the file the tool's own
`mcp add` rewrites (`~/.claude.json`, `~/.codex/config.toml`,
`~/.qwen/settings.json`), each under `home__` plus its path relative to the home
with the separators made `__` (`home__.claude__settings.json`,
`home__.claude.json`, …; the prefix keeps Finder from hiding them) — and writes a manifest of what it applied, after
every action, so a partially applied run is still undoable. The
backup is copied before the command runs, so it holds the
pre-registration state; inside one folder the first copy of a file
is never overwritten, where the registration and the hook touch the
same file. A second run plans nothing and prints `already
connected`: no duplicate hook or registration. The edit is
order-preserving: a settings file keeps its key order, the original
text of every string, number and key it did not write — a `\u2014`
escape stays an escape — and its trailing newline everywhere except
inside `hooks.SessionStart`; a file in another indent style is
re-indented to the two-space form, and the backup holds the original.

**OpenCode, Pi and Mistral Vibe.** Each gets what it can take, checked
in real sessions on a local oMLX model (2026-12-29):

- **OpenCode** (`opencode`): memorAI is added to
  `~/.config/opencode/opencode.json` (or `$OPENCODE_CONFIG_DIR`) as
  `mcp.servers.memorai = {"type": "local", "command": ["<bin>", "mcp"]}`
  — a config edit, since OpenCode has no remove command. OpenCode passes
  memorAI's MCP instructions (with the repo's rules) to the model, so a
  connected session is also a receiving one. A `memorai` entry already
  there (one you configured) is left alone, and `--undo` removes only
  the entry connect wrote — one you changed since stays. The connect
  manifest records which memorai binary ran the connect, so an undo
  run from another binary (a source build, then brew) still finds it. A config that
  exists only as `opencode.jsonc` is refused (its comments cannot be
  kept): add memorAI by hand or rename the file.
- **Pi** (`pi`): `pi mcp add memorai --exposure direct --description
  "…" -- <bin> mcp` (the tools listed for the model directly, and one
  fixed line in Pi's system prompt), plus a marked block in
  `~/.pi/agent/AGENTS.md` (or `$PI_CODING_AGENT_DIR`) whose first line
  is `Before your first reply in every session, call
  memorai_session_start and follow the rules it returns.` Pi has no
  session-start hook: the agent's own `memorai_session_start` call is
  the receiving check, and the rules arrive only when the model follows
  that line (in a test with a small local model and a one-line
  greeting, it did in 2 of 5 sessions; `memorai connect --status`
  shows whether it happens for you). An `AGENTS.md` with unmatched memorAI markers
  is refused, so neither connect nor undo can cut into your own
  instructions. Pi asks once per folder whether to trust it.
- **Mistral Vibe** (`mistral-vibe`): `vibe mcp add memorai --transport
  stdio --command <bin> --arg mcp --env MEMORAI_HOME=<data home>`
  (Vibe starts MCP servers without your environment, so the data home is
  passed explicitly), plus a marked `session_start` hook in
  `~/.vibe/hooks.toml` (or `$VIBE_HOME`) running `env
  MEMORAI_HOME=<data home> <bin> session-start --client mistral-vibe
  --format vibe` — the session-start report as the one line of JSON
  Vibe's hooks read, from the same data home the MCP registration
  uses. A `hooks.toml` that defines its hooks inline (`hooks = [...]`)
  is refused: add the hook by hand. Vibe asks once per folder whether
  to trust it. Vibe's own `vibe mcp add` and `remove` rewrite
  `config.toml` and drop comments in it (the connect backup keeps the
  original), and `remove` leaves `mcp_servers = []`: both are Vibe's
  behaviour, not memorAI's.

None of the three gets a memorai skill. `--undo` removes their entries
and the files connect created (Pi's `AGENTS.md`, Vibe's `hooks.toml`,
OpenCode's `opencode.json` when connect made it), giving back the
original bytes.

A hook from before connect (a `memorai session-start` command
without `--client`) counts as present: connect replaces it with the
`--client` form in place, never adds a second entry.

`memorai connect --undo` removes only memorAI's own entries. It
checks the whole manifest before the first backup, write or command
— at least one action, an undo rule for every file action, the
tool's own undo command for every command action — so a bad action
next to a good one never leaves a half-done undo: on a refusal
nothing is written, nothing runs, and `manifest.json` is kept for
the retry. A manifest action with neither file nor command is
refused with an error. It runs each registration's own undo command
— the one from the tool spec, never what the manifest says, whose
`undo_command` is for the human reader — backs up the file the
remove rewrites first, and unpatches each file, keeping every entry
it did not remove a hook from, byte for byte. Keys and hooks the
user or the tool added after the connect stay. For Codex a failed
`codex mcp get` that is not the missing-server message fails the
undo and keeps the manifest, instead of reading a broken config as
"already removed". A hook connect upgraded (a pre-v1 `memorai
session-start` without `--client`) is put back to its old command,
not deleted — and only when that command is in the connect's own
backup of the file, so an edited manifest cannot install a command
memorAI never saw. The skill is undone the same way: when the
connect replaced an older memorAI skill, the backup's text is
restored — and only when that backup carries the marker, so an
edited manifest or a lost backup cannot make the undo restore text
memorAI never saw; a fresh install is removed — the `SKILL.md` and
the `skills/memorai/` folder only when the undo emptied it, files
the user put next to the skill stay; and a `SKILL.md` the user
rewrote without the marker is left in place. Undo reverses only the
last connect of a tool, not the history: the latest connect is the
newest backup folder holding a manifest in either form, and a
repeated `--undo` prints `nothing to undo (the last connect is
already undone)` and exits 0 without touching the older connects.
The limit, in practice: a user connected before the skill existed
plans only the skill on the next `connect --yes`, so that
connect's manifest holds only the skill and the next `--undo`
removes the skill, not the older registration and hook. A clean
undo marks its manifest done; a failed one keeps its manifest, so
you can retry.

`memorai connect --status` reports, per tool, the two checks from
the sightings memorAI records locally at the moment they happen
(never a model call), the state of the tool's memorai skill, and
the tool's calls of memorAI's MCP tools over the last 7 days, in
two lines per tool (the connection, then the skill and the use):

```
claude-code  connected ✓ 2026-12-14 10:02 (repo webshop) · receiving: waiting for first session
             skill ✓ · used: 5 calls in 7 days (query 3, brief 2) · never: picture, picture_update, impact, note, decision, lesson, rule, find
```

- **connected**: the tool reached memorAI's MCP server (its
  initialize client name) or its hook ran (`--client`).
- **receiving**: a session of that tool, in a registered repo,
  received that repo's rules at start — the session-start hook, or
  the MCP startup call. For a tool whose client puts the MCP server
  instructions into the model context (Claude Code, Qwen Code), the
  connected sighting also counts: the initialize reply already
  carried the repo's rules.
- **skill**: the state of the tool's memorai skill file —
  `skill ✓` — the current text is installed;
  `skill outdated: run memorai connect` — an older memorAI text is
  installed; `skill missing: run memorai connect` — the file is not
  there; `skill: not memorAI's (left alone)` — a `SKILL.md` the user
  or the tool wrote sits at the path, and connect does not touch it.
- **used**: the calls of memorAI's MCP tools the tool's client
  recorded over the last 7 days, per tool by count descending,
  names without the `memorai_` prefix — or `used: no calls in 7
  days` when the store holds none for the tool. A tool listed under
  **never** is one the skill's table names but the tool has not
  called in the window; **never** prints only when the tool has at
  least one call and unused tools are left. The counts are stored
  by the MCP server locally (per client, repo, tool and UTC day,
  kept 90 days); they hold counts only, never arguments or results.
  A call of a tool the server does not have is refused and not
  counted; a call that fails on its arguments is still a use.

Until the first such session the check prints `waiting for first
session`. connect never writes another tool's trust or consent
state; after applying it prints the one step only the user can take
(Codex: approve the hook in `/hooks`; Qwen Code: trust the folder).

## The page (`memorai ui`)

`memorai ui` opens a local web page with two areas: **Review** (what
waits for you, what was decided for you, what you decided) and
**Memory** (what memorAI knows and what an agent gets at session
start). It does nothing the CLI cannot do: every button is the same
operation as a CLI command, with you as the decider, and the page
stores nothing of its own. The config stays a file.

```sh
memorai ui            # prints a one-time link and opens it in your browser
memorai ui --no-open  # prints the link only
```

**Review.** Three tabs:

- **Waiting (n)**: your queue, the same as `memorai pending`. Each card
  shows the item's id, kind, repo, who proposed it and how old it is,
  the change, and a `details` link (the same text as `memorai show`).
  Approve, Reject, and "Edit then approve" (the proposal's JSON in a
  text box; your edit becomes your own record, as with
  `memorai approve <id> --edit`). The mined candidates stay the
  reviewer agent's (`memorai pending --mined`); the tab only counts
  them.
- **Decided for you (n)**: the last 7 days of what the ledger applied
  alone and what the reviewer agent decided, as in `memorai summary`.
- **Recent**: what you decided in the last 7 days.

An approval that wrote something, and your own edit, carry **Undo**,
which asks for a reason (as `memorai undo <id> --reason` does). If an
item was decided elsewhere in the meantime (the CLI, an agent,
another tab), the action is refused with the reason and nothing is
written twice; a refused edit keeps your text in the box.

**Memory.** Pick a repo or "all":

- counts of rules, decisions, lessons and facts;
- search, the same answers as `memorai query`, each with a `details`
  link to the record's or fact's full history;
- the session-start report an agent gets in that repo (the text the
  session-start hook prints), each line from a record marked
  `global` or `repo`; for "all", the global-only report;
- drift, the same lines as `memorai check`;
- connected agents, the same lines as `memorai connect --status`.

**Who can open it.** The page listens on `127.0.0.1` only, on a random
port. The printed link works once: it takes that browser to the
page's secret address and is then spent, so another user on the
machine, another browser or a copied link gets "403". The session is
that secret address, not a cookie (a browser would send a cookie to
every other service on `127.0.0.1` too). A request that does not name
the page's own loopback address is refused (a website cannot reach
it through a name that resolves to your machine), every form carries
a token, and a form posted from another site is refused. To open your
browser, memorAI hands it a private file in the data home that leads
to the link, never the link itself (other accounts can read a
program's arguments). The page has no JavaScript and loads nothing
from the network: its HTML and its stylesheet are inside the binary.

**When it stops.** Ctrl-C, the Quit button, or 15 minutes without a
request. While it runs it holds the store open like any other
memorAI process, so `memorai restore --force` is refused until you
close it.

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
tracked repo's base name and the config's `private_terms` (terms
under 4 chars are not scanned; each is reported once on stderr as
ignored, never silently). A derived term (a fact value, a repo name)
equal to a word in the config's `guard_ignore_terms` is dropped
(case-insensitive) — a public word the store happens to hold — and a
derived term equal to the guarded repo's own base name is dropped:
an explicit `private_terms` entry is never dropped by either filter,
even when it matches the checkout folder. A nested path
(`memorai guard <repo>/subdir`) resolves to the repository root, so
it scans the same files as the root. File and directory names are
scanned as well: a private term in a path is a finding on its own.
`scripts/pre-push` wraps the
guard in push mode:
at push time it reads the destination's real state (git ls-remote on
the exact URL git is pushing to, which the hook receives as `$2` and
passes with `--url`; not the local tracking refs) and scans exactly
what the push transfers — everything your ref has that no
destination ref already has, even commits already on another
remote; a destination sha the local object store does not have (a
force-push of foreign history) never bounds the range — the scan is
conservative, it may rescan, it never skips. It reads commit
messages, the file contents the commits add (including the lines a
merge's conflict resolution introduces), the names of the files and
directories they add or change (not the ones they delete), the
destination ref's name, and an annotated tag's annotation — a tag on a commit the destination already has transfers
no commits, but its annotation still goes up. Not the worktree — so
a secret anywhere in what the push would upload is refused. Install
it per repo; first
check that the repo has no pre-push hook, and if it does, call
memorai from that hook instead of replacing it:

```sh
cp /path/to/memorai/scripts/pre-push .git/hooks/pre-push   # in the repo
chmod +x .git/hooks/pre-push
```

## Releasing (maintainers)

A version tag builds the release; nothing is published by itself.

1. Add a `## vX.Y.Z` section to `CHANGELOG.md` and push it to `main`.
   The release workflow refuses a tag without its section
   (`scripts/release-notes.sh <tag> CHANGELOG.md` shows what it
   will use).
2. Tag and push: `git tag vX.Y.Z && git push origin vX.Y.Z`. A tag
   with a dash (`v0.3.0-rc.1`) becomes a prerelease and uses its
   version's section (`## v0.3.0`) for the notes.
3. `.github/workflows/release.yml` runs the gate, builds the four
   static binaries (`CGO_ENABLED=0`; darwin and linux, arm64 and
   amd64) with the tag as `memorai version`, and creates a **draft**
   release holding `memorai_<ver>_<os>_<arch>.tar.gz`, `SHA256SUMS`
   and `sbom.cdx.json`.
4. Check the draft in a fresh folder: `gh release download vX.Y.Z
   -D "$(mktemp -d)"`, then there `shasum -a 256 -c SHA256SUMS`,
   extract your platform's archive and run `./memorai version` (the
   extracted binary, not the one on your PATH): it must print
   `memorai vX.Y.Z`. Then publish the draft on GitHub.
5. Write the formula from the published sums, in a fresh folder, and
   push it to the tap repository `StefVanG/homebrew-memorai` as
   `Formula/memorai.rb`:
   `d=$(mktemp -d) && gh release download vX.Y.Z -p SHA256SUMS -D "$d" && scripts/brew-formula.sh vX.Y.Z "$d/SHA256SUMS" > memorai.rb`.
   Users then get it with `brew upgrade`.

The binaries are not signed: a `brew` install runs as is, a
browser download on macOS needs `xattr -d com.apple.quarantine`
(see the README).

License: AGPL-3.0-or-later (see `LICENSE` and `NOTICE`).
