// file: internal/books/cutover/m4/bigrun_test.go
// version: 0.1.0
// guid: 8f4c1d6e-2a75-4b39-9e03-5d7b6a1c2e94
// last-edited: 2026-12-07

package m4_test

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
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

// A run whose rows exceed RunBatchBytes is imported over several batches, its
// log lines in portions, and ends exactly where an import in one batch ends:
// the same task keyspace byte for byte, no row of HEAD's left. The 2026-12-07
// rehearsal on a production copy failed on one run that made a 717 MB batch.
func TestCutover_BigRunImportsInPortions(t *testing.T) {
	want, err := newRig(t, withRuns(nil, bigRunSpecs()...)).run(t)
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t, withRuns(nil, bigRunSpecs()...), func(r *rig) { r.runBatch = 2000 })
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
}

// The portioned import resumes from a kill at every one of its batches, the
// boot failing there or the power cut there, and ends where an uninterrupted
// import ends: the record imported once, every log line once under the number
// an uninterrupted import gives it.
func TestCutover_BigRunResumesFromEveryPortion(t *testing.T) {
	opts := func(extra ...func(*rig)) []func(*rig) {
		return append([]func(*rig){withRuns(nil, bigRunSpecs()...), func(r *rig) {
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
				n := 0
				r := newRig(t, opts(func(r *rig) {
					r.imp.onRunData = func(tasks.RunID, tasks.RunData) error {
						if n++; n != k {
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
