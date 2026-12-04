<!-- file: docs/executive-summaries/2026-12-03-scan-split-folder-freeze-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 5dc727ce-6401-4931-ad5b-2c7f9daf4387 -->
<!-- last-edited: 2026-12-03 -->

# Library scans no longer get stuck on folders of split books

**Date:** 3 December 2026. One pull request. The merge commit is added when it
merges.

## Executive Summary

- Some audiobooks were imported as many small books: one book per chapter
  file, or a main book plus a few loose chapters beside it. About 3,500 books
  in the library are like this. A separate repair, planned for later, will
  merge them back into whole books.
- The scanner's new rules for grouping a folder's chapter files (2 December)
  now see such a folder as one book. The scanner also refuses to build a new
  book over files that other books already own, which is correct. But it then
  skipped the folder entirely, including the books that do own the files.
- That left those books stuck. A book marked "re-read me" (organizing a book
  does this, and so does the Force Rescan button) stayed marked on every scan.
  Its changed tags were never read, and Force Rescan reported success while
  doing nothing. The same could already happen to folders of numbered files
  with no tags, which the scanner has grouped this way since June.
- Now, when the scanner's grouping disagrees with the books the library
  already has, each existing book is scanned on its own, exactly as it would
  be without the new grouping. Re-read flags clear, and changed tags are read
  again.
- The scanner merges nothing, moves nothing, and deletes no file records while
  doing this. A brand-new file that lands in such a folder is not turned into
  yet another small book. It waits until the folder belongs to one book again
  (after the repair), then joins that book automatically.
- Each affected folder is noted in the scan log, with the books involved, as
  a candidate for the split-book repair. The scan summary gives the totals.

## Still open

- A few other shapes can still get stuck the same way: a folder that is part
  of a larger book, and an optional sibling-folder grouping that is switched
  off by default. Both are on the TODO list.
