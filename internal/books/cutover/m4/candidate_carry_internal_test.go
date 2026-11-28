// file: internal/books/cutover/m4/candidate_carry_internal_test.go
// version: 0.1.0
// guid: 5e8b2d70-a1c4-4937-b6f2-0d3a9c7e4158
// last-edited: 2026-11-28

package m4

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	"github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

// TestCandidateResultCarry_PrefixIsTheStores: the frozen family prefix and
// kind are books' own. A rename of either in the store or the kind map fails
// here instead of carrying rows to a family nothing reads.
func TestCandidateResultCarry_PrefixIsTheStores(t *testing.T) {
	if prefixCandidateResult != store.CandidateResultPrefix {
		t.Errorf("prefixCandidateResult = %q, the store's family is %q", prefixCandidateResult, store.CandidateResultPrefix)
	}
	tg, err := kindrename.Resolve("metadata.candidate-fetch")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := tg.ForRun(nil)
	if err != nil {
		t.Fatal(err)
	}
	if rt.Kind != CandidateFetchKind {
		t.Errorf("HEAD's metadata.candidate-fetch converts to %q, CandidateFetchKind is %q", rt.Kind, CandidateFetchKind)
	}
}

// v1RunRows is a v1 operation of type typ with one op_result: row per book.
// "metadata.candidate-fetch" is the dotted spelling the kind map converts; HEAD's
// own writer emits "metadata_candidate_fetch" (headV1CandidateFetchType), which
// quarantines.
func v1RunRows(t *testing.T, id, typ string, results map[string]string) *runRows {
	t.Helper()
	op, err := json.Marshal(store.Operation{ID: id, Type: typ, Status: "completed", CreatedAt: time.Date(2026, 11, 5, 3, 0, 0, 0, time.UTC), CompletedAt: new(time.Date(2026, 11, 5, 4, 0, 0, 0, time.UTC))})
	if err != nil {
		t.Fatal(err)
	}
	rr := &runRows{id: id, op1: &storage.KV{Key: []byte("operation:" + id), Value: op}}
	for book, raw := range results {
		rr.res1 = append(rr.res1, storage.KV{Key: []byte("op_result:" + id + ":" + book), Value: []byte(raw)})
	}
	return rr
}

// TestCandidateResultCarry_ConvertSplitsByKind: a candidate-fetch run's result
// rows are carried to the family byte for byte and get NO head-v1-result
// checkpoint copy; any other kind's rows keep the checkpoint copy and carry
// nothing.
func TestCandidateResultCarry_ConvertSplitsByKind(t *testing.T) {
	results := map[string]string{
		"book-1": `{"id": 1,  "operation_id":"R1","book_id":"book-1","result_json":"{\"title\":\"Year One\"}","status":"matched"}`,
		"book-2": `{"status":"no_match","book_id":"book-2"}`,
	}
	c, why := convert(v1RunRows(t, "R1", "metadata.candidate-fetch", results))
	if why != "" {
		t.Fatalf("convert: %s", why)
	}
	if len(c.candidates) != 2 {
		t.Fatalf("carried %d rows, want 2", len(c.candidates))
	}
	for _, cr := range c.candidates {
		book := strings.TrimPrefix(cr.key, "metadata_candidate_result:R1:")
		if want, ok := results[book]; !ok || string(cr.raw) != want {
			t.Errorf("carried %q = %q, want the HEAD bytes %q", cr.key, cr.raw, want)
		}
	}
	for name := range c.data.Checkpoints {
		if strings.HasPrefix(name, CheckpointV1ResultPrefix) {
			t.Errorf("a candidate-fetch run kept the checkpoint copy %q", name)
		}
	}

	c, why = convert(v1RunRows(t, "R2", "dedup.book-scan", results))
	if why != "" {
		t.Fatalf("convert: %s", why)
	}
	if len(c.candidates) != 0 {
		t.Errorf("a dedup.book-scan run carried %d candidate rows", len(c.candidates))
	}
	for book, want := range results {
		if got := string(c.data.Checkpoints[CheckpointV1ResultPrefix+book]); got != want {
			t.Errorf("checkpoint for %s = %q, want %q", book, got, want)
		}
	}
}

// countingSink records what carryCandidates stages, and what a quarantine sets
// aside and why.
type countingSink struct {
	sets       map[string]string
	counts     map[string]int
	quarantine map[string]string // key -> reason
}

func (s *countingSink) Quarantine(key, _ []byte, reason string) error {
	if s.quarantine == nil {
		s.quarantine = map[string]string{}
	}
	s.quarantine[string(key)] = reason
	return nil
}
func (s *countingSink) Batch() *storage.Batch { return nil }

func (s *countingSink) Set(k, v []byte) error               { s.sets[string(k)] = string(v); return nil }
func (s *countingSink) Delete([]byte) error                 { return nil }
func (s *countingSink) SetIfAbsent(_, _ []byte) error       { return nil }
func (s *countingSink) SetIfUnchanged(_, _, _ []byte) error { return nil }
func (s *countingSink) DeleteIfUnchanged(_, _ []byte) error { return nil }
func (s *countingSink) Hold([]byte, string)                 {}
func (s *countingSink) Count(o string)                      { s.counts[o]++ }

// TestCandidateResultCarry_StagesAndCountsEachRow: every carried row is one Set
// of its own key with its own bytes and one candidate-results-carried count; a
// run with none stages and counts nothing.
func TestCandidateResultCarry_StagesAndCountsEachRow(t *testing.T) {
	c, why := convert(v1RunRows(t, "R1", "metadata.candidate-fetch", map[string]string{"b1": `{"a":1}`, "b2": `{"a":2}`, "b3": `{"a":3}`}))
	if why != "" {
		t.Fatal(why)
	}
	sink := &countingSink{sets: map[string]string{}, counts: map[string]int{}}
	if _, err := carryCandidates(datamigrate.NewStepWriter(sink, nil), c); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"metadata_candidate_result:R1:b1": `{"a":1}`,
		"metadata_candidate_result:R1:b2": `{"a":2}`,
		"metadata_candidate_result:R1:b3": `{"a":3}`,
	}
	if len(sink.sets) != 3 {
		t.Fatalf("staged %v, want %v", sink.sets, want)
	}
	for k, v := range want {
		if sink.sets[k] != v {
			t.Errorf("staged %q = %q, want %q", k, sink.sets[k], v)
		}
	}
	if sink.counts[OutcomeCandidateResultsCarried] != 3 {
		t.Errorf("counted %d, want 3: %v", sink.counts[OutcomeCandidateResultsCarried], sink.counts)
	}

	none, _ := convert(v1RunRows(t, "R2", "metadata.candidate-fetch", nil))
	sink = &countingSink{sets: map[string]string{}, counts: map[string]int{}}
	if _, err := carryCandidates(datamigrate.NewStepWriter(sink, nil), none); err != nil || len(sink.sets) != 0 || len(sink.counts) != 0 {
		t.Errorf("a run with no results staged %v counted %v (err %v)", sink.sets, sink.counts, err)
	}
}

// TestCandidateResultCarry_QuarantineCountsHeadV1Runs: a quarantined v1 run of
// HEAD's real candidate-fetch type is counted once under
// OutcomeV1CandidateFetchQuarantined, the number the rehearsal reads; the same
// run of another type, and a run that converts (the dotted spelling), are not.
// Quarantining stages no family row and counts nothing carried.
func TestCandidateResultCarry_QuarantineCountsHeadV1Runs(t *testing.T) {
	results := map[string]string{"book-1": `{"a":1}`, "book-2": `{"a":2}`}
	m := &Migration{logger: slog.New(slog.DiscardHandler)}
	quarantine := func(typ string) *countingSink {
		t.Helper()
		rr := v1RunRows(t, "R1", typ, results)
		if c, why := convert(rr); c != nil {
			if typ == headV1CandidateFetchType {
				t.Fatalf("%s converts: %+v", typ, c)
			}
			return nil
		} else if why == "" {
			t.Fatalf("%s: neither converted nor quarantined", typ)
		}
		sink := &countingSink{sets: map[string]string{}, counts: map[string]int{}}
		if err := m.quarantineRun(rr, datamigrate.NewStepWriter(sink, sink), reasonKind); err != nil {
			t.Fatal(err)
		}
		return sink
	}
	real := quarantine(headV1CandidateFetchType)
	if real.counts[OutcomeV1CandidateFetchQuarantined] != 1 || real.counts[OutcomeCandidateResultsCarried] != 0 || len(real.sets) != 0 {
		t.Errorf("real spelling: counts %v, sets %v; want one v1 candidate-fetch quarantine, nothing carried or staged", real.counts, real.sets)
	}
	if len(real.quarantine) != 3 {
		t.Errorf("real spelling quarantined %v, want the operation row and its two op_result: rows", real.quarantine)
	}
	if other := quarantine("library_scan_not_a_kind"); other.counts[OutcomeV1CandidateFetchQuarantined] != 0 {
		t.Errorf("another type was counted as a candidate-fetch quarantine: %v", other.counts)
	}
	if quarantine("metadata.candidate-fetch") != nil {
		t.Error("the dotted spelling must convert, not quarantine")
	}
}

// TestCandidateResultCarry_QuarantinesAndCountsUndecodableRows: a result row that
// does not decode is not staged: it is quarantined with its own bytes, counted
// by name, and handed back so the delete loop leaves it alone. The decodable
// rows of the same run are still carried and counted carried.
func TestCandidateResultCarry_QuarantinesAndCountsUndecodableRows(t *testing.T) {
	good := `{"book_id":"b1","status":"matched"}`
	c, why := convert(v1RunRows(t, "R1", "metadata.candidate-fetch", map[string]string{
		"b1": good, "b2": `{not json`, "b3": `{"id":"seven"}`, "b4": `{"status":"no_match"}`,
	}))
	if why != "" {
		t.Fatal(why)
	}
	sink := &countingSink{sets: map[string]string{}, counts: map[string]int{}}
	bad, err := carryCandidates(datamigrate.NewStepWriter(sink, sink), c)
	if err != nil {
		t.Fatal(err)
	}
	wantSets := map[string]string{"metadata_candidate_result:R1:b1": good, "metadata_candidate_result:R1:b4": `{"status":"no_match"}`}
	if len(sink.sets) != len(wantSets) {
		t.Errorf("staged %v, want only %v", sink.sets, wantSets)
	}
	for k, v := range wantSets {
		if sink.sets[k] != v {
			t.Errorf("staged %q = %q, want %q", k, sink.sets[k], v)
		}
	}
	if sink.counts[OutcomeCandidateResultsCarried] != 2 || sink.counts[OutcomeCandidateResultsQuarantined] != 2 {
		t.Errorf("counts %v, want 2 carried and 2 quarantined", sink.counts)
	}
	wantBad := []string{"op_result:R1:b2", "op_result:R1:b3"}
	if len(bad) != 2 || !bad[wantBad[0]] || !bad[wantBad[1]] {
		t.Errorf("handed back %v, want %v", bad, wantBad)
	}
	for _, k := range wantBad {
		if sink.quarantine[k] != reasonCandidateRow {
			t.Errorf("%s quarantined as %q, want %q", k, sink.quarantine[k], reasonCandidateRow)
		}
	}
}

// TestCandidateResultCarry_DecodeAgreesWithTheStores: the carry's frozen decode
// shape accepts and refuses exactly the rows store.OperationResult does, the
// decode GetCandidateResults fails closed on. A drift in either would carry a
// row the reader then refuses, or quarantine one it would read.
func TestCandidateResultCarry_DecodeAgreesWithTheStores(t *testing.T) {
	for _, raw := range []string{
		`{"id": 1,  "operation_id":"R1","book_id":"b1","result_json":"{}","status":"matched","created_at":"2026-11-05T03:00:00Z"}`,
		`{}`, `{"status":"no_match"}`, `null`,
		`{not json`, ``, `[]`, `"text"`, `7`,
		`{"id":"seven"}`, `{"result_json":{"a":1}}`, `{"created_at":"last Tuesday"}`, `{"book_id":3}`,
	} {
		var frozen candidateRowShape
		var live store.OperationResult
		f, l := json.Unmarshal([]byte(raw), &frozen) == nil, json.Unmarshal([]byte(raw), &live) == nil
		if f != l {
			t.Errorf("row %q: the carry's shape decodes=%v, store.OperationResult decodes=%v", raw, f, l)
		}
	}
}
