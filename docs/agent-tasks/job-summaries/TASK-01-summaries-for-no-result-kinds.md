<!-- file: docs/agent-tasks/job-summaries/TASK-01-summaries-for-no-result-kinds.md -->
<!-- guid: 0f30b659-fee5-43d1-b63f-315e06dc57ba -->

# TASK-01: every finished job says what it did

**Model:** Sonnet · **Priority:** P2 · **Effort:** M (mechanical, many files) · **Topic:** `job-summaries`

Start with [HANDOFF.md](../HANDOFF.md) sections 1-5.

## Owner's ask (2026-12-21)

"Why don't we show what happened? We say success but we don't say under Updater.check
'No update found', or in ASIN Backfill Books 'Success, applied 84 out of 84'."

## What exists now (verify)

- PR #5560 added the mechanism. A finished run's status line `complete: <phrase>`
  (`tasks.SummaryPrefix`, `core/tasks/summary.go`) is shown under the run's "success" chip
  in the operations bell (`web/src/utils/runSummary.ts`, `booksResultOf` in
  `web/src/components/layout/OperationsIndicator.tsx`).
- The Task and Batch-Finish wrappers (`core/tasks/erased.go`) set it from the returned
  result: `RunSummary()` when the result implements `tasks.ResultSummarizer`, otherwise its
  non-zero whole-number fields by JSON name, otherwise all its counts when every one is zero.
  A Batch with no Finish says "N of M items done"; a Fixer says "N to review" / "applied N".
- PRs #5560 and #5563 covered: `core.updater.check`, both ASIN backfill kinds,
  `core.integrations.health`, `core.diagnostics.prune`, `core.ai.batch-poll`,
  `books.library.scan-process`, the op-journal by-book index, external-ID backfill,
  movement-atom cleanup, malformed M4B remux/transcode and `books.derived.memdb.build`.
  `t6g6Env` and `t6g2Env` (`internal/plugins/maintenance/kinds_t6_g6.go`,
  `kinds_t6_g2.go`) carry a nil-safe `summary(msg)`; `t6g2Env.countingProgress()` keeps a
  walk's highest done count.
- **Still bare "success":** every kind whose result type carries no counts. List the
  definition sites (about 70, some are shells serving several kinds):

```bash
grep -rnE "TaskSpec\[[^]]*, *(struct\{\}|Empty|t6g2NoResult|[a-zA-Z0-9]*NoResult)\]" --include=*.go internal core | grep -v _test
```

  Results that do carry counts but read badly through the automatic fallback are worth a
  `RunSummary` too: check the kinds that show up most in the bell first (Activity page,
  last 24 h).

## Steps

1. Order the work by how often each kind runs (schedules first: `grep -rn "Schedule"` in the
   definition, or ask Claude for prod counts). Do the scheduled and boot kinds first.
2. For each kind, prefer, in this order:
   - a counts struct as its result with a `RunSummary() string` (the result is also stored
     on the run record, so the numbers stay queryable), or
   - when the body already reports through a shared env (`t6g6Env`, `t6g2Env`, the
     `t7`/server envs), an `env.summary(...)` call at each successful return, wiring a
     `Summary` field into that env's native constructor the way #5563 did, or
   - `rc.Progress().Summary(...)` as the body's last call.
3. Phrase rules: plain words, lower-case start (the web capitalises), numbers first, no
   internal names (`opchange_by_book`, def ids). The "nothing to do" outcome must say so
   ("already complete; nothing to do", "no AI batch jobs waiting"). Never set a summary on a
   failing, yielding or canceled path.
4. Don't change what the body does or logs; add the summary only.
5. Tests: one test per shell or per result type that checks the phrase (pattern:
   `TestOpchangeBookIndex_SummarySaysWhatTheRunDid`, `core/tasks/summary_test.go`).
6. Split into PRs of about 15 kinds each; changelog fragment per PR.

## Done when

The grep above lists only kinds that set a summary another way, and a day of prod runs
shows no completed run without a line under its chip in the Activity page's Completed
and System sections.
