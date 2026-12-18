<!-- file: docs/agent-tasks/finish-2026-12/README.md -->
<!-- guid: 4a95377e-e439-47bc-a004-09885f05aec2 -->

# Finish the December 2026 work: task index

Written 2026-12-18 from `TODO.md`, the open PRs and issues, and what merged after the
2026-12-17 handoff refresh. Each task is small and self-contained. The **Model** line in
each file is the weakest model that should take it:

- **Haiku:** mechanical, every file and line is named, tests are named.
- **Sonnet:** one area, some reading and judgement, no design decisions.
- **Opus:** crosses core and books, or needs a design choice the task explains.

Read [`../HANDOFF.md`](../HANDOFF.md) sections 1 to 5 before any task here (setup,
build, rules, PR and merge rules, what never to do).

## Shared start block

Every task starts the same way. Replace `<topic>` with the task's topic name.

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/<topic>" -b agent/<topic> origin/main
cd "$REPO/.worktrees/<topic>"
```

Line numbers in these files drift. Find each named function with `grep -n` before you
edit. If something a task asks for already exists on `main`, check the task off in
`HANDOFF.md` instead of rebuilding it, and say so in your PR.

## Tasks

| Task | Model | Depends on | Can run beside |
| --- | --- | --- | --- |
| [TASK-01](TASK-01-asin-followon-refused.md) ASIN backfill after an apply is refused | Opus | none | all |
| [TASK-02](TASK-02-bulk-apply-writeback-failures.md) Bulk apply: tags not written for some books | Sonnet | its Part A (owner or Claude) | all but TASK-01 if both touch `batch_apply_*.go` |
| [TASK-03](TASK-03-scan-progress-total.md) Deep scan progress counts every pending file | Sonnet | none | all |
| [TASK-04](TASK-04-changelog-on-release.md) Release job collects `changelog.d/` again | Opus | none | not beside TASK-05 (same workflow files) |
| [TASK-05](TASK-05-stable-docker-image.md) Docker image on a stable promotion | Opus | TASK-04 merged | none of 04 |
| [TASK-06](TASK-06-updater-reads-channels.md) Core updater reads the channel manifests | Opus | none | all |
| [TASK-07](TASK-07-retire-google-books-rows.md) Retire the two Google Books limit rows | Opus | none | all |
| [TASK-08](TASK-08-side-records-to-core-plan.md) Plan: per-run side records onto core storage (plan only) | Opus | none | all |
