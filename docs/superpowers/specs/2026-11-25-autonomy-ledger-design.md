# Autonomy ledger, undo, summary (design phase 4)

Status: approved by the owner, 2026-11-25 (§9 answered: Q1 yes, Q2 no, Q3 yes). Written from `docs/design.md` §6 and revised after a Codex review (14 findings, 12 accepted). Where it meets `docs/design.md`, the design wins, except for the deviations listed in §10. Exit: acceptance test 7.

## 1. Why

Today every proposal waits for a decider: the user, or the reviewer agent. The reviewer agent decides while the user is away (unattended mode, or the age fallback), and decides machine proposals at once.

The owner's long-term goal is "approve as few as possible" once memorAI has earned trust. The way there, per §6, is a ledger: a class of change that has been approved again and again, with nothing undone, may happen alone. The owner must still see every such change and be able to reverse it in one command.

Today there is no reversal. `summary` says "record the previous version again; memorai undo comes in a later phase". A wrong rule the reviewer agent approved stays served to every agent until someone retracts it by hand.

The owner's store, as of 2026-11-25 (counts only):
- 7 agent proposals: 1 approved by the user, 6 open;
- 794 mined proposals, all decided by the reviewer agent: 94 approved, 700 rejected.

## 2. Goals, non-goals, anti-goals

**Goals**
1. `memorai undo <id> --reason "<why>"` reverses any approved item, whoever decided it and whenever. It writes an audit event and turns the reason into a lesson candidate.
2. Buckets with the levels ask → trial → auto, derived from the decisions already stored. No counter is stored, so nothing can drift.
3. Every change made alone shows in `summary` and in `brief` with old value, new value, evidence, and the rule that allowed it.
4. `memorai ledger` shows every bucket: level, clean count, threshold, and why (floor, reset, cooldown).

**Non-goals**
- Undo of a rejection. A rejected proposal can be proposed again.
- A time-based or rate-based demotion. Undo and rejection are the signals.
- Mined proposals applied alone. They keep going to the reviewer agent at once (owner's decision of 2026-11-16).

**Anti-goals** (failure even if it works)
- Model output (pass 2) applied without a decider. §7 says it is a candidate, never a fact.
- An approval in one bucket unlocking another (test 7).
- A change made alone that the user cannot find in `summary`, or cannot undo.
- Past approvals counting from the moment this ships, so that a bucket turns auto the first night with nobody watching (Q2).
- A brief that shows one repo's memory in another repo's session.

## 3. Buckets

A bucket is the key `op|kind|source|scope|repo_class|sensitivity|proposer`. It is computed once, at proposal time, and stored on the item. A later change of a repo's role does not move past decisions.

| Field | Values |
|---|---|
| `op` | `add` (no current value for the key), `change` (a current value exists), `retract` |
| `kind` | `fact:<fact kind>`, `note`, `decision`, `lesson`, `rule`, `edge:<relation>` |
| `source` | the proposal's source class: `S1`, `S2`, `S3` |
| `scope` | `global`, `repo` |
| `repo_class` | the scope repo's role (`docs`, `service`, `site`, `host-config`, `image`, `tooling`, `unknown`); `-` for global; for an edge, `<up role>><down role>` |
| `sensitivity` | `protected`, `machine`, `normal`. **`protected`** when any evidence points at a credential path (`ledger.IsCredentialTarget` for repo files, which follows symlinks; `ledger.IsCredentialPath` for home files), or at a path that classifies as `live_config` or `ci` (`live_config_dirs` applies to home files too), or at a file that cannot be resolved (fail closed). **`machine`** when the fact kind is in `machine_kinds`. Otherwise **`normal`**. |
| `proposer` | `mining`, `model`, `parser`, `probe`, `undo` for memorAI's own proposers; `agent` for any MCP client |

**MCP client names cannot borrow machine trust.** A client whose name starts with `memorai-` or equals `user` or `policy` is stored as `mcp:<name>`.

**Hard floors**: the bucket stays `ask` forever, and `memorai ledger` names the floor. Approvals in a floored bucket train nothing.
- Built in:
  - `op=retract` (a deletion);
  - `proposer` is `model` (§7), `mining` (non-goal), or `undo`;
  - `sensitivity=protected`;
  - `repo_class` contains `unknown`, or any field has a value outside the table (unknown labels).
- Configured: `autonomy_floors`, a list of `field=value` conditions. Default `["kind=rule"]`, because a rule is served to every agent in every session (Q3).
- Per item: a proposal by the configured reviewer agent is never decided by policy. It waits for the user, as today.

## 4. Levels

The level is computed from the stored decisions of the bucket.

A **clean approval** meets all of these:
- the bucket is not floored;
- the item was approved at or after `ledger_since`, a setting the migration writes (Q2);
- the decider is the user, or the reviewer agent with a non-empty `checked` note (Q1); `policy` approvals never count;
- it was not a no-op (the approval changed the store);
- it is at least `clean_window_days` old (default 7);
- it is not undone;
- the row it wrote did not leave the current view within the window (a correction).

A **reset** is a rejection or an undo in the bucket. Only approvals after the last reset count. After an undo, approvals within `cooldown_days` (default 7) after it do not count either.

With `N = graduation_threshold` (existing key, default 10) and `c` the clean approvals counted:
- **ask** (`c < N`): today's routing.
- **trial** (`N ≤ c < 2N`): the reviewer agent may decide a new proposal in the bucket at once, as it does for mined ones. Its approvals keep counting.
- **auto** (`c ≥ 2N`): a new proposal is applied at once by the decider `policy`.
- `N < 1` turns the ledger off: every bucket is `ask`.

**Applying alone** is the existing approval, run in the proposal's own transaction under a savepoint, with decider `policy`:
- The checked note is the rule that allowed it: `ledger: auto, <c> clean approvals since <date>`. It is kept on the item, so a later reset does not hide why it happened.
- Every approval check still runs: secret re-validation, base row, edge quotes.
- If the approval fails, the savepoint is rolled back and the item stays open.

## 5. Undo

`memorai undo <id> --reason "<why>"` runs from the CLI only. There is no MCP tool: the user reverses. `<id>` is the item id shown in `pending`, `summary` and `show` (`note-12`, `fact-3`, `edge-5`).

- **The change it made** is the row the approval wrote. New approvals store it on the item, and a no-op approval is stored as such. For an older approval, it is found from the item's own `approve` audit event: the target table's `set`, `add` or `retract` event with the same timestamp.
- **Refused** (each refusal commits nothing):
  - the item is not approved, or is already undone;
  - the approval was a no-op;
  - the change cannot be found;
  - the change is no longer current, with the message "changed since; record the right version with memorai record/fact". For an approved retraction, "current" means no newer row exists for the key and scope.
- **Compensation**, in one transaction with audit events (actor `user`, op `undo`):
  - fact: the previous row's value and evidence are set again; with no previous row (a new fact), the fact is retracted;
  - record: the previous row is added again; with none, the record is retracted; for an approved retraction, the retracted row is added again;
  - edge: the edge is retracted, and a superseded edge is added again.
- The restored version's evidence is resolved with `resolve` and printed with its status, so the user sees whether what came back still holds.
- **Lesson candidate**: a lesson proposal is queued in the same transaction.
  - key `undo.<id>`, the item's scope, source `S1`, proposer `memorai-undo`;
  - text: what was recorded; reason: the user's reason; outcome `undone by the user`.
  - Like every machine proposal, it goes to the reviewer agent at once. Its bucket is floored, so it never applies alone.
- The undo is stored in a new `undos` table (item id, time, reason). It resets the bucket and starts the cooldown.

## 6. Summary, brief, ledger

- **`summary`** (store-wide, for the operator), in this order:
  1. "Needs your eye", moved to the top as §6 requires;
  2. "Done alone": each `policy` change in the window with id, old → new (or the record text), evidence summary, and the rule;
  3. the existing sections. The reviewer agent's section no longer lists `policy` items. Its closing line becomes "To reverse one: memorai undo <id> --reason …".
- **`brief`** lists each `policy` change in its 7-day window, within the brief's read scope (global plus the session's repo). An edge is shown only when one of its ends is the session's repo. A no-op approval is never listed. It uses the same line, capped at 20, with a "more" line pointing to `memorai summary`, and stays quiet when there are none.
- An undone item is marked `(undone)` wherever it is listed.
- **`memorai ledger`** prints one line per bucket that has a decided item: level, `c/N` (or `c/2N` in trial), last reset, cooldown end, and the floor if one holds.
- The MCP reply to a proposal applied alone says so: "applied alone (…); the user can undo it with memorai undo <id>".

## 7. Config

New keys, with defaults: `clean_window_days` 7, `cooldown_days` 7, `autonomy_floors` `["kind=rule"]`. The existing `graduation_threshold` (10) now takes effect. Its README row, and the `live_config_dirs` row, describe the behaviour above.

## 8. Test 7, as an acceptance test

On a synthetic home, with the clock injected, `N=2`, window 7 days:
1. 2 clean user approvals of agent notes in a `docs` repo → `ledger` shows trial. A 3rd note is decided at once by the reviewer agent (with a checked note); 1 more makes 4 → auto.
2. While docs is auto, a note in a `site` repo, one in a `host-config` repo and a global note each stay open. They wait as today, and the reviewer agent may not decide them at once.
3. The next docs note is applied by `policy`, and shows in `summary` and in a docs-repo brief, but not in a site-repo brief.
4. `memorai undo` reverts it, queues the lesson, and `ledger` shows docs at `ask` with the cooldown. A fresh docs note stays open.
5. A `kind=rule` bucket with 4 clean approvals stays at ask (floor). So does a `memorai-model` proposal in a bucket with 4 clean approvals.

## 9. Owner's questions (defaults used until answered)

- **Q1. Do the reviewer agent's approvals count?**
  - Default: yes, when its `checked` note is filled.
  - Why: you have approved 1 item yourself, and Codex 94. Counting only yours leaves every bucket at ask.
  - Risk: Codex's judgement becomes policy.
- **Q2. Do past decisions count?**
  - Default: no. Counting starts at the migration (`ledger_since`).
- **Q3. Should rules stay with a person forever?**
  - Default: yes (`autonomy_floors: ["kind=rule"]`).

## 10. Deviations from `docs/design.md` §6 (Codex review, kept)

- **A seventh bucket field, `proposer`.** It is stricter: it only splits trust further.
- **Repo classes are the repo roles** that the user sets with `memorai repos role`. They are not a separate config list. The roles already exist and are set by the user.
- **Machine proposals keep the reviewer agent's immediate decision.** This is the owner's decision of 2026-11-16, recorded after §6 was written. §6 should be updated to say so when this spec is approved.
- **User approvals count without a written check.** The user is the source of truth. The reviewer agent's approvals need their `checked` note.
