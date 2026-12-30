<!-- file: docs/agent-tasks/mcp-server/TASK-10-book-edits.md -->
<!-- guid: f6a0788c-8495-44e7-99aa-cc650da505a9 -->

# TASK-10: history says who, and the book edit tools

**Model:** Opus · **Effort:** L · **Topic:** `mcp-book-edits` · Needs TASK-12's switches. Start with [README.md](README.md). Two PRs.

## PR 1: who made the change

`MetadataChangeRecord` (`internal/books/store/store.go`) has no user. Add optional `actor_id`,
`actor_name` and `via` (`web`, `mcp`, `job`), filled from the context by
`RecordBookEditHistory`'s callers and the undo paths. Old rows stay valid. Show it in the book's
history. The name is personal data: only callers with `library.edit_metadata` see it.

Then move the body of `Handler.UpdateAudiobook`
(`internal/server/handlers/audiobooks/handler_crud.go`) into a function: save with warnings, file
write-back, cache clearing. The route's answers must not change.

## PR 2: the tools (group Edits, `library.edit_metadata`)

1. **Preview store:** in memory, per server. Holds user, tool, exact payload, and the book's
   version (its update time plus a hash of the fields shown). One use, 10 minutes, at most 20
   per person. TASK-11 reuses it.
2. `preview_book_edit`: one book; title, authors, narrators, series, series number, year,
   language, genre, publisher, description, ISBN, ASIN. An allow-list: `file_path`, `format`,
   state and ids are refused although the update service accepts them. Answer: old and new per
   field, new authors or series that would be created, locked fields, and whether files will be
   written.
3. Several authors: check how the update path treats a credit list. `author_name` alone may
   collapse co-authors; send the list the web edit form sends.
4. `find_metadata` and `preview_metadata_match`: `SearchMetadataForBook`, then a preview of
   `ApplyMetadataCandidate` through the **same** checks as the web apply (candidate pin, scan
   lock, apply gate). A refusal says why. Search costs provider calls: at most 10 a minute per
   person.
5. `apply_book_edit(preview_id)`: re-check the permission, the switch and the book's version. A
   changed book is refused with the difference.
6. `book_history` and `undo_book_edit`: `UndoFieldChange` for a field, `UndoLastApply` for a
   match. A field changed since is refused, never overwritten.
7. Say "saved; the audio files are still being written" on `ErrWriteBackPending`.
8. One book per call, on purpose. Bulk edits are not in this version.

Also here (moved from TASK-12): the profile page's AI section lists the person's last 20 AI edits,
from the edit history's `actor_id` and `via`, each linking to its book.

## Tests

Apply equals preview, field by field; second use, other user, expiry and a changed book are
refused; co-authors survive a title edit; a path in the payload is refused; undo after a later
edit is refused; the actor is recorded for web, MCP and undo; a viewer has none of these tools.
