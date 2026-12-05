<!-- file: docs/executive-summaries/2026-11-29-outcome-ledger-executive-summary.md -->
<!-- version: 0.1.0 -->
<!-- guid: e47b1a93-5c02-4d68-b1f7-9a3d60c8e254 -->
<!-- last-edited: 2026-11-29 -->

# Every book now remembers what went wrong, and the review counts match the Library

**Date:** 29 November 2026. One pull request on the metadata fixes branch. The merge commit is added when it merges.

## Executive Summary

- When the system searched for metadata, applied a match, wrote tags into the
  audio files, embedded a cover, checked the tags afterward or renamed files,
  a failure left no lasting trace on the book. Someone had to dig through logs
  to learn why a book was never updated.
- Each book now keeps a short history of what happened at each of those steps
  and why anything failed. The book page has a new Outcomes tab that shows the
  last failures, and a "Show older" button for the rest. Older entries are
  never thrown away; after 30 days they are packed into a small compressed
  record. A book that has had no failures stores nothing, and a book that
  fails one step every day for a year adds roughly 11 KB.
- One earlier gap is closed: the record that a file's tags had been written was
  never actually saved in the running system, so the files history could not
  show it. It is saved now, and a failed write is saved with its reason.
- Saving a single match with "write back" turned off no longer writes tags to
  the files.
- The review panel's numbers now count the same books the Library counts:
  primary versions only, without trash or quarantined books. Books outside
  that view get their own "outside library view" count that you can click;
  nothing is deleted. Every count in the panel can be clicked and shows
  exactly the books it counts.
- The panel also has new "search failed", "apply failed" and "file write
  failed" counts, and the address bar remembers which count you opened.
- One related count mismatch (books with no candidates) is only half fixed and
  is tracked as a follow-up task.
