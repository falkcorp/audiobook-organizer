<!-- file: docs/executive-summaries/2026-12-29-retired-books-left-alone-executive-summary.md -->
<!-- guid: 33bb4585-d3d4-4228-81f4-53d9d9e16c7e -->

# Books You Put Away Stay As They Were

## Executive summary

- When you trash a book, or merge a duplicate into the copy you keep, the old
  entry stays in the library's records so it can be restored.
- Background jobs could still change those entries: fill in details, change a
  title or author, add a cover. A restored book could come back different from
  the one you put away.
- Background jobs now leave them alone, even if you put the book away while a
  long job is already running.
- An automatic check in the code stops a future job from bringing the problem
  back.

## One case that could have hidden a book

The job that merges duplicate entries chooses which copy to keep at the start of
its run. If you trashed that copy while the job was running, the job could put
the duplicate in the trash as well, so neither copy showed in the library. It
now keeps the duplicate and reports a problem. We found this by reading the
code; we have not seen it happen to a real book.

## What you may notice

- The metadata review list no longer offers books that were merged into another
  book, so its count can drop. They are still counted, under "outside library view".
- If you apply new details while a scan is busy with a book, and then trash or
  merge that book before the scan ends, the details are not applied. The job
  tells you why.

## What did not change

Undo, restore, merging and your own edits still work on books you put away.
Nothing already in the library was changed by this work.
