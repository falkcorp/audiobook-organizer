// file: internal/server/handlers/dedup/reopen_test.go
// version: 1.0.0
// guid: 0e7b4c2a-91d3-4f6e-b8a5-3d2c71e9f048
// last-edited: 2026-12-07

package deduphandler_test

import (
	"encoding/json"
	"net/http"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type reopenResp struct {
	Data struct {
		Attempted   int     `json:"attempted"`
		Reopened    int     `json:"reopened"`
		Failed      int     `json:"failed"`
		ReopenedIDs []int64 `json:"reopened_ids"`
		Failures    []struct {
			CandidateID int64  `json:"candidate_id"`
			Reason      string `json:"reason"`
		} `json:"failures"`
		ClearedLabels []struct {
			CandidateID int64  `json:"candidate_id"`
			Label       string `json:"label"`
			LabelSource string `json:"label_source"`
		} `json:"cleared_labels"`
	} `json:"data"`
}

// A pair dismissed one at a time (or by a maintenance op) has no bulk-dismiss
// undo record, so bulk-reject/revert leaves it alone. reopen sets it back to
// pending, removes the not_dup label the dismissal left (returning it), and
// keeps any other label.
func TestReopenDedupCandidates_DismissedGoBackToPending(t *testing.T) {
	h, d := newHandler(t)
	notDupID, _, _ := insertCandidateWithBand(t, d.es, "a1", "b1", "REVIEW")
	unsureID, _, _ := insertCandidateWithBand(t, d.es, "a2", "b2", "REVIEW")
	pendingID, _, _ := insertCandidateWithBand(t, d.es, "a3", "b3", "REVIEW")
	for _, id := range []int64{notDupID, unsureID} {
		if err := d.es.UpdateCandidateStatus(id, "dismissed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.es.UpsertLabeledExample(database.LabeledExample{CandidateID: notDupID, EntityAID: "a1", EntityBID: "b1",
		Label: "not_dup", LabelSource: "human", LabelReason: "user_dismiss"}); err != nil {
		t.Fatal(err)
	}
	if err := d.es.UpsertLabeledExample(database.LabeledExample{CandidateID: unsureID, EntityAID: "a2", EntityBID: "b2",
		Label: "unsure", LabelSource: "human"}); err != nil {
		t.Fatal(err)
	}

	w := doReq(t, h.ReopenDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/reopen",
		map[string]any{"candidate_ids": []int64{notDupID, unsureID, pendingID, 999999}}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d; body=%s", w.Code, w.Body.String())
	}
	var r reopenResp
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if r.Data.Attempted != 4 || r.Data.Reopened != 2 || r.Data.Failed != 2 {
		t.Fatalf("counts = %+v, want attempted=4 reopened=2 failed=2 (already pending, unknown id)", r.Data)
	}
	for _, id := range []int64{notDupID, unsureID} {
		if got := candidateStatus(t, d.es, id); got != "pending" {
			t.Fatalf("candidate %d status=%q want pending", id, got)
		}
	}
	if len(r.Data.ClearedLabels) != 1 || r.Data.ClearedLabels[0].CandidateID != notDupID || r.Data.ClearedLabels[0].Label != "not_dup" {
		t.Fatalf("cleared labels = %+v, want only the not_dup label of %d", r.Data.ClearedLabels, notDupID)
	}
	if ex, _ := d.es.GetLabeledExample(notDupID); ex != nil {
		t.Fatalf("the withdrawn not_dup label is still stored: %+v", ex)
	}
	if ex, _ := d.es.GetLabeledExample(unsureID); ex == nil || ex.Label != "unsure" {
		t.Fatalf("a non-not_dup label must be kept, got %+v", ex)
	}
}

func TestReopenDedupCandidates_RequiresIDs(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(t, h.ReopenDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/reopen",
		map[string]any{"candidate_ids": []int64{}}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400", w.Code)
	}
}
