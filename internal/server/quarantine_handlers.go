// file: internal/server/quarantine_handlers.go
// guid: c3d4e5f6-a7b8-9c0d-1e2f-3a4b5c6d7e8f

package server

import (
	"errors"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/quarantine"
	"github.com/gin-gonic/gin"
)

// quarantineBook handles POST /api/v1/audiobooks/:id/quarantine
func (s *Server) quarantineBook(c *gin.Context) {
	id := c.Param("id")
	if s.Ops() == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	var req struct {
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if req.Reason == "" {
		req.Reason = "manually quarantined"
	}

	if err := s.quarantineSvc.QuarantineBook(id, req.Reason); err != nil {
		if errors.Is(err, quarantine.ErrFileShared) {
			httputil.RespondWithConflict(c, err.Error())
			return
		}
		httputil.InternalError(c, "quarantine failed", err)
		return
	}
	httputil.RespondWithOK(c, struct {
		Status string `json:"status"`
		BookID string `json:"book_id"`
	}{Status: "quarantined", BookID: id})
}

// unquarantineBook handles DELETE /api/v1/audiobooks/:id/quarantine
func (s *Server) unquarantineBook(c *gin.Context) {
	id := c.Param("id")
	if s.Ops() == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	if err := s.quarantineSvc.UnquarantineBook(id); err != nil {
		if errors.Is(err, quarantine.ErrFileShared) {
			httputil.RespondWithConflict(c, err.Error())
			return
		}
		httputil.InternalError(c, "unquarantine failed", err)
		return
	}
	httputil.RespondWithOK(c, struct {
		Status string `json:"status"`
		BookID string `json:"book_id"`
	}{Status: "unquarantined", BookID: id})
}

// listQuarantinedBooks handles GET /api/v1/audiobooks/quarantined
func (s *Server) listQuarantinedBooks(c *gin.Context) {
	if s.Ops() == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	params := httputil.ParsePaginationParams(c)
	if aud := audience.FromContext(c.Request.Context()); aud != audience.Everything {
		// The hidden books come out before the page is cut, so the page and the
		// total are of what the caller may see.
		all, err := s.Ops().GetQuarantinedBooks(0, 0)
		if err != nil {
			httputil.InternalError(c, "list quarantined books failed", err)
			return
		}
		all = slices.DeleteFunc(all, func(b database.Book) bool { return !aud.Allows(&b) })
		start := min(params.Offset, len(all))
		httputil.RespondWithOK(c, struct {
			Books []database.Book `json:"books"`
			Total int             `json:"total"`
		}{Books: append([]database.Book{}, all[start:min(start+params.Limit, len(all))]...), Total: len(all)})
		return
	}
	books, err := s.Ops().GetQuarantinedBooks(params.Limit, params.Offset)
	if err != nil {
		httputil.InternalError(c, "list quarantined books failed", err)
		return
	}
	if books == nil {
		books = []database.Book{}
	}
	// Do not swallow this error. It used to be `total, _ :=`, which reported
	// total=0 alongside a non-empty Books array — an incoherent response the
	// caller cannot distinguish from "no quarantined books". The list scan
	// immediately above is failed loudly for the same class of error, and
	// CountQuarantinedBooks walks the same keyspace, so if one fails the other
	// almost certainly did too.
	total, err := s.Ops().CountQuarantinedBooks()
	if err != nil {
		httputil.InternalError(c, "count quarantined books failed", err)
		return
	}
	httputil.RespondWithOK(c, struct {
		Books []database.Book `json:"books"`
		Total int             `json:"total"`
	}{Books: books, Total: total})
}
