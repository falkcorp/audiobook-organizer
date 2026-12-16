- [ ] **JOB-LOGS-NOTICES-AUDIT** (owner, 2026-12-16) Jobs in the bell and Activity list
      with no log lines and no completion notice (`memdb.build`; `core.outbox.relay` was
      the first and is now hidden as a Background kind). Audit every kind, give every
      user job progress logs and a success/failure notice, add an archtest. Task file:
      `docs/agent-tasks/prod-log-fixes-2026-12/TASK-01-job-logs-and-notices.md`.
- [ ] **ACTIVITY-OPLOOKUP-CANCELED** 127k WARN `operation lookup failed ... context
      canceled` from the activity handler in 14 days, 124,906 on 2026-12-16 alone.
      Task file: `docs/agent-tasks/prod-log-fixes-2026-12/TASK-02-activity-op-lookup-canceled.md`.
- [ ] **AUTO-ORGANIZE-ALWAYS-FAILS** Post-scan auto-organize logs an ERROR on every run
      (426 in 14 days) with three contradicting counts ("failed for 996 book(s): ...
      all 2 books attempted (of 26 total)"). Task file:
      `docs/agent-tasks/prod-log-fixes-2026-12/TASK-03-auto-organize-fails-every-run.md`.
- [ ] **SCAN-FOLDER-MISSING-FLOOD** ~20k WARN a day `Folder does not exist: <path>`: a
      missing folder is scanned every few seconds. Task file:
      `docs/agent-tasks/prod-log-fixes-2026-12/TASK-04-missing-scan-folder.md`.
- [ ] **SCANNER-LOG-NOISE** Per-file scanner WARNs (suspicious file 89k, tag-read
      failures ~30k, parser fallbacks 17k) become per-scan summaries; files with no book
      row stop being re-hashed every scan (19k skipped write-backs). Task file:
      `docs/agent-tasks/prod-log-fixes-2026-12/TASK-05-scanner-log-noise.md`.
- [ ] **PROD-LOG-SMALL-FIXES** Log the version at boot; metadata review list answers a
      client cancel with a 500; a canceled scan is logged as ERROR; R4's identity_stale
      gate blocks and author-books-index reconcile failure at boot. Task file:
      `docs/agent-tasks/prod-log-fixes-2026-12/TASK-06-small-log-fixes.md`.
- [ ] **ORGANIZE-OCCUPIED-AND-PATH-OWNER** 9,077 WARN `organizeFile destination occupied
      by a file not proven to be this book's` and 4,604 book-path-owner "moved onto path
      whose lookup key belongs to live book": the same books hit these every scan. List
      them on prod and decide per book (duplicate to dedup, wrong match, stale row).
      Read `file-placement` notes before moving any file.
- [ ] **RELEASE-CHANGELOG-UPDATE** The release job cannot update `CHANGELOG.md` (R2, R3
      and R4): the notes were collected by hand (PR #5393). Make `scriv collect` run in
      the release job and land its commit.
