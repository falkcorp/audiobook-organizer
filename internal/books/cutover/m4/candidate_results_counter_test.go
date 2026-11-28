// file: internal/books/cutover/m4/candidate_results_counter_test.go
// version: 0.1.0
// guid: 120081f6-c5e9-4e70-a0fd-e1bbdf5f77c8
// last-edited: 2026-11-28

package m4_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m4"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

// v1CandidateCensusSeed is the shape of the rehearsal's census on a small
// scale: two v1 operations of HEAD's real candidate-fetch type, with 3 and 4
// op_result: rows (and a log line, a summary, a checkpoint and a checkpoint
// journal row each), plus one v1 operation of another type that quarantines
// with 5 op_result: rows of its own. None of the three has a v3 record.
func v1CandidateCensusSeed() map[string]string {
	done := epoch.Add(time.Hour)
	raw := map[string]string{}
	for _, o := range []v1Op{
		{id: runID(1), typ: "metadata_candidate_fetch", status: "completed", done: &done, logs: 1, results: 3, summary: true, state: true, journal: true},
		{id: runID(2), typ: "metadata_candidate_fetch", status: "completed", done: &done, logs: 1, results: 4, summary: true, state: true, journal: true},
		{id: runID(3), typ: "library_scan_not_a_kind", status: "completed", done: &done, logs: 1, results: 5, summary: true, state: true, journal: true},
	} {
		o.put(raw)
	}
	return raw
}

// Rows of that seed: per run, the operation, 1 log line, the summary, the
// checkpoint and the journal row (5) plus its op_result: rows.
const v1CandidateCensusRows = (5 + 3) + (5 + 4) + (5 + 5)

func requireItems(t *testing.T, label string, items map[string]int64, want map[string]int64) {
	t.Helper()
	for outcome, n := range want {
		if items[outcome] != n {
			t.Errorf("%s: %s = %d, want %d (all: %v)", label, outcome, items[outcome], n, items)
		}
	}
}

// TestCandidateResultCarry_CountsV1ResultRowsThroughTheRunner: through the real
// runner, the migration's report (what core/kernel RecordMetrics emits as
// storage_data_migration_items_total{migration, outcome}) carries
// v1-candidate-fetch-quarantined = 2 and v1-candidate-fetch-results-quarantined
// = 7 for two candidate-fetch runs of 3 and 4 op_result: rows and an unrelated
// quarantined run of 5. The generic quarantined outcome counts every row of all
// three runs (the named counters overlay it, they do not replace it), and that
// number is the number of quarantine records. Nothing is carried.
func TestCandidateResultCarry_CountsV1ResultRowsThroughTheRunner(t *testing.T) {
	r := newRig(t, withRaw(v1CandidateCensusSeed()))
	r.runObserve(t, func(ctx context.Context, s *snap) {
		if s.State != "done" || len(s.Left) != 0 || len(s.Verify.Failures) != 0 {
			t.Fatalf("state %q, left %v, verify %+v\n%s", s.State, keysOf(s.Left), s.Verify, r.logs)
		}
		if len(s.Quarantine) != v1CandidateCensusRows || len(s.Candidates) != 0 {
			t.Fatalf("quarantined %d rows and carried %d, want %d and none", len(s.Quarantine), len(s.Candidates), v1CandidateCensusRows)
		}
	})
	// The strings are spelled out: the rehearsal harness (F3-07) and the metric
	// read them by value, so a changed constant must fail here.
	if cutover.TasksCutoverID != "books.tasks-cutover" ||
		m4.OutcomeV1CandidateFetchQuarantined != "v1-candidate-fetch-quarantined" ||
		m4.OutcomeV1CandidateFetchResultsQuarantined != "v1-candidate-fetch-results-quarantined" {
		t.Fatalf("the migration id or an outcome name changed: %q %q %q", cutover.TasksCutoverID,
			m4.OutcomeV1CandidateFetchQuarantined, m4.OutcomeV1CandidateFetchResultsQuarantined)
	}
	items := r.items["books.tasks-cutover"]
	requireItems(t, "flip boot", items, map[string]int64{
		"v1-candidate-fetch-quarantined":         2,
		"v1-candidate-fetch-results-quarantined": 7,
		"candidate-results-carried":              0,
		"quarantined":                            v1CandidateCensusRows,
	})
	if datamigrate.OutcomeQuarantined != "quarantined" {
		t.Errorf("the generic outcome is %q, the rehearsal reads \"quarantined\"", datamigrate.OutcomeQuarantined)
	}
}

// TestCandidateResultCarry_V1ResultCounterSurvivesCrashes: killed at every row
// the step is handed (before and after its work, error and power cut), the
// killed boot's report and the resumed boot's report together hold each named
// counter exactly once: 2 runs and 7 result rows, never more. A chunk that was
// not committed folds no count, and a committed run is not stepped again, so
// the counter resumes the way OutcomeV1CandidateFetchQuarantined does: a boot
// reports the chunks it committed. The sum is what the rehearsal's must-pass
// line has to add up when the flip boot is itself a resumed one.
func TestCandidateResultCarry_V1ResultCounterSurvivesCrashes(t *testing.T) {
	opts := []func(*rig){withRaw(v1CandidateCensusSeed()), func(r *rig) {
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
	if _, err := ref.runWith(t, crashClone(seeded), dm); err != nil {
		t.Fatalf("the oracle: %v\n%s", err, ref.logs)
	}
	requireItems(t, "oracle", ref.items[cutover.TasksCutoverID], map[string]int64{
		m4.OutcomeV1CandidateFetchQuarantined:        2,
		m4.OutcomeV1CandidateFetchResultsQuarantined: 7,
	})

	for _, power := range []bool{false, true} {
		for _, before := range []bool{true, false} {
			for i := range steps {
				label := fmt.Sprintf("power=%v before=%v row %d", power, before, i)
				r := newRig(t, opts...)
				fsys := crashClone(seeded)
				cut := fsys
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
					t.Fatalf("%s: the killed boot finished", label)
				}
				killed := r.items[cutover.TasksCutoverID]

				resumed := newRig(t, opts...)
				got, err := resumed.runOn(t, crashClone(cut))
				if err != nil || got.State != "done" {
					t.Fatalf("%s: resumed boot: %v (state %q)\n%s", label, err, got.State, resumed.logs)
				}
				after := resumed.items[cutover.TasksCutoverID]
				for outcome, want := range map[string]int64{
					m4.OutcomeV1CandidateFetchQuarantined:        2,
					m4.OutcomeV1CandidateFetchResultsQuarantined: 7,
				} {
					if sum := killed[outcome] + after[outcome]; sum != want {
						t.Errorf("%s: %s: killed boot %d + resumed boot %d = %d, want %d", label, outcome, killed[outcome], after[outcome], sum, want)
					}
				}
			}
		}
	}
}
