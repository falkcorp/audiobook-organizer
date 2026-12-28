// file: internal/server/wire_metadata_routes.go
// guid: d4e5f6a7-b8c9-0123-defa-456789012345

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/gin-gonic/gin"
)

// wireMetadataRoutes registers the metadata domain routes on the protected group.
// Handler instantiation stays in wireHandlers.
func (s *Server) wireMetadataRoutes(
	protected *gin.RouterGroup,
	metadataH *metadatahandler.Handler,
) {
	// Metadata domain (handlers/metadata) — 19 routes relocated from
	// server_lifecycle.go. EXACT paths + perm guards preserved.
	protected.POST("/metadata/batch-update", s.perm(auth.PermLibraryEditMetadata), metadataH.BatchUpdateMetadata)
	protected.POST("/metadata/validate", s.perm(auth.PermLibraryEditMetadata), metadataH.ValidateMetadata)
	protected.GET("/metadata/export", s.perm(auth.PermLibraryView), metadataH.ExportMetadata)
	protected.POST("/metadata/import", s.perm(auth.PermLibraryEditMetadata), metadataH.ImportMetadata)
	protected.GET("/metadata/search", s.perm(auth.PermLibraryView), metadataH.SearchMetadata)
	protected.GET("/metadata/fields", s.perm(auth.PermLibraryView), metadataH.GetMetadataFields)
	// POST /metadata/bulk-fetch applied each book's top search candidate with no
	// apply gate (no score floor, sequence guard or identity check). It had no
	// caller in web/src and is retired: it answers 410 Gone for one release
	// (owner decision D9) and is then removed. The gated path is the
	// library.bulk-metadata-fetch operation, which caches candidates, and the
	// metadata.batch-apply-cached operation, which runs every one through
	// applygate. The stub keeps the edit permission, so an unauthenticated caller
	// still gets 401, a read-only caller 403, and only an allowed caller learns
	// the route is gone.
	protected.POST("/metadata/bulk-fetch", s.perm(auth.PermLibraryEditMetadata),
		gone("POST /api/core/v1/tasks/definitions/books.library.bulk-metadata-fetch/runs to fetch candidates, then POST /api/core/v1/tasks/definitions/books.metadata.batch-apply-cached/runs to apply them through the apply gate"))
	protected.POST("/audiobooks/:id/fetch-metadata", s.perm(auth.PermLibraryEditMetadata), metadataH.FetchAudiobookMetadata)
	protected.POST("/audiobooks/:id/search-metadata", s.perm(auth.PermLibraryEditMetadata), metadataH.SearchAudiobookMetadata)
	protected.POST("/audiobooks/:id/apply-metadata", s.perm(auth.PermLibraryEditMetadata), metadataH.ApplyAudiobookMetadata)
	protected.POST("/audiobooks/:id/mark-no-match", s.perm(auth.PermLibraryEditMetadata), metadataH.MarkAudiobookNoMatch)
	protected.POST("/audiobooks/:id/revert-metadata", s.perm(auth.PermLibraryEditMetadata), metadataH.RevertAudiobookMetadata)
	protected.GET("/audiobooks/:id/metadata-rejections", s.perm(auth.PermLibraryView), metadataH.HandleGetMetadataRejections)
	protected.GET("/audiobooks/:id/outcomes", s.perm(auth.PermLibraryView), metadataH.GetBookOutcomes)
	protected.GET("/audiobooks/:id/cow-versions", s.perm(auth.PermLibraryView), metadataH.ListBookCOWVersions)
	protected.POST("/audiobooks/:id/cow-versions/prune", s.perm(auth.PermLibraryEditMetadata), metadataH.PruneBookCOWVersions)
	protected.POST("/audiobooks/:id/write-back", s.perm(auth.PermLibraryEditMetadata), metadataH.WriteBackAudiobookMetadata)
	protected.PATCH("/audiobooks/:id/rating", s.perm(auth.PermLibraryEditMetadata), metadataH.HandleUpdateBookRating)
	protected.POST("/audiobooks/batch-write-back", s.perm(auth.PermLibraryEditMetadata), metadataH.BatchWriteBackAudiobooks)
	protected.POST("/audiobooks/bulk-write-back", s.perm(auth.PermLibraryEditMetadata), metadataH.HandleBulkWriteBack)

	// Global provider throttles. GET is the read-only diagnostic view (kept by
	// owner decision D73). The two DELETE resets had no caller in the repo
	// (01-P81f); they answer 410 Gone for one release (owner decision D9) and are
	// then removed. They stay on the protected group behind their original edit
	// permission, so an unauthenticated caller still gets 401, a read-only caller
	// still gets 403, and only an allowed caller learns they are gone.
	protected.GET("/metadata/providers/throttles", s.perm(auth.PermLibraryView), metadataH.ListProviderThrottles)
	protected.DELETE("/metadata/providers/throttles", s.perm(auth.PermLibraryEditMetadata), gone(""))
	protected.DELETE("/metadata/providers/throttles/:id", s.perm(auth.PermLibraryEditMetadata), gone(""))

	// Metadata-candidate feedback (thumbs-down / implicit thumbs-up on apply),
	// kept as scoring training data. Recording a label is a metadata judgement,
	// so all three take the edit permission (the export carries user ids).
	protected.POST("/metadata/candidate-feedback", s.perm(auth.PermLibraryEditMetadata), s.handlePutCandidateFeedback)
	protected.DELETE("/metadata/candidate-feedback/:id", s.perm(auth.PermLibraryEditMetadata), s.handleDeleteCandidateFeedback)
	protected.GET("/metadata/candidate-feedback", s.perm(auth.PermLibraryEditMetadata), s.handleExportCandidateFeedback)
}
