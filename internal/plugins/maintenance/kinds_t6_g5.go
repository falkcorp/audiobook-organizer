// file: internal/plugins/maintenance/kinds_t6_g5.go
// guid: 30f92b7b-033e-4403-927a-99445211075c

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"runtime"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// Native books Task kinds for the maintenance plugin's file group 5 (F5-10,
// 05-tasks 5T.8.2 group T6, sub-batch 5 of 7): the iTunes clone,
// the library-state repair, the missing-file
// ops, the metadata ops and the two narrator ops. Each definition's body is a
// shared core in its own file; HEAD's v2 Run is the core's v2 shell and the
// kind built here is its native one. The kinds are DARK: nothing registers
// them before the tasks flip (F5-18).
//
// Rule R10: a core reaches its writer and its stores only through the env its
// shell hands it (Writer and Store). The HEAD shell hands adapters over p.deps
// (headT6g5Writer, headT6g5Store); the native shell hands what the owner
// declared in t6g5Deps, with the writer built over rc.Writer().

// --- the env every core takes ---

// t6g5Base is the part of every core's env that both shells fill the same way.
// A def's own env embeds it and adds only what that body needs beyond it.
type t6g5Base struct {
	Summary func(string)
	// Live is false for a preview (HEAD: dry run).
	Live bool
	// Log writes one line to the run's log.
	Log func(level slog.Level, msg string)
	// Logger is the run's logger, for the cores that log with attributes (HEAD:
	// reporter.Logger(); native: rc.Log()). Never nil.
	Logger *slog.Logger
	// Progress reports done of total with a message; a total of 0 is unknown.
	Progress func(done, total int, msg string)
	// Touch stamps the run live without reporting progress, for a loop whose
	// item is much larger than a unit of work (HEAD: registry.TouchLiveness;
	// native: rc.Progress().Tick).
	Touch func()
	// OpID is the run's operation ID (HEAD: ctxOpID(ctx); native: rc.RunID()).
	OpID string
	// Writer is the only write path (rule R10).
	Writer t6g5Writer
	// Store is the only read path (rule R10).
	Store t6g5Store
}

// t6g5Pool is one in-body loop's worker count in both engines' terms. HEAD's
// taskkit.RunItems takes Workers; the native tasks.RunItems takes Par. Both
// come from one of the constructors below, so rule R4's 1:1 mapping holds by
// construction.
type t6g5Pool struct {
	// Workers is HEAD's RunItemsOptions.Concurrency (0 and 1 are sequential).
	Workers int
	// Par is the native parallelism the same worker count maps to.
	Par tasks.Parallelism
}

// t6g5FixedPool is the pool of a loop that HEAD ran with Concurrency: n (n > 0):
// tasks.Fixed(n) (rule R4).
func t6g5FixedPool(n int, reason string) t6g5Pool {
	return t6g5Pool{Workers: n, Par: tasks.Fixed(n, reason)}
}

// t6g5CPUPool is the pool of a loop that HEAD ran with
// Concurrency: runtime.NumCPU(): tasks.CPU() (rule R4).
func t6g5CPUPool() t6g5Pool {
	return t6g5Pool{Workers: runtime.NumCPU(), Par: tasks.CPU()}
}

// t6g5ItemsOpts is what one in-body loop asks of its engine beyond the items:
// the options HEAD's taskkit.RunItems call carries, in the engine-neutral form
// both shells map (HEAD to registry.RunItemsOptions, native to
// tasks.ItemsOptions).
type t6g5ItemsOpts struct {
	// Pool is the loop's worker count (rule R4).
	Pool t6g5Pool
	// Label is HEAD's progress label for a loop whose label reads running
	// counters. Called from worker goroutines: whatever it reads needs a mutex
	// or atomic. The native loop does not carry it: tasks.ItemsOptions.Label is
	// pure (the item only) and is rendered before the item runs, so a counter
	// label would show pre-item tallies and could step backwards. A counter
	// label is dropped natively (seams.d/F5-10.md).
	Label func(i, total int) string
	// PureLabel is HEAD's label for a loop whose label reads only the item
	// index and the total. Both loops carry it: HEAD's as Label, the native as
	// the item-only tasks.ItemsOptions.Label (the item is the index). Set at
	// most one of Label and PureLabel.
	PureLabel func(i, total int) string
	// Collect runs every item and joins the errors (HEAD's ErrModeCollect);
	// otherwise the first error stops the loop.
	Collect bool
}

// t6g5ItemsFunc runs fn over n items on the engine's worker pool; i indexes the
// caller's own slice.
type t6g5ItemsFunc func(ctx context.Context, n int, o t6g5ItemsOpts, fn func(ctx context.Context, i int) error) error

// t6g5NativeItems is the native loop: tasks.RunItems over the indexes with the
// loop's parallelism (rule R4). An item's own error comes back, as at HEAD,
// not the ItemsError around it.
func t6g5NativeItems(rc *tasks.RC) t6g5ItemsFunc {
	return func(ctx context.Context, n int, o t6g5ItemsOpts, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		opts := tasks.ItemsOptions[int]{}
		// Only the index-only label crosses: the item is the index and the
		// total is n, what HEAD's label saw. A counter label is dropped.
		if o.PureLabel != nil {
			opts.Label = func(i int) string { return o.PureLabel(i, n) }
		}
		if o.Collect {
			opts.OnError = tasks.Collect
		}
		_, err := tasks.RunItems(rc, o.Pool.Par, idx, func(ic *tasks.ItemRC, i int) error { return fn(ic.Context(), i) }, opts)
		var ie *tasks.ItemsError
		if errors.As(err, &ie) && ie.First != nil && !o.Collect {
			return ie.First
		}
		return err
	}
}

// t6g5ReportPath is resolveReportPath(explicit, opReportFileName(...)) over the
// env: the explicit path when one was given (confined to {root}/.reports),
// otherwise {root}/.reports/<prefix>-<opID>.tsv ("unknown-op" with no ID), its directory
// proven writable before any work (HEAD's contract).
func t6g5ReportPath(env t6g5Base, explicit, prefix string) (string, error) {
	name := env.OpID
	if name == "" {
		name = "unknown-op"
	}
	return library.ReportPathNotify(env.Store.RootDir(), explicit, prefix+"-"+name+".tsv", func(dir string, was fs.FileMode) {
		logger.New("maintenance").Warn("removed world write from the report directory, its mode was %o dir=%s", was, logger.SanitizeLogValue(dir))
	})
}

// t6g5NativeBase fills the base the way the native shells do: from rc and the
// owner's deps. writes is false for a ReadOnly kind, which gets no writer.
func t6g5NativeBase(kind tasks.Kind, rc *tasks.RC, deps t6g5Deps, writes bool) (t6g5Base, error) {
	if deps.Store == nil {
		return t6g5Base{}, fmt.Errorf("%s: t6g5Deps.Store is not set", kind)
	}
	b := t6g5Base{
		Live:    rc.Mode() == tasks.ModeLive,
		Summary: rc.SuccessSummary,
		Logger:  rc.Log(),
		Log: func(level slog.Level, msg string) {
			rc.Log().Log(rc.Context(), level, msg)
		},
		Progress: func(done, total int, msg string) {
			n := tasks.Unknown()
			if total > 0 {
				n = tasks.Known(int64(total))
			}
			rc.Progress().Update(int64(done), n, msg)
		},
		Touch: func() { rc.Progress().Tick() },
		OpID:  string(rc.RunID()),
		Store: deps.Store,
	}
	if writes {
		if deps.NewWriter == nil {
			return t6g5Base{}, fmt.Errorf("%s: t6g5Deps.NewWriter is not set", kind)
		}
		b.Writer = deps.NewWriter(rc.Writer())
		if b.Writer == nil {
			return t6g5Base{}, fmt.Errorf("%s: t6g5Deps.NewWriter returned no writer", kind)
		}
	}
	return b, nil
}

// t6g5Progress is progressbar.Bar over the env's progress callback: the same
// start + n + finalize + done frames and "(pct%)" suffix, so a core reports
// the numbers HEAD's operation row always showed.
type t6g5Progress struct {
	report        func(done, total int, msg string)
	n, total, cur int
}

// t6g5NewProgress is progressbar.New(reporter, n) over env.Progress.
func t6g5NewProgress(env t6g5Base, n int) *t6g5Progress {
	if n < 0 {
		n = 0
	}
	return &t6g5Progress{report: env.Progress, n: n, total: n + 2}
}

func (p *t6g5Progress) format(cur int, msg string) string {
	if p.total <= 0 {
		return msg
	}
	pct := float64(cur) / float64(p.total) * 100
	if p.n >= 100 {
		return fmt.Sprintf("%s (%.2f%%)", msg, pct)
	}
	return fmt.Sprintf("%s (%.0f%%)", msg, pct)
}

// Start emits the initial frame at (0, total).
func (p *t6g5Progress) Start(msg string) {
	p.cur = 0
	p.report(0, p.total, p.format(0, msg))
}

// StepN jumps to the i-th unit of N.
func (p *t6g5Progress) StepN(i int, msg string) {
	i = max(0, min(i, p.n))
	p.cur = i
	p.report(i, p.total, p.format(i, msg))
}

// Done emits the final frame at (total, total).
func (p *t6g5Progress) Done(msg string) {
	p.cur = p.total
	p.report(p.total, p.total, p.format(p.total, msg))
}

// t6g5Lease is the scan stand-down held for an apply phase.
type t6g5Lease struct {
	// Lost renews the lease (HEAD's per-item heartbeat) and reports whether the
	// caller must abort its remaining writes. Native: the run was fenced.
	Lost func() bool
	// Release gives the stand-down back. Safe to defer when nothing is held.
	Release func()
}

// t6g5LeaseFunc takes the scan stand-down for reason. A genuine failure to
// stand the scan down is returned and the caller must not write.
type t6g5LeaseFunc func(ctx context.Context, reason string) (t6g5Lease, error)

// t6g5NativeLease is the native acquire: standDownScan over the library scan's
// key. When the lease lapses (the executor's reaper or a renewal finds it
// expired) the executor cancels the run's context with cause tasks.ErrHoldLost
// and the run's writer refuses its next write, which the check below reports.
func t6g5NativeLease(rc *tasks.RC, deps t6g5Deps) t6g5LeaseFunc {
	return func(ctx context.Context, reason string) (t6g5Lease, error) {
		none := t6g5Lease{Lost: func() bool { return false }, Release: func() {}}
		if deps.ScanKey == "" {
			return none, fmt.Errorf("no scan stand-down key configured, refusing to %s without it", reason)
		}
		h, err := standDownScan(rc, deps.ScanKey)
		if err != nil {
			return none, fmt.Errorf("%s: the library scan did not stand down: %w", reason, err)
		}
		return t6g5Lease{
			Lost:    func() bool { return ctx.Err() != nil },
			Release: h.Release,
		}, nil
	}
}

// t6g5BatchOpts is the engine-neutral options of one book's batch write:
// bookFileBatchOpts without the reporter.
type t6g5BatchOpts = bookFileBatchHooks

// t6g5WriteBookFileBatch is writeBookFileBatch over the env: the same body
// (writeBookFileBatchVia), with the per-row stamp and the progress line going to
// the env rather than a reporter.
func t6g5WriteBookFileBatch(ctx context.Context, w bookFileBatchWriter, rows []*database.BookFile, env t6g5Base, opts t6g5BatchOpts) bookFileWriteOutcome {
	return writeBookFileBatchVia(ctx, w, rows, bookFileBatchSink{Touch: env.Touch, Progress: env.Progress}, opts)
}

// t6g5PrewriteHeartbeat is prewriteHeartbeat over the env: every
// bookFileStatLivenessEvery rows it stamps the run live, then asks abort.
func t6g5PrewriteHeartbeat(env t6g5Base, abort func() bool) func(i int) bool {
	return prewriteHeartbeatVia(env.Touch, abort)
}

// t6g5Held is a scan stand-down held across a whole run, with everything the
// hold rebinds: HEAD's headops.HoldScanStandDown hands back a context that is
// canceled when the lease is lost and a reporter whose progress stamps renew it.
type t6g5Held struct {
	// Ctx is the context the run's work uses.
	Ctx context.Context
	// Progress is the run's progress and log sink under the hold (HEAD: renews
	// the lease).
	Progress operations.ProgressReporter
	// Finish releases the hold and folds a lost lease into the run's error.
	Finish func(runErr error) error
}

// t6g5HoldFunc takes the scan stand-down for the whole run.
type t6g5HoldFunc func(ctx context.Context, reason string) (t6g5Held, error)

// t6g5NativeHold is the native hold: standDownScan. The progress sink is the
// run's own.
func t6g5NativeHold(rc *tasks.RC, deps t6g5Deps, env t6g5Base) t6g5HoldFunc {
	return func(ctx context.Context, reason string) (t6g5Held, error) {
		if deps.ScanKey == "" {
			return t6g5Held{}, fmt.Errorf("no scan stand-down key configured, refusing to %s without it", reason)
		}
		h, err := standDownScan(rc, deps.ScanKey)
		if err != nil {
			return t6g5Held{}, fmt.Errorf("%s: the library scan did not stand down: %w", reason, err)
		}
		return t6g5Held{
			Ctx:      ctx,
			Progress: t6g5OpsProgress{env: env},
			Finish: func(runErr error) error {
				h.Release()
				return runErr
			},
		}, nil
	}
}

// t6g5OpsProgress is operations.ProgressReporter over the env: the sink the
// store-side scans (RunMetadataRefreshScan) take.
type t6g5OpsProgress struct{ env t6g5Base }

func (r t6g5OpsProgress) SuccessSummary(msg string) {
	if r.env.Summary != nil {
		r.env.Summary(msg)
	}
}

func (r t6g5OpsProgress) UpdateProgress(current, total int, message string) error {
	r.env.Progress(current, total, message)
	return nil
}

func (r t6g5OpsProgress) Log(level, message string, details *string) error {
	lvl := slog.LevelInfo
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	if details != nil {
		message += ": " + *details
	}
	r.env.Log(lvl, message)
	return nil
}

func (r t6g5OpsProgress) IsCanceled() bool { return false }

// t6g5ModeKeys are the params keys that carry the run's mode in HEAD's
// writing ops, refused by every native writing shell (05-tasks 5T.3.7): the
// mode comes from the start request. One list, so a kind cannot forget one.
var t6g5ModeKeys = []string{"apply", "dry_run", "dryRun"}

// t6g5RefuseModeKeys is the first step of the native shells' params decode
// (05-tasks 5T.3.7 mode contract): a key that carries the run's mode (keys:
// dry_run, apply) is refused because the mode comes from the start request, not
// params. Keys compare case-insensitively, as encoding/json matches field
// names. Empty and null params carry none.
func t6g5RefuseModeKeys(kind tasks.Kind, raw json.RawMessage, modeKeys ...string) error {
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
	return nil
}

// t6g5DecodeParams refuses a mode key, then decodes the rest into v the way
// encoding/json does. Empty and null params decode to the zero value.
func t6g5DecodeParams(kind tasks.Kind, raw json.RawMessage, v any, modeKeys ...string) error {
	if err := t6g5RefuseModeKeys(kind, raw, modeKeys...); err != nil {
		return err
	}
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(t, v); err != nil {
		return fmt.Errorf("%s: decode params: %w", kind, err)
	}
	return nil
}

// t6g5DecodeStrictParams refuses a mode key, then decodes with HEAD's strict
// decoder (unknown and duplicate keys refused), for a def whose HEAD shell used
// decodeStrictParams.
func t6g5DecodeStrictParams(kind tasks.Kind, raw json.RawMessage, v any, modeKeys ...string) error {
	if err := t6g5RefuseModeKeys(kind, raw, modeKeys...); err != nil {
		return err
	}
	if err := decodeStrictParams(raw, v); err != nil {
		return fmt.Errorf("%s: decode params: %w", kind, err)
	}
	return nil
}

// --- HEAD field mapping (rules R3, R5, R6) ---

const (

	// t6g5SignalMemDB is the readiness component the kinds wait for (rule R5,
	// NoWarmupWait false). F5-18 registers it with the health registry.
	t6g5SignalMemDB tasks.ReadySignal = "books.memdb"
)

// t6g5SettingsManageScopes is the route requirement of HEAD's settings.manage
// atom (05-rbac 6.1, internal/books.AtomTable). internal/books imports this
// package, so the table cannot be read from here;
// TestT6G5_StartRequirementMatchesAtomTable (an external test) fails when the
// two drift.
func t6g5SettingsManageScopes() []rbac.Permission {
	return []rbac.Permission{
		"core:settings.manage", "books:settings.manage", "core:tasks.manage", "core:system.view",
		"core:system.manage", "core:library.manage", "core:library.browse", "core:integrations.manage",
	}
}

// t6g5Common completes a kind's Common with what every kind of the group shares:
// starting and managing it ask for settings.manage's scopes, and its schedule
// comes from sched (rule R9; nil means none).
func t6g5Common(kind tasks.Kind, sched func(tasks.Kind) *tasks.Schedule, c tasks.Common) tasks.Common {
	c.Perms = tasks.Permissions{Start: rbac.AllOf(t6g5SettingsManageScopes()...), Manage: taskmanage.Requirement()}
	taskkit.SetSchedule(&c, kind, sched)
	return c
}

// --- writer: the write methods the group's cores call ---

// t6g5Writer holds exactly the write methods this group's cores call. Methods
// are only added, never re-signed (rule R10 item 2). Each core's writes are
// grouped into one small interface so the composition stays under the repo's
// interfacebloat limit.
type t6g5Writer interface {
	t6g5BookFileWriter
	t6g5NarratorITunesWriter
}

// t6g5BookFileWriter is the writers of the book and book_file ops.
type t6g5BookFileWriter interface {
	libraryStateRepairModifier
	reapCacheDeleter
	bookFileBatchWriter
	mergeSamePathMerger
	mbfWriter
}

// t6g5NarratorITunesWriter is the writers of the narrator and iTunes ops.
type t6g5NarratorITunesWriter interface {
	narratorSplitWriter
	icStoreWriter
}

// --- store: the read methods the group's cores call ---

// t6g5ScanReader is the read-only library scans that take a progress sink.
type t6g5ScanReader interface {
	// RunMetadataRefreshScan counts and logs books with incomplete metadata
	// (read-only; the server's runMetadataRefreshScan).
	RunMetadataRefreshScan(ctx context.Context, progress operations.ProgressReporter) error
}

// t6g5BookFileReader is the book_file reads of the missing-file ops.
type t6g5BookFileReader interface {
	// GetAllBookFilesCore reads the whole book_file table in its core projection.
	GetAllBookFilesCore() ([]database.BookFileCore, error)
}

// t6g5Store holds exactly the read methods this group's cores call; none of
// them writes (rule R10 item 3).
type t6g5Store interface {
	t6g5BookFileStore
	t6g5NarratorITunesStore
}

// t6g5BookFileStore is the reads of the book, book_file and scan ops.
type t6g5BookFileStore interface {
	t6g5ScanReader
	t6g5BookFileReader
	libraryStateRepairReader
	reapCacheLister
	reapBookResolver
	repointReader
	mbfReader
	// GetAllBookFilesCoreIncludingRetired is GetAllBookFilesCore with the retired
	// rows kept.
	GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error)
}

// t6g5NarratorITunesStore is the reads of the narrator and iTunes ops, and the
// library root.
type t6g5NarratorITunesStore interface {
	narratorPurgeReader
	narratorSplitReader
	icStoreReader
	// Clone rollback checks for retired rows through this capability.
	database.RetiredBookFileReader
	// RootDir is the library root (HEAD: deps.RootDir()).
	RootDir() string
}

// t6g5Deps is what the owner (books, from F5-18) declares for the group's
// kinds (rule R10 item 4).
type t6g5Deps struct {
	Store t6g5Store
	// NewWriter returns the writer for one run, its write methods going through
	// w (F5-18: internal/books/writer over rc.Writer()). It is not called for a
	// ReadOnly kind, whose core writes nothing.
	NewWriter func(w tasks.Writer) t6g5Writer
	// ScanKey is the concurrency key of the library scan kinds, which an apply
	// stands down while it writes (rc.StandDown). Empty refuses an apply.
	ScanKey tasks.Key
}

// --- the HEAD adapters (rule R10 item 5) ---

// errT6g5NoStore is HEAD's "database not initialized".
var errT6g5NoStore = errors.New("database not initialized")

// --- the group's list function ---

// t6g5Kinds returns every native kind of file group 5, in file order, each with
// Schedule: sched(kind) (rule R9; nil means none). Nothing calls it in
// production; F5-18 does.
func (p *Plugin) t6g5Kinds(deps t6g5Deps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return []tasks.Definition{
		p.itunesCloneIntoLibraryKind(deps, sched),
		p.libraryStateRepairKind(deps, sched),
		p.markMissingFilesKind(deps, sched),
		p.mergeSamePathDupesKind(deps, sched),
		p.metadataRefreshKind(deps, sched),
		p.metadataCacheReapKind(deps, sched),
		p.missingFileAuditKind(deps, sched),
		p.missingFileRepairKind(deps, sched),
		p.missingFileRepointKind(deps, sched),
		p.moveBookFileRowsKind(deps, sched),
		p.purgeEmptyNarratorsKind(deps, sched),
		p.splitJoinedNarratorsKind(deps, sched),
	}
}

// t6g5KindList names t6g5Kinds from a package-level function so tasklint's
// unregistered-kind rule counts the group a registration root until F5-18's
// Registrar.Tasks call replaces it (a method is not a list function, and the
// analyzer does not load test files). F5-18 deletes both lines.
func t6g5KindList(p *Plugin, deps t6g5Deps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return p.t6g5Kinds(deps, sched)
}

var _ = t6g5KindList
