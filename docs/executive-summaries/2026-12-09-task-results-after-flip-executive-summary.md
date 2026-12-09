<!-- file: docs/executive-summaries/2026-12-09-task-results-after-flip-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: fe3b7f5a-fb6a-498f-93da-736a909df256 -->
<!-- last-edited: 2026-12-09 -->

# Metadata lookups and the file-hash job work again after the job-system switch

**Date:** 9 December 2026. One pull request. The merge commit is added when it
merges.

## Executive Summary

- On 8 December the organizer moved its background jobs to a new job system
  (the "tasks flip"). The switch locked the old storage areas where jobs kept
  their per-book results, their working notes and their end-of-run summaries.
- Three jobs still wrote to those locked areas. The scheduled metadata lookup,
  which runs every six hours and finds better titles, authors and covers for
  books, lost every result it found: about 850 results over four runs. Each
  run still reported success, because the refusal was only logged as a warning.
  The job that records each audio file's fingerprint failed at its first step.
  The sweep that upgrades older metadata could not remember where it had got to.
- No book information or audio file was lost or changed. The lookups found
  their results and then could not save them, so the same books were looked up
  again on the next run.
- The fix gives these jobs new, writable places to keep the same information.
  Older entries are still read from the old places. A metadata result that
  cannot be saved now counts as a failure in the run's report, and the book
  stays on the list for the next lookup, so a problem like this can no longer
  look like success.
- Results the lookup saved before 8 December were moved into the new job
  system's storage during the switch, and the review screen does not show them
  yet. Showing them, and moving these records fully into the new job system,
  is on the follow-up list.
