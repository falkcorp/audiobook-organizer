<!-- file: docs/agent-tasks/save-first-apply/TASK-01-writeback-flag.md -->
<!-- guid: ef70abd7-ad5e-4bbf-ada4-bd9205c3c11b -->

# TASK-01: a real "needs write-back" flag

**Effort:** M · **Closes review findings:** 1, 2

## Goal
`needs_writeback` (metadata_updated_at after last_written_at) must be true exactly when the
database holds tag-relevant metadata the files don't have yet.

## Steps
1. Find every DB write of tag-relevant fields that does NOT come from the files themselves:
   the apply (`metafetch` `ApplyMetadataCandidate*` → its store update), the single-book edit
   (`internal/server/handlers/audiobooks/handler_crud.go` update), batch save
   (`internal/server/batch_save_op.go`), undo-last-apply, merge field carry-over. Stamp
   `MetadataUpdatedAt = now` in each. Prefer one helper in `internal/books/store`
   (e.g. `MarkMetadataUpdated(id, t)`) using `ModifyBookPreservingUpdatedAt`.
   Do NOT stamp it from the scanner or tag backfill (those values come from the tags).
   Tag-relevant = the fields `WriteBackMetadataForBook` writes; list them in a comment.
2. `SetLastWrittenAt`: use `ModifyBookPreservingUpdatedAt`. In
   `service_writeback.go` stamp `LastWrittenAt` after a write-back that finished without error
   even when `writtenCount == 0` (tags already matched). Do not stamp on a protected-path skip
   with no library copy, or on an error.
3. Mock/fake stores: add the method where the interface requires it.

## Acceptance
- Unit test: apply → `needs_writeback` yes; write-back → no; write-back with 0 changed files →
  no; scan that updates fields from tags → unchanged.
- Unit test: `SetLastWrittenAt` does not change `UpdatedAt`.
- No existing test regresses in `internal/metafetch`, `internal/books/store`, `internal/server`.

## File ownership
`internal/books/store/*` (new helper file), `internal/metafetch/service_writeback.go`,
the apply's store-write site, `handler_crud.go`, `batch_save_op.go`.
