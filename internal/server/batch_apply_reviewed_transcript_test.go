// file: internal/server/batch_apply_reviewed_transcript_test.go
// guid: 7c2e9d41-58b3-4f0a-a6d7-e1b94f3c0a28

package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// 2026-12-20: the owner's 9 picks came back "refused by certainty gate 9". Eight
// were rows fetched by the audio intro's transcription, which speech
// recognition garbles ("Recorded Books presents ...", "Robert Green" for
// Greene), so the exact-title confirmation failed and identity_stale stood
// even under the owner's review. A pin that SAW the candidate now answers the
// identity question; the hashless marker and no pin still refuse.
func TestPlanCachedApply_OwnerReviewLiftsTranscribedIdentity(t *testing.T) {
	const heard = "Recorded Books presents The Art of Seduction unabridged"
	dur := 36000
	authorID := 7
	book := &database.Book{ID: "b1", Title: "", TranscribedTitle: new(heard), AuthorID: &authorID,
		FilePath: "/lib/Robert Greene/Unknown Title/book.m4b", Duration: &dur}
	books := liveAuthorBooks{fakeBooks: fakeBooks{"b1": book},
		authors: map[int]*database.Author{authorID: {ID: authorID, Name: "Robert Greene"}}}
	cand := metafetch.MetadataCandidate{Title: "The Art of Seduction", Author: "Robert Greene", Score: 0.95, DurationSec: 36000, Source: "Audible"}
	blob, err := json.Marshal(cand)
	if err != nil {
		t.Fatal(err)
	}
	svc := realIdentitySvc{fakeApplySvc: &fakeApplySvc{}, entry: &metafetch.MetadataCandidateCache{BookID: "b1",
		SourceHash: metafetch.BatchSourceHash("b1", heard, "Robert Greene"), Candidates: []json.RawMessage{blob}}}

	bulk := metafetch.PinOf(cand)
	bulk.Origin = metafetch.PinOriginReviewBulk
	row := metafetch.PinOf(cand)
	row.Origin = metafetch.PinOriginRow
	unseen := metafetch.CandidatePin{Origin: metafetch.PinOriginReviewBulk}

	none := planCachedApply(svc, books, "b1", nil, nil)
	if none.Reason != applySkipGateBlocked || none.Gate == nil || none.Gate.Reason != applygate.ReasonIdentityStale {
		t.Fatalf("no pin: want identity_stale, got %q %+v", none.Reason, none.Gate)
	}
	if !none.TranscriptReviewable || !none.reviewOnly() || none.rowReviewOnly() {
		t.Fatalf("no pin: the preview must report a review (row or bulk) can land it: %+v", none)
	}
	for name, pin := range map[string]*metafetch.CandidatePin{"bulk": &bulk, "row": &row} {
		p := planCachedApply(svc, books, "b1", nil, pin)
		if p.Reason != "" {
			t.Fatalf("%s pin: want an apply, got %q (%v)", name, p.Reason, p.Err)
		}
		if !strings.Contains(p.Gate.Detail, "owner-reviewed: found by the transcription") {
			t.Errorf("%s pin: detail %q does not say why the identity was lifted", name, p.Gate.Detail)
		}
	}
	if p := planCachedApply(svc, books, "b1", nil, &unseen); p.Reason != applySkipGateBlocked {
		t.Fatalf("hashless marker: nobody saw the candidate, want a refusal, got %q", p.Reason)
	}
}

func TestBatchApplySummary_OnlyNonZero(t *testing.T) {
	got := batchApplySummary(0, 9, []batchApplyCount{{"applied over the certainty gate because you reviewed them", 0},
		{"not confirmed as the same book", 8}, {"holds only part of the book", 1}, {"retired", 0}})
	if want := "applied 0 of 9 (not confirmed as the same book 8, holds only part of the book 1)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := batchApplySummary(3, 3, []batchApplyCount{{"retired", 0}}); got != "applied 3 of 3" {
		t.Fatalf("all zero: got %q", got)
	}
	for r, l := range gateRefusalLabels {
		if strings.ContainsAny(l, ",()") {
			t.Errorf("label for %s has a comma or parenthesis, which breaks web/src/utils/applyResult.ts: %q", r, l)
		}
	}
}

// An owner review lifts the certainty legs, so a hard evidence refusal is the
// reason the owner must act on, even when the verdict names another leg first.
func TestGateRefusalLabel_HardEvidenceFirst(t *testing.T) {
	v := &applygate.Verdict{Reason: applygate.ReasonTranscriptionMismatch}
	v.Evidence.Checks = []applygate.CheckResult{{Outcome: applygate.OutcomeBlock, Reason: applygate.ReasonPartialBook}}
	if got := gateRefusalLabel(v); got != "holds only part of the book" {
		t.Fatalf("got %q", got)
	}
	if got := gateRefusalLabel(&applygate.Verdict{Reason: "brand_new_leg"}); got != "refused by the certainty gate: brand new leg" {
		t.Fatalf("got %q", got)
	}
}

func TestBatchApplyRefusals_List(t *testing.T) {
	var r batchApplyRefusals
	if r.list() != "" {
		t.Fatal("no refusals must add nothing")
	}
	for i := 0; i < batchApplyListRefusedMax+2; i++ {
		r.addBook("id", applyOutcome{BookTitle: "Preface", BookAuthor: "X"}, "not confirmed as the same book")
	}
	got := r.list()
	if !strings.HasPrefix(got, "; not applied: ") || !strings.HasSuffix(got, "; and 2 more (see the run's log)") {
		t.Fatalf("got %q", got)
	}
}
