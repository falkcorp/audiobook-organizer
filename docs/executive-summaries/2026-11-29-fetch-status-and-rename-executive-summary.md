<!-- file: docs/executive-summaries/2026-11-29-fetch-status-and-rename-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: c62a2cfa-c2c1-43d7-8ad7-1cd2c49fdd15 -->
<!-- last-edited: 2026-11-29 -->

# A fetch now records that it filled a book, and a rename keeps the old matches

**Date:** 29 November 2026. One pull request: the fix branch for metadata fetch status (the number and merge commit are added when it merges).

## Executive Summary

- When the app looked a book up online and filled in its blank details (description, narrator, publisher and so on), it did not note that anywhere. The book stayed "unmatched" in every count and in every scheduled lookup, so it was searched for again on every run, spending the limited daily quota of the online providers on books that were already filled.
- A fetch now records a new status, "filled by a fetch". It is a different label from "matched": the app filled the details but nobody has verified that the match is the right book, and every place that trusts a verified match still ignores it.
- Only the places that decide whether to ask again treat the new status like a finished lookup. The search filter has its own entry for it, and "matched" does not include it.
- Renaming a book used to throw away the matches found for its old name whenever the new name found nothing. The old matches are now kept, clearly marked out of date, so they can still be reviewed. They are never applied on their own and never presented as an answer to the new name.
- A repair step (the "Fix the status of books a fetch filled" fixer) was added for the books filled before this change. It starts with a dry run that lists each book and the evidence behind it, holds back any book where it cannot tell a plain fetch from an automatic apply, and changes only the status when run for real. It can be undone book by book. It has not been run on any library.

## A fetch records that it filled a book

**What it was.** Filling a book's blank details left its review status empty, the same as a book nobody had looked at.

**Why it mattered.** The panel counts showed thousands of books as unmatched that were not, and the scheduled lookups kept re-asking the same providers. Nothing was lost, but provider quota and run time were wasted, and the counts could not be trusted.

**The fix.** The fetch writes the status in the same step as the details, so undoing the fetch also puts the earlier status back. A status someone set by hand is never overwritten, and if a person applies a match while the search is running, the person's choice wins.

## A rename keeps the old matches

**What it was.** After a rename, the lookup for the new name replaced the stored matches even when it found none, so the earlier matches disappeared without a trace.

**Why it mattered.** The matches were the only record of what had been found for that book, and the repair tools that rebuild them depend on them. Losing them silently meant re-doing the lookups, or never finding the book again if the providers no longer returned it.

**The fix.** Matches for a name the book no longer has are kept but marked out of date. A real answer for the new name, or a rename back to the old one, replaces or clears them. Repeated lookups no longer re-ask the providers when they have just answered "nothing" for the new name.
