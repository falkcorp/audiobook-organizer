// file: internal/server/handlers/reading_history.go
// guid: 0de6ad4f-4d50-431f-86c0-abdbb7282a57

package handlers

import (
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/readinghistory"
)

// ReadingHistoryHandler serves the caller's own reading history.
type ReadingHistoryHandler struct {
	store     readinghistory.Store
	elsewhere readinghistory.ElsewhereStore
}

// NewReadingHistoryHandler wires the history. elsewhere may be nil: the library's
// books are then the whole history.
func NewReadingHistoryHandler(store readinghistory.Store, elsewhere readinghistory.ElsewhereStore) *ReadingHistoryHandler {
	return &ReadingHistoryHandler{store: store, elsewhere: elsewhere}
}

// Get answers the caller's history as JSON, or as a CSV download.
// GET /api/v1/me/reading-history?status=finished,abandoned&from=2026-01-01&to=2026-12-31&tz=America/New_York&elsewhere=false&format=csv
//
// from and to are days in tz (UTC when absent), both included.
func (h *ReadingHistoryHandler) Get(c *gin.Context) {
	loc := time.UTC
	if tz := c.Query("tz"); tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil || tz == "Local" {
			httputil.RespondWithBadRequest(c, "tz must be a time zone name such as America/New_York")
			return
		}
		loc = l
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

	res, err := readinghistory.For(c.Request.Context(), h.store, h.elsewhere, CallingUserID(c), f)
	if err != nil {
		httputil.InternalError(c, "failed to read the reading history", err)
		return
	}
	if res.Unreadable > 0 {
		slog.Warn("reading history: some records could not be read", "unreadable", res.Unreadable)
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
		slog.Warn("reading history: download cut short", "err", err)
	}
}
