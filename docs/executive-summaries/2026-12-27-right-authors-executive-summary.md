<!-- file: docs/executive-summaries/2026-12-27-right-authors-executive-summary.md -->
<!-- guid: 87a31812-eb6a-44a1-b0b4-78e6d053a6f2 -->

# Books show the right author

## Executive summary

- 1,197 books had their author corrected, and every change can be undone.
- Lists of an author's books load the fast way again after every start.
- The repair keeps the current main author first when only file tags disagree about co-authors.

## Wrong and joined authors

**What it was** — Some books listed two or more people as one author, had the narrator or a
translator as the author, or pointed to an author who had been deleted.

**Why it mattered** — Such a book is missing from its real author's page, and fake authors fill
the author list.

**The fix** — Two repairs now read what Audible and the files say about each book, and change only
what that supports. On December 27 they split joined names on 706 books, corrected the main author
on 412, gave 77 books a living author again and removed junk authors from 2. Rows that looked wrong
in a check before the run were left out.

## Slow author lists

**What it was** — One disagreement anywhere in the library made the app distrust its own list of
who wrote what, so it searched the whole library each time.

**The fix** — The app now remembers the few books that disagree and trusts the list for the rest.

## What is left

About 480 books still have a joined author name, and 121 that point to a deleted author need a
person to decide. Two Doctor Who books still show their narrator as the author.
