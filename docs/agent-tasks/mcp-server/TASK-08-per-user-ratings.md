<!-- file: docs/agent-tasks/mcp-server/TASK-08-per-user-ratings.md -->
<!-- guid: dfb0cc74-88f3-41e9-a1ed-3e9662233efc -->

# TASK-08: ratings per person, and the rating tool

**Model:** Opus · **Effort:** L · **Topic:** `per-user-ratings` · Start with [README.md](README.md). Two PRs: storage, then web and tool.

## As built

It differs from the steps below in four places:

- The rating is `UserBookState.Rating`, not a new `urating:` family. Merges, their undo, account
  merges, purges and deletes already carry that row, so they carry the rating. No store level
  change. An older binary drops the ratings of rows it rewrites.
- Taking a rating back leaves an empty dated one, so an older rating cannot return in a merge.
- The book's JSON no longer has `user_rating_*`. The web app reads `GET /audiobooks/:id/rating`,
  so no cached list can carry one person's rating to another.
- There is no fallback for the owner's reads. The repair `maintenance.owner-ratings` copies the
  old values; until it has run, nobody sees them.

## The gap

`Book.UserRatingOverall/Story/Performance/Notes` is one set of values per book, shared by
everyone, and `PATCH /audiobooks/:id/rating` needs `library.edit_metadata`. With two people the
last one wins, and a viewer cannot rate.

## PR 1: storage and routes

1. New key family `urating:<user>:<book>` (JSON: overall, story, performance, notes, rated at,
   updated at). Register it in `keyfamilies.go`. Same scale and validation as today.
2. `GET` and `PATCH /audiobooks/:id/rating` act on the caller's own rating, need `library.view`,
   and refuse a hidden book. The book's JSON keeps the `user_rating_*` names, filled from the
   caller's rating, so the web app and exports keep working. Response caches must not carry one
   person's rating to another: check the list cache key.
3. **Everything that carries a person's state must carry the rating.** Follow `ubs:` through
   `internal/merge` (merge, undo, restore), `internal/undo/user_content_follow.go`,
   `user_merge.go`, account removal, purge guards and backup tests. When both books are rated,
   the newer rating wins. `internal/metafetch/service_apply.go`,
   `organizer/organized_copy_work_fields.go` and `chapter_groups_blockers.go` also read the old
   fields.
4. Search and sort by the caller's rating: `search/field_routing.go` and `filter_compiled.go`
   treat it as a book field today. Make it per-user, like `read_status`.
5. **Existing values** belong to the owner (decision D3): a previewable maintenance job copies
   them to the owner's account, never overwriting a newer one, and leaves the old fields as they
   are. Put it in `fixgroups`' `NotFixers` with the reason. Until it has run, the owner's reads
   fall back to the old fields; nobody else's do.
6. **Store level:** a new family with a fallback read should not need one. Confirm against the
   migration rules. If it does raise the level, leave the PR unmerged and say it needs a
   rehearsal.

## PR 2: web and tool

- The book page's rating is "Your rating", shown to viewers too.
- Tool `rate_books`: 1 to 50 books, `overall`, `story`, `performance`, `notes`, or `clear`. Group
  Mine, `library.view`. All-or-nothing like `mark_books`. The answer holds the old values.
- `get_book`, `find_books` and `my_reading` return the caller's rating.

## Tests

Two users, one book, two ratings; viewer may rate; merge, undo and account merge keep them;
cache isolation; the copy job twice changes nothing; search by rating per user.
