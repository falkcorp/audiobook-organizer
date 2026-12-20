// file: internal/server/batch_apply_reviewed_standin_test.go
// guid: 3f1b6a0e-9c27-4d85-b4e2-6a0d18c57f93

package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// 2026-12-20: the owner picked "The Will of the Empress" for a book titled
// "01 of 14". The batch fetch searches that book by its folder name, so the
// row's source hash is the folder query's and the apply, which rechecks it
// against the junk title, refused it as identity_stale even after a forced
// refetch. A pin that SAW the candidate now lifts it when the row was fetched
// for the book's current stand-in query; the hashless marker and no pin still
// refuse, and a row fetched for some other query is not lifted.
func TestPlanCachedApply_OwnerReviewLiftsStandInIdentity(t *testing.T) {
	dur := 36000
	authorID := 7
	book := &database.Book{ID: "b1", Title: "01 of 14", AuthorID: &authorID,
		FilePath: "/lib/Tamora Pierce/Circle Reforged/01 of 14.mp3", Duration: &dur}
	books := liveAuthorBooks{fakeBooks: fakeBooks{"b1": book},
		authors: map[int]*database.Author{authorID: {ID: authorID, Name: "Tamora Pierce"}}}
	cur := batchPrimaryQuery(books, book)
	if !cur.Usable || cur.Source == metabatch.SearchQuerySourceTitle || metabatch.IsTranscribedSource(cur.Source) {
		t.Fatalf("fixture: want a non-title, non-transcript stand-in query, got %+v", cur)
	}
	cand := metafetch.MetadataCandidate{Title: "The Will of the Empress", Author: "Tamora Pierce", Score: 0.95, DurationSec: 36000, Source: "Audible"}
	blob, err := json.Marshal(cand)
	if err != nil {
		t.Fatal(err)
	}
	rowFor := func(query string) realIdentitySvc {
		return realIdentitySvc{fakeApplySvc: &fakeApplySvc{}, entry: &metafetch.MetadataCandidateCache{BookID: "b1",
			SourceHash: metafetch.BatchSourceHash("b1", query, "Tamora Pierce"), Candidates: []json.RawMessage{blob}}}
	}
	svc := rowFor(cur.Title)

	bulk := metafetch.PinOf(cand)
	bulk.Origin = metafetch.PinOriginReviewBulk
	row := metafetch.PinOf(cand)
	row.Origin = metafetch.PinOriginRow
	unseen := metafetch.CandidatePin{Origin: metafetch.PinOriginReviewBulk}

	none := planCachedApply(svc, books, "b1", nil, nil)
	if none.Reason != applySkipGateBlocked || none.Gate == nil || none.Gate.Reason != applygate.ReasonIdentityStale {
		t.Fatalf("no pin: want identity_stale, got %q %+v", none.Reason, none.Gate)
	}
	if !none.TranscriptReviewable || !none.reviewOnly() {
		t.Fatalf("no pin: the preview must report a review can land it: %+v", none)
	}
	for name, pin := range map[string]*metafetch.CandidatePin{"bulk": &bulk, "row": &row} {
		p := planCachedApply(svc, books, "b1", nil, pin)
		if p.Reason != "" {
			t.Fatalf("%s pin: want an apply, got %q (%v)", name, p.Reason, p.Err)
		}
		if !strings.Contains(p.Gate.Detail, "stand-in title") {
			t.Errorf("%s pin: detail %q does not say why the identity was lifted", name, p.Gate.Detail)
		}
	}
	if p := planCachedApply(svc, books, "b1", nil, &unseen); p.Reason != applySkipGateBlocked {
		t.Fatalf("hashless marker: nobody saw the candidate, want a refusal, got %q", p.Reason)
	}
	other := rowFor("Some Other Book")
	if p := planCachedApply(other, books, "b1", nil, &bulk); p.Reason != applySkipGateBlocked || p.Gate.Reason != applygate.ReasonIdentityStale {
		t.Fatalf("row fetched for another query: want identity_stale, got %q %+v", p.Reason, p.Gate)
	}
}
