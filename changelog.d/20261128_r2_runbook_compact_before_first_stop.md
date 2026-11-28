### Changed

- The R2 cutover runbook (`docs/system/r2-cutover-runbook.md`) now ends Step 4 by compacting the store before anything stops the service. A store the cutover has just written in bulk is mostly compaction debt, and on a test store shaped like R2's the first stop overran the 25-second shutdown budget; after one full compaction it stopped in under 3 seconds. A new precondition, P7, requires the prod-copy rehearsal to show that the first stop after the cutover finishes inside the budget. Known gap 5 points at the open product fix, `STOP-BUDGET-AFTER-BULK-WRITE` in `TODO.md`.
