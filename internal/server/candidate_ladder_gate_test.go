// file: internal/server/candidate_ladder_gate_test.go
// version: 1.0.0
// guid: 7e2b94a1-3c5d-4f08-b6a7-d1e8f0c92a35
// last-edited: 2026-11-29

package server

import (
	"encoding/json"
	"fmt"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// MERGE GATE (owner ruling 2026-11-29): the bulk apply's certainty gate is
// never looser for a candidate a LATER ladder rung found than for the same
// candidate on a row hashed the way it was before the ladder existed.
//
// The cache row is hashed under the PRIMARY rung (a trusted transcript, else
// the own title), whichever rung found a candidate on it; the planner asks the
// gate about slot 0. This drives the real planner (planCachedApply) and the
// real identity checks over that grid:
//
//	stored title x heard transcript (none = no transcript) x candidate title
//	x rung that found it x runtime
//
// and compares each verdict with the baseline: the same book without a
// transcript, its row hashed under the own title, the candidate carrying no
// provenance (what the code did before the ladder). A candidate the baseline
// refuses must be refused here for every rung.
func TestPlanCachedApply_LadderRungCandidateNeverLooserThanOwnTitleRow(t *testing.T) {
	const tagAuthor = "Bruce Wayne"
	authorID := 7
	stored := []string{"Batman: Year One", "Hush"}
	heard := []string{"", "Hush", "Knightfall", "Batman Year One"}
	candTitles := []string{"Batman: Year One", "Hush", "Knightfall", "The Long Halloween", "Hush: Part 2"}
	sources := []string{metabatch.SearchQuerySourceTranscribedTitle, metabatch.SearchQuerySourceTitle,
		metabatch.SearchQuerySourceFolderTitle, metabatch.SearchQuerySourceFileStem}
	runtimes := []int{0, 36600, 46800}

	mkBook := func(title, hq string) *database.Book {
		dur := 36000
		b := &database.Book{ID: "b1", Title: title, AuthorID: &authorID, Duration: &dur,
			FilePath: "/lib/" + tagAuthor + "/" + title + "/book.m4b"}
		if hq != "" {
			b.TranscribedTitle, b.TranscribedAuthor = &hq, new(tagAuthor)
			b.IntroTranscription = new(fmt.Sprintf("%s written by %s, read by Alfred Pennyworth.", hq, tagAuthor))
		}
		return b
	}
	plan := func(book *database.Book, hashQuery string, c metafetch.MetadataCandidate) cachedApplyPlan {
		blob, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		books := liveAuthorBooks{fakeBooks: fakeBooks{"b1": book},
			authors: map[int]*database.Author{authorID: {ID: authorID, Name: tagAuthor}}}
		svc := realIdentitySvc{fakeApplySvc: &fakeApplySvc{}, entry: &metafetch.MetadataCandidateCache{BookID: "b1",
			SourceHash: metafetch.BatchSourceHash("b1", hashQuery, tagAuthor), Candidates: []json.RawMessage{blob}}}
		return planCachedApply(svc, books, "b1", nil, nil)
	}

	var allowed, total, transcriptPrimary int
	for _, st := range stored {
		for _, hq := range heard {
			book := mkBook(st, hq)
			hashQuery := st
			if q := batchPrimaryQuery(liveAuthorBooks{fakeBooks: fakeBooks{"b1": book}}, book); hq != "" && metabatch.IsTranscribedSource(q.Source) {
				hashQuery = q.Title
				transcriptPrimary++
			}
			for _, ct := range candTitles {
				for _, dur := range runtimes {
					base := metafetch.MetadataCandidate{Title: ct, Author: tagAuthor, Score: 0.95, DurationSec: dur, Source: "Audible"}
					want := plan(mkBook(st, ""), st, base)
					if want.Gate == nil {
						t.Fatalf("baseline gate did not run: %+v", want)
					}
					var first *bool
					for _, src := range sources {
						c := base
						c.SearchQuerySource, c.SearchQuery = src, ct
						got := plan(book, hashQuery, c)
						if got.Gate == nil {
							t.Fatalf("gate did not run for stored %q heard %q cand %q via %s: %+v", st, hq, ct, src, got)
						}
						total++
						if got.Gate.Allowed {
							allowed++
						}
						if got.Gate.Allowed && !want.Gate.Allowed {
							t.Errorf("stored %q heard %q candidate %q runtime %d found via %s: allowed, but the own-title row refuses it (%s: %s)",
								st, hq, ct, dur, src, want.Gate.Reason, want.Gate.Detail)
						}
						// The gate reads the candidate, never the rung that found it.
						if first == nil {
							first = &got.Gate.Allowed
						} else if *first != got.Gate.Allowed {
							t.Errorf("stored %q heard %q candidate %q runtime %d: verdict differs by rung (%s allowed=%v)",
								st, hq, ct, dur, src, got.Gate.Allowed)
						}
					}
				}
			}
		}
	}
	if transcriptPrimary == 0 {
		t.Fatal("no book had a trusted transcript as its primary query: the grid proves nothing about the ladder")
	}
	if allowed == 0 || allowed == total {
		t.Fatalf("degenerate grid: %d of %d allowed", allowed, total)
	}
}
