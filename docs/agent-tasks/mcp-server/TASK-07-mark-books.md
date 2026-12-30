<!-- file: docs/agent-tasks/mcp-server/TASK-07-mark-books.md -->
<!-- guid: 5c5876d7-df9c-40d3-a8bb-d937650478c2 -->

# TASK-07: mark books read or unread

**Model:** Sonnet · **Effort:** M · **Topic:** `mcp-mark-books` · Start with [README.md](README.md).

## What exists (verify)

- `readstatus.SetManualStatus` sets the status and `LastActivityAt = now`. It does not check that
  the book exists or that the caller may see it.
- `stampFinishedAt` (`pebble_store_playback.go`): a book that **becomes** finished takes the
  caller's date, else now. A book that is **already** finished keeps its old date whatever is
  sent, so a wrong or missing date cannot be corrected today.

## Build

1. `readstatus.SetManualStatusAt(store, user, book, status, finishedOn *time.Time)`, under the
   same per-user book lock. With a date, `LastActivityAt` is that date only when the book has no
   later activity. `SetManualStatus` calls it with nil.
2. Correcting the date of an already finished book: add an explicit store option for it. Do not
   weaken `stampFinishedAt`, which protects the date from ordinary writers; its comment lists
   the callers that rely on it.
3. Refuse a future date. A date without a time means noon UTC, so no time zone moves the day.
   "Summer 2024" is the AI's job to turn into a date; the answer repeats the date used.
4. Tool `mark_books`: `books` (1 to 50, id or title), `status` (`read`, `unread`, `reading`,
   `abandoned`, or `automatic` to drop the manual mark), `finished_on` optional. Group Mine,
   permission `library.view`. Resolve **all** books first; if any is missing or has several
   matches, write nothing and say which.
5. The answer lists before and after per book, which is what undo needs. "Unread" does not erase
   the listening position; say so in the tool's description.
6. The web status route accepts an optional `finished_on`, and the book page gets a date field
   beside "Mark as finished".

## Tests

Date kept, defaulted, corrected, future refused; one bad title in ten writes none; another
user's state is untouched; a hidden book reads as not found; the Audiobookshelf progress answer
shows the new state. Race test with a concurrent progress sync.
