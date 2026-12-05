// file: internal/server/handlers/operations/interfaces.go
// version: 1.6.1
// guid: 37502068-5061-401b-841e-0b191567f0bf
// last-edited: 2026-11-09

// Narrow dependency interfaces for the operations domain handlers (scan /
// organize / optimize / transcode triggers, operation status / logs / result /
// changes / revert, stale-op management, and DB optimize). Each interface
// lists only what the handlers actually call so package operations stays
// decoupled from the concrete scheduler / registry / pipeline / store
// implementations and never imports package server (which would create an
// import cycle).
//
// Tasks and the maintenance window moved to handlers.SchedulerHandler
// (TODO.md scheduler-config item, 2026-08-22); Scheduler below is kept
// unused for the same reason the getScheduler field is in handler.go.

package operations

import (
	"context"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scheduler"
)

// The operations handler's database surface, grouped by what each part is for.
//
// OperationsStore previously embedded database.BookStore with the note
// "structural satisfaction requires the full" — accurate until #2566 narrowed the
// sweep/audit parameters that demanded it. The constraint is now
// sweep.fileAuditor (one method) and sweep.tombstoneSweeper (three).
type operationsBookStore interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetBookByID(id string) (*database.Book, error)
	ListBookTombstones(limit int) ([]database.Book, error)
	DeleteBookTombstone(id string) error
}

type operationsContributorStore interface {
	CreateAuthor(name string) (*database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	SetBookAuthors(bookID string, authors []database.BookAuthor) error
	CreateNarrator(name string) (*database.Narrator, error)
	GetNarratorByName(name string) (*database.Narrator, error)
	SetBookNarrators(bookID string, narrators []database.BookNarrator) error
}

type operationsRecordStore interface {
	GetOperationByID(id string) (*database.Operation, error)
	// GetOperationV2 backs GetOperationResult's v2 lookup. The result route is
	// the only place a completed run's payload is readable — rowToResponse
	// (operations_v2_handlers.go) deliberately omits ResultData because the same
	// function renders the LIST, where result blobs would balloon every row — so
	// an op that writes its result to the v2 row and not here has no reader at
	// all. Adding this is what lets a def stop minting a v1 row.
	GetOperationV2(id string) (*database.OperationV2Row, error)
	GetOperationChanges(operationID string) ([]*database.OperationChange, error)
	GetRecentOperations(limit int) ([]database.Operation, error)
	// ListOperationsV2Since backs the pause state's running-op lists, through
	// database.ListRecentOperationsV2 (which takes an OperationsV2SinceLister).
	// Never call it directly with a zero since: that decodes and sorts the whole
	// v2 table.
	ListOperationsV2Since(since time.Time, limit int) ([]database.OperationV2Row, error)
	UpdateOperationStatus(id, status string, progress, total int, message string) error
}

// OperationsStore is kept as a composition so the declaration stays narrow.
// database.SettingsStore is embedded rather than method-listed: it is four
// methods and already the right size — using a domain piece is the goal.
type OperationsStore interface {
	database.SettingsStore
	operationsBookStore
	operationsContributorStore
	operationsRecordStore
}

// OperationsRegistry is the narrow operations-registry subset the operations
// handlers once required: EnqueueOp (scan / organize / optimize / transcode
// starters) and Cancel (the unrouted CancelOperation's v2 path). No handler
// method in this package calls either since CancelOperation was deleted
// (2026-10-09, 01-P3); kept for New's signature, like Scheduler below. The
// variadic opts param on EnqueueOp is preserved so the concrete
// *opsregistry.Registry satisfies the interface.
type OperationsRegistry interface {
	EnqueueOp(ctx context.Context, defID string, params any, opts ...opsregistry.EnqueueOption) (string, error)
	Cancel(opID string) error
}

// Scheduler is the narrow *scheduler.TaskScheduler subset the task and
// maintenance-window handlers used before they moved to
// handlers.SchedulerHandler (which declares its own structurally-identical
// copy, since this package cannot import package handlers without a cycle).
// Unused here since that move; kept only because removing it means narrowing
// New's getScheduler param, which cascades to every operations.New call
// site — out of scope for that mechanical extraction. See the getScheduler
// field's doc comment in handler.go for the fuller reasoning.
type Scheduler interface {
	ListTasks() []scheduler.TaskInfo
	RunTaskManual(name string) (*database.Operation, error)
	RunMaintenanceWindow(ctx context.Context) (scheduler.MaintenanceRunResult, error)
	IsMaintenanceRunning() bool
	GetLastMaintenanceRunDate() string
}

// ScanCanceler is the narrow *aiscan.PipelineManager subset the unrouted
// CancelOperation used to cancel an in-flight AI scan by scan ID. Unused since
// CancelOperation was deleted (2026-10-09, 01-P3); kept for New's signature,
// like Scheduler above.
type ScanCanceler interface {
	CancelScan(scanID int) error
}

// AIScanLister is the narrow *database.AIScanStore subset the unrouted
// CancelOperation used to find the AI scan whose OperationID matched the op
// being canceled. Unused since that deletion (2026-10-09, 01-P3); kept for
// New's signature, like Scheduler above.
type AIScanLister interface {
	ListScans() ([]database.Scan, error)
}
