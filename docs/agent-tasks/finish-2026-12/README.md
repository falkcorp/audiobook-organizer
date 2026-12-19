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
| [TASK-08](TASK-08-side-records-to-core-plan.md) Plan: per-run side records onto core storage: **written and approved 2026-12-19** | Opus | none | all |
| [TASK-08a](TASK-08a-side-records-census.md) Census of side records on a prod copy (read-only) | Claude | none | all |
| [TASK-08b](TASK-08b-core-run-records-api.md) Core: row payload, one-row put, run-record reader, named checkpoints | Opus | none | 08c, 08f, 08g |
| [TASK-08c](TASK-08c-review-decisions-family.md) Review decisions in their own books family | Sonnet | none | 08b, 08f, 08g |
| [TASK-08d](TASK-08d-results-on-core-rows.md) Per-book results as core run rows | Sonnet | 08b, 08c | 08e (rebase) |
| [TASK-08e](TASK-08e-state-on-core-checkpoints.md) Job state as named core checkpoints | Sonnet | 08b | 08d (rebase) |
| [TASK-08f](TASK-08f-summaries-as-run-result.md) Summaries become the run Result | Sonnet | none | 08b, 08c, 08g |
| [TASK-08g](TASK-08g-upgrade-cursor-own-key.md) Metadata-upgrade cursor on its own key | Haiku | none | all |
| [TASK-08h](TASK-08h-rows-by-subject.md) Rows-by-subject index (only if 08a says the scan is slow) | Opus | 08d, 08a | 08e-08g |
| [TASK-08i](TASK-08i-retire-side-record-families.md) Convert and retire the families (store level) | Opus | 08c-08g deployed | none |
| [TASK-08j](TASK-08j-side-records-rehearsal.md) Prod-copy rehearsal, then release | Claude | 08i | none |
| [TASK-09](TASK-09-author-asin-backfill.md) Backfill Audible author ids onto authors | Sonnet | none | all but other author-repair kinds |
