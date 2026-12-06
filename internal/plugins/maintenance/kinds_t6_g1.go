// file: internal/plugins/maintenance/kinds_t6_g1.go
// version: 1.2.0
// guid: 4494039c-1a79-4b3b-9872-ecea118f76ad
// last-edited: 2026-11-18

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// Native books Task kinds for T6 group 1 of the maintenance plugin (F5-06,
// 05-tasks 5T.8.2 group T2): 14 definitions that live in 13 files. They are
// DARK: nothing registers them before the tasks flip (F5-18), which also
// removes the HEAD v2 shells.
//
// Every definition has two shells over one core. HEAD's Run (the v2 shell) keeps
// its param decoding and its Reporter and calls <name>Core; the native shell is
// a tasks.Task and calls the same core. A core reaches the store only through
// the env it is handed: reads through env.Store, writes through env.Writer, and
// everything else (logging, progress, checkpoints, per-item pools) through the
// hooks on env. The HEAD shell fills the env from the plugin's deps; the native
// shell fills it from the run's context, with the writer the kernel gates
// (deps.NewWriters(rc.Writer())).

const (
	// t6g1SignalMemDB is the readiness component every kind waits for (HEAD's
	// NoWarmupWait false). It is the same component F5-01 declares in package
	// jobs (unexported there).
	t6g1SignalMemDB tasks.ReadySignal = "books.memdb"
)

// t6g1SettingsManageScopes is the route requirement of HEAD's settings.manage
// atom (internal/books/atoms.go). internal/books imports this package through
// its import graph, so the table cannot be read from here; it is the same copy
// internal/maintenance/jobs/kinds.go keeps, and drifts the same way.
var t6g1SettingsManageScopes = []rbac.Permission{
	"core:settings.manage", "books:settings.manage", "core:tasks.manage", "core:system.view",
	"core:system.manage", "core:library.manage", "core:library.browse", "core:integrations.manage",
}

// t6g1StartRequirement is rule R6 for all 14 definitions (every one is gated on
// settings.manage at HEAD, directly or through an empty Permissions list that
// the registry defaults to it).
func t6g1StartRequirement() rbac.Requirement {
	return rbac.AllOf(t6g1SettingsManageScopes...)
}

// t6g1ModeKeys are the params every native writing kind refuses because the
// run's mode (Live or Preview, from the start request) is the switch: HEAD's
// dry_run in both spellings and HEAD's inverted spelling (apply). No native kind
// keeps any of them, so one list serves all 12; a start body that carries one is
// a caller still speaking the v2 convention.
var t6g1ModeKeys = []string{"dry_run", "dryRun", "apply"}

// t6g1RefuseModeKeys is F5-01's refuseModeKeys for the group 1 kinds (conversion
// rule 3, 05-tasks 5T.3.7): a JSON object carrying one of t6g1ModeKeys (compared
// case-insensitively, like encoding/json matches field names) is refused rather
// than dropped, because a dropped {"apply":false} or {"dry_run":true} would turn
// a start the caller meant as a dry run into a live write. The native params
// types call it from UnmarshalJSON, so the decode the executor does is the
// refusal. Empty and null params are fine: a requeue starts with none.
func t6g1RefuseModeKeys(data []byte) error {
	t := bytes.TrimSpace(data)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(t, &m); err != nil {
		return err
	}
	for key := range m {
		for _, banned := range t6g1ModeKeys {
			if strings.EqualFold(key, banned) {
				return fmt.Errorf("params carry %q; the run's mode comes from the start request, not params", key)
			}
		}
	}
	return nil
}

// t6g1Env is what every core takes from its shell besides the stores.
type t6g1Env struct {
	// Live is false for a dry run (HEAD) or a Preview run (native).
	Live bool
	// Log writes a run-log line at level.
	Log func(level slog.Level, msg string, attrs ...slog.Attr)
	// Progress reports current out of total (total <= 0 is unknown) with a note.
	Progress func(current, total int, msg string)
	// Canceled reports whether the run was canceled (HEAD: Reporter.IsCanceled).
	Canceled func() bool
	// Logger is the run's logger, for the cores that log with attributes.
	Logger *slog.Logger
	// OpID is the id of the run: HEAD's operation id ("" when the reporter cannot
	// say) or the native RunID.
	OpID string
}

// t6g1Held is a scan stand-down held for a write phase, with everything the
// hold rebinds: HEAD's registry.HoldScanStandDown hands back a context that is
// canceled when the lease is lost and a reporter whose progress stamps renew it.
type t6g1Held struct {
	// Ctx is the context the write phase runs under.
	Ctx context.Context
	// Env is the env for the write phase (progress renews the lease at HEAD).
	Env t6g1Env
	// Items is the pool bound to the held env.
	Items t6g1ItemsFunc
	// Checkpoint is the per-step lease check: nil to go on, else the cause.
	Checkpoint func() error
	// Finish releases the hold and folds a lost lease into the run's error.
	Finish func(runErr error) error
}

// t6g1HeadHold is HEAD's hold (registry.HoldScanStandDown over the plugin's
// scan controller).
func (p *Plugin) t6g1HeadHold(rep sdk.Reporter) func(ctx context.Context, reason string) (t6g1Held, error) {
	return func(ctx context.Context, reason string) (t6g1Held, error) {
		h, err := opsregistry.HoldScanStandDown(ctx, p.deps, rep, reason)
		if err != nil {
			return t6g1Held{}, err
		}
		hrep := h.Reporter()
		return t6g1Held{
			Ctx:        h.Context(),
			Env:        t6g1HeadEnv(hrep, true),
			Items:      t6g1HeadItems(hrep),
			Checkpoint: h.Checkpoint,
			Finish:     h.Finish,
		}, nil
	}
}

// t6g1NativeHold is the native hold: rc.StandDown. When the lease lapses (the
// executor's reaper or a renewal finds it expired) the executor cancels the
// run's context with cause tasks.ErrHoldLost and the run's writer refuses its
// next write (tasks.ErrFenced wrapping tasks.ErrHoldLost); the check below
// reports the cause.
func t6g1NativeHold(rc *tasks.RC, env t6g1Env, items t6g1ItemsFunc, key tasks.Key) func(ctx context.Context, reason string) (t6g1Held, error) {
	return func(ctx context.Context, reason string) (t6g1Held, error) {
		if key == "" {
			return t6g1Held{}, fmt.Errorf("no scan stand-down key configured, refusing to %s without it", reason)
		}
		h, err := rc.StandDown(key)
		if err != nil {
			return t6g1Held{}, fmt.Errorf("%s: the library scan did not stand down: %w", reason, err)
		}
		return t6g1Held{
			Ctx:   ctx,
			Env:   env,
			Items: items,
			Checkpoint: func() error {
				if ctx.Err() != nil {
					return context.Cause(ctx)
				}
				return nil
			},
			Finish: func(runErr error) error {
				h.Release()
				return runErr
			},
		}, nil
	}
}

// t6g1ItemsOptions are the per-loop settings a core hands its pool.
type t6g1ItemsOptions struct {
	// Concurrency is HEAD's worker count (registry.RunItems clamps below 1 up to
	// 1). Only HEAD's pool reads it: the native pool runs the kind's declared
	// tasks.Parallelism (t6g1NativeItems), so the two cannot disagree about
	// what "unset" means.
	Concurrency int
	// ProgressBase and ProgressTotal place a slice of a larger set on the
	// progress bar.
	ProgressBase, ProgressTotal int
	// ResumeFrom skips the first N items, a resumed run's finished prefix.
	ResumeFrom int
	// CheckpointEvery throttles CheckpointState to once per N completed items
	// (0 is every item).
	CheckpointEvery int
	// CheckpointFn is HEAD's sequential hook: called after each item completes
	// successfully (registry.RunItemsOptions.CheckpointFn, which HEAD honours only
	// at one worker), its error logged and dropped. For a kind whose pool is one
	// worker; a concurrent kind uses CheckpointState.
	CheckpointFn func(ctx context.Context) error
	// CheckpointState receives the absolute contiguous-completion watermark
	// (items from the start that are all finished, ResumeFrom included). Calls
	// are serialized. A failed item never advances it.
	CheckpointState func(ctx context.Context, watermark int) error
	// Label is HEAD's per-item progress label for a loop whose label reads
	// running counters. Called inside the worker goroutines, so it reads counters
	// atomically. The native pool does not carry it: tasks.ItemsOptions.Label is
	// pure (the item only) and is rendered before the item runs, so a counter label
	// would show pre-item tallies and could step backwards. A counter label is
	// dropped natively, the one rule of groups 3 to 6 (seams.d/F5-06.md).
	Label func(i, total int) string
	// PureLabel is HEAD's label for a loop whose label reads only the item index
	// and the total. Both pools carry it: HEAD's as Label, the native one as the
	// item-only tasks.ItemsOptions.Label (the item is the index). Set at most one
	// of Label and PureLabel. No group 1 loop has an index-only label today (every
	// one reads a counter), so this field is the rule's slot, not a live path.
	PureLabel func(i, total int) string
}

// t6g1ItemsFunc runs fn over the indexes 0..n-1 on the shell's pool. The first
// item error stops dispatch and is returned.
type t6g1ItemsFunc func(ctx context.Context, n int, o t6g1ItemsOptions, fn func(ctx context.Context, i int) error) error

// t6g1HeadItems is HEAD's pool: registry.RunItems over the indexes.
func t6g1HeadItems(rep sdk.Reporter) t6g1ItemsFunc {
	return func(ctx context.Context, n int, o t6g1ItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		return opsregistry.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, opsregistry.RunItemsOptions{
			Concurrency:       o.Concurrency,
			ProgressOffset:    o.ProgressBase,
			ProgressTotal:     o.ProgressTotal,
			ResumeFrom:        o.ResumeFrom,
			CheckpointEvery:   o.CheckpointEvery,
			CheckpointFn:      o.CheckpointFn,
			CheckpointStateFn: o.CheckpointState,
			Label:             lbl,
		})
	}
}

// t6g1NativeItems is the native pool: tasks.RunItems over the indexes, on par,
// the kind's declared parallelism (never a resolved NumCPU wrapped in Fixed:
// Fixed workers take no CPU slot, CPU() workers share the executor's budget).
// A failed item's own error comes back, as at HEAD, not the ItemsError around it.
//
// The checkpoint is HEAD's, not tasks.ItemsOptions.Watermark: the cores keep
// their own checkpoint struct (it carries more than a position) and
// rc.Checkpoint/rc.Restore store it, so the pool tracks the contiguous
// watermark itself, with the same meaning as registry.RunItems's.
func t6g1NativeItems(rc *tasks.RC, par tasks.Parallelism) t6g1ItemsFunc {
	return func(_ context.Context, n int, o t6g1ItemsOptions, fn func(ctx context.Context, i int) error) error {
		from := min(max(o.ResumeFrom, 0), n)
		idx := make([]int, 0, n-from)
		for i := from; i < n; i++ {
			idx = append(idx, i)
		}
		wm := newT6g1Watermark(from, n, o.CheckpointEvery, o.CheckpointState)
		itemsOpts := tasks.ItemsOptions[int]{ProgressBase: o.ProgressBase + from, ProgressTotal: o.ProgressTotal}
		// Only the index-only label crosses: the item is the index and the total
		// is n, what HEAD's label saw. A counter label is dropped.
		if o.PureLabel != nil {
			itemsOpts.Label = func(i int) string { return o.PureLabel(i, n) }
		}
		_, err := tasks.RunItems(rc, par, idx, func(ic *tasks.ItemRC, i int) error {
			if err := fn(ic.Context(), i); err != nil {
				return err
			}
			if cerr := wm.complete(ic.Context(), i); cerr != nil {
				rc.Log().Warn("checkpoint write failed", "err", cerr)
			}
			if o.CheckpointFn != nil {
				if cerr := o.CheckpointFn(ic.Context()); cerr != nil {
					rc.Log().Warn("checkpoint write failed", "err", cerr)
				}
			}
			return nil
		}, itemsOpts)
		var ie *tasks.ItemsError
		if errors.As(err, &ie) && ie.First != nil {
			return ie.First
		}
		return err
	}
}

// t6g1Watermark tracks the contiguous prefix of finished items out of n and
// hands it to a callback every `every` completions, serialized.
type t6g1Watermark struct {
	mu    sync.Mutex
	done  []bool
	next  int
	count int
	every int
	fn    func(ctx context.Context, watermark int) error
}

func newT6g1Watermark(from, n, every int, fn func(ctx context.Context, watermark int) error) *t6g1Watermark {
	return &t6g1Watermark{done: make([]bool, n), next: from, every: max(every, 1), fn: fn}
}

// complete records item i as finished and reports the watermark when due.
func (w *t6g1Watermark) complete(ctx context.Context, i int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.done[i] = true
	for w.next < len(w.done) && w.done[w.next] {
		w.next++
	}
	w.count++
	if w.fn == nil || w.count%w.every != 0 {
		return nil
	}
	return w.fn(ctx, w.next)
}

// t6g1Hold is a held scan stand-down.
type t6g1Hold struct {
	// Lost renews the lease and reports whether it is gone (the caller aborts its
	// remaining writes). Always false when the hold is not held or the shell
	// cannot renew in the loop (the native writer's fence fails the write
	// instead, with tasks.ErrFenced).
	Lost func() bool
	// Release is always safe to call.
	Release func()
}

// t6g1ProgressSink adapts an env.Progress hook to the sdk.Reporter that
// sdk.NewProgress takes; NewProgress only calls UpdateProgress.
type t6g1ProgressSink struct {
	sdk.Reporter
	fn func(current, total int, msg string)
}

func (s t6g1ProgressSink) UpdateProgress(current, total int, msg string) error {
	s.fn(current, total, msg)
	return nil
}

// t6g1HeadEnv fills the env from HEAD's Reporter.
func t6g1HeadEnv(rep opsregistry.Reporter, live bool) t6g1Env {
	return t6g1Env{
		Live: live,
		Log: func(level slog.Level, msg string, attrs ...slog.Attr) {
			_ = rep.Log(level, msg, attrs...)
		},
		Progress: func(current, total int, msg string) {
			_ = rep.UpdateProgress(current, total, msg)
		},
		Canceled: rep.IsCanceled,
		Logger:   rep.Logger(),
		OpID:     opsregistry.ReporterOpID(rep),
	}
}

// t6g1NativeEnv fills the env from the native run.
func t6g1NativeEnv(rc *tasks.RC) t6g1Env {
	return t6g1Env{
		Live: rc.Mode() == tasks.ModeLive,
		Log: func(level slog.Level, msg string, attrs ...slog.Attr) {
			rc.Log().LogAttrs(rc.Context(), level, msg, attrs...)
		},
		Progress: func(current, total int, msg string) {
			t := tasks.Unknown()
			if total > 0 {
				t = tasks.Known(int64(total))
			}
			rc.Progress().Update(int64(current), t, msg)
		},
		Canceled: rc.Canceled,
		Logger:   rc.Log(),
		OpID:     string(rc.RunID()),
	}
}

// t6g1Common is the Common block every definition shares; the caller fills the
// per-definition fields (Title, Help, Effects, Resume, Priority, Timeout...).
func t6g1Common(kind tasks.Kind, sched func(tasks.Kind) *tasks.Schedule) tasks.Common {
	c := tasks.Common{
		Perms: tasks.Permissions{Start: t6g1StartRequirement(), Manage: taskmanage.Requirement()},
		Ready: []tasks.ReadySignal{t6g1SignalMemDB},
	}
	taskkit.SetSchedule(&c, kind, sched)
	return c
}

// t6g1Writers is every write the 14 cores make, one narrow group per definition
// (declared next to its core). A core takes only its own group, and no wide
// interface is ever built from them: the two author-merge kinds share Merge.
type t6g1Writers struct {
	PruneAIJournal pruneAIJournalWriter
	ActivityFilter activityFilterWriter
	AuthorSplit    authorSplitWriter
	Merge          t6g1MergeWriter
	IDRepair       authorIDRepairWriter
	PathLink       authorPathLinkWriter
	PurgeEmpty     purgeEmptyAuthorsWriter
	AuthorityBuild authorityBuildWriter
	StripMerge     authorStripMergeWriter
}

// t6g1Stores is every library read the cores make, one narrow group per
// definition, like t6g1Writers. A nil field means that kind has no store wired
// and its core reports "database not initialized" as at HEAD.
type t6g1Stores struct {
	TitleFragment       authorTitleFragmentStore
	WhitespaceCollision authorWhitespaceCollisionStore
	PurgeEmpty          purgeEmptyAuthorsStore
	AuthorityBuild      authorityBuildStore
	AuthorSplit         authorSplitStore
	ResolveProduction   resolveProductionStore
	ConjunctionRepair   authorConjunctionRepairStore
	DuplicateMerge      authorDuplicateMergeStore
	IDRepair            authorIDRepairStore
	PathLink            authorPathLinkReader
	StripMerge          authorStripMergeStore
	AutoMatch           autoMatchTranscribedStore
}

// t6g1Deps is what the native shells need from the plugin: the stores and the
// services the cores call. The kernel builds it at F5-18.
type t6g1Deps struct {
	// Stores read the library.
	Stores t6g1Stores
	// NewWriters wraps the run's gated writer: every write a core makes goes
	// through the group it returns (conversion rule 3).
	NewWriters func(tasks.Writer) t6g1Writers
	// AIJournalRetentionDays is the configured ai_journal_retention_days.
	AIJournalRetentionDays func() int
	// ActivityFilter reads the Pebble activity store's filter-index state; nil
	// when no Pebble activity store is wired. Its writes go through NewWriters.
	ActivityFilter activityFilterStore
	// PlanRuns reads the run store an authority-build apply finds its plan in:
	// the succeeded native Preview run its plan_op_id names (F5-18d, O6). Nil
	// refuses every apply.
	PlanRuns authorityRunReader
	// StandDownKey is the concurrency key of the library scan kinds, which a live
	// apply parks while it writes (rc.StandDown). Empty refuses a live apply that
	// needs the stand-down: it never runs without it. F5-18 sets it.
	StandDownKey tasks.Key
	// InvalidateDedupCache drops the duplicate-author cache after a write.
	InvalidateDedupCache func()
	// NewTranscriptionRunners builds the transcription search and apply over the
	// run's gated writer, so the apply's writes do not go around it. Nil means no
	// metadata fetch service is wired.
	NewTranscriptionRunners func(tasks.Writer) TranscriptionRunners
	// ManualOnly are the owner-manual check's readers (applygate.BookManualOnly).
	ManualOnly applygate.ManualOnlyReaders
	// InvalidateAuthorsCache drops the cached author list after a write.
	InvalidateAuthorsCache func()
	// NewMetadataFetcher builds the per-book metadata fetcher over the run's
	// gated writer, so the fetch's writes do not go around it. Nil means no fetch
	// service is wired.
	NewMetadataFetcher func(tasks.Writer) t6g1MetadataFetcher
}

// t6g1Wire is one dependency of t6g1Deps a kind needs, by name.
type t6g1Wire struct {
	Name string
	Set  bool
}

// t6g1RefuseUnwired refuses a Live run whose deps lack a hook the run calls
// after it has written (the cache invalidations): a nil there would panic after
// the writes, so it is refused before the first one. A Preview run never calls
// them and goes ahead.
func t6g1RefuseUnwired(rc *tasks.RC, kind tasks.Kind, wires ...t6g1Wire) error {
	if rc.Mode() != tasks.ModeLive {
		return nil
	}
	for _, w := range wires {
		if !w.Set {
			return fmt.Errorf("%s: %s is not wired; refusing a live run without it", kind, w.Name)
		}
	}
	return nil
}

// t6g1WriterOf builds the writer group of one kind over the run's writer
// (rc.Writer()), refusing with a sentence, in every mode, when deps carry no
// NewWriters or the group the kind needs is nil: a nil there would panic at the
// first write (or at Preview's first read of it) with only a stack trace.
func t6g1WriterOf[W any](deps t6g1Deps, rc *tasks.RC, kind tasks.Kind, pick func(t6g1Writers) W) (W, error) {
	var zero W
	if deps.NewWriters == nil {
		return zero, fmt.Errorf("%s: NewWriters is not wired", kind)
	}
	w := pick(deps.NewWriters(rc.Writer()))
	if any(w) == nil {
		return zero, fmt.Errorf("%s: the kind's writer group is not wired", kind)
	}
	return w, nil
}

// manualOnlyWires are the owner-manual readers a Live run needs: Files,
// Authors and Tags as HEAD wires them for both guards, plus Series when series
// is set (applygate.BookManualOnly: path-link, strip-merge). Auto-match fills
// the series leg from its own run index, so it passes false. A missing reader
// is skipped silently by applygate.BulkManualOnlyGuard and fails closed on
// every book in BookManualOnly; either way a run would report success having
// applied nothing, so the shell refuses first.
func (d t6g1Deps) manualOnlyWires(series bool) []t6g1Wire {
	w := []t6g1Wire{
		{"ManualOnly.Files", d.ManualOnly.Files != nil},
		{"ManualOnly.Authors", d.ManualOnly.Authors != nil},
		{"ManualOnly.Tags", d.ManualOnly.Tags != nil},
	}
	if series {
		w = append(w, t6g1Wire{"ManualOnly.Series", d.ManualOnly.Series != nil})
	}
	return w
}

// cacheWires are the cache hooks the kinds call after a write: the dedup cache
// always, the authors cache too when authors is set.
func (d t6g1Deps) cacheWires(authors bool) []t6g1Wire {
	w := []t6g1Wire{{"InvalidateDedupCache", d.InvalidateDedupCache != nil}}
	if authors {
		w = append(w, t6g1Wire{"InvalidateAuthorsCache", d.InvalidateAuthorsCache != nil})
	}
	return w
}

// t6g1HeadFetcher is HEAD's metadata fetcher: the plugin deps' service.
type t6g1HeadFetcher struct{ deps ServerDeps }

func (f t6g1HeadFetcher) HasService() bool { return f.deps.HasMetadataFetchService() }
func (f t6g1HeadFetcher) FetchByTitle(ctx context.Context, bookID string) (*int, error) {
	return f.deps.FetchMetadataByTitle(ctx, bookID)
}

// t6g1NoFetcher stands in when no fetch service is wired.
type t6g1NoFetcher struct{}

func (t6g1NoFetcher) HasService() bool { return false }
func (t6g1NoFetcher) FetchByTitle(context.Context, string) (*int, error) {
	return nil, fmt.Errorf("metadata fetch service not wired")
}

// t6g1NativeStandDown takes the run's stand-down for a native live apply. Lost
// is always false: a lapse ends the run through the canceled context and the
// writer's refusal (see t6g1NativeHold), not through this check.
func t6g1NativeStandDown(rc *tasks.RC, key tasks.Key) func(ctx context.Context, reason string) (t6g1Hold, error) {
	return func(_ context.Context, reason string) (t6g1Hold, error) {
		if key == "" {
			return t6g1Hold{}, fmt.Errorf("no scan stand-down key configured, refusing to %s without it", reason)
		}
		h, err := rc.StandDown(key)
		if err != nil {
			return t6g1Hold{}, err
		}
		return t6g1Hold{Lost: func() bool { return false }, Release: h.Release}, nil
	}
}

// t6g1HeadStandDown is HEAD's stand-down (acquireScanStandDownForApply over the
// plugin's scan controller).
func (p *Plugin) t6g1HeadStandDown(rep sdk.Reporter) func(ctx context.Context, reason string) (t6g1Hold, error) {
	return func(ctx context.Context, reason string) (t6g1Hold, error) {
		holderID, held, release, err := acquireScanStandDownForApply(ctx, p.deps, rep, reason)
		if err != nil {
			return t6g1Hold{}, err
		}
		return t6g1Hold{
			Lost:    func() bool { return scanStandDownLostForApply(p.deps, holderID, held) },
			Release: release,
		}, nil
	}
}

// t6g1HeadStore is HEAD's store: the plugin's OpsStore plus the reads that
// are a helper over it rather than a method of it.
type t6g1HeadStore struct{ OpsStore }

// AuthorRefCounts is the unfiltered per-author reference count, through the
// decorator chain.
func (s t6g1HeadStore) AuthorRefCounts() (map[int]int, error) {
	return database.AuthorRefCounts(s.OpsStore)
}

// AuthorFileRefCounts is the unfiltered per-author file count over every book
// that references the author by any route, in any state.
func (s t6g1HeadStore) AuthorFileRefCounts() (map[int]int, error) {
	return database.AuthorFileRefCounts(s.OpsStore)
}

// t6g1HeadActivity is HEAD's activity-store adapter, both its reads
// (activityFilterStore) and its writes (activityFilterWriter).
type t6g1HeadActivity struct {
	s database.ActivityFilterIndexBackfiller
}

func (a t6g1HeadActivity) FilterIndexBackfillDone() bool { return a.s.FilterIndexBackfillDone() }
func (a t6g1HeadActivity) FilterIndexEarliestNanos(ctx context.Context) (int64, bool, error) {
	return a.s.FilterIndexEarliestNanos(ctx)
}
func (a t6g1HeadActivity) ClearFilterIndexBackfillDone() error {
	return a.s.ClearFilterIndexBackfillDone()
}
func (a t6g1HeadActivity) MarkFilterIndexBackfillDone() error {
	return a.s.MarkFilterIndexBackfillDone()
}
func (a t6g1HeadActivity) BackfillFilterIndexWindow(ctx context.Context, from, to int64, openEnded bool) (int, error) {
	return a.s.BackfillFilterIndexWindow(ctx, from, to, openEnded)
}

// ReconcileSupport is nil when the store has ReconcileFilterIndexCoverage.
func (a t6g1HeadActivity) ReconcileSupport() error {
	if _, ok := a.s.(activityFilterIndexReconciler); !ok {
		return fmt.Errorf("activity-filter-index-backfill: cannot reconcile: the activity store is %T, which has no "+
			"ReconcileFilterIndexCoverage", a.s)
	}
	return nil
}

func (a t6g1HeadActivity) ReconcileFilterIndexCoverage(ctx context.Context, progress database.FilterIndexProgress) (database.FilterIndexReconcileResult, error) {
	rec, ok := a.s.(activityFilterIndexReconciler)
	if !ok {
		return database.FilterIndexReconcileResult{}, a.ReconcileSupport()
	}
	return rec.ReconcileFilterIndexCoverage(ctx, progress)
}

// t6g1HeadWriter is HEAD's writer: the writes go straight to the plugin's
// store, as they did before the cores existed.
type t6g1HeadWriter struct{ OpsStore }

func (w t6g1HeadWriter) AIJournalPruner(kind string) (t6g1JournalPruner, error) {
	j, err := resultjournal.New(w.OpsStore, kind)
	if err != nil {
		return nil, err
	}
	return j, nil
}

// RecordOperationChange journals one change on the undo ledger.
func (w t6g1HeadWriter) RecordOperationChange(change *database.OperationChange) error {
	return database.RecordOperationChange(w.OpsStore, change)
}

// ModifyBookCredits writes a book's row and its credit lists in one commit, or
// refuses with database.ErrBookCreditsUnsupported: the writes that use it hold a
// lock check and a credit write together, and a store that cannot make them one
// write gets no fallback to two.
func (w t6g1HeadWriter) ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	m, ok := database.AsCapability[database.BookCreditsModifier](w.OpsStore)
	if !ok {
		return nil, database.BookCreditsEdit{}, fmt.Errorf("%w: store is %T", database.ErrBookCreditsUnsupported, w.OpsStore)
	}
	return m.ModifyBookCredits(bookID, fn)
}

// t6g1MergeReader is the reads an author merge makes beyond the library lists.
type t6g1MergeReader interface {
	// The user's field locks: a merge leaves a book whose author the user locked
	// alone (mergeAuthorIntoVia).
	database.MetadataFieldStateReader
	GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error)
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	// CanMergeDelete reports whether the store merge-deletes an author (moving its
	// aliases and writing the redirect). A merge refuses without it.
	CanMergeDelete() bool
	// VerifyAuthorUnlinked errors while a book still links the author
	// (database.VerifyAuthorUnlinked).
	VerifyAuthorUnlinked(authorID int) error
}

// t6g1MergeWriter is the composite writes an author merge makes. Each journals
// an undo row BEFORE its write and voids it when the write is refused
// (internal/authormerge), so the composite is one gated write here: splitting it
// into its journal row and its write would let a fence land between them.
type t6g1MergeWriter interface {
	// MoveCredits moves one book's credits off the merged author.
	MoveCredits(opID string, m authormerge.CreditMove) (authormerge.MoveResult, error)
	// MergeDeleteAuthor deletes the merged author, moving its aliases.
	MergeDeleteAuthor(opID string, from, into database.Author) (authormerge.DeleteResult, error)
	// RenameAuthorJournaled renames an author in place under the name check.
	RenameAuthorJournaled(opID string, author database.Author, name string) error
}

// AuthorRefBucketCounts is the per-author reference count split into live,
// trashed and dangling references.
func (s t6g1HeadStore) AuthorRefBucketCounts() (map[int]database.AuthorRefBuckets, error) {
	return database.AuthorRefBucketCounts(s.OpsStore)
}

// CanMergeDelete is whether the plugin's store merge-deletes authors.
func (s t6g1HeadStore) CanMergeDelete() bool {
	_, ok := database.AsCapability[database.AuthorMergeDeleter](s.OpsStore)
	return ok
}

// CanModifyBookCredits is whether the plugin's store commits a book's credits and
// row together.
func (s t6g1HeadStore) CanModifyBookCredits() bool {
	_, ok := database.AsCapability[database.BookCreditsModifier](s.OpsStore)
	return ok
}

// VerifyAuthorUnlinked is the shared pre-delete link check.
func (s t6g1HeadStore) VerifyAuthorUnlinked(authorID int) error {
	return database.VerifyAuthorUnlinked(s.OpsStore, authorID)
}

// MoveCredits is authormerge.MoveCredits over the plugin's store.
func (w t6g1HeadWriter) MoveCredits(opID string, m authormerge.CreditMove) (authormerge.MoveResult, error) {
	return authormerge.MoveCredits(w.OpsStore, opID, m)
}

// MergeDeleteAuthor is authormerge.MergeDelete over the plugin's store.
func (w t6g1HeadWriter) MergeDeleteAuthor(opID string, from, into database.Author) (authormerge.DeleteResult, error) {
	return authormerge.MergeDelete(w.OpsStore, opID, from, into)
}

// RenameAuthorJournaled is renameAuthorJournaled over the plugin's store.
func (w t6g1HeadWriter) RenameAuthorJournaled(opID string, author database.Author, name string) error {
	return renameAuthorJournaled(w.OpsStore, opID, author, name)
}

// t6g1Kinds returns every native kind of group 1 in file order (author.go's two
// in the order it declares them). sched is rule
// R9's schedule lookup; nil means no kind is scheduled.
func (p *Plugin) t6g1Kinds(deps t6g1Deps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return []tasks.Definition{
		p.activityFilterIndexBackfillNative(deps, sched),
		p.pruneAIJournalNative(deps, sched),
		p.authorSplitScanNative(deps, sched),
		p.resolveProductionAuthorsNative(deps, sched),
		p.authorConjunctionRepairNative(deps, sched),
		p.authorDuplicateMergeNative(deps, sched),
		p.authorIDRepairNative(deps, sched),
		p.authorPathLinkNative(deps, sched),
		p.purgeEmptyAuthorsNative(deps, sched),
		p.authorStripMergeNative(deps, sched),
		p.authorTitleFragmentNative(deps, sched),
		p.authorWhitespaceCollisionNative(deps, sched),
		p.authorityBuildNative(deps, sched),
		p.autoMatchTranscribedNative(deps, sched),
	}
}

// t6g1KindList is t6g1Kinds as a plain function. tasklint's unregistered-kind
// rule only counts a list function without a receiver as a registration root,
// and only once non-test code names it; the blank var below does until
// F5-18's Registrar.Tasks call replaces both (the analyzer does not load test
// files). F5-18 deletes them.
func t6g1KindList(p *Plugin, deps t6g1Deps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return p.t6g1Kinds(deps, sched)
}

var _ = t6g1KindList
