// file: internal/server/bulk_apply_preview_report.go
// guid: 15c79ae3-961e-4d73-bbd8-ddff2e715f08

package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// bulkApplyPreviewReport is one page of a bulk-apply dry run's report. The
// counts cover every row the caller may see, whatever filter chose the page.
type bulkApplyPreviewReport struct {
	Operation *database.Operation `json:"operation"`
	Results   []json.RawMessage   `json:"results"`
	// Total is the number of rows that match the filters.
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
	// ByVerdict counts the rows as apply, blocked and skipped.
	ByVerdict map[string]int `json:"by_verdict"`
	// ByReason counts the blocked and skipped rows by their first reason.
	ByReason map[string]int `json:"by_reason"`
	// OnlyRefusal counts the blocked rows that a single reason holds back: with
	// it gone, every other check of the gate passes.
	OnlyRefusal map[string]int `json:"only_refusal"`
	// UnreadableRows is the number of rows whose stored JSON did not decode.
	UnreadableRows int `json:"unreadable_rows"`
	// SiblingIndexUnreadable is the number of books the run's sibling-part index
	// could not read.
	SiblingIndexUnreadable int `json:"sibling_index_unreadable"`
}

// previewReportFilter picks report rows. An empty field matches every row.
type previewReportFilter struct {
	Verdict, Reason, OnlyRefusal string
}

func (f previewReportFilter) match(r bulkApplyPreviewRow) bool {
	return (f.Verdict == "" || r.Verdict == f.Verdict) &&
		(f.Reason == "" || r.Reason == f.Reason) &&
		(f.OnlyRefusal == "" || r.onlyRefusal() == f.OnlyRefusal)
}

// onlyRefusal is the one reason that blocks the row, or "" when several do or
// the gate did not refuse it.
func (r bulkApplyPreviewRow) onlyRefusal() string {
	if r.Verdict != previewVerdictBlocked || len(r.Refusals) != 1 {
		return ""
	}
	return r.Refusals[0]
}

// buildPreviewReport counts rows and cuts the page out of the ones f matches.
func buildPreviewReport(rows []database.OperationResult, hidden audiobooks.HiddenSet, f previewReportFilter, limit, offset int) bulkApplyPreviewReport {
	rep := bulkApplyPreviewReport{
		Results: []json.RawMessage{}, Limit: limit, Offset: offset,
		ByVerdict: map[string]int{}, ByReason: map[string]int{}, OnlyRefusal: map[string]int{},
	}
	for _, r := range rows {
		if r.BookID == previewIndexRowID {
			var idx previewIndexRow
			if json.Unmarshal([]byte(r.ResultJSON), &idx) == nil {
				rep.SiblingIndexUnreadable = idx.UnreadableBooks
			}
			continue
		}
		if hidden.Has(r.BookID) {
			continue
		}
		var row bulkApplyPreviewRow
		if err := json.Unmarshal([]byte(r.ResultJSON), &row); err != nil {
			rep.UnreadableRows++
			continue
		}
		rep.ByVerdict[row.Verdict]++
		if row.Reason != "" {
			rep.ByReason[row.Reason]++
		}
		if only := row.onlyRefusal(); only != "" {
			rep.OnlyRefusal[only]++
		}
		if !f.match(row) {
			continue
		}
		if rep.Total >= offset && len(rep.Results) < limit {
			rep.Results = append(rep.Results, json.RawMessage(r.ResultJSON))
		}
		rep.Total++
	}
	return rep
}

// serveBulkApplyPreviewReport answers GET /operations/:id/results for a
// bulk-apply dry run the caller may view.
// Query params: limit, offset, verdict, reason, only_refusal.
func (s *Server) serveBulkApplyPreviewReport(c *gin.Context, view tasks.RunView) {
	ctx := c.Request.Context()
	hidden, err := audiobooks.HiddenFrom(ctx, s.Ops())
	if err != nil {
		httputil.InternalError(c, "failed to read which books are hidden", err)
		return
	}
	rows, err := runrecords.New(s.runRowsClient()).Results(ctx, string(view.ID))
	if err != nil {
		httputil.InternalError(c, "failed to get the dry run's report", err)
		return
	}
	page := httputil.ParsePaginationParams(c)
	rep := buildPreviewReport(rows, hidden, previewReportFilter{
		Verdict:     strings.TrimSpace(c.Query("verdict")),
		Reason:      strings.TrimSpace(c.Query("reason")),
		OnlyRefusal: strings.TrimSpace(c.Query("only_refusal")),
	}, page.Limit, page.Offset)
	if rep.UnreadableRows > 0 {
		coreRunsLog.Warn("dry run %s: %d report rows did not decode", logger.SanitizeLogValue(string(view.ID)), rep.UnreadableRows)
	}
	rep.Operation = s.opTextFor(c, coreRunAsOperation(view, bulkApplyPreviewOpID))
	c.JSON(http.StatusOK, gin.H{"data": rep})
}
