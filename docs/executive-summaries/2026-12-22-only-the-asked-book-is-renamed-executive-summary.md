<!-- file: docs/executive-summaries/2026-12-22-only-the-asked-book-is-renamed-executive-summary.md -->
<!-- guid: d72800f0-04e9-4e25-875a-219d19f97b1c -->

# Working on one book no longer renames another

## Executive summary

- Organizing a book, or applying new details to it, now renames only that book's own files.
- Before, a book kept in a protected folder (an import or iTunes folder) could have its library
  copy renamed instead, even when that copy held a different book's audio.
- New details are still written into the library copy's files. Only the renaming stopped, so a
  copy with the wrong audio still needs to be replaced before new details are applied.
- Copies that were already renamed this way are not changed back.

## Before

**What it was** - The app keeps files in protected folders where they are and works on the
library copy of the book. It picked that copy by how the two books are linked, without knowing
whether the copy's files really held the same audio.

**Why it mattered** - Some library copies play another book. Renaming their files after the
requested book hides the mistake and makes the right audio harder to find.

## What changed

The app leaves the other copy's files where they are and says which book to organize instead.
To rename a library copy, organize that copy itself.
