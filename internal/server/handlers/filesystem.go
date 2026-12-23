// file: internal/server/handlers/filesystem.go
// guid: c4d5e6f7-a8b9-0123-cdef-012345678901

// Package handlers — FilesystemHandler covers home-directory, filesystem
// browse, exclusion CRUD, import-path CRUD, and the on-demand single-file
// import HTTP endpoints.

package handlers

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/library"
	"github.com/gin-gonic/gin"
)

// -----------------------------------------------------------------------
// Narrow interfaces
// -----------------------------------------------------------------------

// FileImporter is the narrow interface for importing a single file.
type FileImporter interface {
	ImportFile(ctx context.Context, req *importer.ImportFileRequest) (*importer.ImportFileResponse, error)
}

// FilesystemStore is the narrow database interface required by FilesystemHandler.
// CreateOperation is deliberately ABSENT. AddImportPath used to mint a v1
// operations row here and hand the caller its id, which the client then polled
// against /operations/v2 — where it did not exist. Leaving the method off this
// interface makes reintroducing that a compile error rather than something a
// reviewer has to notice.
//
// The import paths are not the store's: they are books' import roots
// (core.library.roots and the rootscan: rows, ruling R19), reached through
// the installed roots service.
type FilesystemStore interface {
	GetDashboardStats() (*database.DashboardStats, error)
	CountBooksByPathPrefix(prefix string) (int, error)
	GetBookByFilePath(path string) (*database.Book, error)
	UpdateBook(id string, book *database.Book) (*database.Book, error)
}

// -----------------------------------------------------------------------
// Handler
// -----------------------------------------------------------------------

// FilesystemHandler handles filesystem-browse, exclusion CRUD,
// import-path CRUD, and on-demand file-import HTTP endpoints.
//
// opEnqueuer reuses SplitBookOpEnqueuer from split_book.go — both
// are in the same package, and the op-registry signature is identical.
type FilesystemHandler struct {
	SkippedDirtyFolders func() int64 // optional last incremental scan summary
	store               FilesystemStore
	fileImporter        FileImporter
	opEnqueuer          SplitBookOpEnqueuer // may be nil
	publisher           topics.Publisher
	rootDir             string
	// autoOrganize reads the library's auto_organize setting NOW. It is a func
	// and not the bool the constructor used to take because the setting changes
	// at runtime (config.Mutate) while a handler is built once: a bool captured
	// at wiring time kept answering with the value from startup, so a request
	// that omitted `organize` would have followed a setting the owner had since
	// turned off (or on). The scan hook reads the live value, and so must this.
	// May be nil (read as off).
	autoOrganize func() bool
	// holds answers whether the caller may organize; see importOrganizer.holds.
	holds PermissionHolds
	// configActor is the request's config writer: an import path is books'
	// import root in core.library.roots (R19), an admin-protected key whose
	// commit's audit record names the request's user. nil refuses every
	// import-path add and remove (fail closed).
	configActor ConfigActorFunc
}

// ConfigActorFunc fills a config writer from the request: who is writing,
// whether the session may change credentials, whether it proves the owner,
// and what the principal may do (the settings routes' own Actor).
type ConfigActorFunc func(c *gin.Context) config.Actor

// autoOrganizeOn reports the auto_organize setting as it is now.
func (h *FilesystemHandler) autoOrganizeOn() bool {
	return h.autoOrganize != nil && h.autoOrganize()
}

// NewFilesystemHandler constructs a FilesystemHandler.
// opEnqueuer may be nil; the handler falls back to a synchronous scan. holds is
// how POST /import/file asks whether the caller may organize (the route itself
// only requires scan.trigger); nil means the caller may not. configActor is
// who an import-path add or remove writes core.library.roots as; nil refuses
// them.
func NewFilesystemHandler(
	store FilesystemStore,
	fileImporter FileImporter,
	opEnqueuer SplitBookOpEnqueuer,
	publisher topics.Publisher,
	rootDir string,
	autoOrganize func() bool,
	holds PermissionHolds,
	configActor ConfigActorFunc,
) *FilesystemHandler {
	return &FilesystemHandler{
		store:        store,
		fileImporter: fileImporter,
		opEnqueuer:   opEnqueuer,
		publisher:    publisher,
		rootDir:      rootDir,
		autoOrganize: autoOrganize,
		holds:        holds,
		configActor:  configActor,
	}
}

// rootsWriter is the request's config writer for an import-path add or
// remove; ok is false (and the refusal answered) when the handler has none.
func (h *FilesystemHandler) rootsWriter(c *gin.Context) (config.Actor, bool) {
	if h.configActor == nil {
		httputil.RespondWithForbidden(c, "import paths cannot be changed: no config writer is wired")
		return config.Actor{}, false
	}
	return h.configActor(c), true
}

// respondRootsWriteError answers a failed import-path add or remove: config's
// permission and protection refusals (core.library.roots is protect admin)
// are 403; anything else (a duplicate path among them) is 400, as HEAD's
// CreateImportPath failure was.
func respondRootsWriteError(c *gin.Context, err error) {
	var protected *coreconfig.ProtectedError
	switch {
	case errors.Is(err, coreconfig.ErrForbidden), errors.As(err, &protected):
		httputil.RespondWithForbidden(c, err.Error())
	default:
		httputil.RespondWithBadRequest(c, err.Error())
	}
}

// -----------------------------------------------------------------------
// Handlers
// -----------------------------------------------------------------------

// CreateExclusion handles POST /api/v1/filesystem/exclusions.
func (h *FilesystemHandler) CreateExclusion(c *gin.Context) {
	var req struct {
		Path string `json:"path" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	dir, err := allowedDir(req.Path)
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if err := roots.CreateExclusion(roots.Installed().Paths(), dir); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	httputil.RespondWithCreated(c, gin.H{"message": "exclusion created"})
}

// RemoveExclusion handles DELETE /api/v1/filesystem/exclusions.
func (h *FilesystemHandler) RemoveExclusion(c *gin.Context) {
	var req struct {
		Path string `json:"path" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	dir, err := allowedDir(req.Path)
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if err := roots.RemoveExclusion(roots.Installed().Paths(), dir); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	httputil.RespondWithNoContent(c)
}

// ListImportPaths handles GET /api/v1/import-paths.
func (h *FilesystemHandler) ListImportPaths(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	all, err := roots.Installed().List(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to list import paths", err)
		return
	}
	folders := make([]ImportPathView, 0, len(all))
	for _, ir := range all {
		folder := importPathView(ir)
		if folder.Enabled {
			_, err := os.Stat(folder.Path)
			folder.Missing = os.IsNotExist(err)
		}
		folders = append(folders, folder)
	}

	// Refresh BookCount with the live value from the cached LibraryStats.
	// Falls back to per-folder CountBooksByPathPrefix when the cache isn't
	// available — e.g., before first warmup.
	if len(folders) > 0 {
		if stats, serr := h.store.GetDashboardStats(); serr == nil && stats != nil && stats.BooksByImportPath != nil {
			for i := range folders {
				if n, ok := stats.BooksByImportPath[folders[i].ID]; ok {
					folders[i].BookCount = n
				}
			}
		} else {
			for i := range folders {
				if cnt, cerr := h.store.CountBooksByPathPrefix(folders[i].Path); cerr == nil {
					folders[i].BookCount = cnt
				}
			}
		}
	}

	var skipped int64
	if h.SkippedDirtyFolders != nil {
		skipped = h.SkippedDirtyFolders()
	}
	httputil.RespondWithOK(c, gin.H{"import_paths": folders, "count": len(folders), "skipped_dirty_folders": skipped})
}

// AddImportPath handles POST /api/v1/import-paths.
func (h *FilesystemHandler) AddImportPath(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	var req struct {
		Path    string `json:"path" binding:"required"`
		Name    string `json:"name" binding:"required"`
		Enabled *bool  `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	// Reject traversal sequences and require an absolute path before the value
	// reaches the store and the directory scanner (go/path-injection). Import
	// roots are intentionally arbitrary absolute directories, so we normalize
	// rather than confine to a fixed root; CleanAbsolutePath's return value is
	// the sanitized path used downstream.
	cleanPath, err := library.CleanAbsolutePath(req.Path)
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	actor, ok := h.rootsWriter(c)
	if !ok {
		return
	}
	enabled := req.Enabled == nil || *req.Enabled
	created, err := roots.Installed().Add(c.Request.Context(), actor, cleanPath, req.Name, enabled)
	if err != nil {
		respondRootsWriteError(c, err)
		return
	}
	folder := importPathView(created)

	// Auto-scan via the v2 op registry when available.
	if folder.Enabled && h.opEnqueuer != nil {
		// Return the id EnqueueOp minted. The client polls this through
		// api.getOperationStatus, which resolves against /operations/v2 only, so
		// the separately-minted v1 id this used to hand back could never complete
		// the poll — the folder list never refreshed its book count.
		folderPath := folder.Path
		params := folderAutoScanParams{
			FolderPath: folderPath,
			FolderID:   folder.ID,
		}
		opID, enqErr := h.opEnqueuer.EnqueueOp(c.Request.Context(), "library.folder-auto-scan", params)
		if enqErr == nil {
			httputil.RespondWithCreated(c, gin.H{"import_path": folder, "scan_operation_id": opID})
			return
		}
		// The folder WAS created, so this still answers 201 — but the scan the
		// caller asked for is not running and no id is advertised for it. That
		// used to be swallowed silently on the one path whose whole purpose is
		// starting a scan; the synchronous fallback below cannot cover it, being
		// gated on opEnqueuer being nil rather than on the enqueue failing.
		slog.Warn("folder auto-scan enqueue failed; folder created without a scan",
			"folder_id", folder.ID, "path", logger.SanitizeLogValue(folder.Path), "err", enqErr)
	}

	// Fallback: synchronous scan when op registry is unavailable.
	//
	// folder.Path is the value the roots service stored from cleanPath above,
	// i.e. the output of library.CleanAbsolutePath, which rejects any
	// relative path and any path whose filepath.Clean form differs from the
	// input (so no traversal sequence survives). It deliberately does NOT
	// confine the path to a root: an import root is by design an arbitrary
	// absolute directory chosen by the operator, and the access control on this
	// value is authn/authz on POST /api/v1/import-paths, not containment.
	// CodeQL does not model that barrier, so suppress the false positive.
	if folder.Enabled && h.opEnqueuer == nil {
		// CodeQL go/path-injection: verified false positive, DISMISSED via the
		// code-scanning API. folder.Path is the value CleanAbsolutePath already
		// produced (it requires an absolute path and rejects any path whose
		// Clean differs), and the route requires auth.PermSettingsManage. This
		// site rests on authn/authz plus that normalization, and deliberately
		// does not claim filesystem containment.
		if _, statErr := os.Stat(folder.Path); statErr == nil {
			books, scanErr := scanner.ScanDirectory(c.Request.Context(), folder.Path, nil)
			if scanErr == nil {
				if len(books) > 0 {
					_ = scanner.ProcessBooks(books, nil)
					// Auto-organize is NOT performed on this fallback. Until
					// 2026-09-02 it ran its own inline loop here -- OrganizeBook
					// then UpdateBook of FilePath -- which was a fourth copy of
					// the organize path and, like the other three, never wrote
					// or repointed a single book_file row: the book pointed at
					// the library copy while its rows still named the source.
					// The row-writing path is library.organize
					// (Service.CommitLanding -> CreateOrganizedVersion), and it
					// needs the operation registry this branch exists to do
					// without. Decline loudly, the way enqueueImportOrganize
					// below already does, rather than move audio with no rows.
					if h.autoOrganizeOn() {
						slog.Warn("folder auto-organize skipped: the operation registry is unavailable and the synchronous fallback does not organize; run library.organize once the registry is up",
							"folder_id", folder.ID, "path", logger.SanitizeLogValue(folder.Path), "books", len(books))
					}
				}
				folder.BookCount = len(books)
				now := time.Now()
				folder.LastScan = &now
				_ = roots.Installed().RecordScan(c.Request.Context(), folder.ID, len(books), now)
			}
		}
	}

	httputil.RespondWithCreated(c, gin.H{"import_path": folder})
}

// RemoveImportPath handles DELETE /api/v1/import-paths/:id.
func (h *FilesystemHandler) RemoveImportPath(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid import path id")
		return
	}
	actor, ok := h.rootsWriter(c)
	if !ok {
		return
	}
	if err := roots.Installed().Remove(c.Request.Context(), actor, id); err != nil {
		var protected *coreconfig.ProtectedError
		switch {
		case errors.Is(err, roots.ErrNoSuchRoot):
			httputil.RespondWithNotFound(c, "import path", idStr)
		case errors.Is(err, coreconfig.ErrForbidden), errors.As(err, &protected):
			httputil.RespondWithForbidden(c, err.Error())
		default:
			httputil.InternalError(c, "failed to remove import path", err)
		}
		return
	}
	httputil.RespondWithNoContent(c)
}

// ImportFile handles POST /api/v1/import.
func (h *FilesystemHandler) ImportFile(c *gin.Context) {
	var req importer.ImportFileRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	result, err := h.fileImporter.ImportFile(c.Request.Context(), &req)
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	if h.publisher != nil {
		h.publisher.BookImported(c.Request.Context(), topics.BookImportedV1{
			BookID:   result.ID,
			Source:   "import",
			FilePath: result.FilePath,
		})
	}

	// req.Organize used to be decoded here and read NOWHERE — not by this
	// handler and not by importer.ImportFile — while the UI checkbox at
	// web/src/pages/Library.tsx defaulted to ON. Every user who left the box
	// ticked got a 201, no warning, and no organize.
	//
	// It is now a tri-state (importer.ImportFileRequest.Organize): an explicit
	// true or false wins in either direction, and an omitted value follows the
	// auto_organize setting. The omitted case matters because the book is
	// created in the "imported" state and only an organize ever moves it to
	// "organized", which is what the ABS surface lists; a client that says
	// nothing used to leave a book that nothing would ever organize.
	if !req.ShouldOrganize(h.autoOrganizeOn()) {
		httputil.RespondWithCreated(c, result)
		return
	}

	// Honored by ENQUEUEING library.organize rather than organizing inline: the
	// op carries ConcurrencyKey "library.organize" (so an import-triggered
	// organize can never run alongside a library-wide one), cancellation, a 4h
	// timeout, permission and capability checks, and the operation rows the UI
	// already renders. An inline organizer call from this handler would have
	// none of those, and would push an organizer dependency into the importer.
	//
	// An EXPLICIT organize:true is never ANDed with auto_organize. That setting
	// governs AUTOMATIC organize, where no user is in the loop; ticking the box
	// is per-request intent, the same class as pressing "Organize Library",
	// which is likewise not gated on it. ANDing them would make an
	// explicitly-ticked checkbox silently do nothing: this same bug wearing a
	// different condition. Symmetrically, an explicit false is never ORed with
	// it: a caller that said no is not organized because the setting is on.
	resp := gin.H{"id": result.ID, "title": result.Title, "file_path": result.FilePath}
	if opID, skipped := h.enqueueImportOrganize(c, req.Organize != nil, result.ID, result.AuthorResolved); skipped != "" {
		resp["organize_skipped"] = skipped
	} else {
		resp["organize_operation_id"] = opID
	}
	httputil.RespondWithCreated(c, resp)
}

// enqueueImportOrganize queues a library.organize run for one freshly-imported
// book; see importOrganizer.enqueue, which both import handlers share.
func (h *FilesystemHandler) enqueueImportOrganize(c *gin.Context, explicit bool, bookID string, authorResolved bool) (string, string) {
	return importOrganizer{opEnqueuer: h.opEnqueuer, rootDir: h.rootDir, holds: h.holds}.enqueue(c, explicit, bookID, authorResolved)
}

// -----------------------------------------------------------------------
// Internal types
// -----------------------------------------------------------------------

// folderAutoScanParams are the parameters for a library.folder-auto-scan op.
// This mirrors server.folderAutoScanOpParams (defined in server/folder_autoscan_op.go)
// but is redeclared here to avoid importing internal/server.
//
// ⚠️ THE COMPILER CANNOT CHECK THIS PAIR. The two structs are coupled only by
// their JSON tags, so a field removed from one and left on the other does not
// fail the build — it silently marshals a key the decoder ignores, or omits one
// it needs. LegacyOpID was dropped from both on 2026-08-22; if you change either
// struct, change the other in the same commit.
type folderAutoScanParams struct {
	FolderPath string `json:"folder_path"`
	FolderID   int    `json:"folder_id"`
}

// libraryOrganizeParams are the parameters for a library.organize op. Like
// folderAutoScanParams above, this mirrors a struct in internal/server
// (server.libraryOrganizeParams, library_core_ops.go:31) and is redeclared here
// to avoid importing that package.
//
// ⚠️ THE COMPILER CANNOT CHECK THIS PAIR — see the warning on
// folderAutoScanParams. If you change either struct, change the other in the
// same commit.
//
// All three fields are mirrored even though this handler only ever sets BookIDs.
// The registry's ConcurrencyKey dedupe BYTE-COMPARES marshalled params against
// the active op's stored params (registry.go:632-670), so the shape this
// produces is not private to this call site — keeping it identical to the
// canonical struct means a field added there cannot silently change what this
// site's bytes compare against.
type libraryOrganizeParams struct {
	FolderPath *string `json:"folder_path,omitempty"`
	// omitzero, not omitempty: an explicit empty list means "organize these
	// zero books" and must survive the marshal for EnqueueOp. omitempty
	// dropped it, and an absent book_ids decodes to nil, which means the
	// whole library. omitzero still omits nil, so today's bytes are unchanged.
	BookIDs            []string `json:"book_ids,omitzero"`
	FetchMetadataFirst bool     `json:"fetch_metadata_first"`
	// RequireReadableAudio mirrors server.libraryOrganizeParams: it turns the
	// organize audio gate on for a run that names its books.
	RequireReadableAudio bool `json:"require_readable_audio,omitempty"`
}

// ImportPathView is an import root in the shape HEAD's /api/v1/import-paths
// answered (roots.ImportRoot's JSON), so the SPA reads it unchanged.
type ImportPathView struct {
	Missing   bool       `json:"missing,omitempty"`
	ID        int        `json:"id"`
	Path      string     `json:"path"`
	Name      string     `json:"name"`
	Enabled   bool       `json:"enabled"`
	CreatedAt time.Time  `json:"created_at"`
	LastScan  *time.Time `json:"last_scan,omitempty"`
	BookCount int        `json:"book_count"`
}

func importPathView(ir roots.ImportRoot) ImportPathView {
	return ImportPathView{ID: ir.ID, Path: ir.Path, Name: ir.Name, Enabled: ir.Enabled,
		CreatedAt: ir.CreatedAt, LastScan: ir.LastScan, BookCount: ir.BookCount}
}

// allowedDir is a request's directory as a library path under a root books
// may read (roots.AllowedPath through books' Scope); the exclusion marker is
// written through that root's confined filesystem, never os.* on the request
// path.
func allowedDir(path string) (library.Path, error) {
	src := roots.Installed().Paths()
	if src == nil {
		return library.Path{}, roots.ErrPathNotAllowed
	}
	return roots.AllowedPath(src, path)
}
