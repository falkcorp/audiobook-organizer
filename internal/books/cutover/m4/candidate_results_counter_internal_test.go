// file: internal/books/cutover/m4/candidate_results_counter_internal_test.go
// version: 0.1.0
// guid: 440fa244-4e7d-423c-8959-7292e98d2c57
// last-edited: 2026-11-28

package m4

import (
	"log/slog"
	"testing"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

// v1RunWithHistory is v1RunRows plus one row of every other family a v1
// operation owns (a log line, the summary, the checkpoint and a checkpoint
// journal row), so a counter that counts "every row but the driver" counts more
// than the op_result: rows and fails the cell that reads it.
func v1RunWithHistory(t *testing.T, id, typ string, results map[string]string) *runRows {
	t.Helper()
	rr := v1RunRows(t, id, typ, results)
	rr.log1 = []storage.KV{{Key: []byte("operationlog:" + id + ":1:1"), Value: []byte(`{"message":"Year One"}`)}}
	rr.sum1 = &storage.KV{Key: []byte("opsummary:" + id), Value: []byte(`{"id":"` + id + `"}`)}
	rr.state1 = &storage.KV{Key: []byte("opstate:" + id), Value: []byte(`{"phase":"scan"}`)}
	rr.jrnl1 = []storage.KV{{Key: []byte("opstate:" + id + ":params"), Value: []byte(`{"chunk":4}`)}}
	return rr
}

// TestCandidateResultCarry_QuarantineCountsEachV1ResultRow: quarantining two v1
// runs of HEAD's real candidate-fetch type with 3 and 4 op_result: rows (each
// also owning a log line, a summary, a checkpoint and a journal row), and one
// run of another type with 5 op_result: rows, counts
// OutcomeV1CandidateFetchQuarantined 2 times and
// OutcomeV1CandidateFetchResultsQuarantined 7 times: one per op_result: row of
// a candidate-fetch run, no driver, no other family's row, nothing of the other
// type's run. Every row of every run is still quarantined.
func TestCandidateResultCarry_QuarantineCountsEachV1ResultRow(t *testing.T) {
	m := &Migration{logger: slog.New(slog.DiscardHandler)}
	sink := &countingSink{sets: map[string]string{}, counts: map[string]int{}}
	w := datamigrate.NewStepWriter(sink, sink)
	rows := func(n int) map[string]string {
		out := map[string]string{}
		for _, book := range []string{"year-one", "the-long-halloween", "hush", "knightfall", "no-mans-land"}[:n] {
			out[book] = `{"status":"matched"}`
		}
		return out
	}
	for _, run := range []*runRows{
		v1RunWithHistory(t, "R1", headV1CandidateFetchType, rows(3)),
		v1RunWithHistory(t, "R2", headV1CandidateFetchType, rows(4)),
		v1RunWithHistory(t, "R3", "library_scan_not_a_kind", rows(5)),
	} {
		if c, why := convert(run); c != nil || why == "" {
			t.Fatalf("run %s must quarantine, not convert: %+v %q", run.id, c, why)
		}
		if err := m.quarantineRun(run, w, reasonKind); err != nil {
			t.Fatal(err)
		}
	}
	if got := sink.counts[OutcomeV1CandidateFetchQuarantined]; got != 2 {
		t.Errorf("%s = %d, want 2 (one per candidate-fetch run)", OutcomeV1CandidateFetchQuarantined, got)
	}
	if got := sink.counts[OutcomeV1CandidateFetchResultsQuarantined]; got != 7 {
		t.Errorf("%s = %d, want 7 (the op_result: rows of the two candidate-fetch runs: 3 + 4)", OutcomeV1CandidateFetchResultsQuarantined, got)
	}
	// Per run: 1 driver + 1 log + 1 summary + 1 checkpoint + 1 journal + results.
	if want := (5 + 3) + (5 + 4) + (5 + 5); len(sink.quarantine) != want {
		t.Errorf("quarantined %d rows, want all %d of the three runs", len(sink.quarantine), want)
	}
	if len(sink.sets) != 0 {
		t.Errorf("a quarantined run staged %v", sink.sets)
	}
}

// TestCandidateResultCarry_ResultCounterNeedsAV1CandidateFetchRun: a run that
// does not satisfy isHeadV1CandidateFetch (another type, or a run with a v3
// record) counts none of its op_result: rows, however many it owns.
func TestCandidateResultCarry_ResultCounterNeedsAV1CandidateFetchRun(t *testing.T) {
	m := &Migration{logger: slog.New(slog.DiscardHandler)}
	sink := &countingSink{sets: map[string]string{}, counts: map[string]int{}}
	rr := v1RunWithHistory(t, "R9", "library_scan_not_a_kind", map[string]string{"hush": `{}`, "knightfall": `{}`})
	if err := m.quarantineRun(rr, datamigrate.NewStepWriter(sink, sink), reasonKind); err != nil {
		t.Fatal(err)
	}
	if len(sink.counts) != 0 {
		t.Errorf("another type's run counted %v, want nothing", sink.counts)
	}
}
