- [ ] **TASK-SIDE-RECORDS-TO-CORE** Move the per-run side records that the
      tasks flip fix re-homed into books families (taskresult:, taskstate:,
      tasksummary:) onto core's run storage: per-book results as run rows,
      job state and journals as run checkpoints, summaries as the run result.
      Owner decision 2026-12-09: ship the fast books-family fix first, then do
      this cleaner core version. Done = metadata candidate fetch, its review
      and apply screens, revert-metadata-fetch, metabatch, backfill-file-hashes,
      recompute-book-aggregates and the other result/state writers read and
      write core run storage only; the history M4 imported as head-v1-result:
      checkpoints is readable from the review screen; the three books families
      are retired.
