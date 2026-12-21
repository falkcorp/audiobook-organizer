<!-- file: docs/agent-tasks/every-job-beside-scan/TASK-05-prod-check.md -->
<!-- guid: f0b0cca9-21fd-46c2-a9bc-281e7c6dfb07 -->

# TASK-05: Prod check (Claude only)

After each conversion PR deploys: over a day, list runs of converted kinds that
overlapped a scan-process batch or each other, deferral reasons (`reflock`,
`writeset`), item lock-wait times, and any `booklock: write to a book this
item did not lock` errors. A non-zero ErrNotHeld count is a fixer bug: fix the
plan's book list.
