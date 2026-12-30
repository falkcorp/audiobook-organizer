// file: internal/server/handlers/metadata/book_scan_lock.go
// guid: 070620af-532e-4357-a2a3-3f746b5e9e30

package metadatahandler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	"github.com/gin-gonic/gin"
)

// Metadata applies and a running library scan coordinate PER BOOK
// (internal/scanlock), not library-wide. Until 2026-09-30 these handlers
// refused with 409 SCAN_RUNNING whenever any scan was running. Now:
//
//   - an apply takes the scan lock of the ONE book it writes, waiting at most
//     requestBookLockWait for the scanner to finish reading that book;
//   - an apply of any other book never waits;
//   - it submits its file work (tag write, rename) while still holding the
//     lock, and the file-I/O pool marks the book pending until that work has
//     run, so the scanner cannot read the old tags in between;
//   - if the scanner holds the book past the bound, the apply is handed to the
//     durable metadata.apply-when-scanned op and the request answers 202.
//
// A handler that only writes the database and schedules no file work does not
// need the lock: the scanner's merge keeps every field another writer changed
// after the scanner read the book (scanner.mergeScannedKeepingForeignEdits).

var bookLockLog = logger.New("metadata.scanlock")

// requestBookLockWait bounds a request's wait for a book the scanner holds. A
// var so tests can shorten it.
var requestBookLockWait = 60 * time.Second

// Kinds of queued apply.
const (
	QueuedApplyCandidate = "apply-candidate"
	QueuedWriteBack      = "write-back"
	QueuedFetch          = "fetch"
	// QueuedOpResultCandidate is one book of POST
	// /metadata/batch-apply-candidates: the candidate stored for BookID in
	// candidate-fetch operation OperationID, applied fill-only through the
	// certainty gate. Run by package server, which owns that path.
	QueuedOpResultCandidate = "op-result-candidate"
	// QueuedOrganize is POST /audiobooks/:id/organize for BookID. Run by
	// package server through the organize handler.
	QueuedOrganize = "organize"
)

// QueuedApply is one apply handed to the metadata.apply-when-scanned op: the
// book the scanner was holding and everything needed to run it again later.
type QueuedApply struct {
	Kind       string                       `json:"kind"`
	BookID     string                       `json:"book_id"`
	Candidate  *metafetch.MetadataCandidate `json:"candidate,omitempty"`
	Fields     []string                     `json:"fields,omitempty"`
	WriteBack  *bool                        `json:"write_back,omitempty"`
	SegmentIDs []string                     `json:"segment_ids,omitempty"`
	// Rename is the entry's decision about renaming, made while the caller was
	// known and replayed with no principal: for QueuedWriteBack whether the
	// rename-only step runs, for QueuedApplyCandidate and QueuedOpResultCandidate
	// whether the apply's file work MAY rename (the caller held library.organize;
	// metafetch.WithRename). nil is a system queue and renames as the policy says.
	Rename *bool `json:"rename,omitempty"`
	// OperationID is the candidate-fetch operation (QueuedOpResultCandidate).
	OperationID string `json:"operation_id,omitempty"`
	// EditMark and ApplyBatchID (QueuedApplyCandidate) are fixed when the
	// apply is queued. EditMark is the book's newest field-edit history row
	// then (metafetch.ApplyEditMark); ApplyBatchID is the batch id the apply's
	// own history rows will carry. See checkQueuedCandidate.
	EditMark     int64  `json:"edit_mark,omitempty"`
	ApplyBatchID string `json:"apply_batch_id,omitempty"`
	// OverrideASINConflict (QueuedApplyCandidate) is the book ASIN the person
	// confirmed applying a conflicting candidate over. The queued run re-checks
	// the conflict against the book as it is then, and the override lifts it
	// only while the book still carries that ASIN (asinConflictRefusal).
	OverrideASINConflict string `json:"override_asin_conflict,omitempty"`
	// RetiredWhenQueued (QueuedApplyCandidate) is whether the book was already
	// retired (in the trash, or merged into another book) when the person asked.
	// See checkQueuedCandidate.
	RetiredWhenQueued bool `json:"retired_when_queued,omitempty"`
	// BookRowOnly (QueuedApplyCandidate) is the request's book_row_only.
	BookRowOnly bool `json:"book_row_only,omitempty"`
}

// ErrQueuedAlreadyApplied is returned by RunQueuedApply when the queued
// candidate apply's own history rows are already there: the op is re-running
// after a restart that interrupted it after the apply landed. Nothing is
// written again (no second history row); the op completes as "already
// applied".
var ErrQueuedAlreadyApplied = errors.New("already applied: this queued change landed before the server restarted")

// ErrQueuedApplyStale is returned by RunQueuedApply when someone edited the
// book (another apply, a manual edit, an undo, a bulk update, a repair) after
// this apply was queued. Nothing is written; the op fails with the edits named
// so the user can re-apply against the book as it is now. The library scan's
// own merge is not an edit here: it records no change history.
//
// Automated writers that DO record history (auto-fetch, the nightly metadata
// upgrade, an enhanced bulk_update) count as edits too, so one of them landing
// between enqueue and run refuses the queued apply. That is deliberate: it
// fails safe (nothing is overwritten), the message names the source, and the
// user can simply apply the change again.
var ErrQueuedApplyStale = errors.New("this book was edited after the change was queued; nothing was applied")

// ErrQueuedBookRetired is returned by RunQueuedApply when the book was put in
// the trash or merged into another book after the apply was queued. A person may
// apply a candidate to a retired book by hand, but this one picked it for a book
// that was still in the library. Nothing is written.
var ErrQueuedBookRetired = errors.New("this book was put in the trash or merged into another book after the change was queued; nothing was applied")

// newQueuedApplyBatchID is the history batch id a queued apply's rows carry.
func newQueuedApplyBatchID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("apply-queued-%d", time.Now().UnixNano())
	}
	return "apply-queued-" + hex.EncodeToString(b[:])
}

// stampQueuedCandidate fixes the edit mark and the batch id when a candidate
// apply is queued. A history that cannot be read falls back to "now": any
// edit from here on still counts, only one racing the enqueue itself could be
// missed, and that is logged.
func (h *Handler) stampQueuedCandidate(q *QueuedApply) {
	q.ApplyBatchID = newQueuedApplyBatchID()
	mark, err := h.metadataFetchService.ApplyEditMark(q.BookID)
	if err != nil {
		mark = time.Now().UnixNano()
		bookLockLog.Warn("queued apply for book %s: change history unreadable (%v); treating edits from now on as later edits",
			logger.SanitizeLogValue(q.BookID), err)
	}
	q.EditMark = mark
	if h.store != nil {
		// Unreadable counts as live: the queued run then refuses a retired
		// book, and the person can apply again.
		if b, berr := h.store.GetBookByID(q.BookID); berr == nil {
			q.RetiredWhenQueued = b.IsRetired()
		}
	}
}

// checkQueuedCandidate decides, under the book's scan lock, whether the
// queued candidate apply may run. It reads the book's change history newer
// than EditMark:
//   - a row with the apply's own batch id: it already landed
//     (ErrQueuedAlreadyApplied);
//   - any other field-edit row: someone edited the book after the apply was
//     queued, and the apply would overwrite them (ErrQueuedApplyStale);
//   - none: run, unless the book was retired since. A trash or a merge records
//     no field edit, so the row itself is read (ErrQueuedBookRetired). A book
//     that was already retired when the person asked runs: they chose it.
//
// The library scan's merge -- which the op was queued behind, and which
// almost always rewrites the row from the file's tags -- writes no history,
// so it never refuses the apply. An unreadable history refuses (fail closed):
// the op fails and says so rather than risk overwriting an edit.
func (h *Handler) checkQueuedCandidate(q QueuedApply) error {
	if q.ApplyBatchID == "" {
		// Queued without a stamp (no fetch service at enqueue): nothing to
		// compare against; run as the request would have.
		return nil
	}
	edits, err := h.metadataFetchService.ApplyEditsSince(q.BookID, q.EditMark, q.ApplyBatchID)
	if err != nil {
		return fmt.Errorf("%w: could not read the book's change history to check for later edits: %v", ErrQueuedApplyStale, err)
	}
	if edits.OwnApplied {
		return ErrQueuedAlreadyApplied
	}
	if len(edits.Others) > 0 {
		return fmt.Errorf("%w (edited since: %s). Apply the change again if you still want it; it will apply to the book as it is now",
			ErrQueuedApplyStale, strings.Join(edits.Others, "; "))
	}
	if q.RetiredWhenQueued || h.store == nil {
		return nil
	}
	book, err := h.store.GetBookByID(q.BookID)
	if err != nil {
		return fmt.Errorf("read book %s before its queued change: %w", q.BookID, err)
	}
	if book.IsRetired() {
		return ErrQueuedBookRetired
	}
	return nil
}

// QueuedRenameContext puts the rename decision the request made (the apply
// kinds' QueuedApply.Rename) on ctx, so the queued run renames for exactly the
// caller who queued it: one without library.organize cannot rename by waiting
// for the scan. A queued apply with no decision (written before the field
// existed, or queued by a system caller) follows auto_rename_on_apply.
func QueuedRenameContext(ctx context.Context, q QueuedApply) context.Context {
	if q.Rename == nil {
		return ctx
	}
	return metafetch.WithRename(ctx, *q.Rename)
}

// QueuedApplyEnqueuer enqueues a QueuedApply as a durable operation.
type QueuedApplyEnqueuer interface {
	EnqueueApplyWhenScanned(ctx context.Context, q QueuedApply) (opID string, err error)
}

// SetQueuedApplyEnqueuer wires the handoff. Nil makes a request that cannot
// get its book in time keep waiting on the request's own context instead.
func (h *Handler) SetQueuedApplyEnqueuer(q QueuedApplyEnqueuer) { h.queuedApply = q }

// queuedMessage is what the UI shows for a 202: information, not a warning.
const queuedMessage = "The library scan is reading this book right now; your change is queued and will be applied as soon as it moves on."

// lockBookForRequest takes book id's scan lock for a request, waiting at most
// requestBookLockWait. When the bound passes it hands q to the queued op and
// writes 202 (ok=false), or, with no enqueuer wired, keeps waiting on the
// request's context. ok=false with nothing written means the client went away.
func (h *Handler) lockBookForRequest(c *gin.Context, q QueuedApply) (*scanlock.Hold, bool) {
	reqCtx := c.Request.Context()
	wctx, cancel := context.WithTimeout(reqCtx, requestBookLockWait)
	hold, err := scanlock.Books.LockSet(wctx, []string{q.BookID})
	cancel()
	if err == nil {
		return hold, true
	}
	if reqCtx.Err() != nil {
		return nil, false
	}
	if h.queuedApply == nil {
		hold, err = scanlock.Books.LockSet(reqCtx, []string{q.BookID})
		return hold, err == nil
	}
	h.respondQueued(c, q, false)
	return nil, false
}

// backgroundMessage is the 202 message for an apply the caller asked to run in
// the background (apply-metadata with background:true).
const backgroundMessage = "Your change is applying in the background; you can keep working."

// respondQueued hands q to metadata.apply-when-scanned and answers 202
// {queued, background, operation_id, message, book}. A candidate apply is
// stamped first (edit mark + batch id) so the queued run refuses to overwrite
// a later edit and is idempotent across a restart. background distinguishes
// "the caller asked for a background apply" from "the scan held the book past
// the bound"; only the message differs. The caller must have checked
// h.queuedApply != nil.
func (h *Handler) respondQueued(c *gin.Context, q QueuedApply, background bool) {
	if q.Kind == QueuedApplyCandidate && h.metadataFetchService != nil {
		h.stampQueuedCandidate(&q)
	}
	opID, qerr := h.queuedApply.EnqueueApplyWhenScanned(c.Request.Context(), q)
	if qerr != nil {
		httputil.InternalError(c, "queue the change as a background operation", qerr)
		return
	}
	msg := queuedMessage
	if background {
		msg = backgroundMessage
		bookLockLog.Info("metadata %s for book %s queued as background operation %s",
			q.Kind, logger.SanitizeLogValue(q.BookID), opID)
	} else {
		bookLockLog.Info("metadata %s for book %s queued behind the library scan as operation %s",
			q.Kind, logger.SanitizeLogValue(q.BookID), opID)
	}
	resp := gin.H{"queued": true, "background": background, "operation_id": opID, "message": msg}
	if h.store != nil {
		if b, gerr := h.store.GetBookByID(q.BookID); gerr == nil && b != nil && h.enrichBook != nil {
			resp["book"] = h.enrichBook(b)
		}
	}
	// Enveloped like every success, so the client reads it from body.data.
	httputil.RespondWithSuccess(c, http.StatusAccepted, resp)
}

// errRenameWouldFail wraps a preflight refusal so the handler can answer 409
// with the reason the UI already understands.
type errRenameWouldFail struct{ err error }

func (e *errRenameWouldFail) Error() string { return e.err.Error() }
func (e *errRenameWouldFail) Unwrap() error { return e.err }

// applyCandidateCore is the single-book candidate apply, shared by the handler
// and the queued op. The caller holds the book's scan lock; the file work is
// submitted before it returns, so the pool's pending mark is in place before
// the lock is released.
//
// batchID fixes the apply's history batch id (the queued apply's
// ApplyBatchID); "" is the request path, which draws a fresh one.
//
// A candidate naming another ASIN than the book carries is refused
// (*errASINConflict, nothing written) unless overrideASIN is the book's
// current ASIN: the person was shown that conflict and confirmed it
// (asinConflictRefusal). The book is read here, under the caller's scan lock,
// so the request path and the queued path judge the book as it is when the
// apply runs. An overridden apply is recorded as owner-reviewed over
// asin_conflict in the change history.
//
// bookRowOnly limits the apply to what its history batch can undo
// (ApplyOptions.BookRowOnly): the book row and its credits. It does no file
// work whatever writeBack says, titles no track, fetches no cover and merges
// no other copy of the record.
func (h *Handler) applyCandidateCore(ctx context.Context, id string, cand metafetch.MetadataCandidate, fields []string, writeBack *bool, batchID, overrideASIN string, bookRowOnly bool) (*metafetch.FetchMetadataResponse, error) {
	resp, err := h.applyCandidateCoreInner(ctx, id, cand, fields, writeBack, batchID, overrideASIN, bookRowOnly)
	h.recordCandidateApply(ctx, id, err)
	return resp, err
}

func (h *Handler) applyCandidateCoreInner(ctx context.Context, id string, cand metafetch.MetadataCandidate, fields []string, writeBack *bool, batchID, overrideASIN string, bookRowOnly bool) (*metafetch.FetchMetadataResponse, error) {
	overridden := false
	if h.store != nil {
		book, berr := h.store.GetBookByID(id)
		if berr != nil {
			return nil, fmt.Errorf("read book %s for the ASIN check: %w", id, berr)
		}
		if refusal := asinConflictRefusal(book, &cand, overrideASIN); refusal != nil {
			return nil, refusal
		}
		// A candidate the owner rejected is never applied, not even by hand:
		// the owner un-rejects it first (errOwnerRejected).
		if rerr := ownerRejectedRefusal(h.store, id, &cand); rerr != nil {
			return nil, rerr
		}
		overridden = asinConflictRefusal(book, &cand, "") != nil
	}
	// The apply writes the database first; the rename runs afterwards in the
	// background file-IO job. When that rename is known to fail, refuse here,
	// before any write, so the book cannot end up with new metadata and its
	// old file names (three books did on 2026-09-13). Gated on the pool, and on
	// write_back: an apply that leaves the files alone renames nothing.
	//
	// mayRename is the entry's decision (metafetch.WithRename on ctx; a system
	// caller made none and may rename as the policy says). An apply the entry
	// withheld the rename from has no rename to be known to fail, and the preview
	// predicts one from the policy alone, so it would refuse for a rename that
	// will not run.
	mayRename, decided := metafetch.RenameDecision(ctx)
	if !decided {
		mayRename = true
	}
	shouldWriteBack := !bookRowOnly && (writeBack == nil || *writeBack)
	if h.fileIOPool != nil && mayRename && shouldWriteBack {
		if perr := h.metadataFetchService.RenamePreflight(id, cand, fields); perr != nil {
			return nil, &errRenameWouldFail{perr}
		}
	}
	var resp *metafetch.FetchMetadataResponse
	var err error
	by := auth.ActorFromContext(ctx)
	switch {
	case overridden:
		// OwnerReviewed only labels the override in the change history and
		// makes its history write required; the apply is the same hand-picked
		// overwrite as ever (FillOnly false).
		resp, err = h.metadataFetchService.ApplyMetadataCandidateWithOptions(id, cand, fields, metafetch.ApplyOptions{
			By: by, BatchID: batchID, OwnerReviewed: true, GateOverride: applyReasonASINConflict, AllowRetired: true,
			BookRowOnly: bookRowOnly, SkipHashElection: bookRowOnly, RequireHistory: bookRowOnly})
		if !bookRowOnly && errors.Is(err, metafetch.ErrApplyHistoryIncomplete) && resp != nil {
			// The write stood; only its history did not. Finish the apply
			// (the files must match the database) and say so.
			bookLockLog.Error("ASIN-conflict override applied to book %s but its change history was not recorded: %s",
				logger.SanitizeLogValue(id), logger.SanitizeLogValue(err.Error()))
			err = nil
		}
	case bookRowOnly:
		// A failed history write is an error here: the history is the undo
		// this apply was asked for.
		resp, err = h.metadataFetchService.ApplyMetadataCandidateWithOptions(id, cand, fields, metafetch.ApplyOptions{
			By: by, BatchID: batchID, AllowRetired: true, BookRowOnly: true, SkipHashElection: true, RequireHistory: true})
	default:
		resp, err = h.metadataFetchService.ApplyMetadataCandidateWithOptions(id, cand, fields, metafetch.ApplyOptions{By: by, BatchID: batchID, AllowRetired: true})
	}
	if errors.Is(err, metafetch.ErrOwnerRejectedNotApplied) {
		// The apply's own re-read (under the book's write stripe) found a
		// rejection made after the check above: the same 409 owner_rejected
		// refusal, nothing written.
		return nil, &errOwnerRejected{Source: cand.Source, Title: cand.Title}
	}
	if err != nil {
		return nil, err
	}
	// The cached candidates are NOT dropped here. They were, after every
	// apply, which deleted the very candidate just applied. When the apply
	// changes the title or author the store marks the row Stale
	// (database candidateSearchIdentityChanged); it is not deleted, and the
	// next candidate fetch rewrites it. Otherwise the row still answers for
	// the book.

	switch pool := h.fileIOPool; {
	case !shouldWriteBack:
		// write_back=false touches no audio file: no cover embed, no rename, no
		// tags. Until 2026-12-23 it only left out the tags, and an apply told to
		// leave the files alone rewrote all 68 of a book's and moved one. The new
		// cover image is still fetched (cover_url stays the old one until it is
		// on disk), here and not in the pool: a restart replays a pool job as a
		// full file write.
		if resp.PendingCoverURL == "" {
			break
		}
		err := h.metadataFetchService.FinishApplyFileWork(ctx, id, resp.PendingCoverURL, false, false, metafetch.Interactive, nil)
		if _, err := metafetch.SplitCoverError(err); err != nil {
			bookLockLog.Warn("cover-only apply work failed for book %s: %s", logger.SanitizeLogValue(id), logger.SanitizeLogValue(err.Error()))
		}
	case pool != nil:
		mfs := h.metadataFetchService
		pendingCover := resp.PendingCoverURL
		// Interactive: the owner's own action on this one book, so a
		// retired book (the dialog's AllowRetired path) still has its files
		// written, and a restart replays the job the same way.
		// The job records the entry's decision (may rename), not the policy: a job
		// replayed after a restart reads the policy again, as one that never
		// restarted does.
		accepted := pool.SubmitWithRename(id, metafetch.Interactive, mayRename, func() {
			// Cover download FIRST, then the file I/O, then the tags exactly
			// once (FinishApplyFileWork). It takes metafetch's own book and
			// path locks; this job holds none of that table. The response is
			// already written, so a failure can only be logged.
			// A single-book apply: ctx carries no backup opt-out, so the
			// writes keep a .bak-* sibling when create_backups is on.
			err := mfs.FinishApplyFileWork(ctx, id, pendingCover, true, true, metafetch.Interactive, nil)
			// The download logs its own failure; this line is about the files.
			if _, err := metafetch.SplitCoverError(err); err != nil {
				bookLockLog.Warn("background apply file work failed for book %s: %s", logger.SanitizeLogValue(id), logger.SanitizeLogValue(err.Error()))
			}
		})
		if !accepted {
			// The pool is stopping (shutdown): the job was dropped without
			// running. The pool clears its own pending mark on a drop and this
			// path retains no scan hold, so nothing is left held -- but the
			// database now has the new metadata and the files do not. Say so.
			bookLockLog.Error("apply file work for book %s was dropped: the file I/O pool is stopped; the metadata is saved but the tags, cover and rename did not run (write back or re-apply to finish)",
				logger.SanitizeLogValue(id))
		}
	}
	if h.events != nil {
		h.events.MetadataAppliedEvent(ctx, topics.MetadataAppliedV1{BookID: id, Source: resp.Source, Message: resp.Message})
	}
	return resp, nil
}

// writeBackResult is writeBackCore's outcome.
type writeBackResult struct {
	written int
	renamed bool
	// renameSkipped is why an asked-for rename moved nothing: the files belong
	// to the book's library copy (metafetch.ErrRenameOtherBook). "" otherwise.
	renameSkipped string
}

// errWriteBackConflict carries an HTTP status and code for a refusal.
type errWriteBackConflict struct {
	status int
	code   string
	msg    string
}

func (e *errWriteBackConflict) Error() string { return e.msg }

// writeBackCore writes the database's metadata into the book's files and,
// when asked or configured, renames them. Shared by the handler and the
// queued op; the caller holds the book's scan lock for the whole call.
func (h *Handler) writeBackCore(ctx context.Context, id string, segmentIDs []string, doRename bool) (writeBackResult, error) {
	var res writeBackResult
	book, err := h.store.GetBookByID(id)
	if err != nil || book == nil {
		return res, &errWriteBackConflict{status: http.StatusNotFound, code: "NOT_FOUND", msg: "audiobook not found"}
	}
	if doRename && len(segmentIDs) == 0 {
		// Refuse before anything moves when the rename is known to fail.
		if err := h.metadataFetchService.RenameOnlyPreflight(id); err != nil {
			if errors.Is(err, metafetch.ErrApplyFileWorkWouldFail) {
				return res, &errWriteBackConflict{status: http.StatusConflict, code: metafetch.ApplyRefusedReasonFileWorkWouldFail, msg: err.Error()}
			}
			return res, fmt.Errorf("rename preflight failed: %w", err)
		}
		err := h.metadataFetchService.RunApplyPipelineRenameOnly(ctx, id, book, metafetch.Interactive)
		if errors.Is(err, metafetch.ErrRenameOtherBook) {
			// Nothing moved, on purpose. The tags are still written.
			res.renameSkipped = err.Error()
		} else if err != nil {
			// Some files may have moved; writing tags now would stamp a
			// half-moved book.
			status := http.StatusInternalServerError
			if errors.Is(err, organizer.ErrDuplicateRenameTarget) || errors.Is(err, metafetch.ErrApplyFileWorkWouldFail) {
				status = http.StatusConflict
			}
			return res, &errWriteBackConflict{status: status, code: "rename_failed", msg: "rename failed; no tags were written: " + err.Error()}
		} else {
			res.renamed = true
		}
	}
	if len(segmentIDs) > 0 {
		res.written, err = h.metadataFetchService.WriteBackMetadataForBook(id, metafetch.Interactive, segmentIDs)
	} else {
		res.written, err = h.metadataFetchService.WriteBackMetadataForBook(id, metafetch.Interactive)
	}
	if err != nil {
		return res, fmt.Errorf("failed to write back metadata: %w", err)
	}
	return res, nil
}

// fetchCore fetches and applies provider metadata for one book. Its file work
// goes through the pool (metafetch's file-work scheduler), which marks the
// book pending while the caller still holds the lock.
//
// Both callers are the owner's own action on this one book (the Fetch button,
// and that fetch queued behind a library scan), so the fetch is Interactive:
// a retired book is fetched like any other, not refused.
func (h *Handler) fetchCore(ctx context.Context, id string) (*metafetch.FetchMetadataResponse, error) {
	resp, err := h.metadataFetchService.FetchMetadataForBook(ctx, id, metafetch.Interactive)
	if err != nil {
		return nil, err
	}
	// No candidate-cache drop: the store drops the row when the fetched
	// metadata changed the title or author (see applyCandidateCore).
	return resp, nil
}

// queuedWaitBeat is how often a queued apply waiting for its book reports
// progress, well inside the op's progress watchdog.
var queuedWaitBeat = 30 * time.Second

// BookLocker locks every book a queued apply of bookID writes (the book and
// the version copies it may write) with internal/booklock, waiting until ctx
// ends, and returns the function that releases them. A book that is gone is
// not an error: it returns a no-op release and the apply core reports the
// missing book as the request would have.
type BookLocker func(ctx context.Context, bookID string) (release func(), err error)

// SetQueuedBookLocker sets the lock the queued apply takes (package server
// passes its apply lock set: the book and its version group). Without one the
// book alone is locked.
func (h *Handler) SetQueuedBookLocker(l BookLocker) { h.queuedLocker = l }

// lockJustTheBook is the default BookLocker: book id alone.
func lockJustTheBook(ctx context.Context, id string) (func(), error) {
	return booklock.Hold(ctx, id)
}

// WaitForBook takes book id's lock (lock; nil locks the book alone) for a
// queued apply: internal/booklock, so inside the native when-scanned run the
// book's core ref as well as its scan lock, and the kind can declare
// PerItem(books). It waits as long as ctx lives, calling beat each
// queuedWaitBeat so the op's progress watchdog sees a live wait rather than a
// wedged op. An error other than the wait running out is returned.
func WaitForBook(ctx context.Context, id string, lock BookLocker, beat func(msg string)) (release func(), err error) {
	if lock == nil {
		lock = lockJustTheBook
	}
	for {
		wctx, cancel := context.WithTimeout(ctx, queuedWaitBeat)
		release, err := lock(wctx, id)
		waited := wctx.Err() != nil
		cancel()
		if err == nil {
			return release, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !waited {
			return nil, err
		}
		if beat != nil {
			beat("waiting for the library scan to finish reading book " + id)
		}
	}
}

// RunQueuedApply is the body of the metadata.apply-when-scanned op: wait for
// the book as long as the op lives (ctx), then run the same core the request
// would have run. The wait reports through beat so the op's progress watchdog
// sees it is alive.
func (h *Handler) RunQueuedApply(ctx context.Context, q QueuedApply, beat func(msg string)) error {
	release, err := WaitForBook(ctx, q.BookID, h.queuedLocker, beat)
	if err != nil {
		return err
	}
	defer release()
	switch q.Kind {
	case QueuedApplyCandidate:
		if q.Candidate == nil {
			return fmt.Errorf("queued apply for %s has no candidate", q.BookID)
		}
		if err := h.checkQueuedCandidate(q); err != nil {
			bookLockLog.Info("queued apply for book %s not run: %s", logger.SanitizeLogValue(q.BookID), logger.SanitizeLogValue(err.Error()))
			return err
		}
		ctx = QueuedRenameContext(ctx, q)
		_, err := h.applyCandidateCore(ctx, q.BookID, *q.Candidate, q.Fields, q.WriteBack, q.ApplyBatchID, q.OverrideASINConflict, q.BookRowOnly)
		return err
	case QueuedWriteBack:
		_, err := h.writeBackCore(ctx, q.BookID, q.SegmentIDs, q.Rename != nil && *q.Rename)
		return err
	case QueuedFetch:
		_, err := h.fetchCore(ctx, q.BookID)
		if errors.Is(err, metafetch.ErrReviewOnlyCandidatesNotApplied) {
			// A match was found and left for review (the auto-fetch never
			// applies a review-only source): the queued fetch did its job.
			bookLockLog.Info("queued fetch for book %s: %s", logger.SanitizeLogValue(q.BookID), logger.SanitizeLogValue(err.Error()))
			return nil
		}
		if errors.Is(err, metafetch.ErrOwnerRejectedNotApplied) {
			// Every match is a record the owner rejected for the book: the
			// queued fetch did its job by applying none of them.
			bookLockLog.Info("queued fetch for book %s: %s", logger.SanitizeLogValue(q.BookID), logger.SanitizeLogValue(err.Error()))
			return nil
		}
		return err
	default:
		return fmt.Errorf("unknown queued apply kind %q", q.Kind)
	}
}
