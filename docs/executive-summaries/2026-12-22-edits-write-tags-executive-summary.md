<!-- file: docs/executive-summaries/2026-12-22-edits-write-tags-executive-summary.md -->
<!-- guid: 71104c50-c66a-4a41-93fa-084b0c392272 -->

# Edits reach the audio files, and only the right ones

## Executive summary

- Editing a book made of several files now updates every one of its files. Before, none of
  them changed.
- Bulk edits now update the audio files too.
- Books that share a folder no longer overwrite each other's tags.

## Edits that never reached the files

**What it was** — For a book split into several files, saving a new title changed the library
but not the audio files. Changes to the series, language, description, ISBN or ASIN never
reached the files of any book. Bulk edits never reached them at all.

**Why it mattered** — Other players read the files, not our library, so they kept showing the
old details. A later scan could also bring the old details back.

**What changed** — Saving an edit now writes all of the book's details into each of its files,
and says so if a file could not be written. Bulk edits do it in a background job. Correcting
only where a book is stored still leaves the audio files untouched.

## Books overwriting each other's files

**What it was** — When two books' files sat in one folder, saving one book could put its title
and author on the other book's files as well. The two could go back and forth on every save.

**Why it mattered** — Files silently got the wrong book's details.

**What changed** — A book now writes only to files that are recorded as its own. Files that
already hold the wrong details are not rewritten by this change; they are corrected the next
time their own book is saved.
