// file: internal/server/wire_chapters_routes.go
// guid: 4a7f1e93-b2c6-4d08-95e1-6c3d0f8a2b74

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	chaptershandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/chapters"
	"github.com/gin-gonic/gin"
)

// wireChaptersRoutes registers the chapter review queue (GET only). It writes
// nothing, but it requires library.edit_metadata and not library.view: a miss
// derives the queue from the whole library, and the list is the curator's
// worklist, so it is not offered to every viewer.
func (s *Server) wireChaptersRoutes(protected *gin.RouterGroup, h *chaptershandler.Handler, cp *chaptershandler.CopyHandler) {
	protected.GET("/chapters/review", s.perm(auth.PermLibraryEditMetadata), h.ListReview)
	// Copy another copy's chapter markers onto a single-file book that has none
	// (chaptercopy decides whether the two files are the same recording).
	protected.POST("/audiobooks/:id/chapters/copy-from", s.perm(auth.PermLibraryEditMetadata), cp.CopyFrom)
}
