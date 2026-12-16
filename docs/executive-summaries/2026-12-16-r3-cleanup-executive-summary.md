<!-- file: docs/executive-summaries/2026-12-16-r3-cleanup-executive-summary.md -->
<!-- guid: 27bac93d-cbb5-43ac-9185-4740556b7ffa -->

# R3 is live: the move onto the platform core is cleaned up

**Date:** 16 December 2026. R3 is the third and last stage of the move onto
the shared platform core. It shipped as v0.234.0 and went to production as
v0.234.1 on the morning of 16 December, after a rehearsal on a copy of
production passed.

## Executive Summary

- **The one-time conversion code is gone.** The R2 release (v0.233.0)
  converted every server's data to the new layout. R3 deletes the code that
  did it, about 70,000 lines, and puts an "upgrade floor" in its place: the
  server only starts on data that went through v0.233.0. Older data is refused
  before anything is written, with a message saying to install v0.233.0
  first. Production had finished every conversion step and started normally.
- **Old files are cleaned up on first start.** The old search index directory
  is deleted. The old settings key file (`.encryption_key`) is deleted too,
  but only once the secrets have been exported to the new keyring. Until then
  it stays, so nothing can be locked out. On production it is still there,
  waiting for that export.
- **Two do-nothing start-up options are removed** (`--db-type` and
  `--enable-sqlite3-i-know-the-risks`). A script that still passes one stops
  with "unknown flag".
- **The server's start-up order is written out plainly** instead of being
  worked out at every start by a small home-made registry (see the R3-05
  summary of the same day).
- Nothing changed for people using the library, the web app or the phone
  apps. Page addresses did not change in R3: the new interface shell, with its
  new `/books/...` addresses, ships in R4.

## Two fixes that rode along in v0.234.1

- Looking up a book's Audible id now matches on the title parsed from the
  book itself, so fewer books get the wrong Audible match.
- Book descriptions from Audible no longer carry store leftovers (sale
  banners and similar text) into the description.

## What is left

- R4: the new interface shell, the second half of the start-up order cleanup,
  and the removal of the unused "child mode" for operations. It is rehearsed on
  a copy of production before it ships, like R3 was.
- The owner exports the secrets keyring once (`secrets export-keyring`); the
  next start then deletes the old key file.
- The old storage error that read "at version 71, below its upgrade floor 66"
  (a store past the floor that skipped a required step) now says what is
  actually missing (#5390).
