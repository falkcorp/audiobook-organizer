<!-- file: docs/executive-summaries/2026-12-30-renamed-files-shared-by-entries-executive-summary.md -->
<!-- guid: 3ceb9fb9-b825-4132-93ec-72b14c9eaf6f -->

# Renaming a book's file no longer leaves its other entry with nothing to play

## Executive summary

- Two entries in the library can use the same audio file, for example a book and the import it came
  from. When the app renamed the file for one of them, the other still looked for the old name.
- That entry then had nothing to play, and nothing marked it as missing. No audio was lost: the file
  was there under its new name.
- Every entry that uses a renamed file now follows it, including entries in the trash.
- If the app cannot tell who else uses a file, it does not rename it.
- Entries that were already left behind are not repaired by this change.

## How it was found

It showed up in a test on a copy of the library, while checking another fix.
