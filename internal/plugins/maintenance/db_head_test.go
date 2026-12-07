// file: internal/plugins/maintenance/db_head_test.go
// version: 1.0.0
// guid: d5cefa1e-22fe-445b-a79c-f516a788a136
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/mediacore/storage"
)

// dbOptimizeDef is the only registration of the database compaction.
// scheduler.db-optimize ran the same compaction under its own ID and
// ConcurrencyKey until 2026-10-10, so the two could compact the same stores at
// once; it resolves here as a FormerID, and the db_optimize scheduler task
// enqueues this def. Permissions and the 2h Timeout are the stricter gate and
// longer budget the merged def carried (a full main-store compaction measured
// 28m31s on production).
func (p *Plugin) dbOptimizeDef() sdk.OperationDef {
	sched := "0 2 * * 0" // 02:00 every Sunday
	return sdk.OperationDef{
		ID:              "maintenance.db-optimize",
		FormerIDs:       []string{"scheduler.db-optimize"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Optimize database",
		Description:     "Runs VACUUM/ANALYZE/WAL-checkpoint on all database stores.",
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.db-optimize",
		Cancellable:     false,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runDBOptimize,
	}
}

func (p *Plugin) runDBOptimize(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	runDBOptimizeSteps(ctx, store, p.deps, reporter, storage.DefaultInterval)
	return nil
}

// runDBOptimizeSteps compacts the main, AI-scan and OpenLibrary stores, each
// through storage.RunStep so the op log shows what Pebble is doing
// every interval and a before/after line when each store finishes. Before
// 2026-10-02 the only lines were "Compacting main database..." and, ~28
// minutes later, "Main database optimized in ...".
func runDBOptimizeSteps(ctx context.Context, store compactableStore, aux StoreOptimizer, reporter sdk.Reporter, interval time.Duration) {
	storesOptimized := 0
	const storesTotal = 3
	startTotal := time.Now()

	// 1. Main store
	//
	// The log line here said "VACUUM, ANALYZE, WAL checkpoint" until 2026-09-08.
	// That is SQLite vocabulary; the main store is Pebble and Optimize() is a
	// full `db.Compact(nil, 0xff)`. Nobody re-read it when the engine changed.
	_ = reporter.Log(slog.LevelInfo, fmt.Sprintf(
		"Compacting main database (Pebble, full keyspace); engine counters are logged every %s", interval))
	_ = reporter.UpdateProgress(0, storesTotal, "Compacting main database...")
	if err := optimizeMainWithHeartbeat(ctx, store, reporter, storesTotal, interval); err == nil {
		storesOptimized++
	}

	// 2 and 3. The AI scan and OpenLibrary stores: the core shared with
	// books.maintenance.aux-store-compact (auxStoreCompactDef).
	aux2 := compactAuxStores(ctx, aux, auxCompactEnv{
		Rep:      reporter,
		Frame:    func(current int, msg string) { _ = reporter.UpdateProgress(current, storesTotal, msg) },
		First:    1,
		Total:    storesTotal,
		Interval: interval,
		Log:      compactLog(),
	})
	storesOptimized += aux2.Optimized

	_ = reporter.UpdateProgress(storesTotal, storesTotal,
		fmt.Sprintf("Database optimization complete: %d/%d stores in %s",
			storesOptimized, storesTotal, time.Since(startTotal).Round(time.Millisecond)))
}

// optimizeMainWithHeartbeat runs the main-store compaction while reporting real
// progress from Pebble's own counters.
//
// WHY THIS EXISTS. store.Optimize() is a single blocking `db.Compact(nil, 0xff)`
// with no callback, and runDBOptimize only called UpdateProgress at its three
// step boundaries. The operations registry cancels an op that reports nothing
// for five minutes, so on any database large enough for a full compaction to
// exceed 5m -- 31 GB on production -- db-optimize was killed EVERY time, and it
// is scheduled weekly (0 2 * * 0). Measured on prod 2026-09-08: enqueued
// 10:25:45, "canceling stuck op ... no progress for 5m9s" at 10:30:54.
//
// Two things made that worse than a plain failure. The op's own Timeout was then 60m,
// so the deadline the author chose never applied -- a different, shorter clock
// fired first. And the cancellation did not stop anything: the op is declared
// Cancellable:false and PebbleStore.Optimize hardcoded context.Background(), so
// the compaction ran on unsupervised for another 20 minutes while the registry
// reported it dropped. An op whose status says "dead" while its work continues
// is worse than either outcome on its own.
//
// WHY COUNTERS AND NOT A TICKER. A frame on every tick regardless of work
// would satisfy the watchdog and destroy it at the same time: a genuinely
// wedged compaction would keep reporting healthy forever. So progress FRAMES
// go out only when Pebble says work happened (storage.Moved: bytes
// written by a compaction, a compaction completed, or debt fell). Since
// 2026-10-02 the sampling itself lives in storage.RunStep, which also
// LOGS a descriptive line every tick -- logs do not stamp liveness, so that
// adds visibility without masking a wedge.
//
// compactableStore is the two methods the heartbeat actually needs. Narrow on
// purpose: OpsStore is 55 methods, and a fake for it would be 53 stubs written
// to exercise two.
type compactableStore interface {
	Optimize(ctx context.Context) error
	CompactionStats() database.CompactionStats
}

func optimizeMainWithHeartbeat(ctx context.Context, store compactableStore, reporter sdk.Reporter, storesTotal int, interval time.Duration) error {
	res := storage.RunStep(ctx, reporter, storage.Step{
		Label:    fmt.Sprintf("Compacting main database (1/%d)", storesTotal),
		Run:      store.Optimize,
		Stats:    func() storage.Stats { return storage.Stats(store.CompactionStats()) },
		Frame:    func(msg string) { _ = reporter.UpdateProgress(0, storesTotal, msg) },
		Interval: interval,
		Log:      compactLog(),
	})
	return res.Err
}

// compactLog is the logger of a compaction step's own lines (its completion
// line and a sampler panic): the "db-optimize" subsystem logger the sampler
// held as a package variable before it moved into core's storage, whose
// RunStep takes a *slog.Logger instead (04 §8.5 R1). Each line still reads
// "db-optimize: <line>" on stdout and in the activity log's system rows.
func compactLog() *slog.Logger {
	return slog.New(standardLoggerHandler{l: logger.New("db-optimize")})
}
