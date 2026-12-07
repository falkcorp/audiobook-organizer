// file: internal/activity/task_log_mirror_test.go
// version: 1.0.0
// guid: bd0ae4df-d73e-476d-9725-005968be64fa
// last-edited: 2026-12-07

package activity

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type mirrorSink struct {
	mu      sync.Mutex
	entries []database.ActivityEntry
	block   chan struct{}
}

func (s *mirrorSink) Record(e database.ActivityEntry) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
	return nil
}

func (s *mirrorSink) got() []database.ActivityEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]database.ActivityEntry(nil), s.entries...)
}

// TestTaskLogEntry_IsWhatHEADsMirrorWrote: the kind stands where HEAD wrote
// the def ID (type, details.def_id, the def: tag, which M4 rewrote on HEAD's
// rows), the run ID is the operation ID, and the phase and no-op tags carry
// over from the line's fields.
func TestTaskLogEntry_IsWhatHEADsMirrorWrote(t *testing.T) {
	at := time.Date(2026, 12, 7, 4, 0, 0, 0, time.UTC)
	e := TaskLogEntry(tasks.LogAppended{RunID: "run-1", At: at, Level: "warn", Message: "nothing to do",
		Fields: map[string]string{"phase": "scan", taskLogNoOpField: "true", "count": "0"}}, "books.library.scan")
	require.Equal(t, at, e.Timestamp)
	require.Equal(t, "change", e.Tier)
	require.Equal(t, "books.library.scan", e.Type)
	require.Equal(t, "warn", e.Level)
	require.Equal(t, "books", e.Source)
	require.Equal(t, "run-1", e.OperationID)
	require.Equal(t, "nothing to do", e.Summary)
	require.Equal(t, "books.library.scan", e.Details["def_id"])
	require.Equal(t, "books", e.Details["plugin"])
	require.Equal(t, "0", e.Details["count"])
	require.Equal(t, []string{"operation", "plugin:books", "def:books.library.scan", "phase:scan", NoOpTag}, e.Tags)

	d := TaskLogEntry(tasks.LogAppended{RunID: "run-2", Level: "debug"}, "books.x")
	require.Equal(t, "debug", d.Tier)
	require.Equal(t, []string{"operation", "plugin:books", "def:books.x"}, d.Tags)
	require.Equal(t, "info", TaskLogEntry(tasks.LogAppended{RunID: "r"}, "books.x").Level, "a line with no level is info")
}

// TestTaskLogMirror_WritesEachLineAndLooksUpAKindOnce: queued lines reach the
// store after Start, and a run's kind is read once for all its lines.
func TestTaskLogMirror_WritesEachLineAndLooksUpAKindOnce(t *testing.T) {
	sink := &mirrorSink{}
	var lookups atomic.Int32
	m := newTaskLogMirror(sink, func(_ context.Context, run tasks.RunID) (tasks.Kind, error) {
		lookups.Add(1)
		return tasks.Kind("books.k." + string(run)), nil
	}, nil, 16)
	m.enqueue(tasks.LogAppended{RunID: "a", Message: "1"})
	m.enqueue(tasks.LogAppended{RunID: "a", Message: "2"})
	m.enqueue(tasks.LogAppended{RunID: "b", Message: "3"})
	require.Empty(t, sink.got(), "nothing is written before Start")
	m.Start()
	m.Stop()
	got := sink.got()
	require.Len(t, got, 3)
	require.Equal(t, "books.k.a", got[1].Type)
	require.Equal(t, "books.k.b", got[2].Type)
	require.EqualValues(t, 2, lookups.Load())
	require.Zero(t, m.Dropped())
}

// TestTaskLogMirror_DropsInsteadOfBlocking: a full queue drops and counts,
// never blocking the bus's goroutine; a line after Stop is dropped too.
func TestTaskLogMirror_DropsInsteadOfBlocking(t *testing.T) {
	sink := &mirrorSink{}
	m := newTaskLogMirror(sink, func(context.Context, tasks.RunID) (tasks.Kind, error) { return "books.k", nil }, nil, 2)
	for range 5 {
		m.enqueue(tasks.LogAppended{RunID: "a"})
	}
	require.EqualValues(t, 3, m.Dropped())
	m.Start()
	m.Stop()
	require.Len(t, sink.got(), 2)
	m.enqueue(tasks.LogAppended{RunID: "a"})
	require.EqualValues(t, 4, m.Dropped())
}

// TestTaskLogMirror_StopWithoutStartLaunchesNothing: a boot that never ran
// its hooks stops a mirror that never started, and a later Start does nothing.
func TestTaskLogMirror_StopWithoutStartLaunchesNothing(t *testing.T) {
	sink := &mirrorSink{}
	m := newTaskLogMirror(sink, func(context.Context, tasks.RunID) (tasks.Kind, error) { return "books.k", nil }, nil, 4)
	m.enqueue(tasks.LogAppended{RunID: "a"})
	m.Stop()
	m.Start()
	m.Stop()
	require.Empty(t, sink.got())
}

// TestTaskLogMirror_AnUnknownRunIsSkipped: a run whose kind cannot be read
// writes nothing for that line; the next run's lines still land.
func TestTaskLogMirror_AnUnknownRunIsSkipped(t *testing.T) {
	sink := &mirrorSink{}
	m := newTaskLogMirror(sink, func(_ context.Context, run tasks.RunID) (tasks.Kind, error) {
		if run == "gone" {
			return "", errors.New("run not found")
		}
		return "books.k", nil
	}, nil, 4)
	m.enqueue(tasks.LogAppended{RunID: "gone"})
	m.enqueue(tasks.LogAppended{RunID: "here"})
	m.Start()
	m.Stop()
	got := sink.got()
	require.Len(t, got, 1)
	require.Equal(t, "here", got[0].OperationID)
}
