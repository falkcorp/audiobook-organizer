<!-- file: docs/executive-summaries/2026-12-03-library-scan-and-import-fixes-executive-summary.md -->
<!-- version: 1.0.0 -->
<!-- guid: 69904996-26a8-4aed-beae-b1c6e745457d -->
<!-- last-edited: 2026-12-03 -->

# The library scan no longer makes duplicate or half-finished books

**Date:** 3 December 2026. Five pull requests that changed behavior (the
scan's reach, the folder grouping, the half-download guard, the importer's
book state and the date added), plus one test-timing change that does not
affect users. Merge commits are added when this file is combined into the
monthly summary.

## Executive Summary

- The scheduled library scan was creating books that should not exist. It made
  about 330 books, and about 226 library copies of them, out of files from
  downloads that were not finished yet. Many had no length or could not be
  played. The scan now checks the download client first and leaves anything
  from an unfinished download alone, and the automatic organize step that
  follows a scan no longer copies a book whose audio it cannot confirm reads.
  If the download client cannot be reached, the scan does not stop. It waits
  until a file has been untouched for ten minutes before reading it.
- The nightly scan was walking far more than it should have: 8,702 folders,
  when only two import locations are switched on. Each organize run marks the
  folders it touched to be looked at again, and that list grew until it
  reached the download client's own work-in-progress folders. A folder now
  joins the scan only if it is inside a switched-on import location, the
  library folder or the iTunes folder. Anything that merely points into
  somewhere else through a shortcut is left out.
- One audiobook could be split into many books, one per file, when its files
  were named in certain ways (for example "Part 1, Chapter 01" and
  "Part 2, Chapter 01", or files with impossible lengths). The scan now
  recognizes five of these layouts and keeps the folder as one book, with
  safeguards so a folder that really holds several books stays separate.
  Folders that were already split are not rejoined by this change, and a
  rescan of them does no further damage.
- A book brought in by the "import this file" action had no state at all.
  The AudioBooth app lists only organized books and the library's state
  filters could not place it, so the book was invisible there. Ten such books
  exist today. New imports now start as "imported", and a new repair fixes
  the ten.
- The "import this file" action can now be left to follow the
  automatic-organize setting when the caller does not say whether to organize.
  The web page always says, so it behaves as before. Anything else that
  never said will now organize when the setting is on, which is the default.
- Organized copies keep the date the original book arrived, so a batch of old
  books no longer takes over AudioBooth's "Recently Added" shelf. The
  library's "Date added" sort and filter, smart playlists and the search index
  use the same date. This was covered in more detail in the 2 December
  summary and is finished by the repair noted below.
- Nothing in this work deletes or moves audio files. The repairs below show a
  preview first and can be undone.

## What the owner still needs to do

1. **Date added repair.** Before deploying, run the check that tells whether
   the server's own settings would stop "Recently Added" from using its fast
   index. Then run the repair preview, apply the first sample of rows, look at
   them, and only then apply the rest. Do not apply the rest until going back
   to the previous version is ruled out, because the previous version would
   lose the dates the repair sets. Rows matched only by the weaker
   "same version group" link need a person to look at them.
2. **Book state repair.** Run the preview for the repair that gives
   state-less imported books a state, apply a small sample, then the rest.
   The preview writes nothing.
3. **Re-enable scans.** If scheduled scanning was paused while this was being
   investigated, turn it back on after the deploy and watch the first run.
   Its log says how many folders were left out and how many files from
   unfinished downloads were skipped. Books the scan made from unfinished
   downloads before this change are still there; a person decides what to do
   with them.
4. **Paused or stuck downloads.** A download that is paused or in error has
   its files left out of every scan until it finishes or is removed from the
   download client. The scan warns about these.
5. **Old split folders.** Folders already split into one book per file stay
   as they are and need the existing repair tools.
6. **Still open.** One unused automatic-organize setting that is passed
   around but never acted on was not touched by this work and remains a
   tracked to-do item.

## Known limits

- A download that has stalled for more than ten minutes while the download
  client is unreachable can still be scanned.
- Some uncommon folder layouts can still be grouped wrongly: untagged
  separate books named "X Part 1" and so on will merge, and so will a
  collection of short works with a leading number.
- A book held back for unreadable audio is not released until a later scan
  reads a changed file or the duration backfill measures it.
