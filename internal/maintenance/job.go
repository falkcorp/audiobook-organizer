// file: internal/maintenance/job.go
// guid: 11111111-1111-1111-1111-111111111111

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
)

type contextKey string

const opIDKey contextKey = "maintenance_op_id"

const opParamsKey contextKey = "maintenance_op_params"

// WithOperationID returns a context carrying the given operation ID.
func WithOperationID(ctx context.Context, opID string) context.Context {
	return context.WithValue(ctx, opIDKey, opID)
}

// OperationIDFromCtx returns the operation ID stored in the context, or "".
func OperationIDFromCtx(ctx context.Context) string {
	v, _ := ctx.Value(opIDKey).(string)
	return v
}

// WithRawParams returns a context carrying the raw JSON params blob the run was
// enqueued with.
//
// WHY A CONTEXT VALUE. MaintenanceJob.Run takes exactly one parameter —
// dryRun — so a job with any OTHER custom parameter has no argument to receive
// it on. The documented workaround was store.GetOperationParams(opID), which
// reads the Pebble key opstate:<opID>:params. Nothing on the maintenance path
// writes that key: it was written only by operations.SaveParams, deleted with
// the params side table in 01-P4 (its last callers were internal/organizer and
// internal/itunes/service/importer.go). The maintenance dispatcher's call was
// deleted with the v1 op minter (#2784), which persisted params natively on the
// v2 row instead. So the read path survived its writer and any job relying on
// it silently receives nothing.
//
// This carries the v2 row's own params — the same bytes EnqueueOp persisted and
// both resume paths preserve verbatim — to the job, alongside the operation ID
// that already travels this way. A job decodes it into its own param struct,
// the shape DefaultParams() already advertises to clients.
//
// May legitimately be absent or empty: a requeue re-enqueues with nil params.
// RawParamsFromCtx then returns nil and every field takes its zero value, which
// must be the fail-safe choice for whatever the job does with it.
func WithRawParams(ctx context.Context, raw json.RawMessage) context.Context {
	return context.WithValue(ctx, opParamsKey, raw)
}

// RawParamsFromCtx returns the raw JSON params blob for the current run, or nil.
func RawParamsFromCtx(ctx context.Context) json.RawMessage {
	v, _ := ctx.Value(opParamsKey).(json.RawMessage)
	return v
}

// ErrContinueInPlace is what a job's Run returns (wrapped is fine) to say: "I
// made durable progress and am close to my Policy().Timeout; restart this SAME
// run and I will continue". It is tasks.ErrContinueInPlace, which core honours
// only for a kind that resumes with tasks.ResumeContinue (RestartPolicy) and only
// while the run's context is still live (a deadline that fires is still a timeout,
// a cancel is still a cancel).
//
// A job may return it only when (a) its progress record survives the restart under
// the same operation id (the same run is re-queued, so the id, the params and the
// saved state all carry over), and (b) the attempt made progress, because a run
// that yields without progress would be restarted forever.
var ErrContinueInPlace = tasks.ErrContinueInPlace

// ProgressReporter is the minimal interface jobs use to report progress.
type ProgressReporter interface {
	SetTotal(n int)
	Increment()
	Log(level, message string, details *string)
}

// ProgressSeeder is optionally implemented by a ProgressReporter (the real one
// is). A job that resumes an operation by skipping its finished rows calls
// SeedProgress(done) once, before its first Increment, so the position it
// reports continues from where the earlier attempt stopped. A job must work
// without it (a test double need not implement it) by reporting from zero.
type ProgressSeeder interface {
	SeedProgress(done int)
}

// PermissionAware is optionally implemented by jobs that require a non-default
// permission. The dispatcher uses this to enforce per-job access control.
// Jobs that do not implement this interface default to the settings.manage permission.
type PermissionAware interface {
	Permission() string
}

// ExecutionPolicy declares how a job's native kind (jobs.Kinds) resumes, times
// out and serializes. It is the set of knobs CanResume() cannot express.
//
// The zero value is INVALID and deliberately so: registration refuses a kind with
// no resume policy. TestEveryJobDeclaresAUsablePolicy pulls that failure back to
// `go test`.
type ExecutionPolicy struct {
	// ResumePolicy says what happens to an in-flight run when the server restarts:
	//   - tasks.ResumeContinue: the same run is re-entered and restores its
	//     checkpoint. Only for a job whose Run loads one
	//     (operations.LoadCheckpoint); TestKindShell_ResumeContinueMeansCheckpoint
	//     holds every job to that.
	//   - tasks.ResumeFromZero: the same run is re-entered from the top, so the
	//     job must be idempotent.
	ResumePolicy tasks.ResumePolicy

	// Timeout caps a single attempt; every job states one.
	Timeout time.Duration

	// ConcurrencyKey serializes this job with the kinds sharing the key (without
	// its "books." prefix). Empty is the kind's own key, so a job never overlaps
	// itself.
	ConcurrencyKey string

	// Params, when set, is a zero value of the struct the job decodes from
	// maintenance.RawParamsFromCtx, for a job that reads a mode key besides
	// dry_run (repoint-version-primary: apply). The native shell sets that key
	// from the run's mode. Nil for every job whose dry_run alone decides.
	Params any
}

// DefaultPolicy is a 4h timeout, the job's own concurrency key and
// tasks.ResumeFromZero: a job on it re-runs from the start after a service
// restart, under the same run id and params, so it MUST stay idempotent, skipping
// or rewriting identically the items an earlier partial run already did. A job
// that cannot do that must declare its own policy.
func DefaultPolicy() ExecutionPolicy {
	return ExecutionPolicy{
		ResumePolicy: tasks.ResumeFromZero,
		Timeout:      4 * time.Hour,
	}
}

// RestartPolicy is DefaultPolicy with tasks.ResumeContinue, for a job whose Run
// restores a checkpoint. It is also what lets a job yield with
// ErrContinueInPlace.
func RestartPolicy() ExecutionPolicy {
	p := DefaultPolicy()
	p.ResumePolicy = tasks.ResumeContinue
	return p
}

// The maintenance jobs' database surface, grouped by what each part is for.
//
// JobStore was twelve database.* embeds — 187 methods — after #2534 narrowed
// Run's parameter down from database.Store (398). That was the right move at the
// time and the arbitration deliberately chose a shared store over per-job
// interfaces. What it could not know is how little of the 187 the jobs touch.
//
// Measured 2026-08-18 by emptying JobStore and reading the compiler's
// enumeration across all 37 jobs: 37 methods called directly, plus 15 more
// reached only through the narrow slices in jobs/store_slices.go. 52 of 187.
//
// Kept as a composition rather than a flat list because interfacebloat counts
// declared entries: the flat form would trade a smaller method set for a wider
// declaration. Seven entries leaves one slot of headroom under the limit of
// eight, so the next job needing a new capability adds a method to a group
// rather than restructuring this type.
//
// What this does NOT do: it does not delete database.MockStore, which satisfies
// the narrower JobStore just as it satisfied the wider one, so the job tests
// that build one still compile unchanged.
type jobBookReader interface {
	jobBookLookup
	jobBookRelatedReader
}

// jobBookLookup resolves and lists books.
type jobBookLookup interface {
	GetBookByID(id string) (*database.Book, error)
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	ListBookIDs() ([]string, error)
}

// jobBookRelatedReader reads books through a relation (series, version
// group) and a book's history.
type jobBookRelatedReader interface {
	GetBooksBySeriesIDCore(seriesID int) ([]database.BookCore, error)
	// The complete set minus trashed rows. A job that UNLINKS or REPOINTS series
	// membership must read this, not the Core listing getter: the rows Core hides
	// are still rows, and leaving them behind while deleting the series is what
	// strands them.
	GetBooksBySeriesIDAllVersions(seriesID int) ([]database.BookCore, error)
	GetBookChangeHistory(bookID string, limit int) ([]database.MetadataChangeRecord, error)
	// GetBooksByVersionGroup lets a job that retires a book re-elect its
	// version group's primary instead of leaving the group with none.
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
}

type jobBookWriter interface {
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	// ModifyBook is the lost-update-safe read-modify-write. Prefer it over
	// GetBookByID -> mutate -> UpdateBook; see LOCK RULES in
	// database/pebble_store_book_lock.go for what its callback may not do.
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	DeleteBook(id string) error
	RecomputeBookAggregates(bookID string) error
	PruneBookSnapshots(id string, keepCount int) (int, error)
}

// jobManualOnlyReader is what applygate.BookManualOnly reads beyond a book's
// files (jobBookFileReader) and author rows (jobContributorStore): its series
// row, its author credits and its tags. A job that decides which books it
// may touch runs the whole owner-manual check (Doctor Who / Big Finish /
// Torchwood), not one read from the row alone (owner decision 2026-10-05).
type jobManualOnlyReader interface {
	GetSeriesByID(id int) (*database.Series, error)
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	GetBookTagsDetailed(bookID string) ([]database.BookTag, error)
}

type jobBookStore interface {
	jobBookReader
	jobBookWriter
	jobManualOnlyReader
	// The user's field locks. A job that fills or overwrites a user-lockable
	// column (dedup-books' keeper fill, the title/series repairs) goes through
	// database.LoadFieldLocks / ApplyRespectingLocks -- the one guard every
	// metadata writer shares -- and this is what that guard reads.
	database.MetadataFieldStateReader
}

type jobBookFileReader interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	GetBookFileByPath(filePath string) (*database.BookFile, error)
	// BookFilesAtPath: every row at a path, retired ones included, for a job
	// that decides a file is free (fix-version-groups); GetBookFileByPath
	// filters a retired row out.
	BookFilesAtPath(path string) ([]database.BookFile, error)
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	GetBookFilesNeedingDelugeImportCore() ([]database.BookFileCore, error)
}

type jobBookFileWriter interface {
	CreateBookFile(file *database.BookFile) error
	BatchCreateBookFiles(files []*database.BookFile) error
	UpdateBookFile(id string, file *database.BookFile) error
	// MoveBookFilesToBook is the only call that changes which book owns a
	// book_file row. UpsertBookFile keeps the stored BookID, so it cannot move a
	// file; it and DeleteBookFilesForBook are deliberately absent here --
	// dedup-books "moved" files with the first (a no-op) and fix-version-groups
	// deleted and recreated rows with the second, losing every per-file field.
	MoveBookFilesToBook(fileIDs []string, sourceBookID, targetBookID string) error
	SetBookFileHash(id, hash string) error
	// ModifyBookFile sets fields on the stored row under its lock
	// (bulk-deluge-import marks a file already in the library imported with
	// it, writing ImportedFromDelugeAt only).
	ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

type jobBookFileStore interface {
	jobBookFileReader
	jobBookFileWriter
}

type jobContributorStore interface {
	CreateAuthor(name string) (*database.Author, error)
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	// ModifyBookAuthors credits every author of a multi-author tag
	// (refetch-missing-authors), add-only under the junction lock.
	ModifyBookAuthors(bookID string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error)
	GetAllSeries() ([]database.Series, error)
	GetAllSeriesBookCounts() (map[int]int, error)
}

type jobUserStateStore interface {
	ListUsers() ([]database.User, error)
	GetUserBookState(userID, bookID string) (*database.UserBookState, error)
	SetUserBookState(state *database.UserBookState) error
	SetUserPosition(userID, bookID, segmentID string, positionSeconds float64) error
	ListUserPositionsForBook(userID, bookID string) ([]database.UserPosition, error)
	AddBookUserTag(bookID string, tag string) error
	GetBookUserTags(bookID string) ([]string, error)
}

// GetOperationParams is deliberately ABSENT from this interface.
//
// It read the Pebble key opstate:<opID>:params, written only by
// operations.SaveParams, which was deleted with the params side table in 01-P4;
// its last callers were internal/organizer and internal/itunes, neither on the
// maintenance path. The maintenance
// dispatcher's call went away with the v1 op minter (#2784), so from that point
// every maintenance job calling it received nothing, silently, forever. Five
// did: revert-metadata-fetch (which was thereby 100% non-functional, since its
// fetch_op_ids is required), bulk-fetch-metadata (retired in 04-P14f),
// bulk-deluge-import, scan-composer-tags and prune-book-snapshots; four remain.
//
// Removing the method from the interface is the part that makes this
// unrepeatable. Converting the five call sites fixes five jobs; taking the method
// away means a sixth job cannot reach for it — the mistake stops compiling
// instead of silently returning nothing. Custom params reach a job through
// maintenance.RawParamsFromCtx, which is fed from the v2 row the run actually
// has.
type jobOperationRecordStore interface {
	GetOperationByID(id string) (*database.Operation, error)
	// GetOperationV2 is the v2 counterpart. A job that has to ask "does this
	// operation exist / is it finished" must consult both keyspaces: ids minted
	// since 2026-08-23 exist only in v2, and GetOperationByID answers
	// (nil, nil) for one rather than erroring, so a v1-only check reads every
	// current operation as deleted. See retention-and-hygiene's opstate sweep.
	GetOperationV2(id string) (*database.OperationV2Row, error)
	database.ReviewDecisionReader
	GetOperationResults(operationID string) ([]database.OperationResult, error)
	CreateOperationResult(result *database.OperationResult) error
	ListOperations(limit, offset int) ([]database.Operation, int, error)
	DeleteOperationWithLogs(id string) error
}

type jobOperationStateStore interface {
	GetOperationState(opID string) ([]byte, error)
	SaveOperationState(opID string, state []byte) error
	DeleteOperationState(opID string) error
}

// jobUndoLedgerStore reads one book's undo-ledger rows and writes one row.
// backfill-merge-undo-pointers gives older merge journals their pointer rows
// (merge.PointerBackfillStore); on this interface rather than reached by a
// runtime assertion, so a store that lost either method stops compiling
// instead of refusing the job in prod.
type jobUndoLedgerStore interface {
	GetBookChanges(bookID string) ([]*database.OperationChange, error)
	CreateOperationChange(change *database.OperationChange) error
}

type jobOperationStore interface {
	jobOperationRecordStore
	jobOperationStateStore
	jobUndoLedgerStore
}

// jobKVStore is settings plus the raw key/value space the retention and sweep
// jobs use for their own bookkeeping rows. The raw half is database.RawKVStore
// embedded rather than spelled out: jobs pass this store to helpers typed
// database.RawKVStore (metadata fetch cache, source-chain walk), so a
// hand-copied subset stops satisfying it the moment RawKVStore grows.
type jobKVStore interface {
	GetSetting(key string) (*database.Setting, error)
	SetSetting(key, value, typ string) error
	database.RawKVStore
}

type jobExternalIDStore interface {
	GetExternalIDsForBook(bookID string) ([]database.ExternalIDMapping, error)
	ReassignExternalIDs(oldBookID, newBookID string) error
}

// JobStore is the database contract every maintenance job runs against.
// Widening it should still feel like a decision: a job needing a genuinely new
// capability adds one method to one group, and that line is the review surface.
type JobStore interface {
	jobBookStore
	jobBookFileStore
	jobContributorStore
	jobUserStateStore
	jobOperationStore
	jobKVStore
	jobExternalIDStore
	// database.ChapterReader: a job that retires a version group's primary
	// hands the flag on through versionprimary.EnsureSinglePrimary, whose
	// ranking reads the chapter table (purge-unknown-author-duplicates,
	// dedup-books).
	database.ChapterReader
}

// ParamsValidator is implemented by jobs that can reject a request's params
// before an operation is queued. The dispatcher calls it with the raw request
// body and the resolved dry_run and answers 400 on an error. It is a front
// door only: a job must still check the same thing in Run, because other paths
// (a requeue, a resume, a direct enqueue) reach Run without the dispatcher.
type ParamsValidator interface {
	ValidateParams(raw json.RawMessage, dryRun bool) error
}

// MaintenanceJob is the interface that every maintenance job must satisfy.
type MaintenanceJob interface {
	// ID returns the kebab-case identifier used in route paths and operation types.
	ID() string
	// Name returns the human-readable display name shown in the UI.
	Name() string
	// Description returns a one-sentence description of what the job does.
	Description() string
	// Category groups related jobs in the UI (e.g. "library", "files", "itunes", "dedup", "cleanup").
	Category() string
	// DefaultParams returns a struct with default parameter values (used by the frontend).
	DefaultParams() any
	// CanResume reports whether the job supports checkpoint-based resume after restart.
	//
	// It is advisory (the job list's can_resume): Policy().ResumePolicy is what
	// resumes a run.
	CanResume() bool

	// Policy declares how this job's kind resumes, times out and serializes. See
	// ExecutionPolicy: the zero value is invalid.
	Policy() ExecutionPolicy
	// Run executes the job. startFrom is the checkpoint index for resumable jobs (0 = fresh start).
	Run(ctx context.Context, store JobStore, reporter ProgressReporter, dryRun bool) error
}
