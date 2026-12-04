<!-- file: docs/executive-summaries/2026-12-03-held-books-recheck-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 3e8f1a64-92c7-4b05-8d1e-5a7c0b2d6f93 -->
<!-- last-edited: 2026-12-03 -->

# Books held back for an unreadable file are tried again, and a Deluge outage no longer lets half-finished downloads in

**Date:** 3 December 2026. One pull request, a follow-up to the partial-download guard deployed on 2 and 3 December. The merge commit is added when it merges.

## Executive Summary

- The guard that keeps half-downloaded books out of the library holds a book
  back when its audio could not be measured. Before this change, one passing
  hiccup while measuring (a busy disk, a slow read) left a perfectly good book
  held until its file changed or someone ran a manual repair. The next scan
  now measures such a book again by itself, at most once every 30 minutes per
  file, and the number of measurements per run stays capped. A file that has
  failed for a settled reason, such as a file that is not audio, stays held.
- A download that finishes after a scan skipped it needed no fix: the scan
  leaves nothing behind for an unfinished download, so the first scan after
  it finishes imports it. This is now covered by a test that follows a
  download from unfinished to finished.
- If the download client cannot be reached during a scan, the scan now uses
  the last list of unfinished downloads it received (up to a day old), so a
  download that stalled for more than ten minutes during the outage is still
  left alone instead of being imported as a book. Without a recent list the
  old ten-minute rule still applies.
- The scan result now shows how many files were left for later and why.
- The nightly organize run and the organize that follows an automatic import
  now apply the same hold-back rule as the scan. Before, the scan held a book
  back and the nightly run copied it into the library anyway. Organizing a
  book you picked yourself is unchanged and is never held back.
- The hold-back rule now applies only to books that are still outside the
  library, which is where a half-finished file could be copied in. A book that
  is already in the library and only needs renaming is no longer held back
  because of a measuring fault.
- The nightly organize run now reports how many books it held back and why,
  next to how many it organized and how many failed. Before, a run that held
  every book looked like a run with nothing to do.
- The rule's per-run limit on measurements could be used up by files whose
  measurement could not run at all (for example when the measuring tool is
  missing), which left every file behind them unmeasured on every run. Those
  attempts no longer count against the limit.

## What is not done yet

- There is no screen listing the individual books being held back and the
  reason for each; only the counts are shown.
- The time of the last re-measurement and the last known download list are
  kept in memory, so a restart forgets them. The limits on attempts still
  apply.
