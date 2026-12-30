<!-- file: docs/executive-summaries/2026-12-30-restore-before-a-run-executive-summary.md -->
<!-- guid: 2fa505fa-e481-4856-a3cf-31da7fcfb3f9 -->

# Going back to before a bad run also puts the files back

## Executive summary

- When a big job goes wrong, the app offers to go back to just before it started. That restored the
  database, but in several cases it left moved audio files where the job had put them.
- The library would then have pointed at files that were no longer there. Nobody had used the
  offer yet, so no book was affected.
- The app now compares the library before and after the job, file by file, and moves every file back
  first. If one cannot go back, all of them stay put and nothing is restored.
- The offer now survives app updates. Before, the next update silently ended it.
- The preview says how many files move back, which ones are gone, and which other jobs' work is lost.

## Before

**What it was**: The app moved files back from a job's own list of changes. Some jobs kept that list
under a different name, some kept none, and files moved by later jobs were not looked at.

**Why it mattered**: A restore is what you reach for when something has already gone wrong. It
must not make things worse.

## What changed

The app no longer relies on those lists. It opens the saved copy of the database next to
the current one, finds every file whose place differs, checks the disk, and moves the files back
without ever overwriting or deleting one. No other job can write to the library while it does that.
