// file: internal/plugins/deluge/env.go
// guid: ef303b12-eeca-4ad8-bd87-b34265d15f21

package deluge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	delugeclient "github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// F5-05: the engine-neutral half of the Deluge plugin's conversion. Every
// definition has one shared core taking (ctx, params, env); the native books
// kind (kinds*.go, nativeEnv) is its shell. HEAD's v2 shell (headEnv and the
// head* adapters) is a test fixture since F5-18 step 4b (head_shells_test.go).
// The core reaches the run only through the env it is handed.

// kindEnv is what every core takes from its shell besides the stores, the
// writer and the Deluge client (each definition's own env struct embeds it and
// adds those, rule R10).
type kindEnv struct {
	// Live is false for a dry run (HEAD) or a Preview run (native).
	Live bool
	// Logger is the run's logger: HEAD's Reporter.Logger(), or rc.Log().
	Logger *slog.Logger
	// Progress reports current out of total (total <= 0 is unknown) with a note.
	Progress func(current, total int, msg string)
	// Log writes one line to the run's log.
	Log func(level slog.Level, msg string)
	// Canceled reports whether the run was canceled (HEAD: Reporter.IsCanceled).
	Canceled func() bool
	// Items runs a per-item loop on the shell's pool.
	Items kindItemsFunc
	// SetResult persists a result document: HEAD's ReporterSetResult. Nil in a
	// native shell, whose Task returns the result instead.
	SetResult func(v any) error
	// Checkpoint saves state for the run's liveness record (HEAD:
	// Reporter.Checkpoint, native: rc.Checkpoint).
	Checkpoint func(state any) error
	// Touch stamps the run's liveness clock without reporting progress (HEAD:
	// registry.TouchLiveness, native: rc.Progress().Tick).
	Touch func()
	// Lock holds the books a unit of work writes, from its re-read to its
	// write (booklock.Hold natively). Nil holds nothing.
	Lock bookLocker
}

// kindItemsOptions are the per-loop settings a core hands its pool.
type kindItemsOptions struct {
	// Collect runs every item and joins the item errors (HEAD ErrModeCollect);
	// otherwise the first error stops dispatch and is returned.
	Collect bool
	// ProgressBase and ProgressTotal place a slice of a larger set on the
	// progress bar.
	ProgressBase, ProgressTotal int
	// PureLabel is HEAD's per-item progress label when it reads only the item
	// index (and, for the total, nothing the pool does not already know). Both
	// pools carry it: HEAD's as RunItemsOptions.Label, the native as the
	// item-only tasks.ItemsOptions.Label. A label that reads a running counter
	// cannot be native (the kernel's label is pure): set Label instead, which
	// only HEAD's pool carries (a seam recorded in seams.d). Label is called
	// inside HEAD's worker goroutines, so it reads its counters atomically.
	PureLabel func(i, total int) string
	Label     func(i, total int) string
}

// kindItemsFunc runs fn over the indexes 0..n-1 on the shell's pool with the
// parallelism par (the core's own, rule R4).
type kindItemsFunc func(ctx context.Context, par tasks.Parallelism, n int, o kindItemsOptions, fn func(ctx context.Context, i int) error) error

// nativeItems is the native pool: tasks.RunItems over the indexes. A failed
// item's own error comes back, as at HEAD (the first one, or every one joined
// in Collect mode), not the ItemsError around it. A counter Label is dropped
// natively (the kernel's label is pure).
func nativeItems(rc *tasks.RC) kindItemsFunc {
	return func(_ context.Context, par tasks.Parallelism, n int, o kindItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		mode := tasks.FailFast
		if o.Collect {
			mode = tasks.Collect
		}
		// The item is the index, so the pure label closes over the total HEAD's
		// label saw: the absolute ProgressTotal when set (run_items.go), else n.
		var label func(int) string
		if o.PureLabel != nil {
			labelTotal := n
			if o.ProgressTotal > 0 {
				labelTotal = o.ProgressTotal
			}
			label = func(i int) string { return o.PureLabel(i, labelTotal) }
		}
		_, err := tasks.RunItems(rc, par, idx, func(ic *tasks.ItemRC, i int) error {
			return fn(ic.Context(), i)
		}, tasks.ItemsOptions[int]{OnError: mode, ProgressBase: o.ProgressBase, ProgressTotal: o.ProgressTotal, Label: label})
		if ie, ok := errors.AsType[*tasks.ItemsError](err); ok {
			if o.Collect && len(ie.Errs) > 0 {
				return errors.Join(ie.Errs...)
			}
			if ie.First != nil {
				return ie.First
			}
		}
		return err
	}
}

// nativeEnv fills the env from the native run.
func nativeEnv(rc *tasks.RC) kindEnv {
	return kindEnv{
		Live: rc.Mode() == tasks.ModeLive,
		Progress: func(current, total int, msg string) {
			t := tasks.Unknown()
			if total > 0 {
				t = tasks.Known(int64(total))
			}
			rc.Progress().Update(int64(current), t, msg)
		},
		Log: func(level slog.Level, msg string) {
			rc.Log().Log(rc.Context(), level, msg)
		},
		Canceled:   rc.Canceled,
		Logger:     rc.Log(),
		Items:      nativeItems(rc),
		Checkpoint: rc.Checkpoint,
		Touch:      rc.Progress().Tick,
		Lock:       booklock.Hold,
	}
}

// errNeed refuses a run whose owner left a dependency unset, before the core
// dereferences it.
func errNeed(kind tasks.Kind, name string, set bool) error {
	if !set {
		return fmt.Errorf("%s: KindDeps.%s is not set", kind, name)
	}
	return nil
}

// errNeedWriter is the refusal for a NewWriter factory that returned nothing.
func errNeedWriter(kind tasks.Kind) error {
	return fmt.Errorf("%s: the writer factory returned no writer", kind)
}

// headDelugeClient is HEAD's Deluge client for the cores: the plugin's own
// *delugeclient.Client, called exactly as HEAD's bodies called it. The three
// narrow interfaces below are the only parts of the client the cores reach (the
// Deluge client is not a store write and stays in the core, F5-05 brief).
type headDelugeClient struct{ c *delugeclient.Client }

var _ delugeClient = headDelugeClient{}

func (h headDelugeClient) ListTorrentDetailsByLabel(label string) ([]delugeclient.TorrentDetail, error) {
	return h.c.ListTorrentDetailsByLabel(label)
}
func (h headDelugeClient) MoveStorage(ctx context.Context, torrentIDs []string, destPath string) error {
	return h.c.MoveStorageContext(ctx, torrentIDs, destPath)
}
func (h headDelugeClient) ImportToLibrary(cfg *config.Config, store delugeclient.Store, bookFile *database.BookFile, opts delugeclient.ImportOptions) (string, error) {
	return delugeclient.ImportToLibraryWith(cfg, h.c, store, bookFile, opts)
}

// newProgress is taskkit.Progress over the env's Progress hook.
func newProgress(env kindEnv, n int) *taskkit.Progress {
	return taskkit.NewProgress(taskkit.ProgressFunc(env.Progress), n)
}
