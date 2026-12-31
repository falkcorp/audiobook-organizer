// file: internal/server/library_held.go
// guid: 1d3f2e70-663f-4856-8d85-ea8a97c94503

package server

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	reviewhandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/review"
)

var errNoHeldStore = errors.New("the list of held files is not available")

// heldImports is what scans and organize held back, newest first, without what
// hidden keeps from the caller. waiting are the ones that settle by themselves,
// needs the ones a person has to look at and has not dismissed.
func (s *Server) heldImports(ctx context.Context, hidden *audiobooks.HiddenNames) (needs, waiting []database.HeldImport, err error) {
	store := s.storeForWiring()
	db, ok := store.(database.HeldImportStore)
	if !ok {
		return nil, nil, errNoHeldStore
	}
	all, err := db.ListHeldImports(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, h := range all {
		if h.BookID != "" {
			// The record goes with the next organize; until then the book may
			// have been placed, trashed or merged.
			b, err := store.GetBookByID(h.BookID)
			if err != nil {
				return nil, nil, err
			}
			if b == nil || !organizer.AwaitsFirstPlacement(b) {
				continue
			}
			if h.NeedsMetadata() {
				// Confirmed since: the next scan places it.
				confirmed, err := database.DetailsConfirmed(store, b.ID, b.MetadataReviewStatus)
				if err != nil {
					return nil, nil, err
				}
				if confirmed {
					continue
				}
			}
		}
		switch {
		case heldHiddenFrom(h, hidden):
		case h.Waits():
			waiting = append(waiting, h)
		case h.DismissedAt == nil:
			needs = append(needs, h)
		}
	}
	newest := func(a, b database.HeldImport) int {
		if c := b.Since.Compare(a.Since); c != 0 {
			return c
		}
		return strings.Compare(a.ID(), b.ID())
	}
	slices.SortFunc(needs, newest)
	slices.SortFunc(waiting, newest)
	return needs, waiting, nil
}

func heldHiddenFrom(h database.HeldImport, hidden *audiobooks.HiddenNames) bool {
	if hidden.Has(h.BookID) || hidden.Mentions(h.Folder) {
		return true
	}
	return slices.ContainsFunc(h.Notes, func(n database.HeldNote) bool {
		return hidden.Mentions(n.Reason) || hidden.Mentions(n.Files...) || slices.ContainsFunc(n.Books, hidden.Has)
	})
}

// listHeldImports answers GET /library/held?show=needs|waiting&limit=&offset=.
func (s *Server) listHeldImports(c *gin.Context) {
	limit, lerr := strconv.Atoi(c.DefaultQuery("limit", "50"))
	offset, oerr := strconv.Atoi(c.DefaultQuery("offset", "0"))
	show := c.DefaultQuery("show", "needs")
	if lerr != nil || oerr != nil || limit < 1 || limit > 200 || offset < 0 || show != "needs" && show != "waiting" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	hidden, ok := s.namesHiddenFrom(c)
	if !ok {
		return
	}
	rows, waiting, err := s.heldImports(c.Request.Context(), hidden)
	if errors.Is(err, errNoHeldStore) {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		httputil.InternalError(c, "failed to list held files", err)
		return
	}
	body := gin.H{"needs": len(rows), "waiting": len(waiting)}
	if show == "waiting" {
		rows = waiting
	}
	body["total"] = len(rows)
	rows = rows[min(offset, len(rows)):min(offset+limit, len(rows))]
	items := make([]gin.H, 0, len(rows))
	for _, h := range rows {
		items = append(items, s.heldItem(h))
	}
	body["items"] = items
	c.JSON(http.StatusOK, body)
}

// heldItem is a record as the page shows it: with a name for the folder and for
// each book the reasons name. A deleted book is left out.
func (s *Server) heldItem(h database.HeldImport) gin.H {
	title, author := filepath.Base(h.Folder), ""
	if h.Folder != "" {
		title, author = scanner.PendingFolderGuess(h.Folder, "")
	}
	notes := make([]gin.H, 0, len(h.Notes))
	for _, n := range h.Notes {
		books := make([]gin.H, 0, len(n.Books))
		for _, id := range n.Books {
			b, err := s.storeForWiring().GetBookByID(id)
			if err != nil || b == nil {
				continue
			}
			if id == h.BookID {
				title = b.Title
			}
			books = append(books, gin.H{"id": id, "title": b.Title, "trashed": b.IsSoftDeleted()})
		}
		notes = append(notes, gin.H{"kind": n.Kind, "reason": n.Reason, "files": n.Files, "file_count": n.FileCount, "books": books})
	}
	return gin.H{"id": h.ID(), "folder": h.Folder, "book_id": h.BookID, "title": title, "author": author,
		"notes": notes, "since": h.Since, "last_tried": h.LastTried}
}

// dismissHeldImport hides an entry until the scan finds something else there.
func (s *Server) dismissHeldImport(c *gin.Context) {
	db, ok := s.storeForWiring().(database.HeldImportStore)
	if !ok {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	ctx, id := c.Request.Context(), c.Param("id")
	hidden, ok := s.namesHiddenFrom(c)
	if !ok {
		return
	}
	all, err := db.ListHeldImports(ctx)
	if err != nil {
		httputil.InternalError(c, "failed to read held files", err)
		return
	}
	h, found := all[id]
	if found && !heldHiddenFrom(h, hidden) {
		found, err = db.DismissHeldImport(ctx, id, time.Now().UTC())
	} else {
		found = false
	}
	if err != nil {
		httputil.InternalError(c, "failed to dismiss the entry", err)
		return
	}
	if !found {
		httputil.RespondWithNotFound(c, "held entry", id)
		return
	}
	c.Status(http.StatusNoContent)
}

// countQueueHeld counts what a scan or organize held back and nobody but a
// person settles. Unfinished downloads are not in it.
func (s *Server) countQueueHeld(ctx context.Context) reviewhandler.SectionCount {
	needs, _, err := s.heldImports(ctx, nil)
	if errors.Is(err, errNoHeldStore) {
		return reviewhandler.Disabled("not_configured", "The list of held files is not available.")
	}
	if err != nil {
		return reviewhandler.Failed("held", err)
	}
	return reviewhandler.Counted(len(needs))
}
