<!-- file: docs/agent-tasks/restore-points/TASK-06-rehearsal.md -->
<!-- guid: f7578c31-fb76-4dbe-a8fb-b2d6922554a2 -->

# TASK-06: rehearse on a prod clone

**Model:** Claude (needs U0 and the prod clone) · **Priority:** P1 · **Effort:** S
**Depends on:** TASK-01 to TASK-05 merged.

1. Boot main on a U0 ZFS clone of prod. Run an organize on 20 books and a batch apply.
   Check each took exactly one point, released it, and took seconds, not minutes.
2. Force a big failure (e.g. a batch apply with a fault hook or unwritable files), confirm
   the point is pinned and the offer shows, then restore. Check rows and file paths match
   the pre-run state.
3. Run a deep scan of a few hundred pending files: exactly one point.
4. Record disk held by points after a day of normal runs.
5. Report numbers in the thread; check the row off.
