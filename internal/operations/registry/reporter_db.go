// file: internal/operations/registry/reporter_db.go
// guid: 1a2b3c4d-5e6f-7890-abcd-ef0123456789

package registry

// DB-backed Reporter implementation for UOS-03.
// Plugins must call gob.Register(MyState{}) in their init() functions
// before using Checkpoint with custom state types.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	"github.com/falkcorp/audiobook-organizer/internal/opsmetrics"
)

// Bus is satisfied by the EventHub in UOS-06. A nil Bus is safe; all
// Publish calls are skipped when the bus has not been wired.
type Bus interface {
	Publish(ctx context.Context, eventName string, payload any) error
}

// ActivityRecorder is the narrow activity-log surface used by dbReporter.
// *activity.Service satisfies this without creating an import cycle.
type ActivityRecorder interface {
	Record(database.ActivityEntry) error
}

// logEntry is a buffered log line held in memory until flush.
type logEntry struct {
	level     slog.Level
	message   string
	attrs     []slog.Attr
	createdAt time.Time
}

// dbReporter is the UOS-03 DB-backed Reporter.
type dbReporter struct {
	opID        string
	defID       string
	displayName string
	plugin      string
	traceID     string
	spanID      string

	store            database.OpsV2Store
	bus              Bus // may be nil until UOS-06
	activityRecorder ActivityRecorder
	logger           *slog.Logger

	logMu       sync.Mutex
	logBuf      []logEntry
	droppedLogs uint64 // count of oldest entries dropped after logBuf hit the cap (guarded by logMu)
	flushCh     chan struct{}

	// flushWG makes flushLoop JOINABLE. Cancelling runCtx only asks the loop to
	// stop; it then performs a terminal flush that WRITES TO THE STORE. With
	// nothing to join, executeRun returns while that flush is still in flight,
	// the run leaves Registry.running, Shutdown concludes every worker has
	// drained, and the Pebble store closes underneath the write — "pebble:
	// closed", a panic unwinding through Pebble's commit path, and the racing
	// deferred Batch.Close() the race detector reports. See awaitFlush.
	flushWG sync.WaitGroup

	// terminated is flipped by markTerminal() when the owning run is abandoned:
	// its flushLoop has already exited (runCtx canceled) so any further buffered
	// log lines are unrecoverable. Once set, Log() is a cheap no-op. Atomic so
	// the wedged Run goroutine can read it without taking logMu. (R-3)
	terminated atomic.Bool

	progressMu          sync.Mutex
	progressCurrent     int
	progressTotal       int
	lastProgressMessage string
	progressGen         atomic.Uint64 // incremented on every UpdateProgress; flush goroutine tracks last-flushed gen

	// Progress log throttle state (guarded by progressMu). See UpdateProgress.
	lastLoggedShape   string
	lastLoggedMessage string
	lastLoggedAt      time.Time
	pendingLog        *pendingProgressLine // newest suppressed line, written at run end
	nowFn             func() time.Time     // clock for the throttle; time.Now unless a test replaces it
	shapeLogsInWindow int                  // shape-change lines written since the last time-based line

	// items turns UpdateProgress values into ops.items{outcome=processed}
	// increments (see processedItems). Nil counts nothing.
	items *processedItems

	// setCurrentItemFn, if non-nil, updates the runHandle's in-memory label.
	setCurrentItemFn func(string)
	// touchProgressFn, if non-nil, stamps the owning runHandle's lastProgressAt
	// atomic nanosecond clock. Called at the very top of UpdateProgress before
	// any lock or DB write, so the watchdog always sees a fresh timestamp even
	// when UpdateOpProgressV2 is blocked behind PebbleDB compaction.
	touchProgressFn       func()
	synchronous           bool          // legacy: write DB on every UpdateProgress
	progressFlushInterval time.Duration // how often lazy flush fires (0 = no lazy flush)

	runCtx context.Context
}

// pendingProgressLine is the newest progress message the throttle suppressed.
// It is written as the terminal line when the run ends so the final state of a
// throttled stream is never lost.
type pendingProgressLine struct {
	message        string
	current, total int
}

// progressLogInterval is the longest a progress stream may go without a log
// line while its message shape stays the same. Before the throttle every
// distinct message was logged, and counter messages ("Books 3/76994") are
// always distinct: one library.scan wrote about 300,935 log rows, one full
// metafetch.asin-backfill about 76,996 and one 8-second repairs.plan about
// 15,894 (eval R6), each with pebble.Sync and kept forever.
const progressLogInterval = 30 * time.Second

// maxShapeLogsPerWindow caps how many shape-change lines may be written
// between two time-based lines. A handful of phase changes per run is normal;
// a message that embeds a basename, path or ULID ("Processed: 3/76994 books
// (The Hobbit)") is a new shape on every call, and without this cap the shape
// rule would log every one of them (the library.scan case). Past the cap the
// stream falls back to the time-only rule.
const maxShapeLogsPerWindow = 4

// progressShape normalises a progress message by replacing every number with a
// single '#', so "Books 3/76994" and "Books 4/76994" share the shape
// "Books #/#". A number is a run of ASCII digits with an optional decimal part
// ("1.5") and an optional leading sign when the sign is not glued to a word
// ("-3", but not the hyphen in "part-3").
func progressShape(msg string) string {
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isWord := func(c byte) bool {
		return isDigit(c) || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	var b strings.Builder
	b.Grow(len(msg))
	for i := 0; i < len(msg); {
		c := msg[i]
		start := i
		if (c == '-' || c == '+') && i+1 < len(msg) && isDigit(msg[i+1]) && (i == 0 || !isWord(msg[i-1])) {
			i++
		}
		if i < len(msg) && isDigit(msg[i]) {
			for i < len(msg) && isDigit(msg[i]) {
				i++
			}
			if i+1 < len(msg) && msg[i] == '.' && isDigit(msg[i+1]) {
				i++
				for i < len(msg) && isDigit(msg[i]) {
					i++
				}
			}
			b.WriteByte('#')
			continue
		}
		i = start + 1
		b.WriteByte(c)
	}
	return b.String()
}

// fanoutHandler is a slog.Handler that writes to slog.Default() and also
// calls r.Log() so log lines are persisted to op_logs_v2.
type fanoutHandler struct {
	base   slog.Handler
	rep    *dbReporter
	prefix string // phase prefix, empty at root
}

func (h *fanoutHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.base.Enabled(ctx, level)
}

func (h *fanoutHandler) Handle(ctx context.Context, rec slog.Record) error {
	// Forward to the underlying handler (journalctl / stderr).
	_ = h.base.Handle(ctx, rec)

	// Collect attrs from the record.
	var attrs []slog.Attr
	rec.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a)
		return true
	})

	msg := rec.Message
	if h.prefix != "" {
		msg = h.prefix + ": " + msg
	}
	_ = h.rep.Log(rec.Level, msg, attrs...)
	return nil
}

func (h *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &fanoutHandler{base: h.base.WithAttrs(attrs), rep: h.rep, prefix: h.prefix}
}

func (h *fanoutHandler) WithGroup(name string) slog.Handler {
	return &fanoutHandler{base: h.base.WithGroup(name), rep: h.rep, prefix: h.prefix}
}

// NewDBReporterForTest is an exported wrapper around newDBReporter for use in
// external _test packages. Do not use in production code.
// NewDBReporterForTest creates a synchronous (legacy-mode) DB reporter for
// tests that assert on immediate DB state after UpdateProgress.
func NewDBReporterForTest(
	runCtx context.Context,
	opID, defID, plugin, traceID, spanID string,
	store database.OpsV2Store,
	bus Bus,
	logger *slog.Logger,
) Reporter {
	return newDBReporter(runCtx, opID, defID, "", plugin, traceID, spanID, store, bus, nil, logger, nil, nil, 0, true, nil)
}

// NewDBReporterForTestWithTouch creates a reporter with a custom touchFn for
// tests that verify the in-memory atomic clock path.
func NewDBReporterForTestWithTouch(
	runCtx context.Context,
	opID, defID, plugin, traceID, spanID string,
	store database.OpsV2Store,
	bus Bus,
	logger *slog.Logger,
	touchFn func(),
) Reporter {
	return newDBReporter(runCtx, opID, defID, "", plugin, traceID, spanID, store, bus, nil, logger, nil, touchFn, 0, false, nil)
}

// newDBReporter creates a DB-backed Reporter.
// displayName is the human-readable op name (def.DisplayName) bound as the
// op_name attribute on every log line; empty falls back to defID.
// setCurrentItemFn, if non-nil, is called by SetCurrentItem to update
// the registry's in-memory runHandle without a DB write.
// touchProgressFn, if non-nil, stamps the owning runHandle's atomic clock.
// flushInterval controls lazy DB flush cadence (0 = disable lazy flush).
// synchronous = true writes the DB on every UpdateProgress (legacy).
// items, if non-nil, counts progress into ops.items (newProcessedItems).
func newDBReporter(
	runCtx context.Context,
	opID, defID, displayName, plugin, traceID, spanID string,
	store database.OpsV2Store,
	bus Bus,
	activityRecorder ActivityRecorder,
	logger *slog.Logger,
	setCurrentItemFn func(string),
	touchProgressFn func(),
	flushInterval time.Duration,
	synchronous bool,
	items *processedItems,
) Reporter {
	if displayName == "" {
		displayName = defID
	}
	r := &dbReporter{
		opID:                  opID,
		defID:                 defID,
		displayName:           displayName,
		plugin:                plugin,
		traceID:               traceID,
		spanID:                spanID,
		store:                 store,
		bus:                   bus,
		activityRecorder:      activityRecorder,
		flushCh:               make(chan struct{}, 1),
		runCtx:                runCtx,
		setCurrentItemFn:      setCurrentItemFn,
		touchProgressFn:       touchProgressFn,
		synchronous:           synchronous,
		progressFlushInterval: flushInterval,
		nowFn:                 time.Now,
		items:                 items,
	}

	// Every log line emitted via reporter.Logger() inherits these attrs.
	// op_name is the human label (e.g. "AcoustID fingerprint scan") so
	// digest aggregation can group by name without joining against the
	// def table.
	baseAttrs := []slog.Attr{
		slog.String("op_id", opID),
		slog.String("def_id", defID),
		slog.String("op_name", displayName),
		slog.String("plugin", plugin),
		slog.String("trace_id", traceID),
		slog.String("span_id", spanID),
	}

	baseHandler := slog.Default().Handler().WithAttrs(baseAttrs)
	r.logger = slog.New(&fanoutHandler{base: baseHandler, rep: r})

	if logger != nil {
		baseHandler2 := logger.Handler().WithAttrs(baseAttrs)
		r.logger = slog.New(&fanoutHandler{base: baseHandler2, rep: r})
	}

	// Background flush goroutine: flushes every 250ms or when signalled.
	// Tracked rather than fire-and-forget so the owner can join it before the
	// store closes — see flushWG and awaitFlush.
	r.flushWG.Go(func() { r.flushLoop(runCtx) })

	return r
}

// awaitFlush blocks until the background flush loop has exited, so a caller can
// guarantee no further writes will reach the store. It reports whether the loop
// exited.
//
// Bounded, because the terminal flush writes to Pebble and a compaction can
// block it: an unbounded join would let one stuck flush hang shutdown outright,
// which is a worse failure than the one being fixed. On expiry it returns and
// says so — the flushLogs recover() is the backstop for the write that may then
// land late.
func (r *dbReporter) awaitFlush(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		r.flushWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		slog.Default().Warn("dbReporter: flush loop did not exit within the join timeout; "+
			"a late write may still reach the store",
			"op_id", r.opID, "timeout", timeout)
		return false
	}
}

const (
	// reporterJoinTimeout bounds Shutdown's wait for run reporters.
	reporterJoinTimeout = 10 * time.Second
	// reporterJoinFloor is the least Shutdown waits for one: an expired ctx
	// must not skip a join that usually takes milliseconds.
	reporterJoinFloor = 200 * time.Millisecond
)

// trackReporter records a run reporter whose flush loop may still write to the
// store.
func (r *Registry) trackReporter(rep *dbReporter) {
	r.reportersMu.Lock()
	defer r.reportersMu.Unlock()
	if r.liveReporters == nil {
		r.liveReporters = make(map[*dbReporter]struct{})
	}
	r.liveReporters[rep] = struct{}{}
}

// untrackReporter forgets a reporter whose flush loop has been joined.
func (r *Registry) untrackReporter(rep *dbReporter) {
	r.reportersMu.Lock()
	defer r.reportersMu.Unlock()
	delete(r.liveReporters, rep)
}

// joinReporters waits for the flush loop of every tracked reporter, so that no
// progress or log write is left in flight when the caller closes the store. It
// waits at most reporterJoinTimeout, or until ctx's deadline when that is
// sooner.
func (r *Registry) joinReporters(ctx context.Context) {
	deadline := time.Now().Add(reporterJoinTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	r.reportersMu.Lock()
	pending := slices.Collect(maps.Keys(r.liveReporters))
	r.reportersMu.Unlock()
	for _, rep := range pending {
		if rep.awaitFlush(max(time.Until(deadline), reporterJoinFloor)) {
			r.untrackReporter(rep)
		}
	}
}

// flushLoop is the background goroutine that periodically flushes the log
// buffer and, when lazy progress flushing is active, persists the in-memory
// progress state to the DB for crash-recovery observability.
func (r *dbReporter) flushLoop(ctx context.Context) {
	logTicker := time.NewTicker(250 * time.Millisecond)
	defer logTicker.Stop()

	// Wire lazy progress flush when not in synchronous mode.
	var progressTickC <-chan time.Time
	var progressTicker *time.Ticker
	if !r.synchronous && r.progressFlushInterval > 0 {
		progressTicker = time.NewTicker(r.progressFlushInterval)
		progressTickC = progressTicker.C
		defer progressTicker.Stop()
	}

	var lastFlushedGen uint64
	for {
		select {
		case <-ctx.Done():
			r.emitPendingProgressLine()
			r.flushLogs()
			r.flushProgressLazy(&lastFlushedGen) // terminal flush — final state persisted
			return
		case <-logTicker.C:
			r.flushLogs()
		case <-r.flushCh:
			r.flushLogs()
		case <-progressTickC:
			r.flushProgressLazy(&lastFlushedGen)
		}
	}
}

// flushProgressLazy writes the current in-memory progress to the DB only when
// it has changed since the last flush (tracked by generation counter).
func (r *dbReporter) flushProgressLazy(lastFlushedGen *uint64) {
	cur := r.progressGen.Load()
	if cur == *lastFlushedGen {
		return
	}
	r.progressMu.Lock()
	current := r.progressCurrent
	total := r.progressTotal
	msg := r.lastProgressMessage
	r.progressMu.Unlock()
	if err := r.store.UpdateOpProgressV2(r.opID, current, total, msg); err != nil {
		slog.Default().Warn("dbReporter: lazy progress flush failed", "op_id", r.opID, "error", err)
	}
	*lastFlushedGen = cur
}

// flushLogs drains logBuf to the DB.
func (r *dbReporter) flushLogs() {
	// WHY recover: PebbleDB panics with "pebble: closed" when used after
	// Close(), and this runs on a background goroutine where a panic would take
	// the process down.
	//
	// This is a BACKSTOP, not the mechanism. It does not make a use-after-close
	// safe: the panic still unwinds through Pebble's commit path, and the
	// deferred Batch.Close() that runs on the way out races the goroutine doing
	// the closing — which the race detector reported as a genuine DATA RACE in
	// TestRunMaintenanceJob_ForceDefaultsFalse. A recover cannot fix a race.
	// The actual fix is joining this loop before the store closes (flushWG /
	// awaitFlush, called from executeRun and Registry.Shutdown); this remains
	// only for the joins that time out and could still lose the footrace.
	defer func() {
		if rec := recover(); rec != nil {
			slog.Default().Warn("dbReporter: flush recovered from panic", "op_id", r.opID, "panic", rec)
		}
	}()

	r.logMu.Lock()
	if len(r.logBuf) == 0 {
		r.logMu.Unlock()
		return
	}
	batch := r.logBuf
	r.logBuf = nil
	r.logMu.Unlock()

	rows := make([]database.OpLogV2Row, len(batch))
	for i, e := range batch {
		rows[i] = database.OpLogV2Row{
			OperationID: r.opID,
			Level:       levelString(e.level),
			Message:     e.message,
			Attrs:       attrsToJSON(e.attrs),
			CreatedAt:   e.createdAt,
		}
	}
	if err := r.store.AppendOpLogsV2(rows); err != nil {
		// Log to default logger to avoid recursion; can't use r.Log here.
		slog.Default().Warn("dbReporter: failed to flush op logs", "op_id", r.opID, "error", err)
	}
}

// UpdateProgress implements Reporter.
func (r *dbReporter) UpdateProgress(current, total int, message string) error {
	// Stamp the in-memory atomic clock first — before any lock or DB write.
	// The watchdog reads this (lock-free) so it never fires due to a blocked
	// UpdateOpProgressV2 call during PebbleDB L0 compaction.
	if r.touchProgressFn != nil {
		r.touchProgressFn()
	}

	r.progressMu.Lock()
	r.progressCurrent = current
	r.progressTotal = total
	r.lastProgressMessage = message
	flushPending, emitLog := r.decideProgressLogLocked(current, total, message)
	r.progressMu.Unlock()
	r.progressGen.Add(1)

	// OPS-5: export current/total to Prometheus on every progress update so a
	// wedged-but-"running" op is detectable via rate(op_items_processed) == 0
	// rather than only by a human watching the UI. Cleared on terminal
	// transition by registry.publishOpTerminal -> metrics.ClearOpProgress.
	metrics.SetOpProgress(r.opID, r.defID, current, total)
	r.items.observe(current, total)

	if r.synchronous {
		if err := r.store.UpdateOpProgressV2(r.opID, current, total, message); err != nil {
			return err
		}
	}
	if r.bus != nil {
		_ = r.bus.Publish(r.runCtx, "op.updated", map[string]any{
			"op_id":            r.opID,
			"progress_current": current,
			"progress_total":   total,
		})
	}
	// Log a progress line only when the message shape changes (digits
	// normalised), progressLogInterval has passed since the last progress line,
	// or the run ends (emitPendingProgressLine). The progress columns, bus event
	// and Prometheus gauges above still fire on every update. Logging every
	// distinct message wrote ~300K rows for one library.scan (eval R6).
	// A shape change first writes the line the old phase was last on, so a
	// phase's final tally is not dropped.
	if flushPending != nil {
		r.logProgressLine(flushPending.message, flushPending.current, flushPending.total)
	}
	if emitLog {
		r.logProgressLine(message, current, total)
	}
	return nil
}

// decideProgressLogLocked applies the progress log throttle. The caller must
// hold progressMu. It reports whether the line should be logged now, and the
// previously suppressed line (if any) that must be written before it. When
// the line is not logged it is remembered as the pending terminal line.
func (r *dbReporter) decideProgressLogLocked(current, total int, message string) (flushPending *pendingProgressLine, emit bool) {
	if message == "" {
		return nil, false
	}
	if message == r.lastLoggedMessage {
		// An identical message is never logged twice in a row.
		r.pendingLog = nil
		return nil, false
	}
	now := r.nowFn()
	shape := progressShape(message)
	switch {
	case r.lastLoggedAt.IsZero():
		r.shapeLogsInWindow = 0
	case now.Sub(r.lastLoggedAt) >= progressLogInterval:
		// Time-based line: opens a new window and supersedes any pending line.
		r.shapeLogsInWindow = 0
		r.pendingLog = nil
	case shape != r.lastLoggedShape && r.shapeLogsInWindow < maxShapeLogsPerWindow:
		r.shapeLogsInWindow++
		flushPending = r.pendingLog
		r.pendingLog = nil
	default:
		r.pendingLog = &pendingProgressLine{message: message, current: current, total: total}
		return nil, false
	}
	r.lastLoggedShape = shape
	r.lastLoggedMessage = message
	r.lastLoggedAt = now
	r.pendingLog = nil
	return flushPending, true
}

func (r *dbReporter) logProgressLine(message string, current, total int) {
	r.logger.LogAttrs(r.runCtx, slog.LevelInfo, message,
		slog.String("phase", "progress"),
		slog.Int("progress_current", current),
		slog.Int("progress_total", total),
	)
}

// emitPendingProgressLine writes the newest suppressed progress line, if any.
// The worker calls it before the "operation finished" line (so the final
// progress line precedes it); flushLoop calls it again on normal completion as
// a backstop, which is a no-op once the worker has drained the pending line.
// markTerminal deliberately does not: after abandonment Log drops lines.
func (r *dbReporter) emitPendingProgressLine() {
	r.progressMu.Lock()
	p := r.pendingLog
	r.pendingLog = nil
	r.progressMu.Unlock()
	if p != nil {
		r.logProgressLine(p.message, p.current, p.total)
	}
}

// maxBufferedLogEntries caps logBuf. When a run is abandoned its flushLoop has
// exited but the wedged goroutine may keep calling Log; without a cap logBuf
// would grow without bound. Beyond the cap the oldest entries are dropped and
// counted (see droppedLogs). 1,000 entries is far more than any healthy flush
// interval (250ms) ever leaves unflushed. (R-3)
const maxBufferedLogEntries = 1000

// Log implements Reporter.
func (r *dbReporter) Log(level slog.Level, message string, attrs ...slog.Attr) error {
	// R-3: after abandonment the reporter is terminal — its flushLoop is gone,
	// so buffered lines can never be persisted. Drop the line cheaply rather
	// than growing logBuf forever behind a monitored-but-wedged goroutine.
	if r.terminated.Load() {
		return nil
	}

	entry := logEntry{
		level:     level,
		message:   message,
		attrs:     attrs,
		createdAt: time.Now().UTC(),
	}

	r.logMu.Lock()
	r.logBuf = append(r.logBuf, entry)
	// R-3: bound the buffer, dropping oldest-first so the most recent lines
	// survive. Counts the drops for observability.
	if over := len(r.logBuf) - maxBufferedLogEntries; over > 0 {
		r.logBuf = r.logBuf[over:]
		r.droppedLogs += uint64(over)
	}
	shouldFlush := len(r.logBuf) >= 100
	r.logMu.Unlock()

	if shouldFlush {
		select {
		case r.flushCh <- struct{}{}:
		default:
		}
	}

	// Error-level entries also go to op_errors_v2 immediately.
	if level >= slog.LevelError {
		errRow := database.OpErrorV2Row{
			OperationID: r.opID,
			Plugin:      r.plugin,
			DefID:       r.defID,
			Message:     message,
			Attrs:       attrsToJSON(attrs),
			OccurredAt:  entry.createdAt,
		}
		if err := r.store.InsertOpErrorV2(errRow); err != nil {
			slog.Default().Warn("dbReporter: failed to insert op error", "op_id", r.opID, "error", err)
		}
	}

	if r.bus != nil {
		_ = r.bus.Publish(r.runCtx, "op.log", map[string]any{
			"op_id":      r.opID,
			"level":      levelString(level),
			"message":    message,
			"created_at": entry.createdAt.Format(time.RFC3339Nano),
		})
	}
	r.recordActivity(entry)
	return nil
}

// Logger implements Reporter.
func (r *dbReporter) Logger() *slog.Logger {
	return r.logger
}

// markTerminal flags the reporter as terminal so subsequent Log calls become
// cheap no-ops (R-3). Called by the worker on the abandonment paths, where the
// run's flushLoop has already exited (runCtx canceled) and any further log
// lines are unrecoverable by design. If any lines were already dropped by the
// buffer cap it records that fact once, on the process logger (r.Log would
// no-op now, and recursing into it would be pointless).
func (r *dbReporter) markTerminal() {
	if r.terminated.Swap(true) {
		return // already terminal — don't double-log
	}
	r.logMu.Lock()
	dropped := r.droppedLogs
	buffered := len(r.logBuf)
	r.logMu.Unlock()
	if dropped > 0 || buffered > 0 {
		slog.Default().Warn("dbReporter: reporter marked terminal after abandonment; buffered op logs discarded",
			"op_id", r.opID, "dropped_over_cap", dropped, "buffered_unflushed", buffered)
	}
}

// Checkpoint implements Reporter.
// It JSON-encodes state (schema_version=2) and UPSERTs into op_state_v2,
// then updates high_water_progress on operations_v2.
//
// Schema version 2 (JSON) is machine-readable by resumeRestart so the blob
// can be merged back into the re-queued params on server restart — closing
// the resume loop that schema version 1 (gob) left open. Existing v1 rows
// in op_state_v2 are ignored by resumeRestart (treated as no checkpoint).
func (r *dbReporter) Checkpoint(state any) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}

	r.progressMu.Lock()
	hwm := r.progressCurrent
	r.progressMu.Unlock()

	stateRow := database.OpStateV2Row{
		OperationID:   r.opID,
		StateBlob:     data,
		SchemaVersion: 2,
		WrittenAt:     time.Now().UTC(),
	}
	if err := r.store.UpsertOpStateV2(stateRow); err != nil {
		return err
	}
	return r.store.UpdateOpCheckpointV2(r.opID, hwm)
}

// IsCanceled implements Reporter.
func (r *dbReporter) IsCanceled() bool {
	return r.runCtx.Err() != nil
}

// RunPhase implements Reporter.
func (r *dbReporter) RunPhase(ctx context.Context, name string, fn func(context.Context, Reporter) error) error {
	phase := name
	if err := r.store.UpdateOpPhaseV2(r.opID, &phase); err != nil {
		// Non-fatal; log and continue.
		slog.Default().Warn("dbReporter: failed to set current_phase", "op_id", r.opID, "phase", name, "error", err)
	}

	// Thin wrapper that prefixes the phase name in log attrs.
	phaseRep := &phaseReporter{dbReporter: r, phase: name}

	runErr := fn(ctx, phaseRep)

	// Clear phase on exit (best-effort).
	if clearErr := r.store.UpdateOpPhaseV2(r.opID, nil); clearErr != nil {
		slog.Default().Warn("dbReporter: failed to clear current_phase", "op_id", r.opID, "error", clearErr)
	}
	return runErr
}

// Trigger implements Reporter.
func (r *dbReporter) Trigger(ctx context.Context, eventName string, payload any) error {
	if r.bus == nil {
		return nil
	}
	// Inject parent_id into payload if it is a map.
	if m, ok := payload.(map[string]any); ok {
		m["parent_id"] = r.opID
		payload = m
	}
	return r.bus.Publish(ctx, eventName, payload)
}

// OpID returns the id of the run this reporter belongs to.
//
// It is deliberately NOT part of the Reporter interface. Twenty-four types
// implement Reporter and fifteen of them are test fakes that model progress and
// nothing else; adding a method would edit all of them for a concern none of
// them has. (Counted structurally on 2026-08-17 — every implementer must declare
// RunPhase, and `git grep "^func (.*) RunPhase("` returns exactly 24 with zero
// interface-embedders; sdk.Reporter is a type ALIAS of this interface, not a
// second one, so the sdk.Reporter fakes are in that 24. The previous figures,
// 21 and 13, were a name-shaped estimate.) This is also why Reporter needs no
// generated mock: widening it is a compile error in all 24 at once, which is a
// stronger gate than any freshness check.
// This follows the same optional-capability pattern legacy_op_status.go
// uses for legacyOpStore: production runs on dbReporter, which has it, and
// callers reach it through ReporterOpID, which degrades to "" rather than
// panicking on a reporter that does not.
//
// The caller with a real need is the scheduler. Its ops used to be handed a
// separate legacy operation row's id to tag activity-log entries with; now that
// they no longer create one, they tag entries with the id of the operation that
// actually exists.
func (r *dbReporter) OpID() string { return r.opID }

// SetResult implements ResultSetter, persisting v as this operation's final result
// payload on its own v2 row.
//
// Marshals here rather than taking a pre-encoded string so the payload cannot be
// stored as something that will not decode on the way out. Callers reach this via
// ReporterSetResult, which fails loudly for reporters that do not implement it.
//
// The result lands on the v2 row itself (OperationV2Row.ResultData) — not the
// separate op_result:<opID>:<bookID> keyspace, which holds per-book records and is
// read with GetOperationResults. One op-level payload, one per-book collection; they
// are different things and do not overlap.
func (r *dbReporter) SetResult(v any) error {
	if r.store == nil {
		return fmt.Errorf("registry: reporter for op %s has no store", r.opID)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("registry: marshal result for op %s: %w", r.opID, err)
	}
	if err := r.store.SetOperationV2Result(r.opID, string(data)); err != nil {
		return fmt.Errorf("registry: store result for op %s: %w", r.opID, err)
	}
	return nil
}

// AttemptMadeProgress implements AttemptProgress: whether this attempt reported
// progress past the position it started from (see processedItems.madeProgress).
func (r *dbReporter) AttemptMadeProgress() bool { return r.items.madeProgress() }

// TouchLiveness implements LivenessToucher: it stamps the runHandle's
// lastProgressAt atomic -- the clock the stuck-op watchdog reads -- and nothing
// else. No DB write, no bus event, no progress change, so current/total stay
// owned by whoever calls UpdateProgress (RunItems, for LivenessRunItems ops).
func (r *dbReporter) TouchLiveness() {
	if r.touchProgressFn != nil {
		r.touchProgressFn()
	}
}

// SetCurrentItem implements Reporter. Updates the registry's in-memory label
// for this run and emits an op.current_item SSE event. Zero DB writes.
func (r *dbReporter) SetCurrentItem(label string) {
	if r.setCurrentItemFn != nil {
		r.setCurrentItemFn(label)
	}
	if r.bus != nil {
		_ = r.bus.Publish(r.runCtx, "op.current_item", map[string]any{
			"op_id": r.opID,
			"label": label,
		})
	}
}

// --- phaseReporter wraps dbReporter and prefixes phase name in Log attrs ---

type phaseReporter struct {
	*dbReporter
	phase string
}

func (p *phaseReporter) Log(level slog.Level, message string, attrs ...slog.Attr) error {
	phaseAttr := slog.String("phase", p.phase)
	all := make([]slog.Attr, 0, len(attrs)+1)
	all = append(all, phaseAttr)
	all = append(all, attrs...)
	return p.dbReporter.Log(level, message, all...)
}

func (p *phaseReporter) Logger() *slog.Logger {
	return p.dbReporter.logger.With("phase", p.phase)
}

func (p *phaseReporter) RunPhase(ctx context.Context, name string, fn func(context.Context, Reporter) error) error {
	return p.dbReporter.RunPhase(ctx, name, fn)
}

// --- helpers ---

func levelString(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warn"
	case l >= slog.LevelInfo:
		return "info"
	default:
		return "debug"
	}
}

func tierForLevel(level string) string {
	if level == "debug" {
		return "debug"
	}
	return "change"
}

// NoOpAttrKey is the reporter.Log attribute that marks a line as reporting a
// run that found nothing to do. recordActivity turns it into activity.NoOpTag
// on the mirrored activity entry, which the activity feed hides by default, so
// an op enqueued at every boot that is usually a no-op (the one-time backfills
// startBackfills enqueues) does not add a visible line per restart. Pass it as
// NoOpAttr().
const NoOpAttrKey = "no_op"

// noOpActivityTag is activity.NoOpTag spelled out: registry is in pkg/plugin/sdk's
// dependency closure (sdkguard), and importing internal/activity for one string
// pulled most of the server into it. TestRecordActivity_NoOpAttrAddsNoOpTag
// asserts the two stay equal.
const noOpActivityTag = "no-op"

// NoOpAttr returns the NoOpAttrKey attribute for reporter.Log.
func NoOpAttr() slog.Attr { return slog.Bool(NoOpAttrKey, true) }

func (r *dbReporter) recordActivity(entry logEntry) {
	if r.activityRecorder == nil {
		return
	}
	level := levelString(entry.level)
	details := attrsToMap(entry.attrs)
	details["def_id"] = r.defID
	details["op_name"] = r.displayName
	details["plugin"] = r.plugin
	details["component"] = r.plugin
	tags := []string{
		"operation",
		"plugin:" + r.plugin,
		"def:" + r.defID,
	}
	if phase, ok := details["phase"].(string); ok && phase != "" {
		tags = append(tags, "phase:"+phase)
	}
	if noOp, ok := details[NoOpAttrKey].(bool); ok && noOp {
		tags = append(tags, noOpActivityTag)
	}
	_ = r.activityRecorder.Record(database.ActivityEntry{
		Timestamp:   entry.createdAt,
		Tier:        tierForLevel(level),
		Type:        r.defID,
		Level:       level,
		Source:      r.plugin,
		OperationID: r.opID,
		Summary:     entry.message,
		Details:     details,
		Tags:        tags,
	})
}

func attrsToMap(attrs []slog.Attr) map[string]any {
	m := make(map[string]any, len(attrs))
	for _, a := range attrs {
		m[a.Key] = attrValueForJSON(a.Value)
	}
	return m
}

func attrsToJSON(attrs []slog.Attr) string {
	if len(attrs) == 0 {
		return "{}"
	}
	m := make(map[string]any, len(attrs))
	for _, a := range attrs {
		m[a.Key] = attrValueForJSON(a.Value)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// attrValueForJSON is the JSON form of one slog value. It exists because
// encoding/json cannot see an error's text: it marshals the error's concrete
// struct, and one whose fields are unexported (fmt.Errorf's wrapError, a
// *TransportError wrapping one) comes out as {}. That is how a stuck-worker
// outage reached the op log as `"Err":{}` with no way to tell what had failed.
// slog's own JSON handler renders an error with Error(); this sink did not.
//
// LogValuers are resolved first (as slog's handlers do), groups become nested
// objects, and an error that is not itself a json.Marshaler is its Error()
// text (see errorText for an error whose method cannot run). Every other value
// keeps its previous form (Value.Any()).
func attrValueForJSON(v slog.Value) any {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindGroup:
		g := v.Group()
		m := make(map[string]any, len(g))
		for _, a := range g {
			m[a.Key] = attrValueForJSON(a.Value)
		}
		return m
	case slog.KindAny:
		x := v.Any()
		if _, marshals := x.(json.Marshaler); !marshals {
			if err, ok := x.(error); ok {
				return errorText(err)
			}
		}
		return x
	default:
		return v.Any()
	}
}

// errorText is err.Error() for a log attribute, and never a panic. A log call
// that reaches this sink is on its way out of an error path, so it must not
// take the op down with it, and a typed nil (a nil *TransportError stored in an
// error variable, which compares != nil) is exactly the value whose Error()
// dereferences its receiver. It renders as "<nil>", the way slog's text
// handler and fmt print it; any other panic in an Error method is reported in
// fmt's own shape instead of being lost.
func errorText(err error) (text string) {
	defer func() {
		if r := recover(); r != nil {
			if v := reflect.ValueOf(err); v.Kind() == reflect.Pointer && v.IsNil() {
				text = "<nil>"
				return
			}
			text = fmt.Sprintf("%%!v(PANIC=Error method: %v)", r)
		}
	}()
	return err.Error()
}

// processedItems converts one run attempt's UpdateProgress(current, total)
// stream into increments of ops.items{outcome=processed}.
//
// Progress is not a single climbing number. These shapes occur in the tree and
// each needs a different response:
//
//   - Phase resets. A multi-phase op restarts current at 0 for each phase,
//     often over the same or a smaller total (organizer/service.go: metadata
//     fetch, then scan, then organize; dedup/series_dedup.go). A single
//     high-water mark for the whole run counts nothing in any phase that does
//     not climb past the previous phase's peak, which made OpStalledV2 fire on
//     healthy multi-phase runs. So progress is split into segments: any report
//     with current <= 0 starts a new segment at 0 (organizer's (0,0) before
//     the reload and before the pre-organize backup is such a separator), and
//     a report below the mark with a changed total starts a segment at that
//     report (it adds nothing).
//   - Indeterminate reports. A report with current > 0 and total <= 0 has no
//     denominator and is dropped: it neither adds nor starts a segment.
//     folder.autoscan hands one reporter to ScanDirectoryParallel, whose
//     workers interleave a folder stream (dirsScanned, len(dirs)) with a file
//     stream (filesScanned, 0) (scanner/scanner.go). Treating the two as one
//     stream re-added nearly the whole file count at every switch from a
//     folder report back to a file report, an overcount that grew without
//     bound. Dropping the indeterminate stream counts the folders exactly. An
//     op that only ever reports (n, 0) therefore counts nothing.
//   - Out-of-order reports. registry.RunItems workers report concurrently, so
//     11 can arrive after 12 with the same total. That is not a new phase: a
//     decrease with the same total and a non-zero current is ignored, and the
//     mark stays, so the same items are never counted twice.
//   - Growing totals. The library scan reports (processed, discovered) and
//     discovered grows while processed climbs (scanner/scan_progress_owner.go).
//     A report above the mark therefore always adds current - mark, whether
//     or not the total changed, and adopts the new total.
//
// The mark is seeded from the row's persisted progress when the attempt
// starts (newProcessedItems), so a resumed attempt whose first report is its
// checkpoint position (metadata.batch-apply-cached reports (priorDone, total)
// first) does not count the checkpointed items a second time. The persisted
// value can trail the previous attempt's last report by up to one lazy-flush
// interval (ProgressFlushInterval, 30s by default), so such a resume can still
// over-count by that much; it is bounded and affects throughput only.
//
// The seed can also be too high: progress is not cleared on requeue, so a
// manual retry of a ResumeRequeue def (which reruns from zero) or a RunItems
// resume whose checkpoint trails the flushed progress starts below it, and
// RunItems' first report is offset+1, not a 0 marker. So the first
// determinate report of an attempt is special: below the seed it starts a
// segment there (adding nothing, whatever the total), at or above it adds
// current - seed as usual.
//
// Known limits, both bounded and throughput-only:
//   - Within an attempt, a new phase over the same total that starts at a
//     non-zero value below the mark with no (0, ...) marker (a 1-based i+1
//     loop) is read as late out-of-order reports: every report of that phase
//     is lost until it climbs past the old mark, not just its first. No live
//     site has that shape today (the organizer and dedup phases emit a 0
//     marker), and a phase that skips the 0 report but changes the total
//     loses only its first report. A phase that skips the 0 report and starts
//     above the old mark with a different total is read as continuing growth
//     and adds current - mark.
//   - Fixed-step stage markers count as items. dedup/series_dedup.go reports
//     (step, 6) per stage, so each run adds up to 6 "items" that are stages,
//     not business items. ops.items is a throughput signal, not an exact
//     count of the domain objects an op touched.
type processedItems struct {
	ops   *opsmetrics.Recorder
	defID string

	mu       sync.Mutex
	segTotal int  // total of the current segment
	mark     int  // highest current already counted in the current segment
	seen     bool // a determinate report has been observed in this attempt
	// advanced is true once a report moved past the mark the attempt started
	// from or reached: the attempt did new work. Reports that merely replay the
	// inherited position (or sit below it) do not set it.
	advanced bool
}

// newProcessedItems returns the counter for one attempt of defID, seeded with
// the attempt's starting progress (0, 0 for a fresh run). A nil ops records
// into opsmetrics.Default().
func newProcessedItems(ops *opsmetrics.Recorder, defID string, startCurrent, startTotal int) *processedItems {
	if ops == nil {
		ops = opsmetrics.Default()
	}
	return &processedItems{ops: ops, defID: defID, segTotal: startTotal, mark: max(0, startCurrent)}
}

// madeProgress reports whether any report of this attempt counted items beyond
// the position the attempt started from. A nil receiver reports false.
func (p *processedItems) madeProgress() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.advanced
}

// observe accounts for one UpdateProgress(current, total). Safe for
// concurrent use; a nil receiver does nothing.
func (p *processedItems) observe(current, total int) {
	if p == nil {
		return
	}
	if current > 0 && total <= 0 {
		return // indeterminate: no denominator, see the type comment
	}
	var add int
	p.mu.Lock()
	first := !p.seen
	p.seen = true
	switch {
	case current <= 0:
		// A phase separator: a new segment at 0.
		p.mark, p.segTotal = 0, total
	case current > p.mark:
		add = current - p.mark
		p.mark, p.segTotal = current, total
	case current < p.mark && (first || total != p.segTotal):
		// A new phase (or an attempt restarting below its seed): start a
		// segment at this report.
		p.mark, p.segTotal = current, total
	}
	if add > 0 {
		p.advanced = true
	}
	p.mu.Unlock()
	p.ops.Items(p.defID, opsmetrics.ItemsProcessed, int64(add))
}
