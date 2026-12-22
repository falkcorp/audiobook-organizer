// file: core/backup/progress.go
// guid: 9e4b2a60-1c73-4d85-b7f2-6a0d8c3e5f19

package backup

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// Progress is where a long operation reports which phase it is in
// (checkpoint, checksum, archive, verify: 05-backup §5B.3.5 "Progress") and
// that it is moving. runProgress is a task run's; a Service run without one
// reports to the metrics only.
type Progress interface {
	Phase(name string) (end func())
	// Tick says bytes or records moved since the last call. It is called for
	// every chunk, from several goroutines at once, and must be cheap.
	Tick()
	// Note is the status line: the step, and how much of it is done.
	Note(msg string)
}

// runProgress reports to a task run. The ticks are what keeps the executor's
// watchdog from stopping a backup that is slow and not stuck: a run silent for
// its progress timeout is canceled. The amounts go to the status line and not
// to the run's position (tasks.Progress.Set), which the restart guard reads as
// work a restart keeps. An interrupted create starts over, so its position
// would reset that guard for a backup that brings the app down each time.
type runProgress struct{ rc *tasks.RC }

func (p runProgress) Phase(name string) (end func()) { return p.rc.Phase(name) }
func (p runProgress) Tick()                          { p.rc.Progress().Tick() }
func (p runProgress) Note(msg string)                { p.rc.Progress().Note(msg) }

type progressKey struct{}

// meter is a Progress and the step it is in.
type meter struct {
	p   Progress
	cur atomic.Pointer[step]
}

// step is one pass over a known number of bytes.
type step struct {
	label string
	total int64
	done  atomic.Int64
	noted atomic.Int64 // the tenths of total already noted
}

// WithProgress returns a context that carries p, for every operation of a Svc
// to report to.
func WithProgress(ctx context.Context, p Progress) context.Context {
	return context.WithValue(ctx, progressKey{}, &meter{p: p})
}

func meterOf(ctx context.Context) *meter {
	m, _ := ctx.Value(progressKey{}).(*meter)
	return m
}

// startStep begins a pass over total bytes, which ctxReader's reads count. A
// total of 0 is one nobody knows: the step is named and its reads only tick.
func startStep(ctx context.Context, label string, total int64) {
	if m := meterOf(ctx); m != nil {
		m.cur.Store(&step{label: label, total: total})
		m.p.Note(label)
	}
}

// moved reports n more bytes of the current step, and notes each tenth of it.
func moved(ctx context.Context, n int) {
	m := meterOf(ctx)
	if m == nil || n <= 0 {
		return
	}
	m.p.Tick()
	st := m.cur.Load()
	if st == nil || st.total <= 0 {
		return
	}
	done := st.done.Add(int64(n))
	tenth := int64(float64(done) / float64(st.total) * 10)
	last := st.noted.Load()
	if tenth <= last || tenth >= 10 || !st.noted.CompareAndSwap(last, tenth) {
		return
	}
	m.p.Note(fmt.Sprintf("%s: %.1f of %.1f GB (%d%%)", st.label, float64(done)/1e9, float64(st.total)/1e9, tenth*10))
}

// tick reports that work without a byte count is moving.
func tick(ctx context.Context) {
	if m := meterOf(ctx); m != nil {
		m.p.Tick()
	}
}

// totalBytes is the size of the files of entries.
func totalBytes(entries []Entry) (n int64) {
	for _, e := range entries {
		n += e.Size
	}
	return n
}

// phase starts a named phase: it tells the context's Progress and, when the
// returned function is called, records the phase's duration in the metrics.
func (s *Svc) phase(ctx context.Context, name string) (end func()) {
	var done func()
	if m := meterOf(ctx); m != nil {
		done = m.p.Phase(name)
	}
	t0 := time.Now()
	return func() {
		if done != nil {
			done()
		}
		s.o.Metrics.Phase(ctx, name, time.Since(t0))
	}
}
