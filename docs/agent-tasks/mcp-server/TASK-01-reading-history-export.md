<!-- file: docs/agent-tasks/mcp-server/TASK-01-reading-history-export.md -->
<!-- guid: c452d8f2-0cf2-4287-8829-ac701b969ef1 -->

# TASK-01: download your reading history

**Model:** Sonnet · **Effort:** S/M · **Topic:** `reading-history-export` · Start with [README.md](README.md).

## What exists (verify)

- `ReadingHandler.ListByStatus` (`internal/server/handlers/reading.go`, `GET /api/v1/me/:status`):
  paged state rows with book ids only. Leave its answer as it is.
- `ListUserBookStatesByStatus` (`internal/books/store/pebble_store_playback.go`): returns the
  readable rows **and** an `*UnreadableMembersError`. Partial is not failure.
- `UserBookState.FinishedAt` is nil for books finished before 2026-09-13. `LastActivityAt` is
  **not** a finish date.
- Books read but not in the library: `MasterListStore.ListElsewhere(userID)`
  (`internal/books/store/master_list_elsewhere.go`). An empty user id lists everyone's: never
  pass one.

## Build

1. A function `ReadingHistory(ctx, userID, filter)` in a new package `internal/readinghistory`
   (add it to the layer table in `internal/arch`). TASK-06 calls it too. Filter: statuses
   (default finished), finished from/to, include elsewhere (default true). Row: book id, title,
   authors, series and number, narrators, length, ASIN, ISBN, status, `finished_at`,
   `last_activity_at`, percent, source (`library` or `elsewhere`). Result also carries the
   total, how many have no finish date, and how many states could not be read.
2. Load books in batches (`GetBooksByIDs`), with authors, series and narrators in bulk. No
   per-book store walk in a plain loop (CLAUDE.md "Concurrency").
3. **Leave out books hidden from the caller** (`audiobooks.HiddenFrom`; an error is a 500, never
   the full list). A state whose book is gone or merged away is counted as `missing_book`, not
   dropped silently.
4. If one work has two finished versions in a version group, list it once, with the earliest
   finish date.
5. Route `GET /api/v1/me/reading-history?status=&from=&to=&format=json|csv`, `library.view`.
   `/me/:status` is registered already; check gin accepts the static route beside it. Add the
   manifest row in `internal/server/legacy_manifest.go`. CSV: UTF-8 with a header row, dates as
   `YYYY-MM-DD`, attachment filename, and a leading `'` on any cell starting with `= + - @` so a
   spreadsheet does not run it.
6. Web: a "Download reading history" menu item (CSV, JSON) on the Library page while its search
   is `read_status:finished`, and one in the account menu.

## Tests

Two users see only their own rows; a hidden book is absent; an undated finish gives an empty
`finished_at` and is counted; an unreadable state still answers 200 with the count; a formula
title is escaped; elsewhere rows only for the caller. Seed the route in
`internal/server/hidden_books_sweep_test.go`. Run
`go test ./internal/readinghistory/... ./internal/server/... -run 'ReadingHistory|Hidden|Manifest' -race`.

## Done when

Tests pass, `make ci` is green, changelog fragment added, HANDOFF row ticked.
