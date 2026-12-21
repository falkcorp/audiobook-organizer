<!-- file: docs/executive-summaries/2026-12-20-write-run-restore-points-executive-summary.md -->
<!-- guid: e656fcab-d7f4-4b4a-877c-7f6135cf86c0 -->

# Database protection during library changes

[Restore point design](../agent-tasks/restore-points/README.md)

## Executive summary

- Organizing books manually now requests a snapshot of the library database before moving files.
- Metadata updates, bulk tag writes and duplicate merges also request a snapshot.
- Repairs that change books get the same protection. Previews skip this step.
- Automatic organization shares one snapshot across scan batches and restarts.
- Successful runs release their snapshot. If space runs low, work continues with a warning.

## Recovery after a write fails

**What it was** — The last scheduled backup could predate hours of edits.

**Why it mattered** — Recovering from a failed bulk change could also undo work that people wanted to keep.

**The fix** — Each covered run records the name of its local database snapshot when available. Failed runs leave it subject to retention limits. Moving files back and offering a restore action are separate follow-up work.

## Scans with many batches

**What it was** — A scan can organize books repeatedly as it processes folders.

**Why it mattered** — Making a fresh snapshot every time would cost time and could replace the snapshot from before the first change.

**The fix** — Scan batches share the original snapshot name through saved progress. A restart can pick up the same name.
