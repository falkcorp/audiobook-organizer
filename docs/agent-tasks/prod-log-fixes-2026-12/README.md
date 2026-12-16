<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/README.md -->
<!-- guid: 8ad56ab9-e294-4cb1-b47d-e9556186a8fc -->

# Prod log fixes, 2026-12

Task files built from the 2026-12-16 prod log inventory (thread "Inventory prod
logs and errors"). Each is self-contained for another agent. Summary of the
inventory: `/mnt/project-files/log-inventory/2026-12-16-prod-log-inventory.md`.

| Task | TODO id | Priority | Effort |
| --- | --- | --- | --- |
| [Every job a person can see logs its progress and announces how it ended](TASK-01-job-logs-and-notices.md) | `JOB-LOGS-NOTICES-AUDIT` | P1 | M |
| [Stop the activity feed logging 'operation lookup failed ... context canceled'](TASK-02-activity-op-lookup-canceled.md) | `ACTIVITY-OPLOOKUP-CANCELED` | P1 | S |
| [Auto-organize after a scan fails every time, with a self-contradicting message](TASK-03-auto-organize-fails-every-run.md) | `AUTO-ORGANIZE-ALWAYS-FAILS` | P1 | M |
| [A configured scan folder that doesn't exist logs ~20k warnings a day](TASK-04-missing-scan-folder.md) | `SCAN-FOLDER-MISSING-FLOOD` | P2 | S |
| [Turn per-file scanner warnings into per-scan summaries and stop re-hashing](TASK-05-scanner-log-noise.md) | `SCANNER-LOG-NOISE` | P2 | M |
| [Small log and error-status fixes from the 2026-12-16 inventory](TASK-06-small-log-fixes.md) | `PROD-LOG-SMALL-FIXES` | P2 | S |

The tasks touch different files and can run in parallel, except TASK-03 and
TASK-05, which both read the organizer and scanner logs: run TASK-03 first.
