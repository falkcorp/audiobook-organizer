// file: core/internal/executor/debounce_test.go
// guid: 6d41c8e2-9a07-4b35-b1f6-0e83a7c5d924

package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/storage"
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
// system actor, Live, the debounce origin, Normal priority, no permission check.
// Most cells here are about the engine (windows, rows, readiness), not about who
// the run is, and use it; the production starter (flushRunStart) is the default
// when the seam is unset, and debounce_origin_test.go runs it.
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

// fakeReq is a SubjectRequirement fixture: it records every call, answers from
// a table (Waiting by default) and measures how many calls ran at once.
type fakeReq struct {
	mu     sync.Mutex
	state  map[string]tasks.SubjectState
	fail   map[string]error
	panics map[string]bool
	calls  map[string]int
	total  int
	cur    int
	peak   int
	hold   time.Duration // how long one Check takes (virtual time under synctest)
}

func newFakeReq() *fakeReq {
	return &fakeReq{state: map[string]tasks.SubjectState{}, fail: map[string]error{}, panics: map[string]bool{}, calls: map[string]int{}}
}

func (f *fakeReq) set(id string, s tasks.SubjectState) {
	f.mu.Lock()
	f.state[id] = s
	delete(f.fail, id)
	delete(f.panics, id)
	f.mu.Unlock()
}

func (f *fakeReq) callsOf(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[id]
}

func (f *fakeReq) totalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total
}

func (f *fakeReq) requirement() *tasks.SubjectRequirement {
	return &tasks.SubjectRequirement{Name: "clue_logged", Check: func(_ context.Context, s entity.Ref) (tasks.SubjectState, error) {
		f.mu.Lock()
		f.calls[s.ID]++
		f.total++
		f.cur++
		f.peak = max(f.peak, f.cur)
		st, err, boom, hold := f.state[s.ID], f.fail[s.ID], f.panics[s.ID], f.hold
		f.mu.Unlock()
		if hold > 0 {
			time.Sleep(hold)
		}
		f.mu.Lock()
		f.cur--
		f.mu.Unlock()
		if boom {
			panic("the evidence bag is empty")
		}
		if err != nil {
			return 0, err
		}
		if st == 0 {
			st = tasks.SubjectWaiting
		}
		return st, nil
	}}
}

// requiring makes edits that give a debounce kind req (and a Ready signal set
// when ready is not nil).
func requiring(req *fakeReq, recheck time.Duration, ready ...tasks.ReadySignal) func(*tasks.Common) {
	return func(c *tasks.Common) {
		c.Debounce.Requires = req.requirement()
		c.Debounce.Recheck = recheck
		if len(ready) > 0 {
			c.Ready = ready
		}
	}
}

func subjectIDs(refs []entity.Ref) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.ID
	}
	slices.Sort(out)
	return out
}

// TestDebounceRequires_WaitingIsHeldThenDispatched (design cell 1): a subject
// the requirement reports Waiting is not in the run, stays held, and is
// dispatched by a later flush once it is ready. Mutant: Waiting dispatched.
func TestDebounceRequires_WaitingIsHeldThenDispatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 10*time.Second, requiring(req, 0))}, withFlushStart)
		h.hold("gotham.clues", "glove", "cufflink")
		time.Sleep(3 * time.Second)
		synctest.Wait()
		recs, subjects := h.flushedRuns("gotham.clues")
		if len(recs) != 1 || !slices.Equal(subjectIDs(subjects[0]), []string{"glove"}) {
			t.Fatalf("first flush: %d runs %v, want one run with only the ready subject", len(recs), subjects)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 1 || rows[0].Subjects[0].ID != "cufflink" {
			t.Fatalf("held after the first flush: %+v, want only the waiting subject", rows)
		}
		req.set("cufflink", tasks.SubjectReady)
		time.Sleep(3 * time.Second) // one recheck (the window) later
		synctest.Wait()
		recs, subjects = h.flushedRuns("gotham.clues")
		if len(recs) != 2 || !slices.Equal(subjectIDs(subjects[1]), []string{"cufflink"}) {
			t.Fatalf("after it became ready: %d runs %v, want a second run with the subject", len(recs), subjects)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left after both flushed", len(rows))
		}
	})
}

// TestDebounceRequires_WaitingSurvivesARestart (design cell 2, Requires half):
// a waiting subject's row outlives the executor and is dispatched after the
// next boot once ready. Mutant: the flush deletes Waiting rows.
func TestDebounceRequires_WaitingSurvivesARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))}
		h := newHarness(t, defs, withFlushStart)
		h.hold("gotham.clues", "glove")
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if req.callsOf("glove") == 0 {
			t.Fatal("the requirement was never asked")
		}
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		req.set("glove", tasks.SubjectReady)
		h2 := h.reboot(defs, withFlushStart)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if recs, subjects := h2.flushedRuns("gotham.clues"); len(recs) != 1 || !slices.Equal(subjectIDs(subjects[0]), []string{"glove"}) {
			t.Fatalf("after the restart: %d runs %v, want one run for the subject that waited", len(recs), subjects)
		}
	})
}

// TestDebounceRequires_ACheckErrorNeitherDropsNorDispatches (design cell 5): a
// subject whose check errors, panics or gives no verdict stays held, is in no
// run, and is dispatched once the check answers. Mutants: delete on error;
// dispatch on error.
func TestDebounceRequires_ACheckErrorNeitherDropsNorDispatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.fail["cufflink"] = errors.New("evidence locker unreachable")
		req.panics["scarf"] = true
		var buf bytes.Buffer
		var mu sync.Mutex
		lg := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))},
			func(o *Options) { o.flushStart, o.Logger = testFlushStart, lg })
		h.hold("gotham.clues", "glove", "cufflink", "scarf")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		recs, subjects := h.flushedRuns("gotham.clues")
		if len(recs) != 1 || !slices.Equal(subjectIDs(subjects[0]), []string{"glove"}) {
			t.Fatalf("%d runs %v, want one run with only the subject whose check answered", len(recs), subjects)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 2 {
			t.Fatalf("%d rows after a failed and a panicking check, want both kept: %+v", len(rows), rows)
		}
		mu.Lock()
		out := buf.String()
		mu.Unlock()
		if !strings.Contains(out, "requirement check failed") || !strings.Contains(out, "failed=2") {
			t.Fatalf("the failures were not logged:\n%s", out)
		}
		req.set("cufflink", tasks.SubjectReady)
		req.set("scarf", tasks.SubjectReady)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if recs, subjects = h.flushedRuns("gotham.clues"); len(recs) != 2 || !slices.Equal(subjectIDs(subjects[1]), []string{"cufflink", "scarf"}) {
			t.Fatalf("after the checks answered: %d runs %v, want a second run with both", len(recs), subjects)
		}
	})
}

// TestDebounceRequires_APanickingCheckIsAnError: a Check that panics does not
// take the debouncer down: it is an error for that subject, named in the log.
func TestDebounceRequires_APanickingCheckIsAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.panics["scarf"] = true
		var buf bytes.Buffer
		var mu sync.Mutex
		lg := slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil))
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))},
			func(o *Options) { o.flushStart, o.Logger = testFlushStart, lg })
		h.hold("gotham.clues", "scarf")
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		mu.Lock()
		out := buf.String()
		mu.Unlock()
		if !strings.Contains(out, "panicked") {
			t.Fatalf("the panic was not reported as an error:\n%s", out)
		}
		req.set("scarf", tasks.SubjectReady) // the debouncer is still alive
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 1 {
			t.Fatalf("%d runs after the panicking check recovered, want 1", len(recs))
		}
	})
}

// TestDebounceRequires_NoVerdictIsAnError: the zero SubjectState is rejected
// like an error, never read as ready or gone.
func TestDebounceRequires_NoVerdictIsAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &tasks.SubjectRequirement{Name: "n", Check: func(context.Context, entity.Ref) (tasks.SubjectState, error) { return 0, nil }}
		kind := debounceKind("gotham.clues", time.Second, 5*time.Second, func(c *tasks.Common) { c.Debounce.Requires = d })
		h := newHarness(t, []tasks.Definition{kind}, withFlushStart)
		h.hold("gotham.clues", "glove")
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
			t.Fatalf("a check with no verdict dispatched %d runs", len(recs))
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 1 {
			t.Fatalf("%d rows after a check with no verdict, want the subject kept", len(rows))
		}
	})
}

// TestDebounceRequires_GoneIsDroppedAndNeverRuns (design cell 6, the hold half):
// a subject the requirement reports Gone, such as a book a restore did not
// bring back, loses its row and is in no run. Mutant: Gone treated as Ready.
func TestDebounceRequires_GoneIsDroppedAndNeverRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.set("ghost", tasks.SubjectGone)
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))}
		h := newHarness(t, defs, withFlushStart)
		h.hold("gotham.clues", "glove", "ghost")
		if err := h.x.Shutdown(context.Background()); err != nil { // the rows are now "restored"
			t.Fatal(err)
		}
		h2 := h.reboot(defs, withFlushStart)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		recs, subjects := h2.flushedRuns("gotham.clues")
		if len(recs) != 1 || !slices.Equal(subjectIDs(subjects[0]), []string{"glove"}) {
			t.Fatalf("%d runs %v, want one run without the gone subject", len(recs), subjects)
		}
		if rows := h2.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left, want the gone subject's row dropped: %+v", len(rows), rows)
		}
	})
	t.Run("only gone subjects make no run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			req := newFakeReq()
			req.set("ghost", tasks.SubjectGone)
			h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))}, withFlushStart)
			h.hold("gotham.clues", "ghost")
			time.Sleep(3 * time.Second)
			synctest.Wait()
			if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
				t.Fatalf("a hold of only gone subjects made %d runs", len(recs))
			}
			if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
				t.Fatalf("%d rows left", len(rows))
			}
		})
	})
}

// TestDebounceRequires_RecheckCadence: waiting subjects are asked again every
// Recheck, which is the window when unset. Mutant: Recheck ignored.
func TestDebounceRequires_RecheckCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 4*time.Second))}, withFlushStart)
		h.hold("gotham.clues", "glove")
		time.Sleep(10*time.Second + 500*time.Millisecond) // pass at 1s (window), then 5s, 9s
		synctest.Wait()
		if n := req.callsOf("glove"); n != 3 {
			t.Fatalf("asked %d times in 10.5s with window 1s and Recheck 4s, want 3 (1s, 5s, 9s)", n)
		}
	})
}

// TestDebounceRequires_PassIsCapped: one pass asks at most passLimit subjects,
// the ones asked longest ago first, so a held set larger than the cap is walked
// in turn and none starves.
func TestDebounceRequires_PassIsCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))}, withFlushStart)
		const n = 2500
		for i := 0; i < n; i += 250 {
			ids := make([]string, 0, 250)
			for j := i; j < i+250; j++ {
				ids = append(ids, "clue-"+strconv.Itoa(j))
			}
			h.hold("gotham.clues", ids...)
		}
		time.Sleep(1500 * time.Millisecond) // the first pass only
		synctest.Wait()
		if got := req.totalCalls(); got != passLimit {
			t.Fatalf("first pass asked %d subjects, want exactly the cap %d", got, passLimit)
		}
		time.Sleep(2 * time.Second) // two more passes
		synctest.Wait()
		for i := range n {
			if req.callsOf("clue-"+strconv.Itoa(i)) == 0 {
				t.Fatalf("clue-%d was never asked after three passes of %d: the oldest-asked-first order starves it", i, passLimit)
			}
		}
		if got := req.totalCalls(); got != n+(3*passLimit-n) {
			t.Fatalf("three passes asked %d times, want %d", got, 3*passLimit)
		}
	})
}

// TestDebounceRequires_EvaluationIsBounded (design cell 7, run under -race):
// 5000 held subjects, arrivals racing the flush, and the check never runs on
// more than runtime.NumCPU() goroutines at once. Mutant: SetLimit removed.
func TestDebounceRequires_EvaluationIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.hold = 5 * time.Millisecond
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0))}, withFlushStart)
		for i := 0; i < 5000; i += 250 {
			ids := make([]string, 0, 250)
			for j := i; j < i+250; j++ {
				ids = append(ids, "clue-"+strconv.Itoa(j))
			}
			h.hold("gotham.clues", ids...)
		}
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Go(func() { // arrivals racing the passes
				for k := range 5 {
					h.hold("gotham.clues", "late-"+strconv.Itoa(w)+"-"+strconv.Itoa(k))
					time.Sleep(700 * time.Millisecond)
				}
			})
		}
		wg.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		req.mu.Lock()
		peak, total := req.peak, req.total
		req.mu.Unlock()
		if total == 0 {
			t.Fatal("the requirement was never asked")
		}
		if peak > runtime.NumCPU() {
			t.Fatalf("%d checks ran at once, want at most runtime.NumCPU() = %d", peak, runtime.NumCPU())
		}
	})
}

// TestDebounceRequires_ReadinessGate (design cell 23): while the kind's Ready
// signals are not up the flush asks no Check and deletes no row, even past
// MaxWait after a boot reload, then flushes once they are. Mutant: the flush
// skips e.ready(d).
func TestDebounceRequires_ReadinessGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.set("ghost", tasks.SubjectGone)
		reg := readyRegistry(t)
		memdb, err := reg.Register(health.Check{ID: "gotham.memdb", Title: "Gotham memdb", Readiness: true})
		if err != nil {
			t.Fatal(err)
		}
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0, "gotham.memdb"))}
		withHealth := func(o *Options) { o.flushStart, o.Health = testFlushStart, reg }
		h := newHarness(t, defs, withHealth)
		h.hold("gotham.clues", "glove", "ghost")
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute) // far past MaxWait: the reload fires the hold at once
		h2 := h.reboot(defs, withHealth)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if n := req.totalCalls(); n != 0 {
			t.Fatalf("%d checks while gotham.memdb was not up, want none", n)
		}
		if rows := h2.heldRowsOf("gotham.clues"); len(rows) != 2 {
			t.Fatalf("%d rows while gotham.memdb was not up, want both untouched", len(rows))
		}
		memdb.Report(health.Result{Status: health.StatusUp})
		time.Sleep(3 * time.Second)
		synctest.Wait()
		recs, subjects := h2.flushedRuns("gotham.clues")
		if len(recs) != 1 || !slices.Equal(subjectIDs(subjects[0]), []string{"glove"}) {
			t.Fatalf("once ready: %d runs %v, want the ready subject flushed", len(recs), subjects)
		}
		if rows := h2.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows once ready, want the gone one dropped too", len(rows))
		}
	})
}

// TestDebounceRequires_RegistrationRefusals: a Requires without a Check or a
// Name, and a negative Recheck, are refused when the kind is defined.
func TestDebounceRequires_RegistrationRefusals(t *testing.T) {
	bad := map[string]func(*tasks.Common){
		"no check":              func(c *tasks.Common) { c.Debounce.Requires = &tasks.SubjectRequirement{Name: "n"} },
		"no name":               func(c *tasks.Common) { c.Debounce.Requires = newFakeReq().requirement(); c.Debounce.Requires.Name = "" },
		"negative recheck":      func(c *tasks.Common) { c.Debounce.Recheck = -time.Second },
		"negative max subjects": func(c *tasks.Common) { c.Debounce.MaxSubjects = -1 },
	}
	for name, edit := range bad {
		t.Run(name, func(t *testing.T) {
			if len(tasks.Problems(debounceKind("gotham.clues", time.Second, 5*time.Second, edit))) == 0 {
				t.Fatal("definition accepted")
			}
		})
	}
	if ps := tasks.Problems(debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(newFakeReq(), time.Second))); len(ps) != 0 {
		t.Fatalf("a valid Requires was refused: %v", ps)
	}
}

// failInserts is a RunStore whose Insert of a flush run fails while armed: the
// flush batch has then staged everything else it was going to.
type failInserts struct {
	tasks.RunStore
	armed atomic.Bool
}

func (f *failInserts) Insert(ctx context.Context, b *storage.Batch, r tasks.RunRecord) error {
	if f.armed.Load() && r.Trigger == tasks.TriggerDebounce {
		return errors.New("the batcave is dark")
	}
	return f.RunStore.Insert(ctx, b, r)
}

// TestDebounceFlush_RunAndRowDeletesCommitTogether (design cell 9): a flush whose
// run cannot be staged leaves every row held and makes no run; once it can, ONE
// run carries the subjects. Mutant: the rows are deleted in a batch of their own
// before the run is inserted.
func TestDebounceFlush_RunAndRowDeletesCommitTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail *failInserts
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second)}, func(o *Options) {
			if o.NewBatch == nil {
				o.NewBatch = o.Stores.Runs.(batchOpener).NewBatch
			}
			fail = &failInserts{RunStore: o.Stores.Runs}
			fail.armed.Store(true)
			o.Stores.Runs = fail
			o.flushStart = testFlushStart
		})
		h.hold("gotham.clues", "glove", "cufflink", "scarf")
		time.Sleep(3500 * time.Millisecond) // two passes, both failing
		synctest.Wait()
		if recs, _ := h.flushedRuns("gotham.clues"); len(recs) != 0 {
			t.Fatalf("%d runs although the run could not be staged", len(recs))
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 3 {
			t.Fatalf("%d rows after a flush that failed, want all 3 kept: the deletes committed without the run", len(rows))
		}
		fail.armed.Store(false)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		recs, subjects := h.flushedRuns("gotham.clues")
		if len(recs) != 1 || !slices.Equal(subjectIDs(subjects[0]), []string{"cufflink", "glove", "scarf"}) {
			t.Fatalf("after the fault cleared: %d runs %v, want one run with all three", len(recs), subjects)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left", len(rows))
		}
	})
}

// TestDebounceFlush_ArrivalRacingTheFlushIsNeitherLostNorDoubled (design cell
// 10): a subject held again between its verdict and the flush's commit stays
// held, is left out of that run and goes into a later one, so it is in exactly
// one run and its row is not deleted by a decision older than the arrival.
// Mutants: the delete ignores the Last it read (the arrival is lost: one run
// only); a stale row stays held but is still put into the run (doubled).
func TestDebounceFlush_ArrivalRacingTheFlushIsNeitherLostNorDoubled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.set("scarf", tasks.SubjectReady)
		var h *harness
		var once sync.Once
		kind := debounceKind("gotham.clues", 2*time.Second, 20*time.Second, func(c *tasks.Common) {
			inner := req.requirement()
			c.Debounce.Requires = &tasks.SubjectRequirement{Name: "clue_logged", Check: func(ctx context.Context, s entity.Ref) (tasks.SubjectState, error) {
				st, err := inner.Check(ctx, s)
				if s.ID == "glove" {
					once.Do(func() { h.hold("gotham.clues", "glove") }) // held again after the verdict was read
				}
				return st, err
			}}
		})
		h = newHarness(t, []tasks.Definition{kind}, withFlushStart)
		h.hold("gotham.clues", "glove", "scarf")
		time.Sleep(6 * time.Second)
		synctest.Wait()
		recs, subjects := h.flushedRuns("gotham.clues")
		if len(recs) != 2 || !slices.Equal(subjectIDs(subjects[0]), []string{"scarf"}) || !slices.Equal(subjectIDs(subjects[1]), []string{"glove"}) {
			t.Fatalf("%d runs %v, want [scarf] then [glove]: the re-held subject is in exactly one, later, run", len(recs), subjects)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left", len(rows))
		}
	})
}

// TestDebounceFlush_TwoArrivalsWithTheSameLastAreToldApart (design cell 10, the
// tie): a subject held again at the very instant of its row's Last (a coarse
// clock, or a fixed fake one) after the flush judged it still survives: the
// guard is the row's revision, which every merge bumps, not a comparison of
// timestamps. Mutant: compare Last instead of the revision.
func TestDebounceFlush_TwoArrivalsWithTheSameLastAreToldApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cmu sync.Mutex
		t0 := time.Now()
		cur := t0
		setNow := func(at time.Time) {
			cmu.Lock()
			cur = at
			cmu.Unlock()
		}
		now := func() time.Time {
			cmu.Lock()
			defer cmu.Unlock()
			return cur
		}
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.set("scarf", tasks.SubjectReady)
		var h *harness
		var once sync.Once
		kind := debounceKind("gotham.clues", 2*time.Second, 20*time.Second, func(c *tasks.Common) {
			inner := req.requirement()
			c.Debounce.Requires = &tasks.SubjectRequirement{Name: "clue_logged", Check: func(ctx context.Context, s entity.Ref) (tasks.SubjectState, error) {
				st, err := inner.Check(ctx, s)
				if s.ID == "glove" {
					once.Do(func() {
						setNow(t0) // the second arrival carries the first one's Last exactly
						h.hold("gotham.clues", "glove")
						setNow(t0.Add(3 * time.Second))
					})
				}
				return st, err
			}}
		})
		h = newHarness(t, []tasks.Definition{kind}, func(o *Options) { o.flushStart, o.Now = testFlushStart, now })
		h.hold("gotham.clues", "glove", "scarf") // Last = t0
		setNow(t0.Add(3 * time.Second))          // the window has passed on the executor's clock
		time.Sleep(6 * time.Second)
		synctest.Wait()
		recs, subjects := h.flushedRuns("gotham.clues")
		if len(recs) != 2 {
			t.Fatalf("%d runs %v, want [scarf] then [glove]: the second arrival, with the same Last, was lost", len(recs), subjects)
		}
		var runs [][]string
		for _, s := range subjects {
			runs = append(runs, subjectIDs(s))
		}
		slices.SortFunc(runs, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
		if !slices.EqualFunc(runs, [][]string{{"glove"}, {"scarf"}}, slices.Equal[[]string]) {
			t.Fatalf("runs %v, want glove and scarf in separate runs", runs)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows left", len(rows))
		}
	})
}

// TestDebounceFlush_MaxSubjectsSplitsTheRun (design cell 17): a flush with more
// ready subjects than MaxSubjects enqueues several runs, first arrivals first,
// and the unset default is DefaultDebounceMaxSubjects. Mutant: no split.
func TestDebounceFlush_MaxSubjectsSplitsTheRun(t *testing.T) {
	t.Run("explicit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 20*time.Second,
				func(c *tasks.Common) { c.Debounce.MaxSubjects = 3 })}, withFlushStart)
			var want []string
			for i := 1; i <= 7; i++ {
				id := "clue-" + strconv.Itoa(i)
				want = append(want, id)
				h.hold("gotham.clues", id)
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(3 * time.Second)
			synctest.Wait()
			recs, subjects := h.flushedRuns("gotham.clues")
			if len(recs) != 3 {
				t.Fatalf("%d runs, want 3 (3+3+1)", len(recs))
			}
			// The runs of one batch share a creation time, so their listing order
			// says nothing: order them by their first subject instead.
			var got [][]string
			for _, s := range subjects {
				got = append(got, subjectIDsInOrder(s))
			}
			slices.SortFunc(got, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
			wantRuns := [][]string{want[0:3], want[3:6], want[6:7]}
			if !slices.EqualFunc(got, wantRuns, slices.Equal[[]string]) {
				t.Fatalf("runs carried %v, want first arrivals first, in chunks of 3: %v", got, wantRuns)
			}
			if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
				t.Fatalf("%d rows left", len(rows))
			}
		})
	})
	t.Run("default", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", 2*time.Second, 20*time.Second)}, withFlushStart)
			for i := 0; i < 2500; i += 250 {
				ids := make([]string, 0, 250)
				for j := i; j < i+250; j++ {
					ids = append(ids, "clue-"+strconv.Itoa(j))
				}
				h.hold("gotham.clues", ids...)
			}
			time.Sleep(3 * time.Second)
			synctest.Wait()
			_, subjects := h.flushedRuns("gotham.clues")
			var sizes []int
			for _, s := range subjects {
				sizes = append(sizes, len(s))
			}
			slices.Sort(sizes)
			if !slices.Equal(sizes, []int{500, tasks.DefaultDebounceMaxSubjects, tasks.DefaultDebounceMaxSubjects}) {
				t.Fatalf("run sizes %v for 2500 subjects, want 500, 1000, 1000", sizes)
			}
		})
	})
}

func subjectIDsInOrder(refs []entity.Ref) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.ID
	}
	return out
}

// TestDebounce_RestoreSweepDropsTheFlushRunAndKeepsHeldRows: a restored store
// can hold a Debounce kind's unfinished run and rows still being held. The sweep
// ends the run interrupted_dropped, as any system-started one, and leaves the
// rows: they are subjects that still want a check, and the next boot reloads them.
func TestDebounce_RestoreSweepDropsTheFlushRunAndKeepsHeldRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Hour, 2*time.Hour)}, withFlushStart)
		h.hold("gotham.clues", "glove", "cufflink")
		held := h.heldRowsOf("gotham.clues")
		if len(held) != 2 {
			t.Fatalf("%d held rows before the sweep, want 2", len(held))
		}
		// The restore hook sweeps before the executor runs. A running one would
		// dispatch the queued run below while the sweep reads it.
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatalf("shutdown: %v", err)
		}
		f := &sweepFx{t: t, stores: h.stores, ks: h.ks, st: taskstore.New(h.ks), now: time.Now(), kind: "gotham.clues"}
		run := f.put(tasks.StateQueued, tasks.Actor{AuthMethod: systemMethod, System: "gotham"}, "debounce")

		counts, err := SweepRestoredRuns(context.Background(), f.deps())
		if err != nil {
			t.Fatal(err)
		}
		if counts[CountRunsDropped] != 1 {
			t.Errorf("counts = %v, want one dropped run", counts)
		}
		got, err := h.stores.Runs.Get(context.Background(), run)
		if err != nil || got.State != tasks.StateInterruptedDropped || got.Reason != ReasonRestoreDropped {
			t.Errorf("the flush run after the sweep: %s %q (%v), want interrupted_dropped with the restore reason", got.State, got.Reason, err)
		}
		if after := h.heldRowsOf("gotham.clues"); !reflect.DeepEqual(after, held) {
			t.Errorf("held rows after the sweep = %+v, want %+v", after, held)
		}
	})
}
