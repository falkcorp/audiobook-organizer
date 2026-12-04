// file: internal/server/wire_chapters_routes.go
// version: 1.0.0
// guid: 4a7f1e93-b2c6-4d08-95e1-6c3d0f8a2b74
// last-edited: 2026-12-03

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	chaptershandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/chapters"
	"github.com/gin-gonic/gin"
)

// wireChaptersRoutes registers the chapter review queue (GET only, library.view,
// the same guard as the universal review list). It writes nothing.
func (s *Server) wireChaptersRoutes(protected *gin.RouterGroup, h *chaptershandler.Handler) {
	protected.GET("/chapters/review", s.perm(auth.PermLibraryView), h.ListReview)
}
