<!-- file: docs/executive-summaries/2026-12-24-safe-scans-executive-summary.md -->
<!-- guid: 8e9fff69-cd15-4ebe-a198-7a4d0c39e1cb -->

## Executive summary
# Scans no longer move books already in place


- A library scan no longer renames books that are already in their place.
- A file is no longer moved when the library has no record of it for that book.
- A large backlog can now be tried on a few folders first.

## Scans that moved books

**What it was** — With automatic organizing on, every scanned folder was also tidied up. On
December 21 a scan renamed about 200 books already in the library. A third of those renames only
changed a number at the end of the file name, and some were changed back later the same day.

**Why it mattered** — For 25 books, the library's note of where the audio is already pointed at
another file. Moving the book's own file made the two harder to match up again.

**The fix** — A scan adds and places new books only. Any other move is refused when the library's
record does not name the file, and a file that already has a numbered name keeps it.

## One folder that started everything

**What it was** — Scanning or retrying a single folder went on to every other folder waiting to be
read, more than 20,000 of them.

**Why it mattered** — Nobody could check the result on a few books before the rest followed.

**The fix** — One folder's scan now stops after that folder, and the full scan accepts a limit.
