// file: core/internal/executor/debounce_test.go
// version: 0.1.0
// guid: 6d41c8e2-9a07-4b35-b1f6-0e83a7c5d924
// last-edited: 2026-11-28

package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/tasks"
)

// The debounce window engine (F5-18 Requires/Batchable, core unit commit 1):
// per-kind windows, MaxWait, the per-subject hold rows, the boot reload,
// shutdown and the held_subjects gauge. Every fixture is a Batman kind.

const debounceSysStart = "a run the executor's debounce flush enqueues for the subjects it collected"

// clue names a held subject.
func clue(id string) entity.Ref { return entity.Ref{Module: "gotham", Kind: "clues", ID: id} }

// debounceKind is a Debounce fixture kind whose body does nothing; the flush
// run's params are what a cell reads back.
func debounceKind(kind string, window, maxWait time.Duration, edits ...func(*tasks.Common)) tasks.Definition {
	c := common(kind, func(c *tasks.Common) {
		c.Debounce = &tasks.Debounce{Window: window, MaxWait: maxWait}
		c.Perms.SystemStart = debounceSysStart
	})
	for _, e := range edits {
		e(&c)
	}
	return tasks.Task(tasks.Kind(kind), tasks.TaskSpec[tasks.DebounceParams, string]{
		Common: c,
		Run:    func(*tasks.RC, tasks.DebounceParams) (string, error) { return "case closed", nil },
	})
}

// testFlushStart is the test starter of the flush seam: the kind's own module
// system actor, Live, the debounce origin. The executor-internal production
// starter lands with the flush origin; every cell here stands in for it.
func testFlushStart(_ context.Context, d *def, params json.RawMessage) (prepared, error) {
	return prepared{
		d: d, req: tasks.StartRequest{Actor: tasks.Actor{AuthMethod: systemMethod, System: d.module}},
		mode: tasks.ModeLive, params: params, prio: tasks.PriorityNormal, origin: "debounce",
	}, nil
}

func withFlushStart(o *Options) { o.flushStart = testFlushStart }

// hold starts the Debounce kind with subjects clue(ids...) and returns the ref.
func (h *harness) hold(kind string, ids ...string) tasks.RunRef {
	h.t.Helper()
	refs := make([]entity.Ref, len(ids))
	for i, id := range ids {
		refs[i] = clue(id)
	}
	raw, err := json.Marshal(tasks.DebounceParams{Subjects: refs})
	if err != nil {
		h.t.Fatal(err)
	}
	ref, err := h.x.Start(asAll(), tasks.Kind(kind), tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: raw})
	if err != nil {
		h.t.Fatalf("hold %s %v: %v", kind, ids, err)
	}
	return ref
}

// flushedRuns are the runs of kind the flush enqueued, oldest first, with the
// subjects each carries.
func (h *harness) flushedRuns(kind string) (recs []tasks.RunRecord, subjects [][]entity.Ref) {
	h.t.Helper()
	for r, err := range h.stores.Runs.List(context.Background(), tasks.RunQuery{Kinds: []tasks.Kind{tasks.Kind(kind)}}) {
		if err != nil {
			h.t.Fatalf("list %s: %v", kind, err)
		}
		recs = append(recs, r)
	}
	slices.SortFunc(recs, func(a, b tasks.RunRecord) int { return a.Created.Compare(b.Created) })
	for _, r := range recs {
		var p tasks.DebounceParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			h.t.Fatalf("run %s params %s: %v", r.ID, r.Params, err)
		}
		subjects = append(subjects, p.Subjects)
	}
	return recs, subjects
}

// heldRowsOf reads the hold rows of kind straight from the store.
func (h *harness) heldRowsOf(kind string) []tasks.DebounceBucket {
	h.t.Helper()
	var out []tasks.DebounceBucket
	for b, err := range h.stores.Runs.DebounceBuckets(context.Background()) {
		if err != nil {
			h.t.Fatalf("debounce buckets: %v", err)
		}
		if b.Kind == tasks.Kind(kind) {
			out = append(out, b)
		}
	}
	return out
}

// TestDebounce_ArrivalHoldsRowsAndMakesNoRun: a start of a Debounce kind
// returns a Debounced ref with no run ID, stages one row per subject, and
// makes no run until the window ends (the arrival of 5.7's start rule).
func TestDebounce_ArrivalHoldsRowsAndMakesNoRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 10*time.Second)}, withFlushStart)
		ref := h.hold("gotham.clues", "glove", "cufflink")
		if !ref.Debounced || ref.ID != "" || ref.Existing {
			t.Fatalf("a Debounce start returned %+v, want Debounced with no run ID", ref)
		}
		rows := h.heldRowsOf("gotham.clues")
		if len(rows) != 2 {
			t.Fatalf("%d hold rows after the arrival, want one per subject: %+v", len(rows), rows)
		}
		for _, r := range rows {
			if len(r.Subjects) != 1 || r.Bucket != subjectBucket(r.Subjects[0]) {
				t.Fatalf("row %q holds %v, want one subject under its s: bucket", r.Bucket, r.Subjects)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
			t.Fatalf("a run exists inside the window: %+v", recs)
		}
	})
}

// TestDebounce_OneRunForAWindow (design cell 3): N subjects held in one window
// make ONE run carrying all N, and the rows are gone. Mutant: a run per
// subject.
func TestDebounce_OneRunForAWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 10*time.Second)}, withFlushStart)
		for _, id := range []string{"glove", "cufflink", "scarf", "bootprint", "matchbook"} {
			h.hold("gotham.clues", id)
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		recs, subjects := h.flushedRuns("gotham.clues")
		if len(recs) != 1 || len(subjects[0]) != 5 {
			t.Fatalf("%d runs %v, want one run with five subjects", len(recs), subjects)
		}
		if r := recs[0]; r.Actor.System != "gotham" || r.Origin != "debounce" || r.Trigger != tasks.TriggerDebounce || r.Grants != "" {
			t.Fatalf("flush run identity: actor %+v origin %q trigger %q grants %q", r.Actor, r.Origin, r.Trigger, r.Grants)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left after the flush: %+v", len(rows), rows)
		}
	})
}

// TestDebounce_WindowRestartsOnArrival: an arrival inside the window pushes
// the flush out by one window from that arrival, so a pair made 1.5 s apart
// under a 2 s window is one run.
func TestDebounce_WindowRestartsOnArrival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 30*time.Second)}, withFlushStart)
		h.hold("gotham.clues", "glove")
		time.Sleep(1500 * time.Millisecond)
		h.hold("gotham.clues", "cufflink")
		time.Sleep(1500 * time.Millisecond) // 3 s since the first arrival, 1.5 s since the second
		synctest.Wait()
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
			t.Fatalf("flushed %d runs before a quiet window passed since the last arrival", len(recs))
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if recs, subjects := h.flushedRuns("gotham.clues"); len(recs) != 1 || len(subjects[0]) != 2 {
			t.Fatalf("%d runs %v, want one run with both subjects", len(recs), subjects)
		}
	})
}

// TestDebounce_MaxWaitCapsATrickle (design cell 4): an arrival every half
// window never lets the window close, so the flush fires at first+MaxWait and
// carries what had arrived. Mutant: due = lastArrival+Window only.
func TestDebounce_MaxWaitCapsATrickle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 7*time.Second)}, withFlushStart)
		start := time.Now()
		var seen time.Duration
		for tick := 0; tick < 100 && seen == 0; tick++ {
			if tick%5 == 0 { // an arrival every half window (1 s)
				h.hold("gotham.clues", "clue-"+string(rune('a'+tick/5)))
			}
			time.Sleep(200 * time.Millisecond)
			if recs, _ := h.flushedRuns("gotham.clues"); len(recs) > 0 {
				seen = time.Since(start)
			}
		}
		if seen < 6900*time.Millisecond || seen > 7400*time.Millisecond {
			t.Fatalf("first flush seen at %s, want at MaxWait (7s) after the first arrival under a steady trickle", seen)
		}
		_, subjects := h.flushedRuns("gotham.clues")
		if len(subjects[0]) < 6 || len(subjects[0]) > 8 {
			t.Fatalf("the MaxWait flush carried %d subjects %v, want the eight or so that had arrived", len(subjects[0]), subjects[0])
		}
	})
}

// TestDebounce_HoldSurvivesARestart (design cell 2): rows are durable, so a
// held subject whose executor was shut down is flushed after the next boot.
// Mutant: the arrival keeps the hold in memory only (no row staged).
func TestDebounce_HoldSurvivesARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defs := []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 10*time.Second)}
		h := newHarness(t, defs, withFlushStart)
		h.hold("gotham.clues", "glove")
		time.Sleep(500 * time.Millisecond)
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
			t.Fatalf("flushed before the window ended")
		}
		h2 := h.reboot(defs, withFlushStart)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if recs, subjects := h2.flushedRuns("gotham.clues"); len(recs) != 1 || !slices.Equal(subjects[0], []entity.Ref{clue("glove")}) {
			t.Fatalf("after the restart: %d runs %v, want one run for the held subject", len(recs), subjects)
		}
	})
}

// TestDebounce_BootReload (design cell 19): after a restart a hold older than
// MaxWait flushes at once, and a fresh one waits one window. Mutant: Run
// skips the reload step.
func TestDebounce_BootReload(t *testing.T) {
	const window, maxWait = 2 * time.Second, 10 * time.Second
	defs := []tasks.Definition{debounceKind("gotham.clues", window, maxWait)}
	t.Run("past MaxWait fires at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t, defs, withFlushStart)
			h.hold("gotham.clues", "glove")
			if err := h.x.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * maxWait) // the executor was down well past MaxWait
			h2 := h.reboot(defs, withFlushStart)
			time.Sleep(100 * time.Millisecond) // far less than a window
			synctest.Wait()
			if recs, _ := h2.flushedRuns("gotham.clues"); len(recs) != 1 {
				t.Fatalf("%d runs 100ms after a boot that found a hold past MaxWait, want 1 at once", len(recs))
			}
		})
	})
	t.Run("a fresh hold waits one window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t, defs, withFlushStart)
			h.hold("gotham.clues", "glove")
			if err := h.x.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second) // well inside MaxWait
			h2 := h.reboot(defs, withFlushStart)
			time.Sleep(window - 500*time.Millisecond)
			synctest.Wait()
			if recs, _ := h2.flushedRuns("gotham.clues"); len(recs) != 0 {
				t.Fatalf("flushed %d runs inside the window after a boot that found a fresh hold", len(recs))
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if recs, _ := h2.flushedRuns("gotham.clues"); len(recs) != 1 {
				t.Fatalf("%d runs after the window, want 1", len(recs))
			}
		})
	})
}

// gatedStarter is a flush starter that parks inside the start until released:
// an in-flight flush.
type gatedStarter struct {
	in      chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGatedStarter() *gatedStarter {
	return &gatedStarter{in: make(chan struct{}), release: make(chan struct{})}
}

func (g *gatedStarter) start(ctx context.Context, d *def, params json.RawMessage) (prepared, error) {
	g.once.Do(func() { close(g.in) })
	<-g.release
	return testFlushStart(ctx, d, params)
}

// TestDebounce_ShutdownWaitsForTheFlushAndNothingFlushesAfter (design cell 20):
// Shutdown does not return while a flush is in flight (the debouncer is on
// e.bg), the in-flight flush then commits nothing (its context is gone), the
// rows stay held, and no flush happens after Shutdown returned. Mutant: the
// debouncer is not on e.bg.
func TestDebounce_ShutdownWaitsForTheFlushAndNothingFlushesAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGatedStarter()
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second)},
			func(o *Options) { o.flushStart = g.start })
		h.hold("gotham.clues", "glove")
		select {
		case <-g.in: // the flush is in flight, inside its start
		case <-time.After(30 * time.Second):
			t.Fatal("no flush began: nothing held the subject for its window")
		}
		done := make(chan struct{})
		go func() {
			_ = h.x.Shutdown(context.Background())
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("Shutdown returned while a debounce flush was in flight: the debouncer is not on e.bg")
		default:
		}
		close(g.release)
		<-done
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
			t.Fatalf("a flush committed %d runs after Shutdown", len(recs))
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 1 {
			t.Fatalf("%d rows after a Shutdown that interrupted the flush, want the one held subject kept", len(rows))
		}
	})
}

// TestDebounce_NoStarterHoldsAndSaysSo: with the flush seam unset (production
// until the executor-internal flush origin is admitted) nothing is flushed,
// the rows wait, and Run logs ONE ERROR at boot that names the missing starter.
// It never drops a row.
func TestDebounce_NoStarterHoldsAndSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		var mu sync.Mutex
		lg := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second)},
			func(o *Options) { o.Logger = lg })
		h.hold("gotham.clues", "glove")
		time.Sleep(time.Minute)
		synctest.Wait()
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
			t.Fatalf("%d runs with no flush starter", len(recs))
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 1 {
			t.Fatalf("%d rows with no flush starter, want the held subject kept", len(rows))
		}
		mu.Lock()
		out := buf.String()
		mu.Unlock()
		if n := strings.Count(out, "level=ERROR"); n != 1 || !strings.Contains(out, "no starter") {
			t.Fatalf("log has %d ERROR lines, want one naming the missing starter:\n%s", n, out)
		}
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// heldSubjectsOf reads the held_subjects series of kind: its value and whether
// the series is present.
func heldSubjectsOf(t *testing.T, p *metrics.Provider, kind string) (float64, bool) {
	t.Helper()
	mf := family(t, p, "gotham_ops_held_subjects")
	if mf == nil {
		return 0, false
	}
	for _, m := range mf.GetMetric() {
		if label(m, "def_id") == kind {
			return m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

// TestDebounce_HeldSubjectsGauge (design cell 22): held_subjects reports the
// subjects a Debounce kind holds and reads 0, not nothing, once it drained.
// Mutant: the callback skips a kind with nothing held.
func TestDebounce_HeldSubjectsGauge(t *testing.T) {
	clk := newFakeClock()
	p, err := metrics.New(context.Background(), metrics.Options{AppID: "gotham", MetricNamespace: "gotham", Prometheus: true})
	if err != nil {
		t.Fatalf("metrics.New: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	sc, err := p.Core("ops", Attributes()...)
	if err != nil {
		t.Fatalf("core ops scope: %v", err)
	}
	h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 200*time.Millisecond, time.Second)}, func(o *Options) {
		o.Metrics, o.InstrumentsOff, o.Now, o.flushStart = sc, false, clk.Now, testFlushStart
	})
	if n, ok := heldSubjectsOf(t, p, "gotham.clues"); !ok || n != 0 {
		t.Fatalf("held_subjects of an idle Debounce kind = %v present %v, want a 0 sample", n, ok)
	}
	h.hold("gotham.clues", "glove", "cufflink", "scarf")
	if n, ok := heldSubjectsOf(t, p, "gotham.clues"); !ok || n != 3 {
		t.Fatalf("held_subjects after three arrivals = %v present %v, want 3", n, ok)
	}
	clk.Advance(time.Minute) // the window closes on the executor's clock
	deadline := time.Now().Add(10 * time.Second)
	for {
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the hold was never flushed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n, ok := heldSubjectsOf(t, p, "gotham.clues"); !ok || n != 0 {
		t.Fatalf("held_subjects after the flush = %v present %v, want a 0 sample (the series must not vanish)", n, ok)
	}
}
