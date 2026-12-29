### Fixed

#### Background jobs leave retired books alone

A book in the trash, or merged into another book, is no longer changed by jobs nobody asked to change it: metadata and duration backfills, intro transcription, title, author, series and "date added" fixers, cover fills and co-author credits from scans. The check is made on the stored row while the book is locked, so a book retired in the middle of a long run is safe too. The shared helpers are `database.ModifyLiveBook`, `database.ModifyLiveBookAuthors` and `repairs.Writer.ModifyLive`. A new test (`TestRawBookWrites_AreAllReviewed`) fails for any other book write that is not on a reviewed list with its reason. Undo, restore, merges, moved files and a person's own edits still reach retired books, on purpose.

#### Merging duplicates never trashes the last visible copy

"Merge duplicates without a version group" picks the copy to keep from a list read at the start. If that copy was trashed or merged away during the run, its duplicate was trashed into it, leaving no visible copy. That duplicate is now reported as an error and kept.

#### Merged books leave the metadata review list

A merged book that still carried its primary flag was offered for review although an apply refuses it. It is now counted under "outside library view". A restored book no longer reads as "retired" in its identification state, and a change queued behind a scan is refused if its book was trashed or merged while it waited.
