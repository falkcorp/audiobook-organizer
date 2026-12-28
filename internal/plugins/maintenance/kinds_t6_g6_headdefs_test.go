// file: internal/plugins/maintenance/kinds_t6_g6_headdefs_test.go
// guid: 5c4bb44c-e541-49af-903e-684ae614c3ef

package maintenance

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// t6g6HeadItems is HEAD's pool: registry.RunItems over the indexes with the
// worker count the parallelism names (RunItems clamps below 1 up to 1, so a
// Sequential parallelism is the plain loop it was).
func t6g6HeadItems(rep sdk.Reporter) t6g6ItemsFunc {
	return func(ctx context.Context, par tasks.Parallelism, n int, o t6g6ItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		mode := opsregistry.ErrModeFail
		if o.Collect {
			mode = opsregistry.ErrModeCollect
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		return opsregistry.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, opsregistry.RunItemsOptions{
			Concurrency:    par.Workers(),
			ErrMode:        mode,
			ProgressOffset: o.ProgressBase,
			ProgressTotal:  o.ProgressTotal,
			Label:          lbl,
		})
	}
}

// t6g6HeadEnv fills the env from HEAD's Reporter.
func t6g6HeadEnv(rep opsregistry.Reporter, live bool) t6g6Env {
	return t6g6Env{
		Live: live,
		Log: func(level slog.Level, msg string, attrs ...slog.Attr) {
			_ = rep.Log(level, msg, attrs...)
		},
		Progress: func(current, total int, msg string) {
			_ = rep.UpdateProgress(current, total, msg)
		},
		Canceled:  rep.IsCanceled,
		Logger:    rep.Logger(),
		OpID:      taskkit.OpID(rep),
		Items:     t6g6HeadItems(rep),
		SetResult: func(v any) error { return headops.ReporterSetResult(rep, v) },
		Reporter:  rep,
	}
}

// t6g6HeadStandDown is HEAD's stand-down (acquireScanStandDownForApply over the
// plugin's scan controller).
func t6g6HeadStandDown(scan ScanController, rep sdk.Reporter) func(ctx context.Context, reason string) (t6g6Hold, error) {
	return func(ctx context.Context, reason string) (t6g6Hold, error) {
		holderID, held, release, err := acquireScanStandDownForApply(ctx, scan, rep, reason)
		if err != nil {
			return t6g6Hold{}, err
		}
		return t6g6Hold{
			Lost:    func() bool { return scanStandDownLostForApply(scan, holderID, held) },
			Release: release,
		}, nil
	}
}

// t6g6ErrgroupItems is a pool for the cores whose HEAD body ran its own bounded
// errgroup rather than registry.RunItems: the first error stops dispatch and is
// returned, as errgroup.Group.Wait does. HEAD's shell uses it so the loop keeps
// its HEAD behaviour; the native shells hand the core the executor's pool
// instead.
func t6g6ErrgroupItems(ctx context.Context, par tasks.Parallelism, n int, _ t6g6ItemsOptions, fn func(ctx context.Context, i int) error) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(par.Workers(), 1))
	for i := range n {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			return fn(gctx, i)
		})
	}
	return g.Wait()
}

// t6g6HeadOpsStore is the plugin's OpsStore, or nil when the plugin holds no
// deps (the HEAD tests that assert an op refuses before it touches anything
// build the plugin with New(nil)).
func (p *Plugin) t6g6HeadOpsStore() OpsStore {
	if p.deps == nil {
		return nil
	}
	return p.deps.OpsStore()
}

// t6g6HeadStore is HEAD's reads: the plugin's OpsStore plus the reads that are a
// helper over it rather than a method of it. OpsStore is not a database.Store,
// so a wrapper over it hides capability methods; the ones a definition needs are
// resolved here through database.AsCapability.
type t6g6HeadStore struct{ OpsStore }

// AllBookFilesCoreIncludingRetired is every book_file row, retired included.
func (s t6g6HeadStore) AllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	return database.AllBookFilesCoreIncludingRetired(s.OpsStore)
}

// OpChangeIndexVerifier resolves the index's verify surface through the
// decorator chain; desc is the store's type for the refusal messages.
//
// The verify and the build halves are ONE capability, as at HEAD: a decorator
// that carries only one half answers "no index" here (the ensure then warns and
// returns nil) rather than verifying through one half and failing the other.
func (s t6g6HeadStore) OpChangeIndexVerifier() (t6g6OpChangeIndexVerifier, string, bool) {
	v, ok := database.AsCapability[t6g6OpChangeIndexRebuilder](s.OpsStore)
	if !ok {
		return nil, fmt.Sprintf("%T", s.OpsStore), false
	}
	return v, fmt.Sprintf("%T", s.OpsStore), true
}

// t6g6HeadWriter is HEAD's writes: what each HEAD shell called, on the object it
// called it on (the plugin's deps for the activity compactions, the store for the
// rows and the index).
type t6g6HeadWriter struct {
	deps  ServerDeps
	store OpsStore
}

func (w t6g6HeadWriter) CompactActivityEntries(ctx context.Context, cutoff time.Time, progress database.CompactProgress) (database.CompactResult, error) {
	return w.deps.CompactActivityEntries(ctx, cutoff, progress)
}

func (w t6g6HeadWriter) RecompactActivityDigests(ctx context.Context) (database.RecompactResult, error) {
	return w.deps.RecompactActivityDigests(ctx)
}

func (w t6g6HeadWriter) CreateBookFile(file *database.BookFile) error {
	return w.store.CreateBookFile(file)
}

func (w t6g6HeadWriter) builder() (t6g6OpChangeIndexBuilder, error) {
	b, ok := database.AsCapability[t6g6OpChangeIndexRebuilder](w.store)
	if !ok {
		return nil, fmt.Errorf("store %T has no opchange_by_book index", w.store)
	}
	return b, nil
}

func (w t6g6HeadWriter) RebuildOpChangeByBookIndex(ctx context.Context, progress database.OpChangeIndexProgress) (database.OpChangeByBookBackfillResult, error) {
	b, err := w.builder()
	if err != nil {
		return database.OpChangeByBookBackfillResult{}, err
	}
	return b.RebuildOpChangeByBookIndex(ctx, progress)
}

func (w t6g6HeadWriter) EnsureOpChangeByBookIndexWith(ctx context.Context, opts database.OpChangeEnsureOptions) (database.OpChangeByBookEnsureResult, error) {
	b, err := w.builder()
	if err != nil {
		return database.OpChangeByBookEnsureResult{}, err
	}
	return b.EnsureOpChangeByBookIndexWith(ctx, opts)
}
