<!-- file: docs/agent-tasks/finish-2026-12/TASK-08j-side-records-rehearsal.md -->
<!-- guid: 9c9e0111-fafd-48be-9cac-69b78dc02aeb -->

# TASK-08j: rehearse the side-record retirement on a prod copy, then release

**Model:** Claude (needs a prod copy and the release thread) · **Priority:** P3 ·
**Effort:** S · **Topic:** `side-records-rehearsal`
**Depends on:** 08i merged.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).

## Do

1. On a ZFS clone of the prod store, boot the release candidate and let the 08i step
   run. Record its dry-run counts first and compare them with 08a's census.
2. Check: every run that had result rows has the same count of core rows; the review
   screen lists the same fetches with the same per-book statuses; no key remains under
   the six retired prefixes; an interrupted run on the clone resumes from its
   converted checkpoint.
3. Record the result in the plan document and hand the release to the release thread.
