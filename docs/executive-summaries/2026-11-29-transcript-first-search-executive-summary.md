<!-- file: docs/executive-summaries/2026-11-29-transcript-first-search-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: 4d1f8a62-93be-4c07-8a15-6b2e0c7d9f31 -->
<!-- last-edited: 2026-11-29 -->

# Books with a spoken title are now looked up by it first

**Date:** 29 November 2026. One pull request: the transcript-first metadata search. The merge commit is added when it merges.

## Executive Summary

- Many audiobooks begin with a spoken announcement of their title and author.
  The system already writes that announcement down, but it only used it when
  the book's stored title was missing. Books with a poor stored title were
  looked up by that poor title and often found nothing.
- The lookup now starts with the spoken title when it is trustworthy. If that
  finds nothing useful, it tries the stored title, then the folder name, then
  the first file's name. Each name's answer is added to what the earlier
  names found; a later name never throws an earlier find away. (The monthly
  refresh of the book's first question still replaces old suggestions, as it
  did before, and then the other names are tried again.)
- If Audible or Audnexus fails on one of the later names, the lookup stops
  there, asks nothing of Open Library or Google, and tries that name again on
  the next run. A failure is never recorded as "nothing found". A failure on
  the first name keeps the retry schedule it already had.
- The two free-to-ask stores (Audible and Audnexus) are always tried on every
  one of those names before the slower, rationed ones. Open Library and Google
  Books are asked once per book, after all the names have been tried, so the
  daily Google allowance is no longer spent on a book whose spoken title was
  never tried on Audible. This should shrink the pile of books waiting for
  Google, because many of them will now be answered by Audible.
- Each suggestion in the review screen now says which name found it. If the
  spoken title names a different book than the stored title, the suggestion is
  marked "Transcript disagrees with title" and is never applied without a
  person looking at it.
- Nothing is applied more easily than before. A suggestion found through the
  spoken title is accepted automatically only when the book's own stored title
  agrees with it (or the spoken title confirms it and nothing contradicts it).
- A setting (`metadata_transcript_first_search`) turns the whole behaviour off,
  and the number of books re-checked per scheduled run is capped (200 by
  default, changeable without a restart).
