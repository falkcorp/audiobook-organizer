// file: internal/activity/task_log_mirror.go
// version: 1.0.1
// guid: ceeb43b2-a630-4ae0-aeb5-263fdcb4f91e
// last-edited: 2026-12-07

package activity

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	applog "github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
)

// TaskLogMirror copies core task runs' log lines into the Activity Log: books'
// subscriber on core.task.log-appended.v1 (05-events §5E.13, 05-tasks 5T.8.1).
// It replaces HEAD's registry activity mirror (reporter_db.go recordActivity
// and activity_mirror.go), which the tasks flip deleted with HEAD's engine, and
// writes the entry HEAD wrote: the kind where HEAD wrote the def ID (M4 rewrote
// the stored def IDs to the kind names, so old and new rows agree), the run ID
// as the entry's operation ID (so /operations/:id/activity and
// /operations/activity/merged find a core run's lines), and the same tags.
//
// It keeps HEAD's bounded queue and counted drops, for HEAD's reason: a run's
// log line must never wait on the Activity Log, and the bus delivers on a
// subscriber goroutine that a slow store would stall. The canonical record of
// a run's log is core's run log (GET /api/core/v1/tasks/runs/{id}/log); this is
// a convenience copy, so a line dropped from it is counted in
// audiobook_organizer_op_activity_mirror_dropped_total and named in a
// rate-limited WARN, never lost from the run.
type TaskLogMirror struct {
	rec    recorder
	kinds  RunKindFunc
	logger *slog.Logger
	queue  chan tasks.LogAppended

	stop      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
	startOnce sync.Once
	started   atomic.Bool

	// cache maps run ID to kind, so a run's lines cost one lookup. Bounded:
	// cleared when it reaches taskLogKindCacheSize (runs are many and a kind
	// lookup is cheap, so an LRU buys nothing).
	cacheMu sync.Mutex
	cache   map[string]string

	dropped      atomic.Uint64
	lastDropWarn atomic.Int64
	lastErrWarn  atomic.Int64
}

// recorder is the write side of the Activity Log; *Service satisfies it.
type recorder interface {
	Record(database.ActivityEntry) error
}

// RunKindFunc names the kind of a run. Books passes its task client's Get.
type RunKindFunc func(ctx context.Context, run tasks.RunID) (tasks.Kind, error)

const (
	// taskLogMirrorQueueSize is HEAD's activityMirrorQueueSize: it absorbs a
	// multi-minute stall of the activity store at ordinary log rates.
	taskLogMirrorQueueSize = 4096
	// taskLogMirrorDrainBudget bounds how long Stop keeps writing queued lines.
	taskLogMirrorDrainBudget = 5 * time.Second
	taskLogMirrorWarnEvery   = time.Minute
	// taskLogKindLookup bounds one kind lookup, so a slow run store delays
	// the copy without stalling it.
	taskLogKindLookup    = 5 * time.Second
	taskLogKindCacheSize = 1024
	// taskLogNoOpField is HEAD's registry.NoOpAttrKey as a run log field: a
	// line that reports a run that found nothing to do, tagged NoOpTag so
	// the feed hides it by default.
	taskLogNoOpField = "no_op"
)

// TaskLogMirrorSubscription is the subscription's name on the bus.
const TaskLogMirrorSubscription = "books.activity-mirror"

// NewTaskLogMirror builds the mirror. Lines the bus delivers before Start wait
// in the queue; Start launches the drain goroutine, and Stop ends it before
// the store behind rec closes. Books runs the two from a start hook, so a boot
// that fails before its hooks start leaves no goroutine behind.
func NewTaskLogMirror(rec recorder, kinds RunKindFunc, logger *slog.Logger) *TaskLogMirror {
	return newTaskLogMirror(rec, kinds, logger, taskLogMirrorQueueSize)
}

func newTaskLogMirror(rec recorder, kinds RunKindFunc, logger *slog.Logger, size int) *TaskLogMirror {
	if logger == nil {
		logger = applog.FromContext(context.Background())
	}
	if size < 1 {
		size = 1
	}
	m := &TaskLogMirror{
		rec: rec, kinds: kinds, logger: logger,
		queue: make(chan tasks.LogAppended, size),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
		cache: map[string]string{},
	}
	return m
}

// Start launches the drain goroutine. Idempotent; a no-op after Stop.
func (m *TaskLogMirror) Start() {
	m.startOnce.Do(func() {
		select {
		case <-m.stop:
			return
		default:
		}
		m.started.Store(true)
		go m.run()
	})
}

// Subscription is the bus subscription that feeds the mirror, for books'
// Registrar.Subscribe.
func (m *TaskLogMirror) Subscription() events.Subscription {
	return events.On(tasks.LogAppendedTopic(), TaskLogMirrorSubscription,
		func(_ context.Context, e events.Envelope[tasks.LogAppended]) {
			l := e.Payload
			if l.RunID == "" {
				l.RunID = e.Key
			}
			m.enqueue(l)
		})
}

// enqueue never blocks: a full queue, or one nothing drains any more, drops.
func (m *TaskLogMirror) enqueue(l tasks.LogAppended) {
	select {
	case <-m.stop:
		m.drop()
		return
	default:
	}
	select {
	case m.queue <- l:
	default:
		m.drop()
	}
}

// Dropped reports how many lines the mirror has discarded.
func (m *TaskLogMirror) Dropped() uint64 { return m.dropped.Load() }

// Stop drains what it can within taskLogMirrorDrainBudget and waits for the
// drain goroutine, so the store behind the recorder may close once it
// returns. Idempotent.
func (m *TaskLogMirror) Stop() {
	m.stopOnce.Do(func() { close(m.stop) })
	m.startOnce.Do(func() {}) // a Start after Stop launches nothing
	if m.started.Load() {
		<-m.done
	}
}

func (m *TaskLogMirror) run() {
	defer close(m.done)
	for {
		select {
		case l := <-m.queue:
			m.write(l)
		case <-m.stop:
			m.drain()
			return
		}
	}
}

func (m *TaskLogMirror) drain() {
	deadline := time.Now().Add(taskLogMirrorDrainBudget)
	for time.Now().Before(deadline) {
		select {
		case l := <-m.queue:
			m.write(l)
		default:
			m.logFinalDrops()
			return
		}
	}
	for {
		select {
		case <-m.queue:
			m.drop()
		default:
			m.logFinalDrops()
			return
		}
	}
}

func (m *TaskLogMirror) write(l tasks.LogAppended) {
	kind, err := m.kindOf(l.RunID)
	if err != nil {
		if m.warnDue(&m.lastErrWarn) {
			m.logger.Warn("activity mirror: could not read a task run's kind; its log line is not in the Activity Log "+
				"(the run's log still has it)", "run_id", l.RunID, "error", err)
		}
		return
	}
	if err := m.rec.Record(TaskLogEntry(l, kind)); err != nil && m.warnDue(&m.lastErrWarn) {
		m.logger.Warn("activity mirror: could not write a task log line to the Activity Log "+
			"(the run's log still has it)", "kind", kind, "error", err)
	}
}

func (m *TaskLogMirror) kindOf(run string) (string, error) {
	m.cacheMu.Lock()
	kind, ok := m.cache[run]
	m.cacheMu.Unlock()
	if ok {
		return kind, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), taskLogKindLookup)
	defer cancel()
	k, err := m.kinds(ctx, tasks.RunID(run))
	if err != nil {
		return "", err
	}
	m.cacheMu.Lock()
	if len(m.cache) >= taskLogKindCacheSize {
		clear(m.cache)
	}
	m.cache[run] = string(k)
	m.cacheMu.Unlock()
	return string(k), nil
}

// TaskLogEntry is the Activity Log entry for one line of a run of kind: the
// fields HEAD's registry mirror wrote, with the kind for the def ID and its
// owning module for the plugin.
func TaskLogEntry(l tasks.LogAppended, kind string) database.ActivityEntry {
	module, _, _ := strings.Cut(kind, ".")
	level := l.Level
	if level == "" {
		level = "info"
	}
	details := make(map[string]any, len(l.Fields)+4)
	for k, v := range l.Fields {
		details[k] = v
	}
	details["def_id"] = kind
	details["op_name"] = kind
	details["plugin"] = module
	details["component"] = module
	tags := []string{"operation", "plugin:" + module, "def:" + kind}
	if phase := l.Fields["phase"]; phase != "" {
		tags = append(tags, "phase:"+phase)
	}
	if l.Fields[taskLogNoOpField] == "true" {
		tags = append(tags, NoOpTag)
	}
	tier := "change"
	if level == "debug" {
		tier = "debug"
	}
	return database.ActivityEntry{
		Timestamp:   l.At,
		Tier:        tier,
		Type:        kind,
		Level:       level,
		Source:      module,
		OperationID: l.RunID,
		Summary:     l.Message,
		Details:     details,
		Tags:        tags,
	}
}

func (m *TaskLogMirror) drop() {
	n := m.dropped.Add(1)
	metrics.IncOpActivityMirrorDropped()
	if m.warnDue(&m.lastDropWarn) {
		m.logger.Warn("activity mirror: queue full or stopped; dropping task log lines from the Activity Log "+
			"(the run's log still has them)", "dropped_total", n, "queue_size", cap(m.queue))
	}
}

func (m *TaskLogMirror) logFinalDrops() {
	if n := m.dropped.Load(); n > 0 {
		m.logger.Warn("activity mirror stopped", "dropped_total", n)
	}
}

// warnDue reports whether a WARN of the kind tracked by last may be emitted
// now, and claims the slot if so.
func (m *TaskLogMirror) warnDue(last *atomic.Int64) bool {
	now := time.Now().UnixNano()
	prev := last.Load()
	if prev != 0 && now-prev < int64(taskLogMirrorWarnEvery) {
		return false
	}
	return last.CompareAndSwap(prev, now)
}
