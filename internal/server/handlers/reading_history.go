// file: internal/server/handlers/reading_history.go
// guid: 0de6ad4f-4d50-431f-86c0-abdbb7282a57

package handlers

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/readinghistory"
)

var readingHistoryLog = logger.New("handlers.reading-history")

// ReadingHistoryHandler serves the caller's own reading history, and any
// account's to an admin.
type ReadingHistoryHandler struct {
	store     readinghistory.Store
	elsewhere readinghistory.ElsewhereStore
	accounts  AccountResolver
	audit     func(actorID, userID, format string, rows int)
}

// NewReadingHistoryHandler wires the history. elsewhere may be nil: the library's
// books are then the whole history.
func NewReadingHistoryHandler(store readinghistory.Store, elsewhere readinghistory.ElsewhereStore) *ReadingHistoryHandler {
	return &ReadingHistoryHandler{store: store, elsewhere: elsewhere}
}

// AccountResolver turns a user id from a URL into the stored account's id,
// false when there is none.
type AccountResolver interface {
	ResolveAccount(ctx context.Context, raw string) (string, bool, error)
}

// SetAdminRead turns on GetForUser. audit records each read.
func (h *ReadingHistoryHandler) SetAdminRead(accounts AccountResolver, audit func(actorID, userID, format string, rows int)) {
	h.accounts, h.audit = accounts, audit
}

// GetForUser is Get for another account, for an admin (users.manage). Each read
// is recorded in the audit log. Books hidden from the admin stay left out.
// GET /api/v1/users/:id/reading-history
func (h *ReadingHistoryHandler) GetForUser(c *gin.Context) {
	if h.accounts == nil {
		httputil.RespondWithServiceUnavailable(c, "accounts are not available on this server")
		return
	}
	id, found, err := h.accounts.ResolveAccount(c.Request.Context(), c.Param("id"))
	if err != nil {
		httputil.InternalError(c, "read user", err)
		return
	}
	if !found {
		httputil.RespondWithNotFound(c, "user", "")
		return
	}
	h.serve(c, id)
}

// Stats answers the caller's listening statistics, months and years in tz.
// GET /api/v1/me/reading-stats?tz=America/New_York
func (h *ReadingHistoryHandler) Stats(c *gin.Context) {
	loc, ok := queryZone(c)
	if !ok {
		return
	}
	res, err := readinghistory.For(c.Request.Context(), h.store, h.elsewhere, CallingUserID(c),
		readinghistory.Filter{Statuses: readinghistory.StatsStatuses, Elsewhere: true})
	if err != nil {
		httputil.InternalError(c, "failed to read the reading history", err)
		return
	}
	c.Header("Cache-Control", "no-store")
	httputil.RespondWithOK(c, readinghistory.Summarize(res, loc))
}

// queryZone reads tz (UTC when absent), answering 400 for one there is not.
func queryZone(c *gin.Context) (*time.Location, bool) {
	tz := c.Query("tz")
	if tz == "" {
		return time.UTC, true
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "Local" {
		httputil.RespondWithBadRequest(c, "tz must be a time zone name such as America/New_York")
		return nil, false
	}
	return loc, true
}

// Get answers the caller's history as JSON, or as a CSV download.
// GET /api/v1/me/reading-history?status=finished,abandoned&from=2026-01-01&to=2026-12-31&tz=America/New_York&elsewhere=false&format=csv
//
// from and to are days in tz (UTC when absent), both included.
func (h *ReadingHistoryHandler) Get(c *gin.Context) { h.serve(c, CallingUserID(c)) }

// serve answers userID's history to the caller.
func (h *ReadingHistoryHandler) serve(c *gin.Context, userID string) {
	loc, ok := queryZone(c)
	if !ok {
		return
	}
	f := readinghistory.Filter{Elsewhere: c.Query("elsewhere") != "false"}
	for s := range strings.SplitSeq(c.Query("status"), ",") {
		if s = strings.TrimSpace(s); s == "" || slices.Contains(f.Statuses, s) {
			continue
		}
		if !slices.Contains(readinghistory.Statuses, s) {
			httputil.RespondWithBadRequest(c, "status must be one or more of "+strings.Join(readinghistory.Statuses, ", "))
			return
		}
		f.Statuses = append(f.Statuses, s)
	}
	for _, b := range []struct {
		name string
		to   *time.Time
		days int
	}{{"from", &f.FinishedFrom, 0}, {"to", &f.FinishedTo, 1}} {
		v := c.Query(b.name)
		if v == "" {
			continue
		}
		d, err := time.ParseInLocation(time.DateOnly, v, loc)
		if err != nil {
			httputil.RespondWithBadRequest(c, b.name+" must be a day such as 2026-01-31")
			return
		}
		*b.to = d.AddDate(0, 0, b.days)
	}
	format := c.DefaultQuery("format", "json")
	if format != "json" && format != "csv" {
		httputil.RespondWithBadRequest(c, "format must be json or csv")
		return
	}

	res, err := readinghistory.For(c.Request.Context(), h.store, h.elsewhere, userID, f)
	if err != nil {
		httputil.InternalError(c, "failed to read the reading history", err)
		return
	}
	if res.Unreadable > 0 {
		readingHistoryLog.Warn("%d records could not be read", res.Unreadable)
	}
	if actor := CallingUserID(c); actor != userID && h.audit != nil {
		h.audit(actor, userID, format, len(res.Rows))
	}
	c.Header("Cache-Control", "no-store")
	if c.Query("download") != "" || format == "csv" {
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="reading-history-%s.%s"`, time.Now().In(loc).Format(time.DateOnly), format))
	}
	if format == "json" {
		httputil.RespondWithOK(c, gin.H{"rows": res.Rows, "count": len(res.Rows), "undated": res.Undated,
			"missing_books": res.MissingBooks, "unreadable": res.Unreadable})
		return
	}
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Status(http.StatusOK)
	if err := readinghistory.WriteCSV(c.Writer, res.Rows, loc); err != nil {
		readingHistoryLog.Warn("download cut short: %v", err)
	}
}
