<!-- file: docs/agent-tasks/scan-side-by-side/TASK-05-prod-check.md -->
<!-- guid: 1b14b44b-b8b0-4b34-9e38-ab9b17a889fa -->

# TASK-05 — Prod check (Claude only)

**Model:** Claude · **Depends on:** TASK-01..04 deployed

With a scan backlog draining on prod, start a credits backfill preview and a
small bulk apply. Confirm from the run views that both run while
`scan-process` batches are running, that deferrals show `reflock` only briefly,
and that the authors count shows no new duplicates (compare a duplicate-name
author count before and after). Report numbers to the owner.
