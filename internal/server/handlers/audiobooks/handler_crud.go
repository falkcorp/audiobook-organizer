// file: internal/server/handlers/audiobooks/handler_crud.go
// guid: 7f0f10bf-7554-4af5-b2d2-ce0a6af6b46e

// Write-side CRUD + batch endpoints for the audiobooks domain: update
// (full-column replacement with change-history recording + file write-back),
// delete (soft/hard, event publish), batch update, and batch operations.
// Split out of handler.go for readability; one Handler, one New().

package audiobookshandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/batch"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/gin-gonic/gin"
)

// UpdateAudiobook handles PUT /audiobooks/:id. Full-column replacement via the
// update service (which records the change history), writes metadata back to
// the file, enqueues iTunes write-back, and invalidates caches.
func (h *Handler) UpdateAudiobook(c *gin.Context) {
	id := c.Param("id")

	var payload map[string]any
	if err := c.ShouldBindJSON(&payload); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	updatedBook, warnings, err := h.SaveBookEdit(c.Request.Context(), id, payload)
	if err != nil {
		if errors.Is(err, audiobookspkg.ErrInvalidAudiobookUpdate) {
			httputil.RespondWithBadRequest(c, err.Error())
			return
		}
		// A series_id naming a series that no longer exists is the caller's bad
		// input, not a missing audiobook: the store's refusal says "not found"
		// too, so it is matched first (it would otherwise answer 404 for a book
		// that is there).
		if errors.Is(err, database.ErrSeriesNotFound) {
			httputil.RespondWithBadRequest(c, "series_id names a series that does not exist: "+err.Error())
			return
		}
		if strings.Contains(err.Error(), "not found") {
			httputil.RespondWithNotFound(c, "audiobook", id)
			return
		}
		httputil.InternalError(c, "failed to update audiobook", err)
		return
	}

	if len(warnings) == 0 {
		httputil.RespondWithOK(c, h.enrichBook(updatedBook))
		return
	}
	httputil.RespondWithOK(c, bookWithWarnings{book: h.enrichBook(updatedBook), warnings: warnings})
}

// SaveBookEdit saves an edit of one book, writes it to the book's audio files
// and drops the caches it makes stale. The warnings are about an edit that is
// saved but not everywhere it should be. PUT /audiobooks/:id and the AI edit
// tools share it.
func (h *Handler) SaveBookEdit(ctx context.Context, id string, payload map[string]any) (*database.Book, []string, error) {
	started := time.Now()
	updatedBook, warnings, err := h.audiobookUpdater.UpdateAudiobookWithWarnings(ctx, id, payload)
	if err != nil {
		return nil, nil, err
	}

	// Change history for this edit is recorded by the update service
	// (audiobooks.AudiobookService.UpdateAudiobook -> database.RecordBookEditHistory):
	// one "manual" row per changed field, clears included, diffed under the
	// book's write lock. Until 2026-09-30 this handler recorded its own rows
	// for six fields and only for non-empty values, so any other field -- or
	// a clear -- left no history, and a queued metadata apply overwrote it.

	return updatedBook, append(warnings, h.FinishBookEdit(ctx, updatedBook, started)...), nil
}

// FinishBookEdit is what follows a change of a book's row by hand, an edit or
// an undo, made since started: it writes the row to the book's audio files and
// drops the caches it makes stale. The warnings say where the change is not yet.
func (h *Handler) FinishBookEdit(ctx context.Context, updatedBook *database.Book, started time.Time) (warnings []string) {
	id := updatedBook.ID
	// Write the edit to the book's audio files: each of its own files, with
	// every field the row holds. Whether the edit changed anything a tag holds
	// is read off the saved row, not guessed from the payload, so a path-only
	// edit, a rating or a save that changed nothing writes no file.
	//
	// Until 2026-12-22 this handler built its own tag map from five payload
	// fields and wrote it to Book.FilePath, which for a multi-file book is a
	// folder: the write failed and none of the book's files got the edit. An
	// edit of any other field (series, language, description, ISBN, ASIN) was
	// not written at all.
	if updatedBook.FilePath != "" && updatedBook.TagsEditedSince(started) {
		switch {
		case h.isProtectedPath(updatedBook.FilePath):
			slog.Info("skipping write-back for protected path", "updatedBook", logger.SanitizeLogValue(updatedBook.FilePath))
		case h.editWriteBack == nil:
			slog.Warn("no file write-back is wired; the edit stays pending for the nightly write-back", "book_id", logger.SanitizeLogValue(id))
		default:
			if writeErr := h.editWriteBack(ctx, id); writeErr != nil {
				slog.Warn("write-back of an edit not finished", "book_id", logger.SanitizeLogValue(id), "writeErr", logger.SanitizeLogValue(writeErr.Error()))
				// The edit is committed, so this stays a 200; the warning
				// is how the client learns the files do not hold it.
				warnings = append(warnings, writeBackWarning(writeErr))
			}
		}
	}

	// Invalidate caches since book-author and book-series relationships may have changed.
	// Also clear the shared audiobookService's list cache (a no-op unless
	// config.CacheInvalidateOnBookUpdate is on) — the update service owns a
	// separate instance, so its InvalidateListCache() above didn't flush it.
	h.authorsCache.InvalidateAll()
	h.seriesCache.InvalidateAll()
	if h.audiobookService != nil {
		h.audiobookService.InvalidateListCache()
	}
	return warnings
}

// EditWriteBack writes an edited book's metadata into its own audio files. It
// answers ErrWriteBackPending when the write goes on after it returned, and any
// other error when some or all of the files do not hold the edit.
type EditWriteBack func(ctx context.Context, bookID string) error

// ErrWriteBackPending says the files are still being written in the background.
var ErrWriteBackPending = errors.New("the audio files are still being written in the background")

// SetEditWriteBack installs the file write-back of PUT /audiobooks/:id.
func (h *Handler) SetEditWriteBack(fn EditWriteBack) { h.editWriteBack = fn }

// BatchWriteBack queues the job that writes the books' metadata into their
// files and returns its operation id.
type BatchWriteBack func(ctx context.Context, bookIDs []string) (string, error)

// SetBatchWriteBack installs the file write-back of the two batch endpoints.
func (h *Handler) SetBatchWriteBack(fn BatchWriteBack) { h.batchWriteBack = fn }

// writeBatchToFiles queues the file write of a batch request's edits. The rows
// are saved and marked as not yet written, so a job that cannot be queued is
// logged and the nightly write-back picks the books up.
func (h *Handler) writeBatchToFiles(ctx context.Context, resp *batch.BatchResponse) {
	if resp == nil || len(resp.TagsChanged) == 0 || h.batchWriteBack == nil {
		return
	}
	opID, err := h.batchWriteBack(ctx, resp.TagsChanged)
	if err != nil {
		logger.ErrorCtx(ctx, "bulk edit saved, but its file write-back was not queued; the nightly write-back will write it",
			"books", len(resp.TagsChanged), "err", logger.SanitizeLogValue(err.Error()))
		return
	}
	resp.WriteBackOperationID = opID
}

// maxWriteBackWarningErr bounds the error text a write-back warning carries.
const maxWriteBackWarningErr = 200

// writeBackWarning is the PUT /audiobooks/:id warning for a failed file
// write-back: the edit is saved in the library, the audio file does not hold
// it. A verify_after_write failure (tagger.ErrVerifyAfterWrite) names the tag
// keys that did not stick; any other failure carries the (bounded) error.
func writeBackWarning(err error) string {
	if errors.Is(err, ErrWriteBackPending) {
		return ErrWriteBackPending.Error()
	}
	var verr *tagger.VerifyAfterWriteError
	if errors.As(err, &verr) && len(verr.Keys) > 0 {
		return fmt.Sprintf("the edit was saved, but these tags did not stick when written to the audio file: %s",
			strings.Join(verr.Keys, ", "))
	}
	if errors.Is(err, tagger.ErrVerifyAfterWrite) {
		return "the edit was saved, but the tags written to the audio file could not be verified"
	}
	msg := err.Error()
	if r := []rune(msg); len(r) > maxWriteBackWarningErr {
		msg = string(r[:maxWriteBackWarningErr]) + "..."
	}
	return "the edit was saved, but writing it to the audio file failed: " + msg
}

// bookWithWarnings is the PUT /audiobooks/:id response of an edit that
// committed only in part: the enriched book's own JSON object with one more
// key, "warnings" (each says what was saved and what was not, as the batch
// update reports a partial save in its per-book error). The book stays a flat
// object, so a client that does not read "warnings" sees the same shape.
type bookWithWarnings struct {
	book     any
	warnings []string
}

func (r bookWithWarnings) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(r.book)
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("book response is not a JSON object: %w", err)
	}
	w, err := json.Marshal(r.warnings)
	if err != nil {
		return nil, err
	}
	obj["warnings"] = w
	return json.Marshal(obj)
}

// Stable error codes the delete and purge endpoints answer with, for the web
// to branch on instead of the message text.
const (
	// CodeOwnsFiles: 409, the book still owns book_file rows
	// (database.ErrBookOwnsFiles); nothing was deleted or moved (a delete that
	// moved the state first is CodeStateMovedBookKept).
	CodeOwnsFiles = "OWNS_FILES"
	// CodeHoldsRetiredVersions: 409, the book owns no live file row but holds
	// retired versions (database.ErrBookHoldsRetiredVersions, which also wraps
	// database.ErrBookOwnsFiles); nothing was deleted.
	CodeHoldsRetiredVersions = "HOLDS_RETIRED_VERSIONS"
	// CodeRetiredShell: 409, the book's files were retired onto another book
	// as retired versions that still hold rows (database.ErrBookIsRetiredShell);
	// nothing was deleted or restored.
	CodeRetiredShell = httputil.CodeRetiredShell
	// CodeCarryFailed: 500, moving the listening state to the version
	// Audiobookshelf lists did not complete; the book was kept with its
	// state.
	CodeCarryFailed = "CARRY_FAILED"
	// CodeStateMovedBookKept: the listening state WAS moved to another copy
	// and the delete then failed (merge.ErrStateMovedBookKept), so the book
	// was kept without it. Unlike OWNS_FILES, something changed.
	CodeStateMovedBookKept = "STATE_MOVED_BOOK_KEPT"
	// CodeProgressDiscardedBookKept: discard-progress-and-purge erased every
	// user's listening progress (the owner asked for that) and the delete then
	// failed (merge.ErrDiscardedBookKept), so the book is still in the trash
	// without it. Unlike OWNS_FILES, something irreversible happened.
	CodeProgressDiscardedBookKept = "PROGRESS_DISCARDED_BOOK_KEPT"
	// CodeUndoPossible: 409, the book is the retired shell of a combine that
	// can still be undone; purging it would make that undo impossible.
	CodeUndoPossible = "UNDO_POSSIBLE"
	// CodeMergeBusy: 409, a merge or combine is running and holds the merge
	// lock; the action (restore, purge now, discard progress and purge, hard
	// delete) was not started. Try again once it finishes.
	CodeMergeBusy = "MERGE_BUSY"
)

// ownsFilesCode is the stable code for a refusal that wraps
// database.ErrBookOwnsFiles: CodeHoldsRetiredVersions when the book holds only
// retired versions, CodeOwnsFiles when it owns live rows.
func ownsFilesCode(err error) string {
	if errors.Is(err, database.ErrBookHoldsRetiredVersions) {
		return CodeHoldsRetiredVersions
	}
	return CodeOwnsFiles
}

// DeleteAudiobook handles DELETE /audiobooks/:id.
func (h *Handler) DeleteAudiobook(c *gin.Context) {
	id := c.Param("id")
	blockHash := c.Query("block_hash") == "true"
	softDelete := c.Query("soft_delete") == "true"

	opts := &audiobookspkg.DeleteAudiobookOptions{
		SoftDelete: softDelete,
		BlockHash:  blockHash,
	}

	result, err := h.audiobookService.DeleteAudiobook(c.Request.Context(), id, opts)
	if err != nil {
		if strings.Contains(err.Error(), "already soft deleted") {
			httputil.RespondWithConflict(c, err.Error())
			return
		}
		// The state moved and the delete then failed (a file row added by a
		// writer that does not take the merge lock, say): not "nothing was
		// deleted", so it is told apart from OWNS_FILES and tested first. 409
		// when the failure was the file rows, 500 for any other store failure.
		if errors.Is(err, merge.ErrStateMovedBookKept) {
			status := http.StatusInternalServerError
			if errors.Is(err, database.ErrBookOwnsFiles) {
				status = http.StatusConflict
			}
			httputil.RespondWithError(c, status, err.Error(), CodeStateMovedBookKept)
			return
		}
		// A hard delete refused because the book still owns file rows is a
		// conflict with the book's state, not a missing book. The stable
		// OWNS_FILES code lets the web tell it apart without matching the
		// message text.
		if errors.Is(err, database.ErrBookOwnsFiles) {
			httputil.RespondWithError(c, http.StatusConflict, err.Error(), ownsFilesCode(err))
			return
		}
		if errors.Is(err, database.ErrBookIsRetiredShell) {
			httputil.RespondWithError(c, http.StatusConflict, err.Error(), CodeRetiredShell)
			return
		}
		// Refused because users have listening progress on it and there is
		// no copy in the Audiobookshelf library to move it to. The stable
		// code lets the trash page offer "Discard progress and purge".
		if errors.Is(err, audiobookspkg.ErrBookHasProgress) {
			httputil.RespondWithError(c, http.StatusConflict, err.Error(), "HAS_PROGRESS")
			return
		}
		if errors.Is(err, audiobookspkg.ErrPurgeUndoPossible) {
			httputil.RespondWithError(c, http.StatusConflict, err.Error(), CodeUndoPossible)
			return
		}
		if errors.Is(err, merge.ErrMergeBusy) {
			httputil.RespondWithError(c, http.StatusConflict, err.Error(), CodeMergeBusy)
			return
		}
		// A carry of the listening state that did not complete (the state is
		// back on the book, which was kept). "Purge now" reports it as
		// ErrPurgeCarryFailed; the hard delete of a live book returns the
		// merge errors themselves (merge.HardDeleteKeepingUserStateLocked): an
		// incomplete carry, or a target whose listing could not be re-read.
		// Until 2026-10-06 those two answered DELETE_FAILED.
		if errors.Is(err, audiobookspkg.ErrPurgeCarryFailed) || errors.Is(err, merge.ErrStateCarryIncomplete) ||
			errors.Is(err, merge.ErrCarryTargetUnreadable) {
			httputil.RespondWithError(c, http.StatusInternalServerError, err.Error(), CodeCarryFailed)
			return
		}
		if err.Error() == "audiobook not found" {
			httputil.RespondWithNotFound(c, "audiobook", id)
			return
		}
		// A hard delete of a trashed book is a purge with the setting's file
		// mode, and refuses while the library root is not mounted or not
		// answering: not a failure of this book, and one that goes away when the
		// mount is back. A typed 503 lets the UI say so instead of "failed".
		if errors.Is(err, audiobookspkg.ErrLibraryRootNotReady) {
			httputil.RespondWithError(c, http.StatusServiceUnavailable, err.Error(), CodeRootNotReady)
			return
		}
		// Anything else is a failure, not a missing book: until 2026-10-05
		// every other error answered 404, hiding why a delete did not run.
		httputil.RespondWithError(c, http.StatusInternalServerError, err.Error(), "DELETE_FAILED")
		return
	}

	h.afterBookDeleted(c.Request.Context(), id, softDelete, blockHash)

	httputil.RespondWithOK(c, result)
}

// afterBookDeleted is what the API does once a book has been deleted: tell the
// plugin bus (the webhook plugin forwards book.deleted) and drop the author and
// series list caches, whose counts the book was part of. The single-book delete
// and the bulk hard delete (BatchOperations) both end here; until 2026-10-29
// the bulk one did neither, so a webhook consumer never heard of a book removed
// in bulk and the author and series pages kept counting it.
func (h *Handler) afterBookDeleted(ctx context.Context, id string, softDelete, blockHash bool) {
	if h.events != nil {
		h.events.BookDeleted(ctx, topics.BookDeletedV1{BookID: id, SoftDelete: softDelete, BlockHash: blockHash})
	}

	// Invalidate caches since book-author and book-series relationships may have changed
	h.authorsCache.InvalidateAll()
	h.seriesCache.InvalidateAll()
}

// BatchUpdateAudiobooks handles POST /audiobooks/batch.
func (h *Handler) BatchUpdateAudiobooks(c *gin.Context) {
	var req batch.BatchUpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	// Setting marked_for_deletion or library_state "deleted" in `updates` trashes
	// every listed book and marked_for_deletion=false restores them: the same
	// permissions as the single-book routes (see BatchOperations), checked on
	// the bound request about to run.
	if !h.permittedForTrashEffects(c, req.TrashEffects()) {
		return
	}
	// The request's shape only decides what to ask for up front; a row's edit
	// can still change its place in the library (library_state on a book in the
	// trash), so the service judges each row against what the caller holds.
	req.Caller = h.trashGrants(c)
	req.By = auth.ActorFromContext(c.Request.Context())
	// Fail-safe cap (internal/applycap). This is the endpoint the web UI's
	// bulk edit actually calls (web/src/services/api.ts), so of every gate in
	// this PR it is the one a "filter matched everything" click reaches first.
	if ex := applycap.Refuse("audiobooks/batch", len(req.IDs), config.AppConfig.BulkApplyMaxItems); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}

	resp := h.batchService.UpdateAudiobooks(&req)
	h.writeBatchToFiles(c.Request.Context(), resp)

	httputil.RespondWithOK(c, resp)
}

// BatchOperations handles POST /audiobooks/batch-operations.
func (h *Handler) BatchOperations(c *gin.Context) {
	var req batch.BatchOperationsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if len(req.Operations) == 0 {
		httputil.RespondWithBadRequest(c, "no operations provided")
		return
	}
	// The route needs library.edit_metadata, right for a metadata edit. What
	// the request does to books' place in the library needs what the
	// single-book routes need: hard delete and soft delete library.delete,
	// restore library.organize. The check reads the request this handler just
	// bound and is about to execute, never a second parse of the body, so what
	// is checked is exactly what runs.
	if !h.permittedForTrashEffects(c, req.TrashEffects()) {
		return
	}
	req.Caller = h.trashGrants(c) // judged per row by the service, see BatchUpdateAudiobooks
	// Fail-safe cap (internal/applycap). The old fixed 10,000 ceiling sat
	// ABOVE the cap and the operation list includes hard_delete; the cap is
	// the operator-facing number now, and the code says which one refused.
	if ex := applycap.Refuse("audiobooks/batch-operations", len(req.Operations), config.AppConfig.BulkApplyMaxItems); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}

	resp := h.batchService.ExecuteOperations(&req)
	h.writeBatchToFiles(c.Request.Context(), resp)

	// A hard delete that went through ends like the single-book one. The
	// service answers every operation with exactly one result, in order, so the
	// result at an operation's index is that operation's (an id listed twice has
	// one success and one failure, and an update of the same id is not a
	// delete). Soft deletes are left as they were: the batch has never
	// announced them.
	if resp != nil && len(resp.Results) == len(req.Operations) {
		deleted := false
		for i, op := range req.Operations {
			if op.Action == "delete" && op.HardDelete && resp.Results[i].Success {
				h.afterBookDeleted(c.Request.Context(), op.ID, false, false)
				deleted = true
			}
		}
		// The single-book delete clears the list cache inside the service; the
		// bulk one does not go through it, so it is cleared here, once for the
		// whole request (a no-op unless config.CacheInvalidateOnBookUpdate is on).
		if deleted && h.audiobookService != nil {
			h.audiobookService.InvalidateListCache()
		}
	}

	httputil.RespondWithOK(c, resp)
}
