// file: internal/books/cutover/m4/candidate_carry_test.go
// version: 0.1.0
// guid: 91c6e3a4-7d02-4b58-a3f9-1e4b8d5c2076
// last-edited: 2026-11-28

package m4_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// candidateRows are HEAD's per-book result rows as bytes the carry must not
// touch: odd spacing and key order that a decode-and-re-encode would change.
func candidateRows(run string) map[string]string {
	return map[string]string{
		"op_result:" + run + ":book-1": `{"id": 1,  "operation_id":"` + run + `","book_id":"book-1","result_json":"{\"title\":\"Year One\"}","status":"matched","created_at":"2026-11-05T03:00:00Z"}`,
		"op_result:" + run + ":book-2": `{"status":"no_match","book_id":"book-2","operation_id":"` + run + `"}`,
	}
}

func familyOf(run string) map[string]string {
	out := map[string]string{}
	for k, v := range candidateRows(run) {
		out[strings.Replace(k, "op_result:", "metadata_candidate_result:", 1)] = v
	}
	return out
}

func mergeInto(dst map[string]string, srcs ...map[string]string) {
	for _, s := range srcs {
		for k, v := range s {
			dst[k] = v
		}
	}
}

func candidateSeed() (map[string]string, []runSpec) {
	done := epoch.Add(time.Hour)
	raw := map[string]string{}
	// Run 1: a v1 operation whose Type is the dotted definition id
	// "metadata.candidate-fetch". HEAD's v1 writer never emits that spelling
	// (its type is "metadata_candidate_fetch", which is quarantined, see
	// TestCandidateResultCarry_RealV1SpellingIsQuarantined); the fixture only
	// exercises the v1 convert path of the carry. Run 2: a v3 run of the
	// metadata.candidate-fetch definition. Run 3: a v3 run of another kind with
	// result rows of its own.
	v1Op{id: runID(1), typ: "metadata.candidate-fetch", status: "completed", done: &done}.put(raw)
	mergeInto(raw, candidateRows(runID(1)), candidateRows(runID(2)), candidateRows(runID(3)))
	specs := []runSpec{
		{id: runID(2), def: "metadata.candidate-fetch", st: "succeeded", completed: &done, v2op: true},
		{id: runID(3), def: "library.scan", st: "succeeded", completed: &done, v2op: true},
	}
	return raw, specs
}

// TestCandidateResultCarry_EndToEnd: through the real runner, the op_result:
// rows of a candidate-fetch run (a v1 operation of the dotted type, and a
// v2/v3 run of the definition) land under
// metadata_candidate_result:<run>:<book> byte for byte and get no
// head-v1-result checkpoint; another kind's rows keep the checkpoint and carry
// nothing; no op_result: row is left and Verify is clean.
func TestCandidateResultCarry_EndToEnd(t *testing.T) {
	raw, specs := candidateSeed()
	r := newRig(t, withRuns(nil, specs...), withRaw(raw))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if s.State != "done" || len(s.Left) != 0 || len(s.Quarantine) != 0 || len(s.Verify.Failures) != 0 {
			t.Fatalf("state %q, left %v, quarantined %+v, verify %+v\n%s", s.State, keysOf(s.Left), s.Quarantine, s.Verify, r.logs)
		}
		want := map[string]string{}
		mergeInto(want, familyOf(runID(1)), familyOf(runID(2)))
		if d := diffMaps(s.Candidates, want); d != "" {
			t.Errorf("the family does not hold exactly the candidate-fetch runs' rows, byte for byte:\n%s", d)
		}
		for _, id := range []string{runID(1), runID(2)} {
			for _, book := range []string{"book-1", "book-2"} {
				if b, ok, err := s.Stores.Runs.Checkpoint(ctx, tasks.RunID(id), "head-v1-result:"+book); err != nil || ok {
					t.Errorf("run %s kept a head-v1-result checkpoint for %s (%q, %v, %v)", id, book, b, ok, err)
				}
			}
		}
		for book, row := range candidateRows(runID(3)) {
			name := "head-v1-result:" + strings.TrimPrefix(book, "op_result:"+runID(3)+":")
			b, ok, err := s.Stores.Runs.Checkpoint(ctx, tasks.RunID(runID(3)), name)
			if err != nil || !ok || string(b) != row {
				t.Errorf("run 3 (library.scan) checkpoint %s = %q, %v, %v; want its rows unchanged", name, b, ok, err)
			}
		}
	})
}

// TestCandidateResultCarry_ResumeAfterCrashIsIdempotent: killed at every row
// the step is handed (before and after its work, error and power cut), the
// resumed boot ends with the same family, the same task keyspace and nothing
// of HEAD's left as an uninterrupted boot. A carry staged outside the run's
// chunk shows here as a missing, doubled or differing row. A Set that is not a
// plain overwrite does not: SetIfAbsent is refused when the write is staged, so
// a chunk that carries with it fails outright, and the cell would fail on the
// error, not on a differing row.
func TestCandidateResultCarry_ResumeAfterCrashIsIdempotent(t *testing.T) {
	raw, specs := candidateSeed()
	opts := []func(*rig){withRuns(nil, specs...), withRaw(raw), func(r *rig) {
		r.chunkItems = 1
		r.parallelism = func(dm *datamigrate.DataMigration) { dm.Parallelism = fixedOne() }
	}}
	seeded := newRig(t, opts...).seed(t)

	ref := newRig(t, opts...)
	dm := ref.migration()
	inner := dm.Step
	var steps int
	dm.Step = func(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
		steps++
		return inner(ctx, kv, w)
	}
	want, err := ref.runWith(t, crashClone(seeded), dm)
	if err != nil || want.State != "done" || len(want.Candidates) != 4 {
		t.Fatalf("the oracle: state %q, %d candidate rows, err %v\n%s", want.State, len(want.Candidates), err, ref.logs)
	}

	for _, power := range []bool{false, true} {
		for _, before := range []bool{true, false} {
			for i := range steps {
				r := newRig(t, opts...)
				fsys := crashClone(seeded)
				var cut = fsys
				dm := r.migration()
				inner := dm.Step
				calls := 0
				dm.Step = func(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
					calls++
					if calls-1 != i {
						return inner(ctx, kv, w)
					}
					if !before {
						if err := inner(ctx, kv, w); err != nil {
							return err
						}
					}
					if power {
						cut = crashClone(fsys)
					}
					return errKilled
				}
				if _, err := r.runWith(t, fsys, dm); err == nil {
					t.Fatalf("power=%v before=%v row %d: the killed boot finished", power, before, i)
				}
				resumed := newRig(t, opts...)
				got, err := resumed.runOn(t, crashClone(cut))
				if err != nil || got.State != "done" {
					t.Fatalf("power=%v before=%v row %d: resumed boot: %v (state %q)\n%s", power, before, i, err, got.State, resumed.logs)
				}
				if d := diffMaps(got.Candidates, want.Candidates); d != "" {
					t.Errorf("power=%v before=%v row %d: the family differs from the uninterrupted boot's:\n%s", power, before, i, d)
				}
				if d := diffMaps(got.Tasks, want.Tasks); d != "" {
					t.Errorf("power=%v before=%v row %d: the task keyspace differs:\n%s", power, before, i, d)
				}
				if len(got.Left) != 0 {
					t.Errorf("power=%v before=%v row %d: left %v", power, before, i, keysOf(got.Left))
				}
			}
		}
	}
}

// TestCandidateResultCarry_VerifyFailsOnALeftOpResult: Verify's source ranges
// include op_result:, so a boot that leaves one (here a row nothing steps)
// fails on it by name, not on some other family.
func TestCandidateResultCarry_VerifyFailsOnALeftOpResult(t *testing.T) {
	raw, specs := candidateSeed()
	r := newRig(t, withRuns(nil, specs...), withRaw(raw), withRaw(map[string]string{"op_result:" + runID(9) + ":book-1": `{}`}))
	dm := r.migration()
	inner := dm.Step
	dm.Step = func(ctx context.Context, kv storage.KV, w *datamigrate.StepWriter) error {
		if strings.HasPrefix(string(kv.Key), "op_result:") {
			return nil // as if the step had no handling for the family
		}
		return inner(ctx, kv, w)
	}
	_, err := r.runWith(t, r.seed(t), dm)
	if err == nil || !strings.Contains(err.Error(), "a row of op_result is still present") {
		t.Fatalf("boot = %v, want Verify to name op_result", err)
	}
}

// quarantinedValueOf is the quarantined row at key, nil if none.
func quarantinedValueOf(qs []quarantined, key string) *quarantined {
	for i := range qs {
		if qs[i].Key == key {
			return &qs[i]
		}
	}
	return nil
}

// TestCandidateResultCarry_QuarantinedRunCarriesNothing: a v3 candidate-fetch
// run whose state the table does not list is quarantined with its op_result:
// rows, which keep their bytes in the quarantine; the family gets none of its
// rows. A healthy candidate-fetch run beside it is carried, so the cell is not
// vacuous.
func TestCandidateResultCarry_QuarantinedRunCarriesNothing(t *testing.T) {
	done := epoch.Add(time.Hour)
	raw := map[string]string{}
	mergeInto(raw, candidateRows(runID(1)), candidateRows(runID(2)))
	specs := []runSpec{
		{id: runID(1), def: "metadata.candidate-fetch", st: "succeeded", completed: &done, v2op: true},
		{id: runID(2), def: "metadata.candidate-fetch", st: "no-such-state", completed: &done, v2op: true},
	}
	r := newRig(t, withRuns(nil, specs...), withRaw(raw))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if s.State != "done" || len(s.Left) != 0 || len(s.Verify.Failures) != 0 {
			t.Fatalf("state %q, left %v, verify %+v\n%s", s.State, keysOf(s.Left), s.Verify, r.logs)
		}
		if d := diffMaps(s.Candidates, familyOf(runID(1))); d != "" {
			t.Errorf("the family holds more or less than the healthy run's rows:\n%s", d)
		}
		for key, want := range candidateRows(runID(2)) {
			q := quarantinedValueOf(s.Quarantine, key)
			if q == nil || q.Value != want || !strings.Contains(q.Reason, "belongs to a run that is quarantined") {
				t.Errorf("the quarantined run's row %s = %+v, want it quarantined with its own bytes %q", key, q, want)
			}
		}
		if q := quarantinedValueOf(s.Quarantine, "opv3:run:"+runID(2)); q == nil || !strings.Contains(q.Reason, "state or stop reason") {
			t.Errorf("the quarantined run's record = %+v, want the state reason", q)
		}
	})
}

// TestCandidateResultCarry_RealV1SpellingIsQuarantined pins what HEAD's own
// data does today: a v1 operation with HEAD's real candidate-fetch Type
// ("metadata_candidate_fetch", internal/metabatch/fetch_ops_index.go) is not a
// spelling the kind map knows, so the run is QUARANTINED with the kind reason,
// its op_result: rows go with it keeping their bytes, and nothing is carried.
// The rehearsal count of these runs is OutcomeV1CandidateFetchQuarantined
// (TestCandidateResultCarry_QuarantineCountsHeadV1Runs); what to do with them
// is decided after that count (ruling 4(d)), and no alias carry exists.
func TestCandidateResultCarry_RealV1SpellingIsQuarantined(t *testing.T) {
	done := epoch.Add(time.Hour)
	raw := map[string]string{}
	v1Op{id: runID(5), typ: "metadata_candidate_fetch", status: "completed", done: &done}.put(raw)
	mergeInto(raw, candidateRows(runID(5)))
	r := newRig(t, withRaw(raw))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if s.State != "done" || len(s.Left) != 0 || len(s.Verify.Failures) != 0 {
			t.Fatalf("state %q, left %v, verify %+v\n%s", s.State, keysOf(s.Left), s.Verify, r.logs)
		}
		if len(s.Candidates) != 0 {
			t.Errorf("the family holds %v, want nothing carried", s.Candidates)
		}
		op := quarantinedValueOf(s.Quarantine, "operation:"+runID(5))
		if op == nil || !strings.Contains(op.Reason, "fails the kind grammar") {
			t.Errorf("the v1 operation = %+v, want it quarantined with the kind reason", op)
		}
		for key, want := range candidateRows(runID(5)) {
			q := quarantinedValueOf(s.Quarantine, key)
			if q == nil || q.Value != want {
				t.Errorf("the run's row %s = %+v, want it quarantined with its own bytes %q", key, q, want)
			}
		}
	})
}

// TestCandidateResultCarry_UndecodableRowIsQuarantined: a row of a candidate-fetch
// run that does not decode as a result never enters the family. Only that row is
// quarantined (its bytes kept, reason named): the run itself is imported and
// its decodable rows are carried, so one rotten row does not hide a run's good
// candidates. Nothing of the run is left under op_result:.
func TestCandidateResultCarry_UndecodableRowIsQuarantined(t *testing.T) {
	done := epoch.Add(time.Hour)
	raw := map[string]string{}
	mergeInto(raw, candidateRows(runID(2)))
	raw["op_result:"+runID(2)+":book-3"] = "{not json"
	specs := []runSpec{{id: runID(2), def: "metadata.candidate-fetch", st: "succeeded", completed: &done, v2op: true}}
	r := newRig(t, withRuns(nil, specs...), withRaw(raw))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if s.State != "done" || len(s.Left) != 0 || len(s.Verify.Failures) != 0 {
			t.Fatalf("state %q, left %v, verify %+v\n%s", s.State, keysOf(s.Left), s.Verify, r.logs)
		}
		if d := diffMaps(s.Candidates, familyOf(runID(2))); d != "" {
			t.Errorf("the family must hold the decodable rows and not the undecodable one:\n%s", d)
		}
		if len(s.Quarantine) != 1 {
			t.Fatalf("quarantined %+v, want exactly the one rotten row (the run is imported)", s.Quarantine)
		}
		q := s.Quarantine[0]
		if q.Key != "op_result:"+runID(2)+":book-3" || q.Value != "{not json" || !strings.Contains(q.Reason, "does not decode as a result") {
			t.Errorf("quarantined %+v, want the undecodable row with its bytes and the named reason", q)
		}
	})
}
