# The shared picture: agents start a task already knowing the code

Status: draft for the owner's approval, 2026-11-20. Extends `docs/design.md`; where they meet, `docs/design.md` wins.

## 1. Why

Work in a repo is almost always a chain: a plan sets a goal, and its tasks (2, 2b, 3, 3A, 3B, 4…) walk toward it over several days, with breaks in between. Changing subject mid-plan is rare.

Each task runs in a fresh agent session, and each session rebuilds its understanding of the same code from scratch. Measured on the executor agent's last 11 sessions in this repo (tool calls and timings only, 2026-11-20):

- first edit after **11–41 minutes** (one phase 2 task: 62);
- **90k–183k tokens** of a 262k context window already used before the first edit;
- **40–75%** of the files read had been read by the previous session too;
- **67%** of the files read before the first edit (125 of 185) were never edited: reading to understand the surroundings.

The other agents pay the same cost in another currency. The reviewer runs 33–54 commands and 100k–205k tokens per review, even for a 6-file re-review, re-reading what it read an hour earlier. The orchestrator rebuilds its picture after every context compaction and every new session. And all three build their own picture of the same code, separately.

**The picture** is what an agent knows about the code once it has finished orienting. Today it is thrown away at the end of every session. This design keeps it in memorAI, shared by every agent, so the next task starts from it and re-reads only what changed or what it will edit.

## 2. Goals, non-goals, anti-goals

**Goals**
1. A task in a chain starts from the picture the previous tasks left, and re-reads only stale parts and the files it will edit.
2. One picture per repo, shared by every agent (executor, reviewer, orchestrator, any MCP agent).
3. Keeping it current costs almost nothing: no review, no reasoning tokens, about a minute of the executor's time per task.
4. An agent can always tell a fresh part of the picture from a stale one.

**Non-goals**
- Role-specific pictures. What is role-specific already lives in files: the plan and its progress (orchestrator), the review decisions (reviewer), the brief (executor).
- Replacing reading the files an agent edits. Those are always read.
- A copy or mirror of the repo (`docs/design.md` §9 "Not built": no RAG mirror of repos).
- Pictures of non-code knowledge (decisions, rules, lessons): those are memorAI's existing records.

**Anti-goals.** It fails, even if it works, if:
- a stale part is presented as fresh (confidently wrong);
- a secret reaches the picture;
- it grows without bound, so reading it costs what reading the code cost;
- agents start editing files they have not read because "the picture said so".

## 3. What the picture is

Two layers, served together.

### 3.1 The map (built by memorAI, no model)

Computed **on demand** from the repo's current files, never stored, so it is never stale:

- every tracked file (`git ls-files`): repo-relative path, size, and the date and short hash of the last commit that changed it;
- for Go files, parsed with the standard library (`go/parser`): package, exported and unexported top-level types, functions and methods with their signatures, and `Test…` function names;
- for other files: the path line only.

Go first because the user's repos that this pays off in today are Go; other languages are a later addition when a repo needs them (builder: keep the per-language extractor a small interface).

The map replaces the "what is in this file, where is that function" part of exploring (today's `grep`, `glob` and opening files to look inside). It also catches the second layer's slips: a section that names a file or function the map does not have is flagged (§5).

### 3.2 The understanding sections (written by the agent that has the picture)

What the map cannot say: why the code is the way it is, how a flow works end to end, the invariants, the traps already hit. Each section:

- has a **title** (unique per repo, the key an agent updates it by), for example `pass-2 parser` or `mine job: per-session transaction`;
- is bound to the **files** it describes (repo-relative paths);
- has **text** (plain markdown, capped; see §7);
- records the **content hash of each bound file**, the writing agent, the time and the repo's `HEAD` commit. On an update, a file's hash is refreshed **only if the writer says it read that file in this session**; the others keep their old hash. Otherwise a section bound to `a.go` and `b.go`, updated by an agent that read only `a.go`, would make a changed `b.go` look checked: a stale part shown as fresh;
- may list what the writer did **not** read ("not read in this session, don't assume"): honesty is part of the format, as the trial showed (§9).

The sections are written in the agent's own words. They are working notes, not facts: they never enter the rules, `brief` facts or recall answers, and they are always shown as "agent's account, written by <agent> on <date>".

## 4. Who writes it, and when

**The executor, at the end of each task, in the same session**, while the picture is still in its context. Writing it down from context is mechanical, so the executor's non-reasoning profile is enough. A fresh session would first have to re-read everything, which is the waste this removes.

It updates only the sections whose files it read or changed in that task, and adds a section when it worked in an area no section covers. It does not rewrite the rest.

**No review.** Sections bypass the review queue (owner's decision, 2026-11-20): they are re-checked against the code every time they are used (§5), and a wrong one costs a re-read, not a wrong memory.

Any agent may write sections (the orchestrator after a deep verification, the reviewer after a review), through the same tool. In this setup the executor writes nearly all of them because its tokens cost only time.

**Triggering the end-of-task update is the orchestrator's job, not memorAI's.** memorAI only provides the tools (§6). In this setup the orchestrator, after the task's commit, sends the executor's session two inputs: the profile switch to the non-reasoning model, then the update request. That lives in the local task scripts, outside the public repo.

## 5. Fresh, stale, wrong

Hashes are taken from the files on disk in the **checkout the agent is working in** (the session's working directory, as the MCP server already resolves it), uncommitted edits included. A reviewer in a worktree on an older commit therefore sees the sections that do not match its checkout as stale, which is correct for what it is reading. There is one picture per repo, not per branch: the latest write of a title wins (chains run on one branch at a time here).

When a section is served, memorAI compares each bound file's current content hash with the one recorded:

- **fresh:** every bound file unchanged;
- **stale:** one or more bound files changed or removed. The section is still served, with the changed files listed and "changed since <date>, <commit>", so the agent knows exactly what to re-read. Most of a stale section usually still holds; hiding it would throw that away;
- **unresolved:** the repo is not found (for example after a restore, before the roots are configured), as for evidence in `docs/design.md` §4.

On write, memorAI checks the section against the map: a bound file that does not exist is refused; a Go identifier written in backticks that the map does not know is flagged in the response so the writer can fix it (the trial's one slip was a file that does not exist).

Sections are superseded, never deleted (`docs/design.md` §4): the previous text stays recallable, the current view shows the latest.

## 6. How agents get it, and give it

Two MCP tools, and the same as CLI commands for the orchestrator's scripts:

- `memorai_picture(repo, paths?)`: the map, then the sections. With `paths` (for example the files a brief names), only the map entries and sections for those files and their package; without, the whole repo. Each section carries its fresh/stale state.
- `memorai_picture_update(repo, sections[])`: write, update or retire sections by title. Each section gives its title, bound files, text, and **which bound files the writer read in this session** (§3.2). A retire gives the title and a reason (an area removed, two sections merged): the section leaves the current view, superseded, still recallable. Each section's text passes the secret filter before storage (`docs/design.md` §8); dropped spans are counted and reported back.

**At the start of a task** the agent calls `memorai_picture` with the files its task names, reads the fresh sections, re-reads the stale files and the files it will edit, and starts. The executor's brief says so; the reviewer's prompt says so; the orchestrator does it after a compaction.

**The reviewer** uses the picture to orient, never as evidence: a review finding still cites the code.

Repos are referred to by memorAI's repo identity (root commit) and repo-relative paths, so the picture survives a move, a new machine and a backup/restore like every other record.

## 7. Limits

- Section text: at most 2,000 characters (about 40 lines); at most 60 **current** sections per repo (superseded and retired ones do not count). Over the limit, the update is refused with the reason, so the writer condenses or retires instead of piling up. A section whose bound files are all gone is served as "files gone" and still counts until someone retires it.
- The map for a whole repo is capped (builder: pick a cap from this repo's real size, and serve a per-package summary above it).
- These keep reading the picture far cheaper than reading the code: the trial's section was about 3,000 tokens against 60k+ of file reading.

## 8. Measuring success

The same measurement as §1, on the executor's session files, for the next chain of tasks after this ships:

- time to first edit, context used at first edit, files read before the first edit and never edited;
- target (owner's call to confirm): in a chain task, first edit within 10 minutes and under 60k tokens of context;
- cost of the end-of-task update: seconds per task, measured the same way.

If the numbers do not move, the picture is not doing its job and the design is revisited, not extended.

## 9. Evidence from the trial (2026-11-20)

In the executor's open session after a task (64k tokens of context, the reasoning profile), the orchestrator switched the session to the non-reasoning profile and asked for the picture of the code worked on, from context only:

- the conversation survived the switch (context use unchanged);
- the server cache survived: 63,488 prompt tokens from cache, the same as the last reasoning request; only the ~7k new tokens were processed;
- **48 seconds**, no file read, no command run;
- 40 lines: file purpose, exact signatures, how the change fits, invariants, traps, and a "not read in this session" list;
- one slip: a file name that does not exist. §5's check against the map catches it.

## 10. Decided, and left to the builder

**Decided by the owner (2026-11-20):** one shared picture, not one per role; the executor writes it on its non-reasoning profile, at the end of each task, in the same session; no review.

**My calls (owner to check):** the two layers and that the map is never stored; stale sections are shown with the changed files, not hidden; Go only for the map's symbols at first; the limits in §7; the success target in §8; the tool names. After the builder check: a file's hash is refreshed only when the writer read it (§3.2); hashes come from the agent's own checkout, one picture per repo, latest write wins (§5); a retire operation, and the cap counts current sections only (§6, §7).

**Scope of the plan:** two parts. The memorAI part (map, storage, the two tools and CLI forms, tests) is the public repo's plan. The orchestration part (the end-of-task trigger in the local task scripts, the brief and reviewer-prompt lines that call `memorai_picture`, and the §8 measurement) is a short local follow-up done by the orchestrator, outside the public repo; the feature is only judged after it, on a real task chain.

**Left to the builder:** storage schema (a new table with the repo identity, title, files with hashes, text, writer, time, commit, supersedes; one migration), the map's output format, how `paths` expands to "package", the per-language extractor interface, the CLI command names.
