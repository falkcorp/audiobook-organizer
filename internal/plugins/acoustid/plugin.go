// file: internal/plugins/acoustid/plugin.go
// version: 1.15.2
// guid: d4e5f6a7-b8c9-0123-def0-123456789abc
// last-edited: 2026-12-06

// Package acoustid is the UOS plugin for AcoustID fingerprinting operations.
// It wraps the internal dedup.Engine and registers OperationDefs through
// the public pkg/plugin/sdk interface.
package acoustid

import (
	"context"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
)

// Plugin is the AcoustID plugin's live state: the window kind's tool wiring
// and scan probe, and the remote fingerprint worker hub. Its native kinds are
// in kinds*.go; its v2 op shells and their engine/store deps were deleted at
// the tasks flip (F5-18 step 4b).
type Plugin struct {
	// toolsMu guards the window op's tool wiring: SetToolRegistry runs
	// during server startup, the op reads it when dispatched.
	toolsMu      sync.Mutex
	toolResolver fingerprint.ToolResolver
	// scanProbe lets the window op yield to a running library.scan.
	scanProbe libraryScanProbe
	// windowToolsFn replaces tool resolution in tests (fake binaries).
	windowToolsFn func(context.Context) (fingerprint.WindowTools, error)

	// hub is the remote fingerprint worker lease manager, created on first
	// use (WorkerHub); a live acoustid.window-backfill attaches to it.
	hubOnce sync.Once
	hub     *WorkerHub
}

// New constructs an acoustid Plugin.
func New() *Plugin { return &Plugin{} }

// pluginStore is what this plugin reads and writes, measured with an
// empty-interface compiler probe under -gcflags=-e: nine methods, no
// forwarding constraints, plus the four fpwin: sidecar methods the window
// backfill added (2026-09-19). Composed from four small interfaces to stay
// under the interfacebloat limit. It was pluginStore -- 398 methods -- until
// 2026-08-19.
//
// The batched fast paths (ClearAllAcoustIDFingerprints and friends) live on
// *PebbleStore, not on this interface, and are resolved with
// database.AsPebbleStore rather than a bare assertion -- see reset_all.go.
type pluginStore interface {
	pluginBookReader
	pluginFileStore
	pluginBookSigWriter
	windowSidecarStore
}

// pluginBookReader pages through books for the backfill.
type pluginBookReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	// CountAllBooks sizes the backfill progress bar now that the op pages
	// through books instead of loading them all up front.
	CountAllBooks() (int, error)
}

// pluginFileStore reads and writes the book_file rows that carry prints.
type pluginFileStore interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
	// GetBookFileByID hydrates ONE full row. The whole-library ops that
	// rewrite a row they listed as a Core use it instead of GetBookFiles
	// plus a search: GetBookFiles loads every sibling's fingerprint blobs
	// too, and a worker pool multiplies that by its width.
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	GetFilesWithZeroDurationFingerprint(limit, offset int) ([]database.BookFile, int64, error)
	UpdateBookFile(id string, file *database.BookFile) error
}

// pluginBookSigWriter writes the book-level signature.
type pluginBookSigWriter interface {
	// ModifyBook is the book-signature write: a locked read-modify-write of
	// the five BookSig* columns, never GetBookByID -> UpdateBook.
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	// ClearBookSignature deletes a book's signature when re-synthesis finds
	// no usable current-era data.
	ClearBookSignature(id string) error
}

// windowSidecarStore is the part of database.FingerprintWindowStore the
// window backfill uses. It is on database.Store (via BookFileFingerprintStore),
// so a Store-embedding decorator satisfies it through its embedded Store at
// compile time; nothing is type-asserted at run time.
type windowSidecarStore interface {
	GetFingerprintWindows(ref database.FingerprintWindowRef) ([]database.FingerprintWindow, error)
	GetFingerprintWindowFailure(ref database.FingerprintWindowRef) (*database.FingerprintWindowFailure, error)
	ReplaceFingerprintWindows(ref database.FingerprintWindowRef, ws []database.FingerprintWindow) error
	RecordFingerprintWindowFailure(f *database.FingerprintWindowFailure) error
}
