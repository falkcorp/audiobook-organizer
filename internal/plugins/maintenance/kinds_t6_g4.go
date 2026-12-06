// file: internal/plugins/maintenance/kinds_t6_g4.go
// version: 1.0.23
// guid: a6f18f0f-9e00-4b3a-a135-2ea70c56209f
// last-edited: 2026-12-05

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/ai"
	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// Native books kinds for T6 group 4 (F5-09, 05-tasks 5T.8.2 conversion group T6,
// sub-batch 4 of 7): the maintenance-plugin definitions of the 14 files named in
// docs/agent-tasks/platform-core/F5-09-*.md. They land DARK: t6g4Kinds is called
// by nothing in production, and HEAD's v2 definitions keep running unchanged
// until the tasks flip (F5-18) registers these and deletes HEAD's engine.
//
// Each definition's body lives once, in an unexported <run>Core function in its
// own file that takes the decoded params and a per-definition env. HEAD's Run is
// the v2 shell around the core and the func in this file's Kind builders is the
// native shell around the same core (rule R2). The core reaches its writer and
// its stores only through the env its shell hands it (rule R10): nothing in a
// core reads p.deps, a receiver field or a package variable for a store.

// t6g4SignalMemDB is the readiness component the kinds wait for (rule R5,
// NoWarmupWait false, which every definition of this group is). Books registers
// the component with the health registry at F5-18.
const t6g4SignalMemDB tasks.ReadySignal = "books.memdb"

// t6g4SettingsManageScopes is the route requirement of HEAD's settings.manage
// atom (05-rbac 6.1, internal/books.AtomTable), which HEAD's empty Permissions
// list and file-integrity-check's explicit PermSettingsManage both mean. This
// package cannot import internal/books (books imports it), so the scopes are
// copied here and kinds_t6_g4_atoms_test.go (package maintenance_test) fails
// when the two drift.
var t6g4SettingsManageScopes = []rbac.Permission{
	"core:settings.manage", "books:settings.manage", "core:tasks.manage", "core:system.view",
	"core:system.manage", "core:library.manage", "core:library.browse", "core:integrations.manage",
}

// t6g4StartRequirement is rule R6 for a definition with no Permissions of its own
// (or exactly settings.manage): all of the atom's scopes.
func t6g4StartRequirement() rbac.Requirement {
	return rbac.AllOf(t6g4SettingsManageScopes...)
}

// t6g4Res is rule R7's res(s) = tasks.Res("books", s). It takes the pkg/ops
// constants by convention; a bare string converts to ops.Resource, so
// TestT6G4Kinds_EveryDeclaredResourceIsAPkgOpsConstant is what closes the vocabulary.
func t6g4Res(resources ...ops.Resource) []tasks.Resource {
	out := make([]tasks.Resource, len(resources))
	for i, r := range resources {
		out[i] = tasks.Res("books", string(r))
	}
	return out
}

// t6g4ResProvenance is the resource the file-provenance ledger (the file_prov
// keyspace the capture and export kinds append to) is declared as:
// ops.ResFileProvenance ("file_provenance"), the constant F5-06 added. The
// capture and export Effects follow it; the tests spell the resource
// independently, so a wrong value here fails a test.
const t6g4ResProvenance = ops.ResFileProvenance

// t6g4IntroTranscribeWrites is transcribe-book-intros' declared write set.
// ResAIJournal is the whisper result journal it also writes (OpenWhisperJournal).
// ResFiles is the clips it cuts into the clip cache (bytes on disk, written
// outside the writer). The Effects, the expected table and the parity case
// follow this variable; the spy map names the journal's resource itself.
// ResMetadataCache and ResIndexes are what its ModifyBook calls can write besides
// the books row (the stale stamp on an identity change, the ident: rows), the
// shared ModifyBook row of t6WriterResources.
var t6g4IntroTranscribeWrites = []ops.Resource{ops.ResBooks, ops.ResBookFiles, ops.ResAIJournal, ops.ResFiles, ops.ResMetadataCache, ops.ResIndexes}

// ---- the group's two interfaces and its dependency value (rule R10) ----

// t6g4Store holds exactly the READ methods this group's cores call, with HEAD's
// signatures; a method that writes is never on it. It is composed of small
// groups (the interface-width ratchet counts declared entries) and grows by one
// group per definition.
type t6g4Store interface {
	t6g4BookFileReads
	t6g4IdentReads
	t6g4AIDedupReads
	t6g4TriageReads
	t6g4WAVReads
	t6g4ProvReads
	t6g4BookCoreReads
	t6g4StoreReadsB
}

// t6g4StoreReadsB is the second half of t6g4Store's composition; it exists only
// to keep every declared interface at or under the width ratchet's 8 entries.
type t6g4StoreReadsB interface {
	t6g4OpQueueReads
	t6g4FileIntroReads
	t6g4RegroupReads
	t6g4DurationReads
}

// t6g4Writer holds exactly the WRITE methods this group's cores call. Where HEAD
// wrote through a store method, the method here has that method's name and
// signature. Nothing passes a real implementation in production before F5-18,
// which wires internal/books/writer behind t6g4Deps.NewWriter.
type t6g4Writer interface {
	t6g4IdentWrites
	t6g4AIDedupWrites
	t6g4TriageWrites
	t6g4WAVWrites
	t6g4ProvWrites
	t6g4BookFileWrites
	t6g4WriterB
}

// t6g4WriterB is the second half of t6g4Writer's composition (width ratchet).
type t6g4WriterB interface {
	t6g4DedupeRowsWrites
	t6g4FileIntroWrites
	t6g4BookModifyWrites
	t6g4BookFilesBatchWrites
	t6g4RegroupWrites
	t6g4DurationWrites
	t6g4TranscribeWrites
}

// t6g4BookFileReads is the book_file read the file-integrity scan makes.
type t6g4BookFileReads interface {
	GetAllBookFilesCore() ([]database.BookFileCore, error)
}

// t6g4IdentReads is the read of ident-index-rebuild's preview pass.
type t6g4IdentReads interface {
	VerifyIdentIndex(ctx context.Context) (database.IdentIndexReport, error)
}

// t6g4IdentWrites is the one write of ident-index-rebuild: the rebuild of the
// ident: rows (never a book or cache row).
type t6g4IdentWrites interface {
	RebuildIdentIndex(ctx context.Context) (database.IdentRebuildStats, error)
}

// t6g4AIDedupReads is what ai-dedup-batch reads: whether AI parsing is on (a
// read of the server's configuration, so it arrives through the store the shell
// hands the core), the in-flight batch listing, and the authors it samples.
type t6g4AIDedupReads interface {
	HasAIParsing() bool
	ListAIJobs(typeFilter, statusFilter string, limit, offset int) ([]database.AIJob, error)
	GetAllAuthors() ([]database.Author, error)
	GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error)
}

// t6g4AIDedupWrites is ai-dedup-batch's one write: submitting the author dedup
// batch, which writes the ai_jobs rows. The implementation owns the OpenAI
// parser (HEAD builds it from config in the shell).
type t6g4AIDedupWrites interface {
	SubmitAuthorDedupJob(ctx context.Context, sourceID string, inputs []ai.AuthorDiscoveryInput) (string, error)
}

// t6g4TriageReads is dedup-exact-triage's read side: whether the dedup engine is
// up, and the classify-only scan a preview runs (apply=false, which dismisses
// nothing).
type t6g4TriageReads interface {
	HasDedupEngine() bool
	DedupTriagePreview(ctx context.Context) (*TriageReport, error)
}

// t6g4TriageWrites is the applying scan: it classifies and dismisses every
// purgeable candidate (a status update on dedup candidate rows).
type t6g4TriageWrites interface {
	DedupTriageApply(ctx context.Context) (*TriageReport, error)
}

// t6g4PathReads is the library root every run that writes under the library
// reads (a read of the server's configuration, not a store row).
type t6g4PathReads interface {
	RootDir() string
}

// t6g4WAVReads is what extract-wav-clips reads: the book ids and books it
// walks, each book's files, and the library root.
type t6g4WAVReads interface {
	t6g4PathReads
	ListBookIDs() ([]string, error)
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// t6g4WAVWrites is extract-wav-clips' one write: the content-addressed file
// hash on a book_files row that has none (when-missing only).
type t6g4WAVWrites interface {
	SetBookFileHash(id, hash string) error
}

// t6g4ProvReads is what the two provenance kinds read from the ledger.
// FileProvenanceAvailable is false where no layer of the store implements the
// file_prov keyspace (HEAD's FileProvenanceStore() returning nil).
type t6g4ProvReads interface {
	FileProvenanceAvailable() bool
	FindFileEventsByHash(hash string) ([]database.FileEvent, error)
	GetFileProvExportCursor() (uint64, error)
	MaxFileEventSeq() (uint64, error)
	ScanFileEventsBySeq(afterSeq uint64, limit int) ([]database.FileEventSeqRow, error)
	GetFileHistory(bookFileID string) ([]database.FileEvent, error)
}

// t6g4ProvWrites is the provenance kinds' writes: an orphan observation appended
// by capture, and the durable export cursor advanced by export.
type t6g4ProvWrites interface {
	AppendFileEvent(e database.FileEvent) error
	SetFileProvExportCursor(seq uint64) error
}

// t6g4BookCoreReads is the whole-library book listing the filepath collision
// report reads in one snapshot.
type t6g4BookCoreReads interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
}

// t6g4BookFileWrites is the whole-row book_file write-back
// (UpdateBookFile) the intro migration and the file-row dedup share.
type t6g4BookFileWrites interface {
	UpdateBookFile(id string, file *database.BookFile) error
}

// t6g4OpQueueReads is the active-operation listing the file-row dedup consults
// before it applies (a library.scan rewrites the rows it deletes).
// HasOperationQueue is false where HEAD's OperationQueueStore() returned nil.
type t6g4OpQueueReads interface {
	HasOperationQueue() bool
	ListActiveOperationsV2() ([]database.OperationV2Row, error)
}

// t6g4DedupeRowsWrites are the file-row dedup's writes beyond UpdateBookFile: the
// fingerprint-window carry-over, the sync-file repoint, the undo-ledger row, the
// batched delete and the aggregate recompute.
type t6g4DedupeRowsWrites interface {
	CarryOverFingerprintWindows(from []database.FingerprintWindowRef, to database.FingerprintWindowRef) (int, error)
	RepointSyncFile(bookID, oldFileID, newFileID string) error
	CreateOperationChange(change *database.OperationChange) error
	DeleteBookFilesByIDs(refs []database.BookFileRef) ([]database.BookFile, error)
	RecomputeBookAggregates(bookID string) error
}

// t6g4FileIntroReads is what the per-file intro transcription reads beyond the
// shared groups: a file row and a book row by id (donor reuse, the rollback
// preview), and whether the store can write per-file intro results at all (HEAD's
// database.AsCapability probe, which a core cannot make on a store it only reads).
type t6g4FileIntroReads interface {
	FileIntroWritesAvailable() bool
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	GetBookByID(id string) (*database.Book, error)
}

// t6g4FileIntroWrites are the per-file intro writes: a result, a rollback and the
// timeout strikes. The run's persisted counters are not here: see t6g4StatsSink.
type t6g4FileIntroWrites interface {
	SetBookFileIntro(bookID, fileID string, r database.BookFileIntroResult) (database.BookFileIntroWrite, error)
	ClearBookFileIntro(bookID, fileID, runOpID string) (before *database.BookFile, cleared bool, err error)
	RecordIntroTimeout(bookID, fileID string, s database.IntroTimeoutStrike) (database.IntroTimeoutOutcome, error)
	ClearIntroTimeouts(bookID, fileID, sourceHash string) (cleared bool, err error)
}

// t6g4TranscribeWrites is the per-book intro transcription's one write beyond the
// shared groups: the whisper result journal, a write-through key/value store. The
// run's persisted counters are not here: see t6g4StatsSink.
type t6g4TranscribeWrites interface {
	OpenWhisperJournal() (transcribe.ResultJournal, error)
}

// t6g4StatsSink persists the two transcribe runs' counters: the PebbleDB keys
// stats:transcribe (transcribe-book-intros) and stats:transcribe-files
// (transcribe-file-intros).
//
// It is deliberately NOT part of t6g4Writer. A write through the writer is gated:
// the writer checks the resource it touches against the kind's declared write
// set, and these two keys have no pkg/ops Resource constant to declare, so a
// gated write would be refused once F5-18 wires the real writer over rc.Writer()
// and the counters would silently stop being written (both accumulators log a
// failed flush and carry on). They are monitoring aggregates a run derives from
// its own outcomes (no run reads them back to decide anything), so they are
// written straight to the store, like a log line. HEAD's sink resolves the store
// capability and persists nothing where there is none; the native kinds take it
// from t6g4Deps.Stats (required: t6g4Kinds refuses a nil one).
type t6g4StatsSink interface {
	t6g4TranscribeStatsSink
	t6g4FileIntroStatsSink
}

// t6g4BookModifyWrites is ModifyBook: a write of the book row's own columns
// under its lock (a book-level transcript fill or its revert).
type t6g4BookModifyWrites interface {
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}

// t6g4RegroupReads is what fs-regroup-xml reads beyond the shared groups: the
// planner's whole-library snapshot, the apply's per-group re-reads, and the
// reads of the helpers it hands the store to (merge, versionprimary,
// itunesguard, the field-lock loader).
type t6g4RegroupReads interface {
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	GetBookFileByPath(filePath string) (*database.BookFile, error)
	BookFilesAtPath(path string) ([]database.BookFile, error)
	t6g4RegroupReadsB
}

// t6g4RegroupReadsB is the rest of t6g4RegroupReads (width ratchet).
type t6g4RegroupReadsB interface {
	GetExternalIDsForBook(bookID string) ([]database.ExternalIDMapping, error)
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
	GetChaptersForBook(bookID string) ([]database.Chapter, error)
	GetMetadataFieldStates(bookID string) ([]database.MetadataFieldState, error)
	GetUserPreference(key string) (*database.UserPreference, error)
	LiveBookIDsAtPath(path string) ([]string, error)
}

// t6g4BookFilesBatchWrites is the batched book_file write-back that recomputes
// each touched book once (UpdateBookFiles).
type t6g4BookFilesBatchWrites interface {
	UpdateBookFiles(ctx context.Context, files []*database.BookFile, afterRow func(i int, applied bool)) (int, error)
}

// t6g4RegroupWrites are fs-regroup-xml's writes beyond the shared groups: a row
// created in a gap, rows moved to the survivor, a soft-delete row's void, and
// the retired shell's external ids moved one at a time.
type t6g4RegroupWrites interface {
	CreateBookFile(file *database.BookFile) error
	MoveBookFilesToBookBulk(moves []database.BookFileMove, targetBookID string) error
	MarkOperationChangesReverted(operationID string, changeIDs []string) error
	ReassignExternalID(source, externalID, newBookID string) error
}

// t6g4DurationReads is what duration-backfill reads beyond the shared groups: the
// library's book count (the progress denominator), and two capability probes
// (HEAD's database.AsCapability). DeferAggregatesAvailable is whether the store
// can defer a book's aggregate recompute on a row write, which both the
// probe-failure record and the unknownRows row write need.
// ReportingRecomputeAvailable is whether it can also recompute inside a write and
// report the recompute's error, which only the unknownRows row that finishes a
// book needs, so the unknownRows run is offered a writer only when BOTH hold.
type t6g4DurationReads interface {
	CountAllBooks() (int, error)
	DeferAggregatesAvailable() bool
	ReportingRecomputeAvailable() bool
}

// t6g4DurationWrites are the per-row book_file writes of the duration kinds: the
// one that defers the book's aggregate recompute (a probe-failure record, or an
// unknownRows measurement) and ModifyBookFileReportingRecompute, which recomputes
// inside the write and returns the recompute's error (the unknownRows row that
// finishes a book).
type t6g4DurationWrites interface {
	ModifyBookFileDeferAggregates(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
	ModifyBookFileReportingRecompute(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

// t6g4View is the read-write store a core hands to a helper that needs both
// (a recompute that follows its own row writes, a ledger helper): the env's
// reads and the env's writes, nothing else.
type t6g4View struct {
	t6g4Store
	t6g4Writer
}

// t6g4LedgerPath is t6g4ReportPath for a ledger kept outside the reports: the
// same confinement over {RootDir}/.ledger (library.LedgerPathNotify), a directory
// no report writer resolves into and reports-prune never looks in. The directory
// is created without group write, and group and world write are removed from one
// that already has them, so only the account the service runs as can create,
// unlink or rename files inside it. That does not protect the directory itself:
// whoever can write the library root can rename it aside and let the next run make
// a fresh one. The export detects that (it refuses a ledger file that does not
// continue from its cursor unless start_new is passed).
func t6g4LedgerPath(store t6g4PathReads, explicit, fileName string) (string, error) {
	return library.LedgerPathNotify(store.RootDir(), explicit, fileName, func(dir string, was fs.FileMode) {
		logger.New("maintenance").Warn("removed group and world write from the ledger directory, its mode was %o dir=%s", was, logger.SanitizeLogValue(dir))
	})
}

// t6g4ReportPath is the report-path resolution Plugin.resolveReportPath makes,
// over the library root a core reads from its store rather than from the
// plugin's deps: the caller's explicit path when given (confined to
// {RootDir}/.reports), else {RootDir}/.reports/<fileName>, with its directory
// proven writable.
func t6g4ReportPath(store t6g4PathReads, explicit, fileName string) (string, error) {
	return library.ReportPathNotify(store.RootDir(), explicit, fileName, func(dir string, was fs.FileMode) {
		logger.New("maintenance").Warn("removed world write from the report directory, its mode was %o dir=%s", was, logger.SanitizeLogValue(dir))
	})
}

// t6g4Deps is what the owner (books, from F5-18) declares for the group's kinds
// (rule R10 item 4; 05-tasks 5T.8.4 store-capture).
type t6g4Deps struct {
	Store t6g4Store
	// NewWriter wraps one run's tasks.Writer in the typed writer the cores call
	// (F5-18: internal/books/writer over rc.Writer()). The shell of a ReadOnly
	// kind never calls it.
	NewWriter func(tasks.Writer) t6g4Writer
	// StandDownKey is the concurrency key of the library scan kinds, which
	// fs-regroup-xml's live apply parks (rc.StandDown) around its writes. Declared
	// by the owner, as t6g3Deps.StandDownKey and repairs.Deps.StandDownKey are.
	// Empty means none: a live apply then refuses rather than writing beside a
	// scan. HEAD's shell does not read it (it takes the registry's controller
	// through the plugin's own deps).
	StandDownKey tasks.Key
	// Stats persists the two transcribe kinds' counters, outside the gated writer
	// (t6g4StatsSink says why). Required: t6g4Kinds refuses a nil one (a nil sink
	// persists nothing, silently). No other kind reads it.
	Stats t6g4StatsSink
}

// ---- the env every core receives (rule R2, widened by the notes in seams.d/F5-09.md) ----

// t6g4Base is the part of every per-definition env that does not vary: what the
// engine around the core supplies. Its shape is rule R2's list, with Log taking
// slog attributes (HEAD's reporter.Log does, and a core's log lines carry
// them), and Logger, SetItem, Canceled and OpID added because the bodies call
// reporter.Logger(), SetCurrentItem, IsCanceled and ReporterOpID and the
// helpers beneath them take an sdk.Reporter that tests pin (rule R2 item 4).
type t6g4Base struct {
	Live     bool
	OpID     string
	Log      func(level slog.Level, msg string, attrs ...slog.Attr)
	Logger   func() *slog.Logger
	Progress func(done, total int, msg string)
	SetItem  func(label string)
	Canceled func() bool
	// Touch tells the engine's liveness watchdog the run is alive without
	// moving the progress bar (HEAD: registry.TouchLiveness; native:
	// rc.Progress().Tick()).
	Touch          func()
	SaveCheckpoint func(v any) error
	LoadCheckpoint func(v any) (bool, error)
	Writer         t6g4Writer // rule R10: the only write path
	Store          t6g4Store  // rule R10: the only read path
	// Stats is the one write that is not through Writer (see t6g4StatsSink); set
	// by the two transcribe kinds' shells only.
	Stats t6g4StatsSink
	// Each is the loop runner the core calls where HEAD called
	// registry.RunItems: n items addressed by index (the core closes over its
	// slice), at the concurrency in o. HEAD's shell backs it with
	// registry.RunItems, the native shell with tasks.RunItems (rule R4).
	Each func(ctx context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error
}

// withStats returns b with the stats sink set (a HEAD shell of one of the two
// transcribe kinds).
func (b t6g4Base) withStats(s t6g4StatsSink) t6g4Base {
	b.Stats = s
	return b
}

// t6g4CPU is t6g4EachOpts.Concurrency for a loop HEAD sizes at runtime.NumCPU():
// the native shell declares it tasks.CPU() (rule R4).
const t6g4CPU = -1

// t6g4EachOpts is the part of HEAD's registry.RunItemsOptions a group 4 loop
// sets, in the terms both runners understand.
type t6g4EachOpts struct {
	// Concurrency: 0 or 1 is HEAD's sequential default (tasks.Sequential), n>1
	// is tasks.Fixed(n), t6g4CPU is tasks.CPU().
	Concurrency int
	// Label names item i of total for a loop whose label reads running
	// counters; it runs inside the worker goroutine, so any counter it reads
	// needs the caller's mutex or atomic. The native runner does not carry it:
	// tasks.ItemsOptions.Label is pure (the item only) and is rendered before
	// the item runs, so a counter label would show pre-item tallies and could
	// step backwards. A counter label is dropped natively (seams.d/F5-09.md).
	Label func(i, total int) string
	// PureLabel names item i of total for a loop whose label reads only the
	// index and the total. Both runners carry it: HEAD's as Label, the native
	// as the item-only tasks.ItemsOptions.Label (the item is the index). Set at
	// most one of Label and PureLabel.
	PureLabel func(i, total int) string
	// ItemTimeout is HEAD's PerItemTimeout.
	ItemTimeout time.Duration
	// Collect is HEAD's ErrModeCollect (tasks.Collect): run every item, join
	// the errors.
	Collect bool
	// ProgressTotal is the absolute denominator (0 = n).
	ProgressTotal int
	// Reason is what bounds Concurrency, as the loop's declared Parallelism shows
	// it. Every Fixed or Sequential loop names its own; empty falls back to
	// t6g4GenericReason. A CPU loop takes no reason.
	Reason string
	// ProgressBase is the absolute offset of item 0 when the n items are the tail
	// of a larger set an earlier attempt already completed (0 = item 0 is the
	// first). HEAD's registry.RunItemsOptions calls it ProgressOffset.
	ProgressBase int
}

// t6g4GenericReason is the reason a Fixed or Sequential loop declares when its
// options name none. A CPU loop takes no reason.
const t6g4GenericReason = "a T6 group 4 loop at HEAD's registry.RunItems concurrency"

// t6g4WorkersFor is the worker count a loop of n items runs with: the declared
// Parallelism's Workers(), never more than n. A caller that logs or sizes
// something from the width uses this instead of reading runtime.NumCPU itself,
// so the number it reports is the one the loop declares.
func t6g4WorkersFor(o t6g4EachOpts, n int) int {
	reason := o.Reason
	if reason == "" {
		reason = t6g4GenericReason
	}
	return min(t6g4Par(o, reason).Workers(), n)
}

// t6g4Par returns the tasks.Parallelism a loop declares for o.
func t6g4Par(o t6g4EachOpts, reason string) tasks.Parallelism {
	switch {
	case o.Concurrency == t6g4CPU:
		return tasks.CPU()
	case o.Concurrency > 1:
		return tasks.Fixed(o.Concurrency, reason)
	default:
		return tasks.Sequential(reason)
	}
}

// t6g4EachFn is the type of t6g4Base.Each, for the helpers that take a loop runner.
type t6g4EachFn = func(ctx context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error

// t6g4RunEach is the shared native loop: tasks.RunItems over the indexes.
func t6g4RunEach(rc *tasks.RC, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	opts := tasks.ItemsOptions[int]{ItemTimeout: o.ItemTimeout, ProgressTotal: o.ProgressTotal, ProgressBase: o.ProgressBase}
	if o.Collect {
		opts.OnError = tasks.Collect
	}
	// Only the index-only label crosses. HEAD's label total is the absolute
	// ProgressTotal when set (run_items.go), else n.
	if o.PureLabel != nil {
		labelTotal := n
		if o.ProgressTotal > 0 {
			labelTotal = o.ProgressTotal
		}
		opts.Label = func(i int) string { return o.PureLabel(i, labelTotal) }
	}
	reason := o.Reason
	if reason == "" {
		reason = t6g4GenericReason
	}
	_, err := tasks.RunItems(rc, t6g4Par(o, reason), idx,
		func(ic *tasks.ItemRC, i int) error { return fn(ic.Context(), i) }, opts)
	return err
}

// t6g4RunEachHEAD is HEAD's loop runner: registry.RunItems with HEAD's options.
func t6g4RunEachHEAD(reporter sdk.Reporter) func(ctx context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error {
	return func(ctx context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		conc := o.Concurrency
		if conc == t6g4CPU {
			conc = runtime.NumCPU()
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		opts := registry.RunItemsOptions{
			Concurrency:    conc,
			PerItemTimeout: o.ItemTimeout,
			Label:          lbl,
			ProgressTotal:  o.ProgressTotal,
			ProgressOffset: o.ProgressBase,
		}
		if o.Collect {
			opts.ErrMode = registry.ErrModeCollect
		}
		return registry.RunItems(ctx, reporter, idx, func(ctx context.Context, i int) error { return fn(ctx, i) }, opts)
	}
}

// reporter is an sdk.Reporter over the env, for the helpers beneath a core that
// take one. It adds no behaviour: every method calls the env function the
// shell wired to the engine's own.
func (b t6g4Base) reporter(ctx context.Context) sdk.Reporter { return t6g4Reporter{ctx: ctx, b: b} }

type t6g4Reporter struct {
	ctx context.Context
	b   t6g4Base
}

func (r t6g4Reporter) UpdateProgress(current, total int, message string) error {
	if r.b.Progress != nil {
		r.b.Progress(current, total, message)
	}
	return nil
}

func (r t6g4Reporter) Log(level slog.Level, message string, attrs ...slog.Attr) error {
	if r.b.Log != nil {
		r.b.Log(level, message, attrs...)
	}
	return nil
}

func (r t6g4Reporter) Logger() *slog.Logger {
	if r.b.Logger != nil {
		return r.b.Logger()
	}
	// The sanitizing subsystem logger, not slog.Default(): a direct slog call
	// bypasses the log-injection barrier (TestGuard_NoDirectSlogCalls).
	return slog.New(standardLoggerHandler{l: logger.New("maintenance")})
}

func (r t6g4Reporter) Checkpoint(state any) error {
	if r.b.SaveCheckpoint == nil {
		return nil
	}
	return r.b.SaveCheckpoint(state)
}

func (r t6g4Reporter) IsCanceled() bool {
	if r.b.Canceled != nil {
		return r.b.Canceled()
	}
	return r.ctx.Err() != nil
}

func (r t6g4Reporter) RunPhase(ctx context.Context, _ string, fn func(context.Context, registry.Reporter) error) error {
	return fn(ctx, r)
}

func (r t6g4Reporter) Trigger(context.Context, string, any) error {
	return fmt.Errorf("maintenance: a T6 group 4 core fires no triggers")
}

func (r t6g4Reporter) SetCurrentItem(label string) {
	if r.b.SetItem != nil {
		r.b.SetItem(label)
	}
}

// TouchLiveness makes registry.TouchLiveness reach the env's Touch.
func (r t6g4Reporter) TouchLiveness() {
	if r.b.Touch != nil {
		r.b.Touch()
	}
}

// OpID makes registry.ReporterOpID answer with the run's id.
func (r t6g4Reporter) OpID() string { return r.b.OpID }

// t6g4HeadBase is HEAD's shell filling the part of the env every core shares from
// the reporter (rule R2 item 2). store is what HEAD's body read; writer is the
// adapter over the HEAD writer (rule R10 item 5).
func t6g4HeadBase(reporter sdk.Reporter, live bool, store t6g4Store, writer t6g4Writer) t6g4Base {
	return t6g4Base{
		Live:     live,
		OpID:     registry.ReporterOpID(reporter),
		Log:      func(level slog.Level, msg string, attrs ...slog.Attr) { _ = reporter.Log(level, msg, attrs...) },
		Logger:   reporter.Logger,
		Progress: func(done, total int, msg string) { _ = reporter.UpdateProgress(done, total, msg) },
		SetItem:  reporter.SetCurrentItem,
		Canceled: reporter.IsCanceled,
		Touch:    func() { registry.TouchLiveness(reporter) },
		// No SaveCheckpoint here: of HEAD's v2 defs of this group only
		// ai-dedup-batch checkpoints (its job id), and its shell sets the field
		// itself. The rest are restartWithoutCheckpoint entries in internal/arch,
		// and forwarding reporter.Checkpoint for them would only make the resume
		// guard believe they checkpoint.
		Writer: writer,
		Store:  store,
		Each:   t6g4RunEachHEAD(reporter),
	}
}

// t6g4NativeBase is the native shell filling the same part from rc (rule R2 item
// 3): Live is the run's mode, and the writer is deps.NewWriter(rc.Writer()).
// needsWriter is false for a ReadOnly kind, which gets none (core hands a
// ReadOnly run no writer, and its core writes nothing).
func t6g4NativeBase(rc *tasks.RC, deps t6g4Deps, needsWriter bool) (t6g4Base, error) {
	if deps.Store == nil {
		return t6g4Base{}, fmt.Errorf("%s: t6g4Deps.Store is not set", rc.Kind())
	}
	var w t6g4Writer
	if needsWriter {
		if deps.NewWriter == nil {
			return t6g4Base{}, fmt.Errorf("%s: t6g4Deps.NewWriter is not set", rc.Kind())
		}
		if w = deps.NewWriter(rc.Writer()); w == nil {
			return t6g4Base{}, fmt.Errorf("%s: t6g4Deps.NewWriter returned no writer", rc.Kind())
		}
	}
	ctx := rc.Context()
	return t6g4Base{
		Live: rc.Mode() == tasks.ModeLive,
		OpID: string(rc.RunID()),
		Log: func(level slog.Level, msg string, attrs ...slog.Attr) {
			rc.Log().LogAttrs(ctx, level, msg, attrs...)
		},
		Logger: rc.Log,
		Progress: func(done, total int, msg string) {
			t := tasks.Unknown()
			if total > 0 {
				t = tasks.Known(int64(total))
			}
			rc.Progress().Update(int64(done), t, msg)
		},
		SetItem:        func(label string) { rc.Progress().Note(label) },
		Canceled:       rc.Canceled,
		Touch:          func() { rc.Progress().Tick() },
		SaveCheckpoint: rc.Checkpoint,
		LoadCheckpoint: rc.Restore,
		Writer:         w,
		Store:          deps.Store,
		Stats:          deps.Stats,
		Each: func(_ context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error {
			return t6g4RunEach(rc, n, o, fn)
		},
	}, nil
}

// ---- HEAD's adapters (rule R10 item 5) ----

// headT6G4Store is the t6g4Store HEAD's shells hand a core: the store HEAD's body
// read (every method of t6g4Store is one of OpsStore's) plus the non-store
// reads the plugin's deps answer.
type headT6G4Store struct {
	OpsStore
	deps ServerDeps
	// ident is the identification-index capability database.AsCapability
	// resolved off the store (ident-index-rebuild only).
	ident identIndexRebuilder
	// aiJobs is the ai_jobs capability resolved off the store (ai-dedup-batch).
	aiJobs database.AIJobsStore
	// prov is the file_prov keyspace resolved off the deps (nil when absent).
	prov database.FileProvenanceStore
}

func (h headT6G4Store) FileProvenanceAvailable() bool { return h.prov != nil }

// errT6G4StoreLacks is the error of an adapter method whose store method is not
// part of OpsStore (HEAD's fs-regroup-xml reaches it by a type assertion, and
// refuses to run when the store lacks it).
func errT6G4StoreLacks(method string) error {
	return fmt.Errorf("store lacks %s; refusing to run", method)
}

func (h headT6G4Store) BookFilesAtPath(path string) ([]database.BookFile, error) {
	r, ok := any(h.OpsStore).(interface {
		BookFilesAtPath(string) ([]database.BookFile, error)
	})
	if !ok {
		return nil, errT6G4StoreLacks("BookFilesAtPath")
	}
	return r.BookFilesAtPath(path)
}

func (h headT6G4Store) GetChaptersForBook(bookID string) ([]database.Chapter, error) {
	r, ok := any(h.OpsStore).(interface {
		GetChaptersForBook(string) ([]database.Chapter, error)
	})
	if !ok {
		return nil, errT6G4StoreLacks("GetChaptersForBook")
	}
	return r.GetChaptersForBook(bookID)
}

func (h headT6G4Store) DeferAggregatesAvailable() bool {
	_, ok := t6g4DeferAggregatesWriter(h.OpsStore)
	return ok
}

// ReportingRecomputeAvailable resolves reportingRecomputeWriter the way the
// writer does (headT6G4Writer.ModifyBookFileReportingRecompute), so the probe and
// the write cannot disagree about which store layer has it.
func (h headT6G4Store) ReportingRecomputeAvailable() bool {
	_, ok := database.AsCapability[reportingRecomputeWriter](h.OpsStore)
	return ok
}

// t6g4DeferAggregatesWriter is HEAD's one resolution of the deferred-aggregate
// writer off a store: the capability database.AsCapability finds through the
// store's decorator chain, absent where no layer has it. HEAD's shell, the
// writer adapter and the unknown-rows test shim all resolve through it.
func t6g4DeferAggregatesWriter(store any) (segmentFailureWriter, bool) {
	return database.AsCapability[segmentFailureWriter](store)
}

func (h headT6G4Store) FileIntroWritesAvailable() bool {
	_, ok := database.AsCapability[database.BookFileIntroStore](h.OpsStore)
	return ok
}

func (h headT6G4Store) FindFileEventsByHash(hash string) ([]database.FileEvent, error) {
	return h.prov.FindFileEventsByHash(hash)
}

func (h headT6G4Store) GetFileProvExportCursor() (uint64, error) {
	return h.prov.GetFileProvExportCursor()
}

func (h headT6G4Store) MaxFileEventSeq() (uint64, error) { return h.prov.MaxFileEventSeq() }

func (h headT6G4Store) ScanFileEventsBySeq(afterSeq uint64, limit int) ([]database.FileEventSeqRow, error) {
	return h.prov.ScanFileEventsBySeq(afterSeq, limit)
}

func (h headT6G4Store) GetFileHistory(bookFileID string) ([]database.FileEvent, error) {
	return h.prov.GetFileHistory(bookFileID)
}

func (h headT6G4Store) HasOperationQueue() bool { return h.deps.OperationQueueStore() != nil }

func (h headT6G4Store) ListActiveOperationsV2() ([]database.OperationV2Row, error) {
	return h.deps.OperationQueueStore().ListActiveOperationsV2()
}

func (h headT6G4Store) RootDir() string { return h.deps.RootDir() }

func (h headT6G4Store) HasDedupEngine() bool { return h.deps.HasDedupEngine() }

func (h headT6G4Store) DedupTriagePreview(ctx context.Context) (*TriageReport, error) {
	return h.deps.DedupTriageExactPending(ctx, false)
}

func (h headT6G4Store) HasAIParsing() bool { return h.deps.HasAIParsing() }

func (h headT6G4Store) ListAIJobs(typeFilter, statusFilter string, limit, offset int) ([]database.AIJob, error) {
	return h.aiJobs.ListAIJobs(typeFilter, statusFilter, limit, offset)
}

func (h headT6G4Store) VerifyIdentIndex(ctx context.Context) (database.IdentIndexReport, error) {
	return h.ident.VerifyIdentIndex(ctx)
}

// headT6G4Writer is the t6g4Writer HEAD's shells hand a core: each method calls
// exactly what HEAD's body called, in the same order with the same arguments.
type headT6G4Writer struct {
	store OpsStore
	ident identIndexRebuilder
	// aiParser and aiJobs are what HEAD's body built to submit the batch.
	aiParser t6g4AIBatchSubmitter
	aiJobs   database.AIJobsStore
	// deps is the server dependency set whose service dedup-exact-triage calls.
	deps ServerDeps
	// prov is the file_prov keyspace resolved off the deps (nil when absent).
	prov database.FileProvenanceStore
}

func (h headT6G4Writer) MarkOperationChangesReverted(operationID string, changeIDs []string) error {
	r, ok := any(h.store).(interface {
		MarkOperationChangesReverted(string, []string) error
	})
	if !ok {
		return errT6G4StoreLacks("MarkOperationChangesReverted")
	}
	return r.MarkOperationChangesReverted(operationID, changeIDs)
}

func (h headT6G4Writer) CreateBookFile(file *database.BookFile) error {
	return h.store.CreateBookFile(file)
}

func (h headT6G4Writer) MoveBookFilesToBookBulk(moves []database.BookFileMove, targetBookID string) error {
	return h.store.MoveBookFilesToBookBulk(moves, targetBookID)
}

func (h headT6G4Writer) ReassignExternalID(source, externalID, newBookID string) error {
	return h.store.ReassignExternalID(source, externalID, newBookID)
}

func (h headT6G4Writer) UpdateBookFiles(ctx context.Context, files []*database.BookFile, afterRow func(i int, applied bool)) (int, error) {
	return h.store.UpdateBookFiles(ctx, files, afterRow)
}

func (h headT6G4Writer) ModifyBookFileDeferAggregates(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	w, ok := t6g4DeferAggregatesWriter(h.store)
	if !ok {
		return nil, fmt.Errorf("the store cannot defer aggregates")
	}
	return w.ModifyBookFileDeferAggregates(bookID, fileID, fn)
}

// reportingRecomputeWriter is the store capability ModifyBookFileReportingRecompute
// is: not on database.Store (TestStoreFlattenedWidth), resolved through the
// store's decorator chain like the deferred-aggregate writer.
type reportingRecomputeWriter interface {
	ModifyBookFileReportingRecompute(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

func (h headT6G4Writer) ModifyBookFileReportingRecompute(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	w, ok := database.AsCapability[reportingRecomputeWriter](h.store)
	if !ok {
		return nil, fmt.Errorf("the store cannot report a book's aggregate recompute")
	}
	return w.ModifyBookFileReportingRecompute(bookID, fileID, fn)
}

func (h headT6G4Writer) intros() (database.BookFileIntroStore, error) {
	intros, ok := database.AsCapability[database.BookFileIntroStore](h.store)
	if !ok {
		return nil, fmt.Errorf("the store does not support per-file intro writes")
	}
	return intros, nil
}

func (h headT6G4Writer) SetBookFileIntro(bookID, fileID string, r database.BookFileIntroResult) (database.BookFileIntroWrite, error) {
	intros, err := h.intros()
	if err != nil {
		return 0, err
	}
	return intros.SetBookFileIntro(bookID, fileID, r)
}

func (h headT6G4Writer) ClearBookFileIntro(bookID, fileID, runOpID string) (*database.BookFile, bool, error) {
	intros, err := h.intros()
	if err != nil {
		return nil, false, err
	}
	return intros.ClearBookFileIntro(bookID, fileID, runOpID)
}

func (h headT6G4Writer) RecordIntroTimeout(bookID, fileID string, s database.IntroTimeoutStrike) (database.IntroTimeoutOutcome, error) {
	intros, err := h.intros()
	if err != nil {
		return database.IntroTimeoutOutcome{}, err
	}
	return intros.RecordIntroTimeout(bookID, fileID, s)
}

func (h headT6G4Writer) ClearIntroTimeouts(bookID, fileID, sourceHash string) (bool, error) {
	intros, err := h.intros()
	if err != nil {
		return false, err
	}
	return intros.ClearIntroTimeouts(bookID, fileID, sourceHash)
}

// headT6G4Stats is the t6g4StatsSink HEAD's shells hand a core: best effort, as
// HEAD's sinks are, so a store without the capability simply persists no counters.
type headT6G4Stats struct{ store OpsStore }

func (h headT6G4Stats) PutFileIntroStats(st *database.FileIntroStats) error {
	sink, ok := database.AsCapability[database.FileIntroStatsStore](h.store)
	if !ok {
		return nil
	}
	return sink.PutFileIntroStats(st)
}

func (h headT6G4Stats) PutTranscribeStats(st *database.TranscribeStats) error {
	sink, ok := database.AsCapability[database.TranscribeStatsStore](h.store)
	if !ok {
		return nil
	}
	return sink.PutTranscribeStats(st)
}

func (h headT6G4Writer) OpenWhisperJournal() (transcribe.ResultJournal, error) {
	j, err := resultjournal.New(h.store, whisperJournalKind)
	if err != nil {
		return nil, err
	}
	return j, nil
}

func (h headT6G4Writer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return h.store.ModifyBook(id, fn)
}

func (h headT6G4Writer) AppendFileEvent(e database.FileEvent) error { return h.prov.AppendFileEvent(e) }

func (h headT6G4Writer) SetFileProvExportCursor(seq uint64) error {
	return h.prov.SetFileProvExportCursor(seq)
}

func (h headT6G4Writer) CarryOverFingerprintWindows(from []database.FingerprintWindowRef, to database.FingerprintWindowRef) (int, error) {
	return h.store.CarryOverFingerprintWindows(from, to)
}

// RepointSyncFile moves the ABS sync file (the ino a phone app streams and
// downloads by) from a row about to be deleted onto the row that keeps the
// file. A store without the sync-file keyspace has no sync files to move.
func (h headT6G4Writer) RepointSyncFile(bookID, oldFileID, newFileID string) error {
	sf := database.AsSyncFileStore(h.store)
	if sf == nil {
		return nil
	}
	return sf.RepointSyncFile(bookID, oldFileID, newFileID)
}

func (h headT6G4Writer) CreateOperationChange(change *database.OperationChange) error {
	// Through the classification check, as HEAD's body did (an unclassified change
	// type is refused there); a bare store call is what TestJournalRowsAreCreatedThroughTheClassificationCheck forbids.
	return database.RecordOperationChange(h.store, change)
}

func (h headT6G4Writer) DeleteBookFilesByIDs(refs []database.BookFileRef) ([]database.BookFile, error) {
	return h.store.DeleteBookFilesByIDs(refs)
}

func (h headT6G4Writer) RecomputeBookAggregates(bookID string) error {
	return h.store.RecomputeBookAggregates(bookID)
}

func (h headT6G4Writer) UpdateBookFile(id string, file *database.BookFile) error {
	return h.store.UpdateBookFile(id, file)
}

func (h headT6G4Writer) SetBookFileHash(id, hash string) error {
	return h.store.SetBookFileHash(id, hash)
}

func (h headT6G4Writer) DedupTriageApply(ctx context.Context) (*TriageReport, error) {
	return h.deps.DedupTriageExactPending(ctx, true)
}

func (h headT6G4Writer) SubmitAuthorDedupJob(ctx context.Context, sourceID string, inputs []ai.AuthorDiscoveryInput) (string, error) {
	return h.aiParser.SubmitAuthorDedupJob(ctx, h.aiJobs, sourceID, inputs)
}

func (h headT6G4Writer) RebuildIdentIndex(ctx context.Context) (database.IdentRebuildStats, error) {
	return h.ident.RebuildIdentIndex(ctx)
}

// t6g4RequireLive is rule R7's "Live-only writer": HEAD runs such a definition only
// in an explicit live mode, and so does its native kind. A requeue or resume
// reaches here with the mode the run was started with.
func t6g4RequireLive(rc *tasks.RC) error {
	if rc.Mode() != tasks.ModeLive {
		return fmt.Errorf("%s: preview not supported; start with mode live", rc.Kind())
	}
	return nil
}

// t6g4ModeKeys is embedded in the native params struct of every writing kind of
// the group (05-tasks 5T.3.7, coordinator decision 3): the run's mode comes from
// the start request, so a params body that carries dry_run, dryRun or apply is
// refused rather than silently ignored. The fields are json.RawMessage so that
// presence is what counts: "dry_run": null and "apply": false are refused too.
// encoding/json matches keys case-insensitively, so DRY_RUN and Apply land here
// as well. A kind that embeds this declares no field of its own under any of
// the three names (an outer field would shadow the embedded one and the key
// would never reach it).
type t6g4ModeKeys struct {
	DryRun      json.RawMessage `json:"dry_run,omitempty"`
	DryRunCamel json.RawMessage `json:"dryRun,omitempty"`
	Apply       json.RawMessage `json:"apply,omitempty"`
}

// t6g4RefuseModeKeys is the one params check of every writing native shell: it
// names the first mode key the request carried (dry_run, dryRun, apply, in that
// order) and refuses the run before anything else happens.
func t6g4RefuseModeKeys(kind tasks.Kind, m t6g4ModeKeys) error {
	for _, k := range []struct {
		name string
		v    json.RawMessage
	}{{"dry_run", m.DryRun}, {"dryRun", m.DryRunCamel}, {"apply", m.Apply}} {
		if len(k.v) > 0 {
			return fmt.Errorf("%s: the %s param is not accepted; the run's mode comes from the start request (live applies, preview reports)", kind, k.name)
		}
	}
	return nil
}

// t6g4Kinds is the group's registration entry: it refuses deps that would make a
// kind fail only when it first runs, then returns every native kind of this
// group (t6g4KindsUnchecked). Nothing calls it in production: F5-18 passes the
// list to Registrar.Tasks.
//
// A nil deps.Stats is such a case (review N20): the two transcribe kinds would
// run and persist none of their counters, so the monitors that read
// stats:transcribe and stats:transcribe-files go dark with no error and no log.
// It is refused here, at wiring.
func t6g4Kinds(deps t6g4Deps, sched func(tasks.Kind) *tasks.Schedule) ([]tasks.Definition, error) {
	if deps.Stats == nil {
		return nil, errors.New("maintenance: t6g4Deps.Stats is nil: the transcribe kinds would not persist their counters " +
			"(stats:transcribe, stats:transcribe-files) and both monitors would go dark without an error; set Stats before registering")
	}
	return t6g4KindsUnchecked(deps, sched), nil
}

// t6g4KindsUnchecked returns every native kind of this group, in file order, each
// with Schedule: sched(kind) (rule R9; a nil sched means none), without checking
// deps. t6g4Kinds is the checked entry; the tests that exercise one kind with
// the deps it needs use this.
func t6g4KindsUnchecked(deps t6g4Deps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	// The kinds are methods only to reach the shared helper methods of *Plugin;
	// the native cores read nothing from the plugin's fields (rule R10).
	p := &Plugin{}
	at := func(k tasks.Kind) *tasks.Schedule {
		if sched == nil {
			return nil
		}
		return sched(k)
	}
	return []tasks.Definition{
		p.aiDedupBatchKind(deps, at(aiDedupBatchKind)),
		p.dedupExactTriageKind(deps, at(dedupExactTriageKind)),
		p.dedupeBookFileRowsKind(deps, at(dedupeBookFileRowsKind)),
		p.durationBackfillKind(deps, at(durationBackfillKind)),
		p.extractWAVClipsKind(deps, at(extractWAVClipsKind)),
		p.fileIntroTranscribeKind(deps, at(fileIntroKind)),
		p.fileProvenanceCaptureKind(deps, at(fileProvenanceCaptureKind)),
		p.fileProvenanceExportKind(deps, at(fileProvenanceExportKind)),
		p.filePathCollisionReportKind(deps, at(filePathCollisionReportKind)),
		p.fsRegroupXMLKind(deps, at(fsRegroupKind)),
		p.identIndexKind(deps, at(identIndexKind)),
		p.integrityCheckKind(deps, at(integrityCheckKind)),
		p.introMigrateSingleFileKind(deps, at(introMigrateSingleFileKind)),
		p.introTranscribeNativeKind(deps, at(introTranscribeKind)),
		// The per-batch children of the three parents above (F5-18h).
		p.extractWAVBatchKind(deps),
		p.fileIntroBatchKind(deps),
		p.introMigrateBatchKind(deps),
	}
}

// t6g4KindsRoot names t6g4Kinds from non-test code so tasklint's unregistered-kind
// rule counts it a registration root until F5-18's Registrar.Tasks call replaces
// this line. F5-18 deletes it.
var _ = t6g4Kinds
