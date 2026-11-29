// file: internal/server/handlers/import_folder.go
// version: 1.0.0
// guid: 2371690a-d527-478a-8934-5ac405fc3dac
// last-edited: 2026-11-29

package handlers

import (
	"errors"
	"io/fs"
	"net/http"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/plugin"
	"github.com/gin-gonic/gin"
)

// FolderImporter is the narrow interface for importing a folder as one book.
type FolderImporter interface {
	ImportFolder(req *importer.ImportFolderRequest) (*importer.ImportFolderResponse, error)
}

// ImportFolderHandler serves POST /api/v1/import/folder.
type ImportFolderHandler struct {
	importer  FolderImporter
	publisher EventPublisher // may be nil
}

// NewImportFolderHandler constructs an ImportFolderHandler.
func NewImportFolderHandler(folderImporter FolderImporter, publisher EventPublisher) *ImportFolderHandler {
	return &ImportFolderHandler{importer: folderImporter, publisher: publisher}
}

// ImportFolder handles POST /api/v1/import/folder.
//
// Body: {"folder_path": "<directory>"}. 201 with the created book and its files
// in chapter order. It never organizes: the caller organizes by book id
// afterwards. Refusals, all before anything is created: 400 (not a directory,
// no audio, audio in sub-folders, a symlinked audio file in the folder, more
// files than one book may have), 403 (the folder, or a linked sub-folder, resolves
// outside the allowed directories), 404 (no such folder), 409 (a book or file of
// the folder is already in the library), 503 (the book_file lookup is not ready
// yet; retry). The link rule holds at listing time: a file swapped for a link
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

	result, err := h.importer.ImportFolder(&req)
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
	httputil.RespondWithCreated(c, result)
}

func respondImportFolderError(c *gin.Context, err error) {
	var incomplete *importer.FolderImportIncompleteError
	var claimed *importer.FolderAlreadyImportedError
	switch {
	case errors.Is(err, fileops.ErrPathNotAllowed):
		httputil.RespondWithForbidden(c, err.Error())
	case errors.Is(err, fs.ErrNotExist):
		httputil.RespondWithNotFound(c, "folder", "")
	case errors.As(err, &claimed):
		httputil.RespondWithErrorFields(c, http.StatusConflict, err.Error(), "CONFLICT",
			map[string]any{"owners": claimed.Owners, "files_already_imported": claimed.Files})
	case errors.As(err, &incomplete):
		httputil.RespondWithErrorFields(c, http.StatusInternalServerError, err.Error(), "IMPORT_INCOMPLETE",
			map[string]any{"book_id": incomplete.BookID})
	case errors.Is(err, importer.ErrFolderNotDirectory),
		errors.Is(err, importer.ErrFolderNoAudio),
		errors.Is(err, importer.ErrFolderNestedAudio),
		errors.Is(err, importer.ErrFolderBadLink),
		errors.Is(err, importer.ErrFolderTooManyFiles):
		httputil.RespondWithBadRequest(c, err.Error())
	case errors.Is(err, database.ErrOwnershipLookupIncomplete),
		errors.Is(err, database.ErrBookFilesWithHashUnavailable):
		httputil.RespondWithServiceUnavailable(c, err.Error())
	default:
		httputil.InternalError(c, "folder import failed", err)
	}
}
