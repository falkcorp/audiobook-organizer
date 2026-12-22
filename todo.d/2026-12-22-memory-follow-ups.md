- [ ] **REVIEW-SNAPSHOT-MEMORY** The review list keeps its full snapshot in memory
      between requests (`reviewSnapshotBuilder.buildFull`), about 361 MB on the
      production library on 2026-12-22 with nobody using the page. Drop it after
      an idle period, or keep only the fields the list sorts and filters on.
- [ ] **TASK-LIST-DECODES-HISTORY** The task list and timeline endpoints decode
      every stored run on each request (`nativeRuns.List`, `getTimeline`), the
      largest non-GC CPU cost in the 2026-12-22 profiles. Read an index of the
      fields the list shows, or cache decoded finished runs.
- [ ] **DELUGE-FUZZY-LOOKUP-DEAD** `GetBookFileByAcoustIDFuzzy` has answered "no
      match" on every warmed store since the fingerprint segments left the
      in-memory rows, so Deluge discovery's near-match check never fires. Move
      `IsContentFingerprintTracked` to the fingerprint index, then delete the
      method.
