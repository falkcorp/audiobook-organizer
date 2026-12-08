// file: internal/plugins/dedup/rebuild_gold_labels_resume_test.go
// version: 1.0.0
// guid: 3e9a6c12-7f45-4d08-b2e1-8c0d5a4f6b97
// last-edited: 2026-12-08

package dedup

import (
	"context"
	"encoding/json"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// errKilled is the panic killingLabelWriter throws to stop a run mid-write, as
// a process kill would.
type errKilled struct{}

// killingLabelWriter forwards to the real writes and "dies" on the upsert
// numbered killAt (1-based), before it lands.
type killingLabelWriter struct {
	rebuildGoldLabelsWriter
	upserts, killAt int
}

func (w *killingLabelWriter) UpsertLabeledExample(ex database.LabeledExample) error {
	w.upserts++
	if w.upserts == w.killAt {
		panic(errKilled{})
	}
	return w.rebuildGoldLabelsWriter.UpsertLabeledExample(ex)
}

// A rebuild killed part-way through its writes used to lose labels for good:
// it deleted every rule/auto_high_conf row first, and the re-run derived its
// fresh set from the rows that were left. Writing the fresh set first and
// deleting only the stale rows afterwards makes the re-run rebuild everything.
func TestRebuildGoldLabels_KilledMidApplyLosesNoLabelOnReRun(t *testing.T) {
	pebble, es, p := rebuildFixture(t)

	var cands []int64
	for i, title := range []string{"GhostA", "GhostB", "GhostC"} {
		ghost := createBookStubAudio(t, pebble, title)
		real := createBookWithHashedFile(t, pebble, title+"Real", "hash-kill-000"+string(rune('1'+i)))
		cand := candidateID(t, es, ghost, real)
		cands = append(cands, cand)
		if err := es.UpsertLabeledExample(database.LabeledExample{
			CandidateID: cand, EntityAID: ghost, EntityBID: real,
			Label: "true_dup", LabelSource: "rule", LabelReason: "stale",
		}); err != nil {
			t.Fatalf("seed rule example: %v", err)
		}
	}
	const orphan int64 = 888888
	if err := es.UpsertLabeledExample(database.LabeledExample{
		CandidateID: orphan, EntityAID: "gone-a", EntityBID: "gone-b",
		Label: "true_dup", LabelSource: "rule", LabelReason: "orphaned",
	}); err != nil {
		t.Fatalf("seed orphaned example: %v", err)
	}

	h := headRebuildGoldLabels{emb: es, store: pebble}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(errKilled); !ok {
					panic(r)
				}
			}
		}()
		_, _ = rebuildGoldLabelsCore(context.Background(), rebuildGoldLabelsEnv{
			kindEnv: headEnv(&fakeReporter{}, true),
			Store:   h,
			Writer:  &killingLabelWriter{rebuildGoldLabelsWriter: h, killAt: 2},
		})
		t.Fatal("the run was not killed")
	}()

	// The killed run deleted nothing: every label is still there.
	for _, c := range append(cands, orphan) {
		if ex, err := es.GetLabeledExample(c); err != nil || ex == nil {
			t.Fatalf("label %d lost by the killed run (ex=%v, err=%v)", c, ex, err)
		}
	}

	// The re-run (HEAD Requeue / native FromZero) rebuilds the whole set.
	if err := p.runRebuildGoldLabels(context.Background(), json.RawMessage(`{"apply":true}`), &fakeReporter{}); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	for _, c := range cands {
		ex, err := es.GetLabeledExample(c)
		if err != nil || ex == nil {
			t.Fatalf("label %d missing after the re-run (err=%v)", c, err)
		}
		if ex.Label != "not_dup" || ex.LabelSource != "rule" {
			t.Fatalf("label %d = %+v, want the re-derived not_dup/rule", c, ex)
		}
	}
	if ex, err := es.GetLabeledExample(orphan); err != nil || ex != nil {
		t.Fatalf("the stale orphan row must be gone after the re-run: %+v, %v", ex, err)
	}
}
