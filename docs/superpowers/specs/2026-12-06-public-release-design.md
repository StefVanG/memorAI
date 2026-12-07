# Phase 6: public release

Status: draft, 2026-12-06; owner's answers recorded 2026-12-07; waiting for the owner's approval.

## Intent

Publish memorAI as a public AGPL repository a stranger can clone, build, understand and trust: why it exists next to the many free memory projects, how to install and configure it, and proof that no private string of the owner's machine, projects or clients is in the tree or the history. Design §9, phase 6: "Clean clone works with the example config; no private string in tree or history."

## Already decided (owner, 2026-11-30 and 2026-12-06)

- Applicant/author shown as `StefVanG`; license AGPL-3.0 (already in the repo).
- This repository (`StefVanG/memorAI`) becomes public itself: no new repository and no private archive (owner, 2026-12-07). The agent-tooling folders were never committed; the full history is kept and cleaned once with `git filter-repo` (private names and literal test secrets replaced), replacing the current history with one force-push while the repository is still private, then the visibility switch.
- The author name stays the owner's real name (owner, 2026-12-07).
- The README has a section "why memorAI when there are plenty of free, open-source LLM memory projects?", built from the funding audit's comparison, every memorAI claim checked against the code and every other project's facts re-verified at publication (decision `public-readme-why-memorai`).
- No grant application now (NLnet GenAI policy); nothing in this phase is shaped for a grant.

## Goals

1. `main` carries all the work (fast-forward from `design-portability`, verified possible: `main` has no commit of its own).
2. The guard is usable on memorAI's own repo and every real signal is triaged (today: 3,890 signals, 3,825 of them the derived terms "memorAI" and "home"; about 50 real ones: the owner's private names in tracked files, listed in the private plan, plus secret-pattern test fixtures).
3. The push guard covers what a push actually sends (review finding 9: destination-specific range, merge commits).
4. Public docs: a public README (install, quick start, the "why memorAI" section, the honest limits), `docs/` for depth, an example config, `SECURITY.md`, `CONTRIBUTING.md`, `CHANGELOG.md`.
5. CI on the public repo: build, vet, race tests, the guard, an SBOM from the actual build.
6. A clean-clone test: fresh clone into `/tmp`, build, the example config, a scripted walk through the main commands with synthetic data.
7. Publication, each step separately approved by the owner: rename, filtered history reviewed as a set, public repo created, pushed, tag.

## Non-goals

- No change of behaviour of memorAI itself, except the guard (goals 2–3).
- No packaging (Homebrew, release binaries) and no website in this phase.
- Phase 7 (docs snapshots) and the deferred review finding 10 stay out.

## Constraints

- Nothing is pushed, renamed or created on GitHub without the owner's explicit go for that step.
- What becomes public is reviewed as a set (files, every retained commit message, tag messages, binaries/images): the guard is an additional check, not the only one.
- Private terms: the owner's project, client, host and person names (the list lives in the private plan and in the guard's `private_terms`, never in a public file) never appear in the public tree or history; synthetic test data uses neutral names.
- The funding folder `Memorai-open/` and every agent-tooling folder (`.ai/ .agents/ .claude/ .codex/ .qwen/ .remember/ .zed/ .lsp.json .mcp.json docs/superpowers/briefs/`, the executor's launcher scripts) never reach the public repo.

## The work, in order

| Step | What | Who |
|---|---|---|
| 1 | Fast-forward `main` to `design-portability` (local only) | planner agent |
| 2 | Guard: stop deriving the repo's own name and generic path words as private terms; set the owner's `private_terms` list; tests | executor agent |
| 3 | Triage the remaining signals: replace private names in tracked files with neutral ones, mark synthetic secret fixtures so the guard reports them as fixtures | executor agent, list reviewed by the planner agent |
| 4 | Push guard (finding 9): scan the commits the destination lacks (the pre-push `<remote sha>`), merges included; tests with local bare remotes | executor agent |
| 5 | Public README + docs split + example config + SECURITY/CONTRIBUTING/CHANGELOG | planner agent drafts, owner reads |
| 6 | CI workflow + SBOM | executor agent |
| 7 | Clean-clone test script, run locally | executor agent, verified by the planner agent |
| 8 | Independent review of steps 2–7 | reviewer agent |
| 9 | Filtered history in a separate clone under `/tmp`; guard over every commit; list of retained files, commit and tag messages for the owner | planner agent |
| 10 | Owner go → force-push the cleaned history (repository still private), switch it to public, tag `v0.1.0`, enable private vulnerability reporting | planner agent, one go per action |

## Owner's answers (2026-12-07)

- The three design specs in `docs/superpowers/specs/` go public as design rationale, with the executor, the reviewer and the local model server named neutrally ("the executor agent", "the reviewer agent", "a local model server"); `docs/design.md`'s links keep working. The same neutral naming applies to this spec and to `docs/design.md`.
- The README makes no statement about how memorAI was built.
- The first public tag is `v0.1.0`.
- The SBOM is CycloneDX, generated by `cyclonedx-gomod` in the CI workflow only and attached to the run; `go.mod` gains nothing.

## Left to the builder

File layout of `docs/`, wording of the docs (the owner reads the README before publication), CI runner details.
