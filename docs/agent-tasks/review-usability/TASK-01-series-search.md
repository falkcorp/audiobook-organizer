<!-- file: docs/agent-tasks/review-usability/TASK-01-series-search.md -->
<!-- guid: 1ff2e775-13c4-4a6c-866f-ed4defc9f529 -->

# TASK-01: Search once for a whole series, assign the volumes

**Model:** Opus · **Priority:** P1 (tier 1, metadata) · **Effort:** L · **Topic:** `series-search`

Read [the plan](../../plans/2026-12-21-review-and-library-usability.md) §4.1 item 8 first.

## The problem

Owner screenshot, 2026-12-21: Review > Metadata, eight *Shadow Slave* volumes, every one
"No candidates cached", narrator "not specified". Each book fails the same way because
its tags ask the providers the same wrong question. Today the reviewer has to open the
manual search eight times and type the series eight times, then pick the right volume
each time. A series should be one search and one screen of assignments.

## What exists (verify before building)

- Browse search: `POST /api/v1/audiobooks/:id/search-metadata` with `browse: true`
  (`internal/server/handlers/metadata/browse.go`, `browseSearch`). An author alone lists
  that author's books: local author catalog first, then the live Audible listing
  (`catalog.LiveAuthorListing`). Results go through a 60 s list cache, never into the
  persistent candidate cache.
- Web: `api.searchMetadataForBook(bookId, title, author, …)`; the candidates card's
  "Search again" (`web/src/components/review/spine/CandidatesCard.tsx`) is the browse UI
  for one book; `MetadataSearchDialog` applies one pick to one book.
- Series fields on candidates: `series`, `series_position` (`MetadataCandidate`).
- Per-book apply with an owner pin: the row Apply path (`batch-apply-cached` with a row
  pin, see memory note "Bulk apply job" and PR #5546). A manual pick is an owner pick
  (`OwnerReviewed`), which may replace a junk main author (PR #5448).

## Build

1. **Selection entry point.** On the Metadata lane, when 2+ selected books share a series
   name (or the reviewer picks "Search as a series…" from the bulk bar), open a
   **Series search** dialog seeded with the series name and the most common author
   across the selection (editable).
2. **One search.** Run one browse search (author + series as title). Keep only results
   whose `series` matches the typed series, compared through the existing
   `catalog.SeriesKey` (`internal/catalog/normalize.go`; expose it or mirror it exactly
   in the web, with a test that pins the two together). Don't write another normaliser.
3. **Proposed assignment.** For each selected book, propose the result whose
   `series_position` equals the book's volume number. Volume number from, in order:
   the book's own `series_position`; a number in its title ("Volume 7", "Vol. 7",
   "Book 7", "#7", "7 -"); nothing. Show a two-column table: book (title, runtime) ↔
   proposed result (title, position, runtime, ASIN), with a per-row dropdown of every
   result to override, and "leave unchanged".
4. **Guards (adversarial review, owner rule 2026-12-16).**
   - Two books proposed the same result: flag both rows, apply neither until resolved
     (likely a duplicate or a split book).
   - Runtime off by more than 20% (same threshold as the dupes runtime gate, PR #5511):
     warn on the row; whole multiples say "this file may hold several volumes".
   - A book already carrying an ASIN different from the proposal: show the existing
     ASIN conflict refusal text, don't override silently.
   - Fractional positions (0.5, 1.5 novellas) only match exactly.
5. **Apply.** One background job for the confirmed rows, using the existing per-book
   row-pin apply so each book is its own item with its own outcome, undo and
   write-back. No new apply path.

## Tests

- Go: none needed if no server change; if you add a series filter param to browse
  search, table-test it.
- Vitest: volume-number parsing table ("Shadow Slave Volume 7 The Tomb of Ariel" → 7,
  "Book 2: Demon of Change" → 2, "Novella 0.5" → 0.5, no number → none); duplicate
  proposal blocks apply; runtime warning; override dropdown.

## Done when

The eight *Shadow Slave* volumes can be matched from one dialog with one search and
one Apply, each landing as its own book in the apply job's outcome list.
