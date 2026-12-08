// file: internal/plugins/metafetch/env.go
// version: 1.0.1
// guid: c4bd21d4-6171-4d06-9fe8-6701e962a591
// last-edited: 2026-12-06

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/tasks"
)

// F5-05: the engine-neutral half of the metafetch plugin's conversion (same
// shape as dedup's env.go, F5-04). Every definition has one shared core taking
// (ctx, env); the native books kind (kinds.go, nativeEnv) is its shell. HEAD's
// v2 shell (headEnv) is a test fixture since F5-18 step 4b
// (head_shells_test.go). The core reaches the run only through the env it is
// handed.

// kindEnv is what every core takes from its shell besides the stores and the
// writer (each definition's own env struct embeds it and adds those, rule R10).
type kindEnv struct {
	// Live is false for a dry run (HEAD) or a Preview run (native).
	Live bool
	// Logger is the run's logger: HEAD's Reporter.Logger(), or rc.Log().
	Logger *slog.Logger
	// Progress reports current out of total (total <= 0 is unknown) with a note.
	Progress func(current, total int, msg string)
	// Canceled reports whether the run was canceled (HEAD: Reporter.IsCanceled).
	Canceled func() bool
	// Items runs a per-item loop on the shell's pool.
	Items kindItemsFunc
	// Checkpoint saves state for the run's resume: HEAD's Reporter.Checkpoint, or
	// rc.Checkpoint.
	Checkpoint func(state any) error
	// Restore loads the state Checkpoint saved into v and reports whether there
	// was any (rc.Restore). Nil in a HEAD shell, where the registry merges the
	// checkpoint into the params before Run.
	Restore func(v any) (bool, error)
}

// kindItemsOptions are the per-loop settings a core hands its pool.
type kindItemsOptions struct {
	// ProgressBase and ProgressTotal place a slice of a larger set on the
	// progress bar.
	ProgressBase, ProgressTotal int
	// PureLabel is HEAD's per-item progress label when it reads only the item
	// index and the total. Both pools carry it: HEAD's as RunItemsOptions.Label,
	// the native as the item-only tasks.ItemsOptions.Label. The label is called
	// inside HEAD's worker goroutines.
	PureLabel func(i, total int) string
	// Label is a label that reads a running counter. It cannot be native (the
	// kernel's label is pure), so only HEAD's pool carries it (a seam recorded in
	// seams.d). It reads its counters atomically: HEAD calls it inside the workers.
	Label func(i, total int) string
}

// kindItemsFunc runs fn over the indexes 0..n-1 on the shell's pool with the
// parallelism par (the core's own, rule R4). The first error stops dispatch and
// is returned.
type kindItemsFunc func(ctx context.Context, par tasks.Parallelism, n int, o kindItemsOptions, fn func(ctx context.Context, i int) error) error

// nativeItems is the native pool: tasks.RunItems over the indexes. A failed
// item's own error comes back, as at HEAD, not the ItemsError around it. A
// counter Label is dropped natively (the kernel's label is pure).
func nativeItems(rc *tasks.RC) kindItemsFunc {
	return func(_ context.Context, par tasks.Parallelism, n int, o kindItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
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
		}, tasks.ItemsOptions[int]{OnError: tasks.FailFast, ProgressBase: o.ProgressBase, ProgressTotal: o.ProgressTotal, Label: label})
		var ie *tasks.ItemsError
		if errors.As(err, &ie) && ie.First != nil {
			return ie.First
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
		Canceled:   rc.Canceled,
		Logger:     rc.Log(),
		Items:      nativeItems(rc),
		Checkpoint: rc.Checkpoint,
		Restore:    rc.Restore,
	}
}

// newProgress is taskkit.Progress over the env's Progress hook.
func newProgress(env kindEnv, n int) *taskkit.Progress {
	return taskkit.NewProgress(taskkit.ProgressFunc(env.Progress), n)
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
