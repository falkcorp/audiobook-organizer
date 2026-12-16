<!-- file: docs/agent-tasks/post-r4/TASK-04-plugin-sdk-migration-plan.md -->
<!-- guid: 196f8c37-c824-4363-91b6-8eb0b6329e6c -->

# TASK-04: Write the plan to retire `pkg/plugin/sdk` (plan only, no code)

**Gate:** PLAN ONLY. Write the plan doc, open a docs PR, admin-merge it (HANDOFF §4), and stop. The owner approves the plan before anyone cuts code (CLAUDE.md "Plan Before Execution").
**Priority:** P3 · **Effort:** M (reading) · **Recommended:** strongest model you have · **Depends on:** none

## ⛔ START HERE

```bash
git fetch origin
git worktree add ../audiobook-organizer-sdk-plan -b agent/plugin-sdk-plan origin/main
cd ../audiobook-organizer-sdk-plan
```

## Why

Platform-core row R3-01 listed `pkg/plugin/sdk` and its guard `tools/cmd/sdkguard`
as dead-package deletions. The R3 work found that the premise was wrong: the
package has ~226 importers, because the books plugins (`internal/plugins/*`) reach
the store and services through its interfaces. Retiring it is a migration, not a
deletion, so it was left out of R3. Core (mediacore) is moving to its own repo, so
whatever replaces the SDK must not make books code depend on core internals.

## What the plan must answer

1. **Inventory.** List every exported type and function in `pkg/plugin/sdk/...`
   with its importer count, grouped by importing package. Use
   `go list -deps`/`grep`, and show the commands so the numbers can be re-run.
2. **What each piece is for now,** after the platform-core flips. Kinds are core
   tasks (F5), integrations go through core's registry (F7), and config goes
   through core's facade (F3). For each piece, decide whether it is (a) dead,
   (b) duplicated by a core API, or (c) a genuine books-internal seam that
   should move to an `internal/` package.
3. **Target shape** for each group, and the order of PRs (each PR must build:
   `check-commits-build`). Say how the CI guards change: `sdkguard`, the deadcode
   ratchet (`scripts/deadcode-baseline.txt`, never hand-edit), and `internal/arch`
   layering (`layerOf`). Also cover the TODO.md items that mention sdkguard and
   `pkg/plugin/sdk` (`grep -n 'pkg/plugin/sdk' TODO.md`).
4. **Risks:** anything that persists SDK type names (stored JSON, op kinds, task
   ledger rows). `grep` the store codecs for SDK types.
5. **Effort estimate** per PR.

## Output

`docs/plans/2026-12-plugin-sdk-retirement.md` (file + guid header), linked from
`TODO.md` through a `todo.d/` fragment (headerless) that says "owner: approve
plan". Don't change any Go code.
