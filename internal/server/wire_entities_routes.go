// file: internal/server/wire_entities_routes.go
// guid: e5f6a7b8-c9d0-1234-efab-567890123456

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	entities "github.com/falkcorp/audiobook-organizer/internal/server/handlers/entities"
	"github.com/gin-gonic/gin"
)

// narratorsGone names where the retired per-book narrator routes point callers.
// Narrators are an ordered credit list (owner decision 2026-10-04), so edits go
// through the book record's narrator credit.
const narratorsGone = "PUT /api/v1/audiobooks/:id (narrator credit; GET returns narrators[])"

// wireEntitiesRoutes registers the entities domain routes (authors, narrators,
// series, works) on the protected group. Handler instantiation stays in wireHandlers.
func (s *Server) wireEntitiesRoutes(
	protected *gin.RouterGroup,
	entitiesH *entities.Handler,
) {
	// Entities domain (migrated from server_lifecycle.go): authors, narrators,
	// series, and works. Paths + permission guards copied verbatim. Sibling
	// /authors/duplicates*, /series/duplicates* and the entity-tag routes stay on
	// *Server / their own handlers. (/authors/duplicates/ai-review* was removed.)
	protected.GET("/authors", s.perm(auth.PermLibraryView), entitiesH.ListAuthors)
	protected.GET("/authors/count", s.perm(auth.PermLibraryView), entitiesH.CountAuthors)
	// Read-only diagnostic: classify author ids as live / tombstoned (self-healing)
	// / dangling, so a dangling-book.AuthorID population can be scoped before repair.
	protected.GET("/authors/ref-audit", s.perm(auth.PermLibraryView), entitiesH.AuditAuthorRefs)
	protected.POST("/authors/merge", s.perm(auth.PermLibraryEditMetadata), entitiesH.MergeAuthors)
	protected.POST("/authors/:id/reclassify-as-narrator", s.perm(auth.PermLibraryEditMetadata), entitiesH.ReclassifyAuthorAsNarrator)
	protected.PUT("/authors/:id/name", s.perm(auth.PermLibraryEditMetadata), entitiesH.RenameAuthor)
	protected.POST("/authors/:id/split", s.perm(auth.PermLibraryEditMetadata), entitiesH.SplitCompositeAuthor)
	protected.POST("/authors/:id/resolve-production", s.perm(auth.PermLibraryEditMetadata), entitiesH.ResolveProductionAuthor)
	protected.GET("/authors/:id/aliases", s.perm(auth.PermLibraryView), entitiesH.GetAuthorAliases)
	protected.POST("/authors/:id/aliases", s.perm(auth.PermLibraryEditMetadata), entitiesH.CreateAuthorAlias)
	protected.DELETE("/authors/:id/aliases/:aliasId", s.perm(auth.PermLibraryDelete), entitiesH.DeleteAuthorAlias)
	protected.GET("/authors/:id/books", s.perm(auth.PermLibraryView), entitiesH.GetAuthorBooks)
	// Registered AFTER the /authors/:id/* sub-resources and after the static
	// /authors/count and /authors/ref-audit siblings: gin ranks static segments
	// above the :id wildcard, so ordering here is for readability, not routing.
	protected.GET("/authors/:id", s.perm(auth.PermLibraryView), entitiesH.GetAuthor)
	protected.DELETE("/authors/:id", s.perm(auth.PermLibraryDelete), entitiesH.DeleteAuthor)
	protected.POST("/authors/bulk-delete", s.perm(auth.PermLibraryDelete), entitiesH.BulkDeleteAuthors)

	protected.GET("/narrators", s.perm(auth.PermLibraryView), entitiesH.ListNarrators)
	protected.GET("/narrators/count", s.perm(auth.PermLibraryView), entitiesH.CountNarrators)
	// Review → Authors, Narrators view (narrator_dupes.go).
	protected.GET("/narrators/duplicates", s.perm(auth.PermLibraryView), s.listNarratorDuplicates)
	protected.POST("/narrators/merge", s.perm(auth.PermLibraryEditMetadata), s.mergeNarrators)
	// Review → Authors, Publishers view (publisher_dupes.go).
	protected.GET("/publishers/duplicates", s.perm(auth.PermLibraryView), s.listPublisherDuplicates)
	protected.POST("/publishers/merge", s.perm(auth.PermLibraryEditMetadata), s.mergePublishers)
	protected.GET("/audiobooks/:id/narrators", s.perm(auth.PermLibraryView), gone(narratorsGone))
	protected.PUT("/audiobooks/:id/narrators", s.perm(auth.PermLibraryEditMetadata), gone(narratorsGone))

	protected.GET("/series", s.perm(auth.PermLibraryView), entitiesH.ListSeries)
	protected.GET("/series/count", s.perm(auth.PermLibraryView), entitiesH.CountSeries)
	protected.PATCH("/series/:id", s.perm(auth.PermLibraryEditMetadata), entitiesH.UpdateSeriesName)
	protected.GET("/series/:id/books", s.perm(auth.PermLibraryView), entitiesH.GetSeriesBooks)
	protected.PUT("/series/:id/name", s.perm(auth.PermLibraryEditMetadata), entitiesH.RenameSeries)
	protected.POST("/series/:id/split", s.perm(auth.PermLibraryEditMetadata), entitiesH.SplitSeries)
	protected.DELETE("/series/:id", s.perm(auth.PermLibraryDelete), entitiesH.DeleteEmptySeries)
	protected.POST("/series/bulk-delete", s.perm(auth.PermLibraryDelete), entitiesH.BulkDeleteSeries)

	protected.GET("/works", s.perm(auth.PermLibraryView), entitiesH.ListWorks)
	protected.POST("/works", s.perm(auth.PermLibraryEditMetadata), entitiesH.CreateWork)
	protected.GET("/works/:id", s.perm(auth.PermLibraryView), entitiesH.GetWork)
	protected.PUT("/works/:id", s.perm(auth.PermLibraryEditMetadata), entitiesH.UpdateWork)
	protected.DELETE("/works/:id", s.perm(auth.PermLibraryDelete), entitiesH.DeleteWork)
	protected.GET("/works/:id/books", s.perm(auth.PermLibraryView), entitiesH.ListWorkBooks)
	protected.GET("/work", s.perm(auth.PermLibraryView), entitiesH.ListWork)
	protected.GET("/work/stats", s.perm(auth.PermLibraryView), entitiesH.GetWorkStats)
}
