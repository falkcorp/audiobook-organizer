// file: internal/server/batch_apply_near_miss_test.go
// guid: 50a7067c-7b66-4c9c-9cc4-9f105a492f14

package server

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// The near-miss rule applies a refused match only when the apply could not
// merge two entries, and never on behalf of a review button.
func TestPlanCachedApply_NearMiss(t *testing.T) {
	cand := metafetch.MetadataCandidate{Title: "Honor Reclaimed", Author: "Radclyffe", Series: "Honor", SeriesPosition: "5",
		DurationSec: 32940, Score: 1.5, ASIN: "B00TEST001", Source: "Audible"}
	hash := metafetch.CandidateSourceHash(cand)
	oldHash := "older-record"
	deleted := true
	script := bulkPin(cand)
	script.Origin = "script"
	cases := []struct {
		name  string
		other *database.Book // a second book in the library
		claim bool           // the other book would take the same match
		noIdx bool           // no batch index
		pin   *metafetch.CandidatePin
		group *string
		old   *string // the record the book itself was applied from before
		want  bool
	}{
		{name: "nothing else holds the record", want: true},
		{name: "another book has the ASIN", other: &database.Book{ASIN: new("B00TEST001")}},
		{name: "another book was applied from the record", other: &database.Book{MetadataSourceHash: &hash}},
		{name: "another book would take the same match", other: &database.Book{}, claim: true},
		{name: "the other book is in the trash", other: &database.Book{ASIN: new("B00TEST001"), MarkedForDeletion: &deleted}, want: true},
		{name: "the other book is a version of this one", other: &database.Book{ASIN: new("B00TEST001"), VersionGroupID: new("g1")}, group: new("g1"), want: true},
		// The apply keeps the book's old hash when it keeps its title, and
		// merges on that.
		{name: "another book holds this book's older record", other: &database.Book{MetadataSourceHash: &oldHash}, old: &oldHash},
		{name: "only this book holds its older record", old: &oldHash, want: true},
		{name: "no batch index to check", noIdx: true},
		{name: "a script's pin", pin: script},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			book := &database.Book{ID: "b1", Title: "Honor 5: Honor Reclaimed", Duration: new(33000), VersionGroupID: tc.group, MetadataSourceHash: tc.old,
				FilePath:         "/lib/Radclyffe/Honor 5_ Honor Reclaimed/Honor 5_ Honor Reclaimed.m4b",
				TranscribedTitle: new("Honor Reclaimed"), TranscribedAuthor: new("Radcliffe")}
			books := fakeBooks{"b1": book}
			claims := applygate.NewClaimIndex()
			claims.Add(book, &cand)
			if tc.other != nil {
				tc.other.ID, tc.other.Title, tc.other.FilePath = "b2", "Other", "/lib/x/Other/Other.m4b"
				books["b2"] = tc.other
				if tc.claim {
					claims.Add(tc.other, &cand)
				}
			}
			if tc.noIdx {
				claims = nil
			}
			plan := planCachedApply(&fakeApplySvc{candidates: candidateJSON(t, cand)}, books, "b1", claims, tc.pin)
			if plan.Gate == nil {
				t.Fatalf("no gate verdict: %+v", plan)
			}
			if plan.Gate.Allowed != tc.want || (plan.Gate.NearMiss != nil) != tc.want || (plan.Err == nil) != tc.want {
				t.Fatalf("allowed=%v near_miss=%+v reason=%q err=%v, want allowed %v", plan.Gate.Allowed, plan.Gate.NearMiss, plan.Gate.Reason, plan.Err, tc.want)
			}
			if tc.want && !plan.applyOptions().FillOnly {
				t.Fatal("a near-miss apply must only fill, like any unattended apply")
			}
			if tc.want && !plan.applyOptions().SkipHashElection {
				t.Fatal("a near-miss apply must not merge entries")
			}
		})
	}
}
