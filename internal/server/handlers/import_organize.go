// file: internal/server/handlers/import_organize.go
// guid: 6c1f0e52-8a4b-4d7e-9b35-2f7d1a90c4e8

package handlers

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// organizeDeniedReason is the organize_skipped answer for an explicit
// organize:true from a caller who may import (scan.trigger) but not organize.
const organizeDeniedReason = "permission denied: " + string(auth.PermLibraryOrganize)

// organizeNeedsMetadataReason is the organize_skipped answer when only the
// auto_organize setting asked for the organize.
const organizeNeedsMetadataReason = "it needs metadata first; apply a match or edit its details, or organize it yourself"

// importOrganizer is what an import endpoint needs to queue library.organize for
// a book it just created: how a job is started and the library root. It is
// shared by POST /api/v1/import/file (FilesystemHandler) and
// POST /api/v1/import/folder (ImportFolderHandler) so the author and
// root guards below are written once and cannot drift between the two.
type importOrganizer struct {
	start   taskstart.Starter
	rootDir string
}

// of is what c's caller holds. A nil h holds nothing: a handler the server did
// not wire never organizes on a caller's say-so.
func (h PermissionHolds) of(c *gin.Context) func(auth.Permission) bool {
	return func(p auth.Permission) bool { return h != nil && h(c, p) }
}

// enqueue queues a library.organize run for one freshly-imported
// book. It returns (opID, "") when a run was queued, or ("", reason) when none
// was — the caller reports the reason rather than leaving a bare 201 to imply
// an organize that never happened.
//
// explicit says the caller asked for the organize (organize:true in the body)
// rather than the auto_organize setting turning it on. Both import routes
// require scan.trigger, not library.organize, so an explicit request is judged
// here, first, against library.organize: a caller without it keeps the import
// and is told "permission denied: library.organize" instead of having files
// moved on its say-so. An organize that auto_organize turned on is the
// library's own policy, not this caller's request, and is not judged.
//
// The book is identified by ID, never by path: OrganizeOneBook os.Renames the
// file under RootDir, so a FilePath captured before the run is stale after it.
//
// A failed start is reported, not inferred: the import succeeded, the organize
// did not happen.
func (o importOrganizer) enqueue(ctx context.Context, can func(auth.Permission) bool, explicit bool, bookID string, authorResolved bool) (string, string) {
	importLog := logger.New("import")
	if explicit && !can(auth.PermLibraryOrganize) {
		importLog.Warn("organize requested for book %s by a caller without %s; the book was imported but not organized",
			logger.SanitizeLogValue(bookID), auth.PermLibraryOrganize)
		return "", organizeDeniedReason
	}
	if !authorResolved {
		// The SECOND gate, and the one that kept organize-on-import inert for
		// untagged files even after the book_file gate was closed.
		// FilterBooksNeedingOrganization defers any book whose author does not
		// resolve (internal/organizer/service.go:715) rather than baking the
		// placeholder into its path -- the 2026-08-11 mass-reorganize
		// mechanism. That deferral is CORRECT; queueing an op that is
		// guaranteed to hit it, and then reporting an op id for it, is not.
		//
		// Declining here is the same contract as the guards below: the import
		// succeeded, the organize did not, and the caller is told which.
		importLog.Warn("organize requested but book %s has no resolved author; organize would defer it", logger.SanitizeLogValue(bookID))
		return "", "book has no resolved author — fetch metadata first, then organize"
	}
	if o.rootDir == "" {
		// organizer.ensureUnderRoot already fails closed on an empty root
		// (filepath.Clean("") is ".", which no generated relative path
		// prefix-matches), so nothing would be moved to a CWD-relative path.
		// This guard exists so the caller is not handed an op id for a run
		// guaranteed to fail every book. Mirrors the other guards here.
		importLog.Warn("organize requested for book %s but root_dir is not set", logger.SanitizeLogValue(bookID))
		return "", "root_dir is not configured"
	}
	if !explicit {
		// The rule of every automatic organize (organizer.Request.
		// RequireConfirmedMetadata), and nobody has confirmed the details of a
		// book created a moment ago: a queued run could only hold it back.
		return "", organizeNeedsMetadataReason
	}
	opID, err := o.start.Start(ctx, taskstart.Request{Kind: "books.library.organize", Params: libraryOrganizeParams{
		// A person's request, so no gate holds it (server.organizeEnforcesAudioGate).
		BookIDs: []string{bookID},
	}})
	if err != nil {
		importLog.Warn("organize enqueue failed for book %s; the book was imported but not organized: %s",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
		return "", "enqueue failed"
	}
	if opID == "" {
		// Core answers no id when it holds a start to join a later run (a
		// Debounce kind). library.organize is not one today, but an empty
		// organize_operation_id would advertise an organize nobody can follow.
		importLog.Warn("organize enqueued for book %s with no op id; not advertising one", logger.SanitizeLogValue(bookID))
		return "", "organize queued without a trackable id"
	}
	return opID, ""
}
