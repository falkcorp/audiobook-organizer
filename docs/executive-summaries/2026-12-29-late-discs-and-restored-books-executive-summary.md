<!-- file: docs/executive-summaries/2026-12-29-late-discs-and-restored-books-executive-summary.md -->
<!-- guid: c9d34c30-da75-472d-94a5-b3c30f1d9d39 -->

# Late discs join their book, and restored books show up again

## Executive summary

- When the first disc of a book arrives after a later one, the library copy now gets it, in the
  right place. Before, the app held those files back and the book stayed incomplete.
- Listening positions, bookmarks and chapters move along, so nobody loses their place.
- If anything about the copy looks unusual, the app changes nothing and says why.
- Library copies that were already incomplete get their own repair. It shows every book first and
  changes only the ones you approve.
- A book brought back from the trash shows up in Audiobookshelf again once the app has put it in the
  library. Before, its old link could still open the book it was once merged into.
- All of this was tested on small test libraries. The live library has not been changed.

## Before

**What it was**: The files in a library copy are numbered in playing order. If disc two came first, it
took the numbers that belong to disc one. When disc one arrived later, its names were taken, so the
app left it out.

**Why it mattered**: The book you saw started in the middle, although the app had the missing part.

## What changed

The app now renumbers the files that are already there and then adds the new ones, in one step. If
that step fails, the files go back to their old names. It does not touch a copy whose
files were changed by hand, and it does not guess when it cannot measure how long the new files are
while somebody is listening to the book.
