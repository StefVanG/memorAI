# Agents use memorAI without being told: design

## Intent

A stranger installs memorAI from GitHub, runs `memorai connect`, and
goes back to work with their usual agent. If that agent never calls
memorAI, they conclude memorAI is useless and uninstall it before it
can pay off. The connected agents must know that memorAI exists, what
each tool is for and when to call it, without the user writing task
briefs or instruction files.

The owner's three signals that memorAI works, in the order they
arrive (2026-12-15):

- **A.** You see its tools invoked in the agent's session (day one).
- **B.** After some use you rarely repeat things (weeks).
- **C.** Work is faster than before (weeks).

A must happen reliably, because without it B and C never get the
chance. This design makes A happen and lets the user (and us) see
whether it does.

## Evidence (2026-12-15)

- Agents call the memorAI tools their always-present instructions
  name, and almost no others. Session logs, tool calls per tool:
  - another repo, Claude: decision 65, query 39, lesson 39, brief 36,
    rule 35, find 35, note 33, picture **0**.
  - the same repo, every local executor: brief and query only (what
    the briefs named), picture **0**.
  - memorAI repo, where the briefs asked for it: picture 24 / 127
    reads, 24 / 147 updates (Claude / local executor).
- The picture tool's own description says when to call it, but
  Claude Code loads MCP tool descriptions on demand: the model sees
  only the tool name until it picks the tool.
- First fix, already shipped (75cf3c2): the preamble (MCP
  instructions and the pasted instruction-file copy) names both
  picture calls, and the session-start report has a picture line
  (`picture: none yet for this repo; …` / `picture: <n> sections,
  <m> stale; …`).
- Nothing in memorAI noticed that a tool was never called. It was
  found by grepping session logs by hand.

## Goals

1. **A memorAI skill, installed by `memorai connect`.** Each supported
   tool (Claude Code, Codex, Qwen Code) gets one skill, `memorai`, in
   its user skills folder:
   - Claude Code: `~/.claude/skills/memorai/SKILL.md`
   - Codex: `~/.codex/skills/memorai/SKILL.md`
   - Qwen Code: `~/.qwen/skills/memorai/SKILL.md`

   A skill is the harnesses' own way to teach when to use a tool: the
   agent matches the skill's description against the task and loads
   the body when it fits. So it works even in clients that ignore MCP
   server instructions.
   - **Frontmatter:** `name` and `description` only. Codex refuses
     unknown frontmatter keys.
   - **Description:** says when to use it: starting a task in a git
     repo; the user states a preference, decision or rule; before
     planning a change; after working out how some code works; when
     unsure what the user already decided.
   - **Body:** a short table, situation → tool → what to pass, for
     `memorai_brief`, `memorai_query`, `memorai_picture`,
     `memorai_picture_update`, `memorai_impact`, `memorai_note` /
     `memorai_decision` / `memorai_lesson` / `memorai_rule` (with the
     `said_by` rule), and `memorai_find`. It also says that picture
     sections orient and are never evidence.
   - **Single source:** the text is generated from one source inside
     the binary, together with the preamble, so the two cannot drift.
     A new tool that agents should call unprompted must be added
     there (lesson `lesson-887`).

2. **The skill goes through connect's existing machinery,** exactly
   like the SessionStart hook:
   - it is shown in the preview and applied only with `--yes`;
   - a file it replaces is backed up and recorded in the manifest;
   - `--undo` removes it, or restores memorAI's own older version;
   - `--status` reports it.
   - A `SKILL.md` already at that path that memorAI did not write is
     refused (left untouched, plan fails for that tool, as with a
     foreign hook).
   - A memorAI skill with outdated text is upgraded. memorAI
     recognises its own file by a marker in the body, not the
     frontmatter.

3. **memorAI counts its own use.** The MCP server already sees every
   `tools/call` in its receiving middleware and already knows the
   client name and repo (sightings). It counts calls per (client,
   repo, tool, UTC day) in the store.
   - Only counts: no arguments, no results, no text.
   - `memorai connect --status` gains, per tool, the last 7 days of
     use, e.g.:

     ```
     codex  connected ✓ … · receiving ✓ … · used: 41 calls in 7 days (query 18, brief 12, decision 6, picture 5) · never: impact, picture_update, note, lesson, rule, find
     ```

     "never" lists the tools of the skill table (Goal 1) with 0 calls
     in the same 7 days, for that client, in any repo or global. The
     single source therefore holds the skill table's tool list, and
     status reads it from there. A tool that is connected and
     receiving but has 0 calls says so plainly: `used: no calls in 7
     days`.

4. **README: "Is it working?"** A short section telling a new user
   what to look for: memorAI tool calls in the agent's session, and
   `memorai connect --status`.

## Later (not this design): a starting memory at first connect

The owner's idea (2026-12-15). At the first connect, parse the
connected tools' session histories and propose a starting memory
from the work already done, for the user to review. That gives
signal B on day one, and the first brief already holds things the
user said.

Most of the machinery exists: `memorai history survey`, `memorai
backfill` and `memorai mine`. What is missing is offering it at the
end of the first connect, with a clear count and review flow. It
gets its own design once this one has shipped and been measured.

## Non-goals

- Counting CLI use (`memorai query` typed in a shell): this measures
  the agents.
- Tools other than the three `connect` supports today (Plan D adds
  the others; each gets the skill when it gets connect support, if it
  has skills).
- Telemetry of any kind: the counts never leave the machine.
- Changing what the tools do. Only how agents learn about them.

## Anti-goals (a failure even if it works)

- **Intrusive presence:** memorAI injecting itself into every prompt,
  or adding noise to say "I'm here" (owner, 2026-12-15: "we haven't
  to be too intrusive just to say hey, I'm here").
- A skill so long or so broad that the agent loads it for every task
  and burns context.
- Overwriting a user's own `memorai` skill or any file memorAI did
  not write.
- Counts that store what the agent asked or what memorAI answered.

## Constraints

- Same rules as connect today: nothing changes without `--yes`, every
  change is backed up, undone exactly, and reported in `--status`.
  The skill files are plain files (no CLI of the tool is needed to
  install them).
- Schema change: one migration for the counts table (store is at
  14). The migration must be safe on the owner's real store (backup
  before install, as for 14).
- The counting must never fail or slow a tool call: a write error is
  dropped, like a sighting's.
- Go, existing dependencies only. AGPL public repo: neutral names,
  no private data in tests or docs.

## Decided by the owner (2026-12-15)

- Improve the agent integration so agents know memorAI exists. Do not
  make memorAI intrusive.
- The plan (skill via connect, session-start text, self-counting,
  mining at first connect later): "perfect".

## Calls made by the planner agent (owner to check)

- **Undo for users connected before the skill existed.** Their next
  `connect --yes` plans only the skill, so its manifest holds only the
  skill. From then on, `--undo` removes the skill and cannot reach the
  older registration and hook, because undo reverses only the newest
  connect (the 4d fix). This limit is accepted and documented in
  `docs/reference.md`: undo reverses the last connect, not every
  connect. A "remove everything memorAI installed" command is out of
  scope; it can come later if users ask.
- **An outdated skill after a binary upgrade.** The preamble changes
  with the binary, but the installed `SKILL.md` changes only on the
  next `connect --yes`. Accepted. `--status` reports `skill outdated:
  run memorai connect` for that tool. The session-start report stays
  silent about it (anti-intrusive). The skill text changes rarely.
- **The skill loads at the start of most repo tasks.** That is the
  point, so the body must stay small: at most 60 lines and 4 KB,
  checked by a test against the generated text.

- **One skill named `memorai` per tool,** not several small ones:
  one file to install, undo and keep current.
- **Counts kept 90 days,** then pruned. That is enough for the 7-day
  status view and for trends.
- **This belongs to v1** (oMLX users run exactly these three tools);
  it goes before Plans B–D.
- The skill folders were confirmed **from the installed tools, not
  their docs** (Context7 quota exhausted): Codex 0.177.4 has
  `~/.codex/skills/` with three skills in this format and validates
  frontmatter keys; the Qwen Code 0.29.10 package references
  `.qwen/skills` and `SKILL.md`; Claude Code 2.1.346 uses
  `~/.claude/skills/`.

## Finish line

1. In a guarded temp `HOME`: `memorai connect --yes` installs the
   three skills, `--status` reports them, `--undo` leaves every file
   byte-identical to before. A foreign `SKILL.md` at the path is
   refused and untouched.
2. **Each tool loads the skill in a real session,** seen directly:
   the tool lists it, or a short real task in a repo ends with
   memorAI tool calls the brief did not ask for. This is the proof
   that A happens; a unit test cannot stand in for it.
3. On the owner's Mac, after the install: `memorai connect --status`
   shows per-tool counts. After a few days, `picture` is no longer
   among the "never" tools for the tools used in repos.

## Left to the builder

- The exact skill wording, within the goals above. Keep it short.
  The description decides when it loads, so test it in the real
  tools.
- The table and column names, the pruning moment (at write or at
  start), and how status formats when the line gets long.
- How the skill text and the preamble share one source.
- Whether Codex also reads `~/.agents/skills/` and whether to prefer
  it: verify, don't assume.
