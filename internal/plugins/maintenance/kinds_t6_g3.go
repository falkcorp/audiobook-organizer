// file: internal/plugins/maintenance/kinds_t6_g3.go
// guid: 29eb0771-6105-406d-b32a-2a11e3535809

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	pathutil "github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/versions"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// Native books Task kinds for the maintenance plugin's file group 3 (F5-08,
// 05-tasks 5T.8.2 group T6, sub-batch 3 of 7). Each definition's body is a
// shared core in its own file; HEAD's v2 Run is the core's v2 shell and the
// kind built here is its native one. The kinds are DARK: nothing registers
// them before the tasks flip (F5-18).
//
// Rule R10: a core reaches its writer and its stores only through the env its
// shell hands it (Writer and Store below). The HEAD shell hands adapters over
// p.deps (headT6g3Writer, headT6g3Store); the native shell hands what the
// owner declared in t6g3Deps, with the writer built over rc.Writer().

// --- writer: the write methods the group's cores call ---

// t6g3PurgeWriter is the retention and reclamation writes.
type t6g3PurgeWriter interface {
	RunAutoPurgeSoftDeleted(ctx context.Context, opID string) error
	ActivityFlushOp(opID string)
	ResolveTombstoneChains() (int, error)
	CleanupTrashedVersions(ctx context.Context) (versions.CleanupResult, error)
}

// t6g3FileWriter is the writes that remove files.
type t6g3FileWriter interface {
	CleanupOrphanedTempFiles(rootDir string, opID string) int
	// CleanupStaleTempFiles removes the stale transcode temp files under root and
	// returns how many. It is the live removal only: a preview counts with a read
	// outside the writer (runTranscodeTempCleanupCore).
	CleanupStaleTempFiles(root string, app pathutil.AppDirs, maxAge time.Duration) int
	RemoveOldBackupFiles(ctx context.Context, root string, app pathutil.AppDirs,
		match func(name string) (time.Time, bool), maxAge time.Duration,
		log func(level slog.Level, msg string, kv ...any)) (int, error)
}

// t6g3ActivityWriter is the activity-log writes.
type t6g3ActivityWriter interface {
	CompactActivityEntries(ctx context.Context, cutoff time.Time, progress database.CompactProgress) (database.CompactResult, error)
	MaintainActivityLog(ctx context.Context, changeDays, debugDays int) (summarized int, pruned int, indexOrphansRemoved int64, err error)
}

// t6g3PreferenceWriter is the user-preference write.
type t6g3PreferenceWriter interface {
	SetUserPreferenceForUser(userID, key, value string) error
}

// t6g3CoverWriter is the cover ops' writes: a book row, and a raw-key record
// (the cover-text store's records and per-book index).
type t6g3CoverWriter interface {
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	SetRaw(key string, value []byte) error
}

// t6g3CreditsWriter is the credits backfill's book and narrator writes.
type t6g3CreditsWriter interface {
	ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error)
	CreateNarrator(name string) (*database.Narrator, error)
	DeleteNarrator(id int) error
	CreateOperationChange(change *database.OperationChange) error
	InvalidateAuthorsCache()
}

// t6g3OpRowWriter is the operation-row writes: the class id lists beside a
// result, and the judged markers on other operations.
type t6g3OpRowWriter interface {
	ReplaceOpRowsPrefix(opID, rowPrefix string, n int, at func(i int) (database.OpRow, error)) error
	SaveClassLists(opID string, lists map[string][]string) (*database.ClassListSummary, error)
	ClearClassLists(opID string) error
}

// t6g3Writer holds exactly the write methods this group's cores call. Methods
// are only added, never re-signed (rule R10 item 2).
type t6g3Writer interface {
	t6g3PurgeWriter
	t6g3FileWriter
	t6g3ActivityWriter
	t6g3PreferenceWriter
	t6g3CoverWriter
	t6g3CreditsWriter
	t6g3OpRowWriter
}

// --- store: the read methods the group's cores call ---

// t6g3ConfigReader is the configuration reads.
type t6g3ConfigReader interface {
	RootDir() string
	BackupRetentionDays() int
	ActivityLogNightlyCompactionEnabled() bool
	ActivityLogCompactionDays() int
	ActivityLogRetentionChangeDays() int
	ActivityLogRetentionDebugDays() int
}

// t6g3ImportPathReader is the import-path read.
type t6g3ImportPathReader interface {
}

// t6g3PreferenceReader is the user-preference read.
type t6g3PreferenceReader interface {
	GetAllPreferencesForUser(userID string) ([]database.UserPreferenceKV, error)
}

// t6g3RawReader is the raw-key read (the combine journal's).
type t6g3RawReader interface {
	GetRaw(key string) ([]byte, error)
	ScanPrefix(prefix string) ([]database.KVPair, error)
}

// t6g3CoverReader is the cover ops' reads: the books they examine, a book's
// files and metadata locks (foldercover's reads), and the operation queue the
// live folder-cover run checks for a scan.
type t6g3CoverReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetAllBooksCore(limit int, offset int) ([]database.BookCore, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	database.MetadataFieldStateReader
	OpQueueReader
}

// t6g3Capability names a read a store may lack: the core asks Can before it
// relies on one, and the optional read answers errT6g3NoCapability without it.
type t6g3Capability int

const (
	// t6g3CapNameIndex is GetNarratorByName (a store without it is answered by
	// the run's frozen index).
	t6g3CapNameIndex t6g3Capability = iota + 1
	// t6g3CapOpsLister is ListOperationsV2Since.
	t6g3CapOpsLister
	// t6g3CapOpRows is GetOpRows and ScanOpRowIndex (and ReplaceOpRowsPrefix on
	// the writer): the judged markers.
	t6g3CapOpRows
)

// t6g3CreditsReader is the credits backfill's reads beyond the census's.
type t6g3CreditsReader interface {
	repairs.GuardReader
	GetAllSeries() ([]database.Series, error)
	GetOperationChanges(operationID string) ([]*database.OperationChange, error)
}

// t6g3OptionalReader is the reads a store may lack (database.NarratorRefStore's
// three methods are the narrator link reads, database.OpRowStore's reads are the
// marker reads). Each answers errT6g3NoCapability when the store lacks it; Can
// says so without a call.
type t6g3OptionalReader interface {
	Can(c t6g3Capability) bool
	GetNarratorByName(name string) (*database.Narrator, error)
	ListOperationsV2Since(since time.Time, limit int) ([]database.OperationV2Row, error)
	GetOpRows(opID string, rowIDs []string) ([][]byte, error)
	ScanOpRowIndex(opID string, fn func(rowID string, index []byte) error) error
	database.NarratorRefStore
}

// t6g3Store holds exactly the read methods this group's cores call; none of
// them writes (rule R10 item 3).
type t6g3Store interface {
	creditCensusStore
	t6g3ConfigReader
	t6g3ImportPathReader
	t6g3PreferenceReader
	t6g3RawReader
	t6g3CoverReader
	t6g3CreditsReader
	t6g3OptionalReader
}

// t6g3Deps is what the owner (books, from F5-18) declares for the group's
// kinds (rule R10 item 4).
type t6g3Deps struct {
	Store t6g3Store
	// GuardTags is the credits backfill's franchise-tag reader (nil: the tag
	// check is skipped, as repairs.GuardOwnerManualBooks documents).
	GuardTags repairs.GuardTagReader
	// StandDownKey is the concurrency key the library scan runs under, which a
	// live credits backfill holds down for its writes (HEAD held the registry's
	// scan stand-down). Declared by the owner, as repairs.Deps.StandDownKey is:
	// empty, a live backfill is refused rather than run beside a scan.
	StandDownKey tasks.Key
	// ScanProcessKey is the concurrency key of the scan's folder batches
	// (books.library.scan-process), which StandDownKey does not cover. The
	// credits backfill dispatches beside a running batch (PerItem(books)) and
	// then holds this key down too, so the batch parks for the apply: the
	// plan, the narrator records it creates and the cleanup of the unused
	// ones all assume no scan writes under them. Empty, a live backfill is
	// refused, as for StandDownKey.
	ScanProcessKey tasks.Key
	// NewWriter returns the writer for one run, its write methods going through
	// w (F5-18: internal/books/writer over rc.Writer()). w is nil for a
	// ReadOnly kind, whose core writes nothing.
	NewWriter func(w tasks.Writer) t6g3Writer
	// Runs is the tasks run store the credits backfill keeps its class id lists
	// in (its own run rows) and lists its other runs from (F5-18d, O10-O12).
	// F5-18 passes the kernel's NativeStores.Runs. Nil: the credits backfill is
	// refused; no other kind of the group reads it.
	Runs cbRunStore
}

// --- the HEAD adapters (rule R10 item 5) ---

// CreateOperationChange creates the row through the writer, behind the
// classification check (database.RecordOperationChange refuses an unclassified
// change type). Neither this view nor the HEAD writer selects the store's own
// journal method, so the journal-writer guard (internal/arch) allowlists
// neither file; the check also runs in credits_backfill.go before it reaches
// here, and running it again is harmless.
func (v t6g3CBStoreView) CreateOperationChange(change *database.OperationChange) error {
	return database.RecordOperationChange(v.w, change)
}

// errT6g3NoCapability marks a store that lacks an optional capability a core
// can work without or must refuse on. A core tells it from a read that failed.
var errT6g3NoCapability = errors.New("store lacks the capability")

// --- the env every core takes ---

// t6g3Base is the part of every core's env that both shells fill the same way.
// A def's own env embeds it and adds only what that body needs beyond it.
type t6g3Base struct {
	Summary func(string)
	// Live is false for a preview (HEAD: dry run).
	Live bool
	// Log writes one line to the run's log.
	Log func(level slog.Level, msg string, attrs ...slog.Attr)
	// Progress reports done of total with a message; a total of 0 is unknown.
	Progress func(done, total int, msg string)
	// OpID is the run's operation ID (HEAD: ctxOpID(ctx); native: rc.RunID()).
	OpID string
	// Writer is the only write path (rule R10).
	Writer t6g3Writer
	// Store is the only read path (rule R10).
	Store t6g3Store
}

// t6g3ItemsOpts is what one in-body loop asks of its engine beyond the items:
// the options HEAD's registry.RunItems call carries, in the engine-neutral form
// both shells map (HEAD to registry.RunItemsOptions, native to
// tasks.ItemsOptions).
type t6g3ItemsOpts struct {
	// Label is HEAD's progress label for a loop whose label reads running
	// counters. Called from worker goroutines: whatever it reads needs a mutex
	// or atomic. The native loop does not carry it: tasks.ItemsOptions.Label is
	// pure (the item only) and is rendered before the item runs, so a counter
	// label would show pre-item tallies and could step backwards. A counter
	// label is dropped natively (seams.d/F5-08.md, F5-10.md and F5-11.md).
	Label func(i, total int) string
	// PureLabel is HEAD's label for a loop whose label reads only the item
	// index and the total. Both loops carry it: HEAD's as Label, the native as
	// the item-only tasks.ItemsOptions.Label (the item is the index). Set at
	// most one of Label and PureLabel.
	PureLabel func(i, total int) string
	// Collect runs every item and joins the errors (HEAD's ErrModeCollect);
	// otherwise the first error stops the loop.
	Collect bool
	// ItemTimeout bounds each item's context when > 0.
	ItemTimeout time.Duration
	// Refs is an item's core ref locks (tasks.ItemsOptions.ExclusiveRefs),
	// taken in one call before the item runs. The native loop only: HEAD's
	// registry has no ref locks.
	Refs func(i int) []entity.Ref
}

// t6g3ItemsFunc runs fn over n items on the engine's worker pool; i indexes the
// caller's own slice. The pool size is the engine's: rule R4 fixes it per def.
type t6g3ItemsFunc func(n int, opts t6g3ItemsOpts, fn func(ctx context.Context, i int) error) error

// t6g3NativeItems is the native loop: tasks.RunItems over the indexes with the
// def's parallelism (rule R4).
func t6g3NativeItems(rc *tasks.RC, par tasks.Parallelism) t6g3ItemsFunc {
	return func(n int, o t6g3ItemsOpts, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		opts := tasks.ItemsOptions[int]{ItemTimeout: o.ItemTimeout}
		if o.Refs != nil {
			opts.ExclusiveRefs = o.Refs
		}
		// Only the index-only label crosses: the item is the index and the
		// total is n, what HEAD's label saw. A counter label is dropped.
		if o.PureLabel != nil {
			opts.Label = func(i int) string { return o.PureLabel(i, n) }
		}
		if o.Collect {
			opts.OnError = tasks.Collect
		}
		_, err := tasks.RunItems(rc, par, idx, func(ic *tasks.ItemRC, i int) error { return fn(ic.Context(), i) }, opts)
		return err
	}
}

// t6g3NativeBase fills the base the way the native shells do: from rc and the
// owner's deps. writes is false for a ReadOnly kind, which gets no writer.
func t6g3NativeBase(kind tasks.Kind, rc *tasks.RC, deps t6g3Deps, writes bool) (t6g3Base, error) {
	b := t6g3Base{
		Live: rc.Mode() == tasks.ModeLive,
		Log: func(level slog.Level, msg string, attrs ...slog.Attr) {
			rc.Log().LogAttrs(rc.Context(), level, msg, attrs...)
		},
		Summary: rc.SuccessSummary,
		Progress: func(done, total int, msg string) {
			n := tasks.Unknown()
			if total > 0 {
				n = tasks.Known(int64(total))
			}
			rc.Progress().Update(int64(done), n, msg)
		},
		OpID:  string(rc.RunID()),
		Store: deps.Store,
	}
	if writes {
		if deps.NewWriter == nil {
			return t6g3Base{}, fmt.Errorf("%s: t6g3Deps.NewWriter is not set", kind)
		}
		b.Writer = deps.NewWriter(rc.Writer())
		if b.Writer == nil {
			return t6g3Base{}, fmt.Errorf("%s: t6g3Deps.NewWriter returned no writer", kind)
		}
	}
	return b, nil
}

// t6g3NeedStore fails a native run whose owner declared no store, before the
// core reads one.
func t6g3NeedStore(kind tasks.Kind, b t6g3Base) error {
	if b.Store == nil {
		return fmt.Errorf("%s: t6g3Deps.Store is not set", kind)
	}
	return nil
}

// t6g3DecodeParams is the native shells' params step (05-tasks 5T.3.7 mode
// contract): a key that carries the run's mode (keys: dry_run, apply) is refused
// because the mode comes from the start request, not params, then the rest is
// decoded into v. Keys compare case-insensitively, as encoding/json matches
// field names. Empty and null params decode to the zero value.
func t6g3DecodeParams(kind tasks.Kind, raw json.RawMessage, v any, modeKeys ...string) error {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(t, &keys); err != nil {
		return fmt.Errorf("%s: decode params: %w", kind, err)
	}
	for key := range keys {
		for _, banned := range modeKeys {
			if strings.EqualFold(key, banned) {
				return fmt.Errorf("%s: params carry %q; the run's mode comes from the start request, not params", kind, key)
			}
		}
	}
	if err := json.Unmarshal(t, v); err != nil {
		return fmt.Errorf("%s: decode params: %w", kind, err)
	}
	return nil
}

// t6g3ModeKeys are the param keys that would carry the run's mode: dry_run,
// dryRun and apply. The mode comes from the start request (05-tasks 5T.3.7).
var t6g3ModeKeys = []string{"dry_run", "dryRun", "apply"}

// t6g3RefuseModeKeys is the params step of a native shell whose body takes no
// params of its own: a mode key is refused (case-insensitively), and so is
// params that are not a JSON object. Any other key is ignored, as HEAD ignored
// the params of these defs.
func t6g3RefuseModeKeys(kind tasks.Kind, raw json.RawMessage) error {
	return t6g3DecodeParams(kind, raw, &struct{}{}, t6g3ModeKeys...)
}

// t6g3LiveOnly is rule R7's "Live-only writer": HEAD runs such a def only in an
// explicit live mode, so its native shell refuses a preview.
func t6g3LiveOnly(kind tasks.Kind, rc *tasks.RC) error {
	if rc.Mode() != tasks.ModeLive {
		return fmt.Errorf("%s: preview not supported; start with mode live", kind)
	}
	return nil
}

// t6g3ProgressStart and t6g3ProgressDone are progressbar.New(reporter, 0)'s
// Start and Done frames: (0, 2) and (2, 2) with a "(pct%)" suffix.
func t6g3ProgressStart(env t6g3Base, msg string) { env.Progress(0, 2, msg+" (0%)") }
func t6g3ProgressDone(env t6g3Base, msg string)  { env.Progress(2, 2, msg+" (100%)") }

// --- HEAD field mapping (rules R5, R6) ---

const (

	// t6g3SignalMemDB is the readiness component the kinds wait for (rule R5,
	// NoWarmupWait false). F5-18 registers it with the health registry.
	t6g3SignalMemDB tasks.ReadySignal = "books.memdb"
)

// t6g3SettingsManageScopes is the route requirement of HEAD's settings.manage
// atom (05-rbac 6.1, internal/books.AtomTable). internal/books imports this
// package, so the table cannot be read from here;
// TestT6G3_StartRequirementMatchesAtomTable (an external test) fails when
// the two drift.
var t6g3SettingsManageScopes = []rbac.Permission{
	"core:settings.manage", "books:settings.manage", "core:tasks.manage", "core:system.view",
	"core:system.manage", "core:library.manage", "core:library.browse", "core:integrations.manage",
}

// t6g3Common completes a kind's Common with what every kind of the group shares:
// starting and managing it ask for settings.manage's scopes, and its schedule
// comes from sched (rule R9; nil means none).
func t6g3Common(kind tasks.Kind, sched func(tasks.Kind) *tasks.Schedule, c tasks.Common) tasks.Common {
	c.Perms = tasks.Permissions{Start: rbac.AllOf(t6g3SettingsManageScopes...), Manage: taskmanage.Requirement()}
	taskkit.SetSchedule(&c, kind, sched)
	return c
}

// --- the group's list function ---

// t6g3Kinds returns every native kind of file group 3, in file order, each with
// Schedule: sched(kind) (rule R9; nil means none). Nothing calls it in
// production; F5-18 does.
func (p *Plugin) t6g3Kinds(deps t6g3Deps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return []tasks.Definition{
		p.purgeDeletedKind(deps, sched),
		p.tombstoneCleanupKind(deps, sched),
		p.tempFileCleanupKind(deps, sched),
		p.transcodeTempCleanupKind(deps, sched),
		p.cleanupActivityLogKind(deps, sched),
		p.cleanupOldBackupsKind(deps, sched),
		p.trashCleanupKind(deps, sched),
		p.clearApplyRenameFailuresKind(deps, sched),
		p.combineJournalCheckKind(deps, sched),
		p.compactActivityLogKind(deps, sched),
		p.folderCoverBackfillKind(deps, sched),
		p.coverTextReadKind(deps, sched),
		p.creditCensusKind(deps, sched),
		p.creditsBackfillKind(deps, sched),
	}
}

// t6g3KindList names t6g3Kinds from a package-level function so tasklint's
// unregistered-kind rule counts the group a registration root until F5-18's
// Registrar.Tasks call replaces it (a method is not a list function, and the
// analyzer does not load test files). F5-18 deletes both lines.
func t6g3KindList(p *Plugin, deps t6g3Deps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return p.t6g3Kinds(deps, sched)
}

var _ = t6g3KindList

// t6g3Res is the whole-kind Effects reference for a bookres resource under the
// books module. Every Effects resource in this group is written through it, as
// the bookres constant, never as a string literal.
func t6g3Res(r bookres.Resource) tasks.Resource { return tasks.Res("books", string(r)) }

// t6g3ResRow is t6g3Res for every resource of a row of t6WriterResources
// (kinds_resources.go), so a kind whose writer calls one method can declare
// exactly that method's row, derived and not retyped.
func t6g3ResRow(row []bookres.Resource) []tasks.Resource {
	out := make([]tasks.Resource, len(row))
	for i, r := range row {
		out[i] = t6g3Res(r)
	}
	return out
}

// The shared rows the group 3 kinds derive their Effects from, converted once at
// package initialisation. A kind copies the slice before adding its own writes.
var (
	// t6g3PurgeWrites is the purge-deleted chain: the carry and the hard delete
	// (stack review D2).
	t6g3PurgeWrites = t6g3ResRow(t6WriterResources["RunAutoPurgeSoftDeleted"])
	// t6g3TrashCleanupWrites is trash-cleanup's own call: version rows, the files it
	// unlinks and its merge-stop streak setting (stack review N2).
	t6g3TrashCleanupWrites = t6g3ResRow(t6WriterResources["CleanupTrashedVersions"])
	// t6g3ModifyBookWrites is what a kind's ModifyBook call writes.
	t6g3ModifyBookWrites = t6g3ResRow(t6WriterResources["ModifyBook"])
)

func (e t6g3Base) summary(msg string) {
	if e.Summary != nil {
		e.Summary(msg)
	}
}
