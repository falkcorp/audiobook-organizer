// file: internal/books/cutover/m4/bigrun_test.go
// version: 0.2.1
// guid: 8f4c1d6e-2a75-4b39-9e03-5d7b6a1c2e94
// last-edited: 2026-12-07

package m4_test

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/tasks"
)

// bigRunSpecs are a run with many log lines of every family (v3, v2 log and
// error) beside smaller runs.
func bigRunSpecs() []runSpec {
	done := epoch.Add(time.Hour)
	return []runSpec{
		{id: runID(1), def: "library.scan", st: "succeeded", completed: new(done), evts: 3, items: 2, logs: 40,
			v2op: true, v2state: true, v2logs: 60, v2errs: 20, ckpt: true},
		{id: runID(2), def: "library.scan", st: "succeeded", completed: new(done), evts: 2, logs: 2, v2op: true, v2logs: 1},
		{id: runID(3), def: "dedup.book-scan", st: "failed", completed: new(done), evts: 1, v2op: true, v2errs: 2},
	}
}

// bigDataSeeds are runs whose bulk is not log lines: a v1 operation with
// hundreds of per-book results (the 2026-12-07 second rehearsal: a
// scan-composer-tags operation with 465,477 results, a 467 MB batch with its
// record), and a v3 Fixer run with many plan rows, item outcomes and marks.
func bigDataSeeds() func(*rig) {
	done := epoch.Add(time.Hour)
	raw := map[string]string{}
	v1Op{id: runID(7), typ: "maintenance:scan-composer-tags", status: "completed", done: &done, logs: 3, results: 300, summary: true}.put(raw)
	return func(r *rig) {
		withRuns(nil, runSpec{id: runID(8), def: "library.scan", st: "succeeded", completed: new(done), evts: 2, items: 60, rows: 60, rowmarks: 20, marks: 10, logs: 2, v2op: true})(r)
		withRaw(raw)(r)
	}
}

// bigRunCells are the stores the big-run tests import: many log lines, and
// much else.
var bigRunCells = []struct {
	name string
	seed func() func(*rig)
}{
	{"log-lines", func() func(*rig) { return withRuns(nil, bigRunSpecs()...) }},
	{"results-and-rows", bigDataSeeds},
}

// A run whose rows exceed RunBatchBytes is imported over several batches, its
// data and its log lines in portions, and ends exactly where an import in one
// batch ends: the same task keyspace byte for byte, no row of HEAD's left. The
// 2026-12-07 rehearsals on a production copy failed on one run that made a 717
// MB batch (log lines) and on one that made a 467 MB batch (v1 results).
func TestCutover_BigRunImportsInPortions(t *testing.T) {
	for _, cell := range bigRunCells {
		t.Run(cell.name, func(t *testing.T) { bigRunImportsInPortions(t, cell.seed) })
	}
}

func bigRunImportsInPortions(t *testing.T, seed func() func(*rig)) {
	want, err := newRig(t, seed()).run(t)
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, seed(), func(r *rig) { r.runBatch = 2000 })
	got, err := r.run(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, r.logs)
	}
	if got.State != "done" || len(got.Left) != 0 {
		t.Fatalf("state %q, %d source rows left: %v", got.State, len(got.Left), keysOf(got.Left))
	}
	if !reflect.DeepEqual(got.Tasks, want.Tasks) {
		t.Errorf("the portioned import differs from the one-batch import:\n%s", diffMaps(got.Tasks, want.Tasks))
	}
	if n := r.imp.runData; n < 4 {
		t.Errorf("%d RunData calls: the big run was not imported in portions", n)
	}
	if !strings.Contains(r.logs.String(), "imported in portions") {
		t.Errorf("no big run was logged:\n%s", r.logs)
	}
	parts := 0
	for _, m := range regexp.MustCompile(`data_parts=(\d+)`).FindAllStringSubmatch(r.logs.String(), -1) {
		n, _ := strconv.Atoi(m[1])
		parts = max(parts, n)
	}
	if parts < 2 {
		t.Errorf("no big run's data (beside its log lines) was cut into parts:\n%s", r.logs)
	}
}

// The portioned import resumes from a kill at every one of its batches, the
// boot failing there or the power cut there, and ends where an uninterrupted
// import ends: the record imported once, every log line once under the number
// an uninterrupted import gives it.
func TestCutover_BigRunResumesFromEveryPortion(t *testing.T) {
	for _, cell := range bigRunCells {
		t.Run(cell.name, func(t *testing.T) { bigRunResumesFromEveryPortion(t, cell.seed) })
	}
}

func bigRunResumesFromEveryPortion(t *testing.T, seed func() func(*rig)) {
	opts := func(extra ...func(*rig)) []func(*rig) {
		return append([]func(*rig){seed(), func(r *rig) {
			r.runBatch = 2000
			r.chunkItems = 5
		}}, extra...)
	}
	seeded := newRig(t, opts()...).seed(t)
	ref := newRig(t, opts()...)
	want, err := ref.runOn(t, crashClone(seeded))
	if err != nil {
		t.Fatalf("uninterrupted boot: %v\n%s", err, ref.logs)
	}
	calls := ref.imp.runData
	if calls < 4 {
		t.Fatalf("%d RunData calls: the big run was not imported in portions", calls)
	}
	carried := 0
	for _, power := range []bool{false, true} {
		for k := 1; k <= calls; k++ {
			t.Run(fmt.Sprintf("power_%v/rundata_%02d", power, k), func(t *testing.T) {
				fsys := crashClone(seeded)
				var cut *vfs.MemFS
				// The step's shards run in parallel: two big runs call
				// RunData from two workers.
				var n atomic.Int64
				r := newRig(t, opts(func(r *rig) {
					r.imp.onRunData = func(tasks.RunID, tasks.RunData) error {
						if n.Add(1) != int64(k) {
							return nil
						}
						if power {
							cut = crashClone(fsys)
						}
						return errKilled
					}
				})...)
				if _, err := r.runOn(t, fsys); !errors.Is(err, errKilled) {
					t.Fatalf("the killed boot returned %v, want the injected kill", err)
				}
				target := vfs.FS(fsys)
				if power {
					target = cut
				}
				r2 := newRig(t, opts()...)
				got, err := r2.runOn(t, target)
				if err != nil {
					t.Fatalf("resumed boot: %v\n%s", err, r2.logs)
				}
				if got.State != "done" || len(got.Left) != 0 {
					t.Fatalf("state %q, %d source rows left: %v", got.State, len(got.Left), keysOf(got.Left))
				}
				if !reflect.DeepEqual(got.Tasks, want.Tasks) {
					t.Errorf("the task keyspace differs from an uninterrupted boot's:\n%s", diffMaps(got.Tasks, want.Tasks))
				}
				if len(got.Quarantine) != len(want.Quarantine) {
					t.Errorf("quarantine = %+v, want %+v", got.Quarantine, want.Quarantine)
				}
				if strings.Contains(r2.logs.String(), "part imported by an earlier boot is carried on") {
					carried++
				}
			})
		}
	}
	// A kill after the record's batch leaves a run part imported: most kills
	// must have exercised the carry-on path, not only a clean restart.
	if carried < calls {
		t.Errorf("only %d of %d resumed boots carried a part-imported run on", carried, 2*calls)
	}
}
