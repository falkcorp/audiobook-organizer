// file: internal/plugins/maintenance/db.go
// version: 1.5.3
// guid: d4e5f6a7-b8c9-0123-def0-345678901234
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"

	"github.com/falkcorp/audiobook-organizer/pkg/ops"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// auxCompactEnv is what the shared auxiliary-store core takes from its shell.
// HEAD's shell (runDBOptimizeSteps) fills it from its Reporter; the native
// kind's shell fills it from the run (05-tasks 5T.8.2 conversion rules 2 and 3).
type auxCompactEnv struct {
	// Rep receives the compaction steps' log lines and current-item labels
	// (storage.RunStep's reporter).
	Rep storage.LogReporter
	// Frame publishes a progress frame: current is the zero-based index of the
	// step in the shell's own sequence. It is called with a status line before
	// each store and, from inside a running compaction, only when an engine
	// counter moved (storage.Moved), so it is the one call that stamps liveness.
	Frame func(current int, msg string)
	// First is the zero-based index of the AI scan step in the shell's
	// sequence (HEAD 1, after the main store; native 0) and Total the length
	// of that sequence (HEAD 3, native 2). They place the steps in the "(n/m)"
	// labels and in Frame's current.
	First, Total int
	// Interval is how often a running compaction is sampled.
	Interval time.Duration
	// Log receives each step's completion line and a sampler panic.
	Log *slog.Logger
}

// auxCompactOutcome is what the core did: how many stores it compacted (a
// store with no database of its own that was asked and answered counts, as at
// HEAD), how many it failed on and why. HEAD's shell ignores Failed and Errs,
// as its op always has; the native kind turns them into the run's error.
type auxCompactOutcome struct {
	Optimized, Failed int
	Errs              []error
}

// compactAuxStores is steps 2 and 3 of HEAD's maintenance.db-optimize, shared
// by that definition and books.maintenance.aux-store-compact: the AI scan store
// and the OpenLibrary cache, each through storage.RunStep so the log shows
// what Pebble is doing every interval and a before/after line when a store
// finishes. It reaches the stores only through aux, the shell's own handle.
func compactAuxStores(ctx context.Context, aux StoreOptimizer, env auxCompactEnv) auxCompactOutcome {
	var out auxCompactOutcome
	fail := func(err error) {
		out.Failed++
		out.Errs = append(out.Errs, err)
	}

	// The AI scan store.
	env.Frame(env.First, "Optimizing AI scan database...")
	if _, owned := aux.AIScanStoreCompactionStats(); !owned {
		// Absent, or (the production wiring) sharing the main database, in
		// which case the main store's compaction already did its keys and
		// Optimize is a no-op.
		if err := aux.OptimizeAIScanStore(ctx); err != nil {
			_ = env.Rep.Log(slog.LevelError, fmt.Sprintf("AI scan DB optimization failed: %v", err))
			fail(fmt.Errorf("AI scan store: %w", err))
		} else {
			out.Optimized++
			_ = env.Rep.Log(slog.LevelInfo,
				"AI scan store has no separate database (absent or shares the main one); nothing separate to compact")
		}
	} else {
		res := storage.RunStep(ctx, env.Rep, storage.Step{
			Label:    fmt.Sprintf("Compacting AI scan database (%d/%d)", env.First+1, env.Total),
			Run:      aux.OptimizeAIScanStore,
			Stats:    func() storage.Stats { st, _ := aux.AIScanStoreCompactionStats(); return storage.Stats(st) },
			Frame:    func(msg string) { env.Frame(env.First, msg) },
			Interval: env.Interval,
			Log:      env.Log,
		})
		if res.Err == nil {
			out.Optimized++
		} else {
			fail(fmt.Errorf("AI scan store: %w", res.Err))
		}
	}

	// The OpenLibrary store.
	env.Frame(env.First+1, "Optimizing OpenLibrary cache...")
	if _, ok := aux.OLStoreCompactionStats(); !ok {
		_ = env.Rep.Log(slog.LevelInfo, "OpenLibrary cache not initialized, skipping")
	} else {
		res := storage.RunStep(ctx, env.Rep, storage.Step{
			Label:    fmt.Sprintf("Compacting OpenLibrary cache (%d/%d)", env.First+2, env.Total),
			Run:      aux.OptimizeOLStore,
			Stats:    func() storage.Stats { st, _ := aux.OLStoreCompactionStats(); return storage.Stats(st) },
			Frame:    func(msg string) { env.Frame(env.First+1, msg) },
			Interval: env.Interval,
			Log:      env.Log,
		})
		if res.Err == nil {
			out.Optimized++
		} else {
			fail(fmt.Errorf("OpenLibrary cache: %w", res.Err))
		}
	}
	return out
}

// auxStoreCompactKind is the native kind over compactAuxStores (05-tasks 5T.8.2:
// the half of maintenance.db-optimize that compacts books' separate AI-scan and
// OpenLibrary stores; the main store is core.storage.compact).
const auxStoreCompactKind tasks.Kind = "books.maintenance.aux-store-compact"

// auxStoreCompactSteps is the length of the native kind's own step sequence.
const auxStoreCompactSteps = 2

type auxStoreCompactParams struct{}

type auxStoreCompactResult struct {
	Optimized int `json:"optimized"`
	Failed    int `json:"failed"`
}

// auxStoreCompactDef returns books.maintenance.aux-store-compact over aux, the
// owner-declared handle to the auxiliary stores (conversion rule 3: the kind
// reaches them only through it). sched is the books key's schedule (F5-14
// declares modules.books.scheduler.schedules.db_optimize, a nightly member;
// F5-18 passes it in): nil gives an unscheduled kind (conversion rule 4). The
// kind has no imported runs, so it needs no FormerIDs.
//
// HEAD's definition swallowed every store failure and finished clean; the
// native run fails when a store did, after trying both. A nil aux yields a
// definition whose Run is nil, which tasks.Problems reports, so registration
// fails closed.
func auxStoreCompactDef(aux StoreOptimizer, sched *tasks.Schedule) tasks.Definition {
	return auxStoreCompactDefEvery(aux, sched, storage.DefaultInterval)
}

// auxStoreCompactKindList is the books kind as the kind list tasklint's
// unregistered-kind rule counts as a registration root (a list function without
// a receiver, named by non-test code: the blank var below does, as t6g1KindList's
// does). F5-18's Registrar.Tasks call replaces both; F5-18 deletes them.
func auxStoreCompactKindList(aux StoreOptimizer, sched *tasks.Schedule) []tasks.Definition {
	return []tasks.Definition{auxStoreCompactDef(aux, sched)}
}

var _ = auxStoreCompactKindList

// auxStoreCompactDefEvery is auxStoreCompactDef with the compaction sampling
// interval a test can shorten.
func auxStoreCompactDefEvery(aux StoreOptimizer, sched *tasks.Schedule, interval time.Duration) tasks.Definition {
	c := t6g1Common(auxStoreCompactKind, func(tasks.Kind) *tasks.Schedule { return sched })
	c.Title = "Compact the AI scan and OpenLibrary stores"
	c.Help = "Compacts books' separate AI scan database and OpenLibrary cache, logging what the engine is doing as it goes. A store that has no database of its own is skipped."
	c.Effects = tasks.Writes(tasks.Res("books", string(ops.ResAuxStores)))
	// FromZero after a restart: compaction is idempotent; a re-run only costs time.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.Timeout = 2 * time.Hour
	var run func(rc *tasks.RC, _ auxStoreCompactParams) (auxStoreCompactResult, error)
	if aux != nil {
		run = func(rc *tasks.RC, _ auxStoreCompactParams) (auxStoreCompactResult, error) {
			out := compactAuxStores(rc.Context(), aux, auxCompactEnv{
				Rep: auxRunReporter{rc: rc},
				// The frame is the one call that stamps liveness. RunStep sends it
				// from inside a compaction only when an engine counter moved.
				Frame: func(current int, msg string) {
					rc.Progress().Update(int64(current), tasks.Known(auxStoreCompactSteps), msg)
				},
				First:    0,
				Total:    auxStoreCompactSteps,
				Interval: interval,
				Log:      rc.Log(),
			})
			res := auxStoreCompactResult{Optimized: out.Optimized, Failed: out.Failed}
			if len(out.Errs) > 0 {
				return res, fmt.Errorf("compact auxiliary stores: %w", errors.Join(out.Errs...))
			}
			return res, nil
		}
	}
	return tasks.Task(auxStoreCompactKind, tasks.TaskSpec[auxStoreCompactParams, auxStoreCompactResult]{Common: c, Run: run})
}

// auxRunReporter adapts a native run to storage.LogReporter. Log goes to the
// run's logger, which does not stamp liveness. SetCurrentItem is dropped: a
// label every tick would publish progress the engine did not make.
type auxRunReporter struct{ rc *tasks.RC }

func (r auxRunReporter) Log(level slog.Level, message string, attrs ...slog.Attr) error {
	r.rc.Log().LogAttrs(r.rc.Context(), level, message, attrs...)
	return nil
}

func (auxRunReporter) SetCurrentItem(string) {}

// standardLoggerHandler writes slog records through an internal/logger
// StandardLogger at the record's level. The message is passed as a "%s"
// argument, never as a format, and attributes are appended in
// logger.FormatAttrs form; groups are flattened.
type standardLoggerHandler struct {
	l     *logger.StandardLogger
	attrs []slog.Attr
}

func (h standardLoggerHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h standardLoggerHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := slices.Clone(h.attrs)
	r.Attrs(func(a slog.Attr) bool { attrs = append(attrs, a); return true })
	msg := r.Message + logger.FormatAttrs(attrs)
	switch {
	case r.Level >= slog.LevelError:
		h.l.Error("%s", msg)
	case r.Level >= slog.LevelWarn:
		h.l.Warn("%s", msg)
	case r.Level >= slog.LevelInfo:
		h.l.Info("%s", msg)
	default:
		h.l.Debug("%s", msg)
	}
	return nil
}

func (h standardLoggerHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return standardLoggerHandler{l: h.l, attrs: append(slices.Clone(h.attrs), as...)}
}

func (h standardLoggerHandler) WithGroup(string) slog.Handler { return h }
