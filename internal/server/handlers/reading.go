// file: internal/server/handlers/reading.go
// guid: b8c9d0e1-f2a3-4567-bcde-567890123456

package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/readstatus"
	svrmw "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// SetPositionRequest is the JSON body for POST /api/v1/audiobooks/:id/position
// (also reachable via the deprecated alias /api/v1/books/:id/position).
type SetPositionRequest struct {
	SegmentID       string  `json:"segment_id" binding:"required"`
	PositionSeconds float64 `json:"position_seconds"`
}

// PatchStatusRequest is the JSON body for PATCH /api/v1/audiobooks/:id/status
// (also reachable via the deprecated alias /api/v1/books/:id/status).
type PatchStatusRequest struct {
	Status string `json:"status" binding:"required"`
	// FinishedOn is the day the person finished the book (2024-07-31), only
	// with status finished. It also corrects the date of a finished book.
	FinishedOn string `json:"finished_on,omitempty"`
}

// ReadingStore is the narrow database interface ReadingHandler requires.
//
// Measured with an empty-interface compiler probe: 4 direct calls, plus
// readstatus.Store because the handler forwards its store to
// readstatus.RecomputeUserBookStateLocked and SetManualStatus.
//
// It previously embedded database.BookFileStore + database.UserPositionStore
// wholesale, with a comment explaining that this was to satisfy the ANONYMOUS
// composite those two functions declared inline. Now that readstatus names its
// parameter interface, the relationship is expressed by embedding it rather
// than by restating two whole store surfaces and a comment.
type ReadingStore interface {
	readstatus.Store

	GetBookByID(id string) (*database.Book, error)
	GetUserPosition(userID, bookID string) (*database.UserPosition, error)
	SetUserPosition(userID, bookID, segmentID string, positionSeconds float64) error
	ListUserBookStatesByStatus(userID, status string, limit, offset int) ([]database.UserBookState, error)
}

// ReadingHandler handles per-user read/progress tracking endpoints.
type ReadingHandler struct {
	store ReadingStore
}

// NewReadingHandler constructs a ReadingHandler backed by the given store.
func NewReadingHandler(store ReadingStore) *ReadingHandler {
	return &ReadingHandler{store: store}
}

// CallingUserID pulls the authenticated user's ID from context.
// Falls back to "_local" for unauthenticated / bootstrap mode so
// single-user installs can exercise the endpoints before running
// the 3.7 setup wizard.
func CallingUserID(c *gin.Context) string {
	if u, ok := auth.UserFromContext(c.Request.Context()); ok && u != nil {
		return u.ID
	}
	if u, ok := svrmw.CurrentUser(c); ok && u != nil {
		return u.ID
	}
	return "_local"
}

// SetPosition records one position heartbeat and recomputes derived UserBookState.
// POST /api/v1/audiobooks/:id/position (deprecated alias: /api/v1/books/:id/position)
//
// The position write and the recompute are one step under the per-(user,
// book) user-state stripe (database.LockUserBookState), the lock every other
// listening-state writer holds. Without it the heartbeat could land between
// another writer's read and write -- the merge undo's put-back replaces the
// book's whole position set from what it read -- and be erased, or its
// recompute could write a state derived from positions another writer was
// about to replace. Lock order: this stripe only; the store calls under it
// take nothing that leads back to it.
func (h *ReadingHandler) SetPosition(c *gin.Context) {
	bookID := c.Param("id")
	if bookID == "" {
		httputil.RespondWithBadRequest(c, "book id required")
		return
	}
	var req SetPositionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	userID := CallingUserID(c)
	state, err := h.recordPosition(userID, bookID, req.SegmentID, req.PositionSeconds)
	if errors.Is(err, errPositionWrite) {
		httputil.InternalError(c, "failed to record position", err)
		return
	}
	if err != nil {
		respondReadStatusError(c, "failed to recompute book state", err)
		return
	}
	httputil.RespondWithOK(c, state)
}

// errPositionWrite marks a failure of the heartbeat's position write itself,
// as opposed to the recompute after it.
var errPositionWrite = errors.New("record position")

// recordPosition writes one heartbeat position and recomputes the derived
// state, holding the (userID, bookID) user-state stripe across both.
func (h *ReadingHandler) recordPosition(userID, bookID, segmentID string, positionSeconds float64) (*database.UserBookState, error) {
	defer database.LockUserBookState(userID, bookID)()
	if err := h.store.SetUserPosition(userID, bookID, segmentID, positionSeconds); err != nil {
		return nil, fmt.Errorf("%w: %w", errPositionWrite, err)
	}
	return readstatus.RecomputeUserBookStateLocked(h.store, userID, bookID)
}

// GetPosition returns the latest position for the calling user.
// GET /api/v1/audiobooks/:id/position (deprecated alias: /api/v1/books/:id/position)
func (h *ReadingHandler) GetPosition(c *gin.Context) {
	bookID := c.Param("id")
	if bookID == "" {
		httputil.RespondWithBadRequest(c, "book id required")
		return
	}
	pos, err := h.store.GetUserPosition(CallingUserID(c), bookID)
	if err != nil {
		httputil.InternalError(c, "failed to load position", err)
		return
	}
	httputil.RespondWithOK(c, pos)
}

// GetBookState returns the derived UserBookState for the calling user.
// GET /api/v1/audiobooks/:id/state (deprecated alias: /api/v1/books/:id/state)
func (h *ReadingHandler) GetBookState(c *gin.Context) {
	bookID := c.Param("id")
	if bookID == "" {
		httputil.RespondWithBadRequest(c, "book id required")
		return
	}
	state, err := h.store.GetUserBookState(CallingUserID(c), bookID)
	if err != nil {
		httputil.InternalError(c, "failed to load state", err)
		return
	}
	httputil.RespondWithOK(c, state)
}

// SetBookStatus sets a manual status override.
// PATCH /api/v1/audiobooks/:id/status (deprecated alias: /api/v1/books/:id/status)
func (h *ReadingHandler) SetBookStatus(c *gin.Context) {
	bookID := c.Param("id")
	if bookID == "" {
		httputil.RespondWithBadRequest(c, "book id required")
		return
	}
	var req PatchStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	switch req.Status {
	case database.UserBookStatusFinished,
		database.UserBookStatusInProgress,
		database.UserBookStatusUnstarted,
		database.UserBookStatusAbandoned:
		// ok
	default:
		httputil.RespondWithBadRequest(c, "invalid status: "+req.Status)
		return
	}
	var on *time.Time
	if req.FinishedOn != "" {
		at, err := readstatus.ParseFinishedOn(req.FinishedOn, time.Now())
		if err != nil {
			httputil.RespondWithBadRequest(c, err.Error())
			return
		}
		on = &at
	}
	state, err := readstatus.SetManualStatusAt(h.store, CallingUserID(c), bookID, req.Status, on)
	if errors.Is(err, readstatus.ErrFinishDateNeedsFinished) {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if err != nil {
		respondReadStatusError(c, "failed to set status", err)
		return
	}
	httputil.RespondWithOK(c, state)
}

// ClearBookStatus clears the manual override.
// DELETE /api/v1/audiobooks/:id/status (deprecated alias: /api/v1/books/:id/status)
func (h *ReadingHandler) ClearBookStatus(c *gin.Context) {
	bookID := c.Param("id")
	if bookID == "" {
		httputil.RespondWithBadRequest(c, "book id required")
		return
	}
	state, err := readstatus.SetManualStatus(h.store, CallingUserID(c), bookID, "")
	if err != nil {
		respondReadStatusError(c, "failed to clear status", err)
		return
	}
	httputil.RespondWithOK(c, state)
}

// GetRating returns the calling user's own rating of a book, null when they have
// not rated it.
// GET /api/v1/audiobooks/:id/rating
func (h *ReadingHandler) GetRating(c *gin.Context) {
	state, err := h.store.GetUserBookState(CallingUserID(c), c.Param("id"))
	if err != nil {
		httputil.InternalError(c, "failed to load rating", err)
		return
	}
	if state == nil {
		httputil.RespondWithOK(c, (*database.UserRating)(nil))
		return
	}
	httputil.RespondWithOK(c, state.Rating)
}

// SetRating changes the calling user's own rating of a book and returns it.
// PATCH /api/v1/audiobooks/:id/rating
func (h *ReadingHandler) SetRating(c *gin.Context) {
	bookID := c.Param("id")
	var req RatingPatchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	edit, err := req.edit()
	if err == nil {
		err = edit.Check()
	}
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	book, err := h.store.GetBookByID(bookID)
	if err != nil {
		httputil.InternalError(c, "failed to load book", err)
		return
	}
	if book == nil {
		httputil.RespondWithError(c, http.StatusNotFound, "book not found", "NOT_FOUND")
		return
	}
	rating, err := readstatus.SetRating(h.store, CallingUserID(c), bookID, edit)
	if err != nil {
		respondReadStatusError(c, "failed to save rating", err)
		return
	}
	httputil.RespondWithOK(c, rating)
}

// readingLog records the fail-closed refusals of the reading endpoints with
// their cause, so an unreadable row is visible to the operator.
var readingLog = logger.New("reading")

// respondReadStatusError answers 503 when a read the status derivation needs
// failed (the stored state row, the positions or the book files) and 500
// otherwise, logging the wrapped error either way. On a 503 readstatus itself
// wrote nothing; for SetPosition the position was already stored before the
// recompute ran, and it stays stored (a retry of the same position is
// idempotent).
func respondReadStatusError(c *gin.Context, msg string, err error) {
	userID := CallingUserID(c)
	bookID := c.Param("id")
	if errors.Is(err, readstatus.ErrStateUnreadable) || errors.Is(err, readstatus.ErrPositionsUnreadable) ||
		errors.Is(err, readstatus.ErrBookFilesUnreadable) {
		readingLog.Warn("reading: %s: user_id=%s book_id=%s: nothing written by readstatus, answering 503: %v",
			msg, logger.SanitizeLogValue(userID), logger.SanitizeLogValue(bookID), err)
		httputil.RespondWithError(c, http.StatusServiceUnavailable, msg, "STATE_UNREADABLE")
		return
	}
	readingLog.Error("reading: %s: user_id=%s book_id=%s: %v",
		msg, logger.SanitizeLogValue(userID), logger.SanitizeLogValue(bookID), err)
	httputil.InternalError(c, msg, err)
}

// RepairStatusRequest is the optional JSON body for POST
// /api/v1/audiobooks/:id/status/repair (deprecated alias: /api/v1/books/:id/status/repair).
// Apply defaults to false: a dry run.
type RepairStatusRequest struct {
	Apply bool `json:"apply"`
}

// RepairBookStatus is the repair path for an UNREADABLE user_book_state row
// for the calling user and this book. Every state write fails closed on such
// a row (503), so without it the book stays unwritable. Dry run by default:
// it reports whether the row is readable and, if not, the state it would
// rebuild from the positions (readstatus.RebuildUserBookState). With
// {"apply":true} it writes that state over the bad row. A readable row is
// never touched.
// POST /api/v1/audiobooks/:id/status/repair (deprecated alias: /api/v1/books/:id/status/repair)
func (h *ReadingHandler) RepairBookStatus(c *gin.Context) {
	bookID := c.Param("id")
	if bookID == "" {
		httputil.RespondWithBadRequest(c, "book id required")
		return
	}
	var req RepairStatusRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			httputil.RespondWithBadRequest(c, "invalid repair body")
			return
		}
	}
	userID := CallingUserID(c)
	rep, err := readstatus.RebuildUserBookState(h.store, userID, bookID, req.Apply)
	if err != nil {
		respondReadStatusError(c, "failed to repair book state", err)
		return
	}
	if rep.WouldRebuild {
		readingLog.Warn("reading: repair book state: user_id=%s book_id=%s apply=%t applied=%t unreadable_row_error=%s",
			logger.SanitizeLogValue(userID), logger.SanitizeLogValue(bookID), req.Apply, rep.Applied, logger.SanitizeLogValue(rep.StateError))
	}
	httputil.RespondWithOK(c, rep)
}

// ListByStatus returns the calling user's books filtered by status, paginated.
// GET /api/v1/me/:status
func (h *ReadingHandler) ListByStatus(c *gin.Context) {
	status := c.Param("status")
	switch status {
	case database.UserBookStatusInProgress,
		database.UserBookStatusFinished,
		database.UserBookStatusAbandoned,
		database.UserBookStatusUnstarted:
	default:
		httputil.RespondWithBadRequest(c, "invalid status")
		return
	}
	p := httputil.ParsePaginationParams(c)
	userID := CallingUserID(c)
	list, err := h.store.ListUserBookStatesByStatus(userID, status, p.Limit, p.Offset)
	// One unreadable state record must not turn the whole page into a 500:
	// serve the states that read and report how many did not. Any other error
	// (a failed index scan) is a hard failure.
	unreadable, partial := database.UnreadableMemberCount(err)
	if err != nil && !partial {
		httputil.InternalError(c, "failed to list states", err)
		return
	}
	if partial {
		slog.Warn("reading list: some states could not be read", "user", userID, "status", logger.SanitizeLogValue(status), "unreadable", unreadable, "err", err)
	}
	httputil.RespondWithOK(c, gin.H{"states": list, "count": len(list), "limit": p.Limit, "offset": p.Offset, "unreadable": unreadable})
}
