- [ ] **SCAN-FAST-THEN-FOLLOWUP** (owner, 2026-12-16) Split library scans in two.
      The scan job does only a fast file walk, compares it against the paths
      and imports the library already knows, puts every new or changed file in
      a pending holding area, and exits. All follow-up work (tag reads,
      metadata, dedup, organize) runs in separate jobs started when the fast
      scan finishes, so nothing else waits on a long scan.
  - [ ] Pending files are visible in the library right away with what the walk
        knows (file name, title guess, size, folder), marked pending until the
        deep scan fills them in.
  - [ ] Lock only the files being processed, not the library, so other jobs
        keep running around them.
- [ ] **SCAN-PROGRESS-ESTIMATE** (owner, 2026-12-16) Make the "items left"
      estimate a plain count: total files in the directory minus files the
      library already knows = files left to process; progress is processed /
      that number. Count the walk first, then report against it.
- [ ] **BELL-CANCEL-FEEDBACK** (owner, 2026-12-16) Cancelling a job from the
      bell drop-down looks like it does nothing. Show a notification saying
      whether the cancel succeeded or failed, and update the job's row in the
      drop-down.
