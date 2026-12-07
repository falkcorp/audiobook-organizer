// file: internal/plugins/maintenance/kinds_t6_g1_head_test.go
// version: 1.0.0
// guid: 14da8f59-f258-4543-a580-a45f3bc51463
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/opreport"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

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

// t6g1HeadItems is HEAD's pool: taskkit.RunItems over the indexes, renewing
// HEAD's scan stand-down hold (when ctx carries one) before each item.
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
		return taskkit.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, taskkit.ItemsOptions{
			Concurrency:       o.Concurrency,
			ProgressOffset:    o.ProgressBase,
			ProgressTotal:     o.ProgressTotal,
			ResumeFrom:        o.ResumeFrom,
			CheckpointEvery:   o.CheckpointEvery,
			CheckpointFn:      o.CheckpointFn,
			CheckpointStateFn: o.CheckpointState,
			Label:             lbl,
			BeforeItem: func(ctx context.Context, _ string) error {
				return opsregistry.ScanStandDownCheckpoint(ctx)
			},
		})
	}
}

// t6g1HeadEnv fills the env from HEAD's Reporter.
func t6g1HeadEnv(rep opreport.Reporter, live bool) t6g1Env {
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
		OpID:     opreport.ReporterOpID(rep),
	}
}

// t6g1HeadFetcher is HEAD's metadata fetcher: the plugin deps' service.
type t6g1HeadFetcher struct{ deps ServerDeps }

func (f t6g1HeadFetcher) HasService() bool { return f.deps.HasMetadataFetchService() }
func (f t6g1HeadFetcher) FetchByTitle(ctx context.Context, bookID string) (*int, error) {
	return f.deps.FetchMetadataByTitle(ctx, bookID)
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
