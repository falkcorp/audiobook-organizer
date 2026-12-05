<!-- file: docs/executive-summaries/2026-11-30-offline-restore-hooks-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 09282dd6-9ef4-4735-8584-eadf3e7f0340 -->
<!-- last-edited: 2026-11-30 -->

# A restore done while the program is stopped now gets its clean-up steps

**Date:** 30 November 2026. Two pull requests: the evidence an offline
restore records (#5130, merged) and the next start running the steps it owes
(this one). The merge commit is added when it merges.

## Executive Summary

- A backup can be restored in two ways: while the program runs, or with a
  command while it is stopped (an "offline" restore). After a restore, the
  program runs a short set of clean-up steps: it signs everyone out, asks an
  administrator to confirm API keys it cannot vouch for, and writes an audit
  record of the restore.
- An offline restore could not run those steps itself, and the next start did
  not always notice it owed them. So after some offline restores, old sign-ins
  and API keys kept working when they should have been stopped.
- Now the offline restore leaves a record that it owes the steps, and the
  first start after it runs them once and marks them done. Starts after that
  run nothing. If the program stops part-way through, the next start finishes
  the job without running it twice.
- When the program cannot prove which data is in place (several restores
  waiting, a missing record, an unreadable one), it takes the strict path:
  every API key needs confirming and every session ends.
- After any restore, an API key the replaced data did not have now needs
  confirming, even in the cases the stricter path does not cover. Keys an
  administrator left alone stay active.
- What a person may notice: everyone is signed out once after an offline
  restore, a rollback, or a reset, and an administrator may be asked to
  confirm some API keys. An account that signed in after the upgrade may need a
  password reset after a rollback or restore.
