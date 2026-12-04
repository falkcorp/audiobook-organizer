// file: internal/server/handlers/import_folder.go
// version: 1.0.0
// guid: 2371690a-d527-478a-8934-5ac405fc3dac
// last-edited: 2026-11-29

package handlers

import (
	"context"
	"errors"
	"io/fs"
	"net/http"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/plugin"
	"github.com/gin-gonic/gin"
)

// FolderImporter is the narrow interface for importing a folder as one book.
type FolderImporter interface {
	ImportFolder(ctx context.Context, req *importer.ImportFolderRequest) (*importer.ImportFolderResponse, error)
}

// PermissionHolds reports whether the request's caller holds p, writing no
// response: the question a route's permission middleware asks, for a decision
// that is not a refusal of the whole request. The server passes the same
// semantics as its route middleware (auth disabled, first-run bypass).
type PermissionHolds func(c *gin.Context, p auth.Permission) bool

// organizeDeniedReason is the organize_skipped answer for an explicit
// organize:true from a caller who may import (scan.trigger) but not organize.
const organizeDeniedReason = "permission denied: " + string(auth.PermLibraryOrganize)

// ImportFolderHandler serves POST /api/v1/import/folder.
type ImportFolderHandler struct {
	importer  FolderImporter
	publisher EventPublisher // may be nil
	organizer importOrganizer
	// autoOrganize reads the library's auto_organize setting NOW, per request,
	// for the same reason FilesystemHandler.autoOrganize does. May be nil (off).
	autoOrganize func() bool
	// holds answers whether the caller holds a permission. nil holds nothing:
	// a handler the server did not wire never organizes on a caller's say-so.
	holds PermissionHolds
}

// NewImportFolderHandler constructs an ImportFolderHandler. opEnqueuer, rootDir
// and autoOrganize are what POST /api/v1/import/file's handler is built with
// (NewFilesystemHandler): they decide whether and how the created book is
// organized. opEnqueuer may be nil; autoOrganize may be nil (read as off).
// holds is how the handler asks whether the caller may organize (the route
// itself only requires scan.trigger); nil means the caller may not.
func NewImportFolderHandler(
	folderImporter FolderImporter,
	publisher EventPublisher,
	opEnqueuer SplitBookOpEnqueuer,
	rootDir string,
	autoOrganize func() bool,
	holds PermissionHolds,
) *ImportFolderHandler {
	return &ImportFolderHandler{
		importer:     folderImporter,
		publisher:    publisher,
		organizer:    importOrganizer{opEnqueuer: opEnqueuer, rootDir: rootDir},
		autoOrganize: autoOrganize,
		holds:        holds,
	}
}

// ImportFolder handles POST /api/v1/import/folder.
//
// Body: {"folder_path": "<directory>", "organize": <bool, optional>}. 201 with
// the created book and its files in chapter order. The import itself never
// moves a file. "organize" is the same tri-state POST /api/v1/import/file takes:
// omitted follows the auto_organize setting, an explicit true or false wins. When
// it resolves to true the handler queues library.organize for the book and the
// response carries organize_operation_id, or organize_skipped with the reason
// none was queued. An explicit "organize" also needs library.organize (the route
// itself needs only scan.trigger): without it the book is imported and
// organize_skipped says "permission denied: library.organize". Refusals, all before anything is created: 400 (not a
// directory, no audio, audio in sub-folders, a symlinked audio file in the
// folder, more files than one book may have, audio that cannot be read), 403
// (the folder, or a linked sub-folder, resolves outside the allowed
// directories), 404 (no such folder), 409 (a book or file of the folder is
// already in the library, code CONFLICT; or the folder is still downloading,
// code FOLDER_HELD), 503 (the book_file lookup is not ready yet; retry). The link rule holds at listing time: a file swapped for a link
// after the folder was listed is not detected here (read-side enforcement is
// separate). 500 with code IMPORT_INCOMPLETE and book_id means the book was
// created without all of its files, or its files could not be read back; the
// book is left in place.
//
// The call is synchronous: it answers when the book and its rows exist, and
// there is nothing to poll. A hashing pass over a large folder is why it can
// take a while. If the response is lost, repeating the request answers 409
// naming the book the first call created (it is not created twice).
func (h *ImportFolderHandler) ImportFolder(c *gin.Context) {
	var req importer.ImportFolderRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	result, err := h.importer.ImportFolder(c.Request.Context(), &req)
	if err != nil {
		respondImportFolderError(c, err)
		return
	}

	if h.publisher != nil {
		h.publisher.Publish(c.Request.Context(), plugin.NewEvent(plugin.EventBookImported, result.ID, map[string]any{
			"file_path": result.FolderPath,
			"source":    "import-folder",
		}))
	}
	if req.ShouldOrganize(h.autoOrganize != nil && h.autoOrganize()) {
		// See FilesystemHandler.ImportFile: an explicit organize:true is never
		// ANDed with auto_organize and an explicit false is never ORed with it.
		if req.Organize != nil && !h.mayOrganize(c) {
			// The route requires scan.trigger, not library.organize: a caller
			// who may import must not be able to move files by asking for it.
			// The import itself stands; the skip is reported like any other.
			// An omitted flag that auto_organize turned on is the library's own
			// policy, not this caller's request, and is not judged here.
			result.OrganizeSkipped = organizeDeniedReason
		} else if opID, skipped := h.organizer.enqueue(c.Request.Context(), result.ID, result.AuthorResolved); skipped != "" {
			result.OrganizeSkipped = skipped
		} else {
			result.OrganizeOperationID = opID
		}
	}
	httputil.RespondWithCreated(c, result)
}

// mayOrganize reports whether the caller holds library.organize.
func (h *ImportFolderHandler) mayOrganize(c *gin.Context) bool {
	return h.holds != nil && h.holds(c, auth.PermLibraryOrganize)
}

func respondImportFolderError(c *gin.Context, err error) {
	var incomplete *importer.FolderImportIncompleteError
	var claimed *importer.FolderAlreadyImportedError
	var held *importer.FolderHeldError
	switch {
	case errors.Is(err, fileops.ErrPathNotAllowed):
		httputil.RespondWithForbidden(c, err.Error())
	case errors.Is(err, fs.ErrNotExist):
		httputil.RespondWithNotFound(c, "folder", "")
	case errors.As(err, &claimed):
		httputil.RespondWithErrorFields(c, http.StatusConflict, err.Error(), "CONFLICT",
			map[string]any{"owners": claimed.Owners, "files_already_imported": claimed.Files})
	case errors.As(err, &held):
		httputil.RespondWithErrorFields(c, http.StatusConflict, err.Error(), "FOLDER_HELD",
			map[string]any{"reason": held.Reason, "paths": held.Paths, "held": held.Count})
	case errors.As(err, &incomplete):
		httputil.RespondWithErrorFields(c, http.StatusInternalServerError, err.Error(), "IMPORT_INCOMPLETE",
			map[string]any{"book_id": incomplete.BookID})
	case errors.Is(err, importer.ErrFolderNotDirectory),
		errors.Is(err, importer.ErrFolderNoAudio),
		errors.Is(err, importer.ErrFolderNestedAudio),
		errors.Is(err, importer.ErrFolderBadLink),
		errors.Is(err, importer.ErrFolderUnreadableAudio),
		errors.Is(err, importer.ErrFolderTooManyFiles):
		httputil.RespondWithBadRequest(c, err.Error())
	case errors.Is(err, database.ErrOwnershipLookupIncomplete),
		errors.Is(err, database.ErrBookFilesWithHashUnavailable):
		httputil.RespondWithServiceUnavailable(c, err.Error())
	default:
		httputil.InternalError(c, "folder import failed", err)
	}
}
