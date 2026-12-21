<!-- file: docs/executive-summaries/2026-12-21-failure-restore-offer-executive-summary.md -->
<!-- guid: ec4c94e4-340a-414e-853e-1e40681190a7 -->

# Recovering after a large library update fails

December 21, 2026 · [Task 04](../agent-tasks/restore-points/TASK-04-failure-restore-offer.md) · Review and merge pending

## Executive Summary

- A large failure keeps a copy of the database from before the run for seven days.
- The run tells the operator when recovery is available.
- A preview identifies other work that returning to the earlier copy could undo.
- An administrator must confirm the specific run before recovery starts.
- If the program cannot undo a recorded file change, it stops before replacing the database.

## Keeping the earlier copy

**What it was** A job could reach the end of its list even when many items failed.

**Why it mattered** The program could discard the earlier copy while the operator still needed it.

**The fix** By default, the program keeps the copy when at least 10 items and at least 20% of attempts fail. An error that stops a job after it has made changes also qualifies.

## Explaining the recovery option

**What it was** Operators had to investigate whether a usable copy existed.

**Why it mattered** A missing copy could waste time during recovery.

**The fix** The run reports when a restore is available. The result stops offering recovery once the copy is gone.

## Showing what else could change

**What it was** Restoring the database takes the entire library back to an earlier time.

**Why it mattered** A later successful update could disappear along with the failed one.

**The fix** The preview shows when the copy was taken and identifies other runs with evidence of later changes.

## Confirming the decision

**What it was** Choosing the wrong copy could undo unrelated work.

**Why it mattered** A restore also restarts the service, interrupting anyone using it.

**The fix** An authenticated administrator must confirm the run identifier. The service requests one restart after preparing the restore and refuses repeat requests while it is pending.

## Keeping files and records together

**What it was** Restoring a database alone cannot move audio files back or undo changes to their tags.

**Why it mattered** The library could point to a location where the book no longer exists.

**The fix** Recovery first tries to undo the run's recorded file changes. If any remain unresolved, the operator receives a list and the database restore stops.
