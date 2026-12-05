// file: internal/applygate/transcribed_own_title_test.go
// version: 1.1.0
// guid: 5b7e2d94-0a13-4c68-9f5e-2d8c61a4b7e3
// last-edited: 2026-11-29

package applygate

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// The transcript is the batch fetch's primary query for a book that has a
// title of its own (owner ruling 2026-11-29). The cache row is then hashed
// under the transcript, so every candidate on it -- the transcript rung's and
// the later rungs' (own title, folder, file stem) -- reaches the gate with a
// stale identity the caller explained. The gate must never be looser for any of
// them than it was for the same candidate on a row hashed under the own title
// (identity fine, no transcribed search): that is the baseline here.
func TestEvaluateTranscribed_OwnTitleSearchableNeverLooserThanOwnTitleRow(t *testing.T) {
	stale := metafetch.ErrStaleMetadataCache
	stored := []string{"Batman: Year One", "Hush", "Dark Victory"}
	heard := []string{"Hush", "Batman: Year One", "Knightfall", "Dark Victory Returns", "The Long Halloween"}
	candTitles := []string{"Batman: Year One", "Hush", "Dark Victory", "Knightfall", "Hush: Part 2", "The Long Halloween", "Dark Victory Returns"}
	runtimes := []int{0, 36600, 46800}
	var lifted, total int
	for _, st := range stored {
		for _, hq := range heard {
			for _, ct := range candTitles {
				for _, dur := range runtimes {
					for _, transcribed := range []bool{false, true} {
						for _, src := range []string{"Audible", "Open Library"} {
							book := database.Book{ID: "b1", Title: st, Author: &database.Author{Name: "Bruce Wayne"}, Duration: new(36000)}
							if transcribed {
								book.TranscribedTitle, book.TranscribedAuthor = new(hq), new("Bruce Wayne")
							}
							cand := metafetch.MetadataCandidate{Title: ct, Author: "Bruce Wayne", Score: 0.95, DurationSec: dur, Source: src}
							rt := database.ComputeBookRuntime(&book, nil)
							base := EvaluateTranscribed(&book, snap(&book), rt, &cand, nil, nil, nil, TranscribedSearch{}, ManualOnlyGuard{})
							ts := TranscribedSearch{Query: hq, Author: "Bruce Wayne", Source: "transcribed_title",
								ExplainsStaleIdentity: true, OwnTitleSearchable: true}
							c2 := cand
							got := EvaluateTranscribed(&book, snap(&book), rt, &c2, stale, nil, nil, ts, ManualOnlyGuard{})
							total++
							if got.Allowed && !base.Allowed {
								t.Errorf("stored %q heard %q candidate %q runtime %d transcribed=%v source=%s: allowed with a transcript-hashed row, refused on an own-title row (%s: %s)",
									st, hq, ct, dur, transcribed, src, base.Reason, base.Detail)
							}
							if got.Allowed {
								lifted++
							}
						}
					}
				}
			}
		}
	}
	if lifted == 0 || lifted == total {
		t.Fatalf("degenerate grid: %d of %d allowed", lifted, total)
	}
}

// A candidate the stored title agrees with is the own-title rung's find: its
// row's transcript-hashed identity is explained and it passes exactly as on an
// own-title row.
func TestEvaluateTranscribed_OwnTitleRungCandidateLifts(t *testing.T) {
	book := database.Book{ID: "b1", Title: "Hush", Author: &database.Author{Name: "Bruce Wayne"}, Duration: new(36000)}
	cand := metafetch.MetadataCandidate{Title: "Hush", Author: "Bruce Wayne", Score: 0.95, DurationSec: 36600, Source: "Audible"}
	rt := database.ComputeBookRuntime(&book, nil)
	ts := TranscribedSearch{Query: "Hush Returns", Source: "transcribed_title", ExplainsStaleIdentity: true, OwnTitleSearchable: true}
	v := EvaluateTranscribed(&book, snap(&book), rt, &cand, metafetch.ErrStaleMetadataCache, nil, nil, ts, ManualOnlyGuard{})
	if !v.Allowed {
		t.Fatalf("own-title candidate refused: %s: %s", v.Reason, v.Detail)
	}
	if v.IdentityEvidence != nil {
		t.Fatalf("identity evidence %+v recorded for a candidate the transcript did not explain", v.IdentityEvidence)
	}
}

// A candidate neither the stored title nor the transcript confirms (a folder
// or file-stem stand-in's find) stays identity_stale.
func TestEvaluateTranscribed_StandInCandidateThatConfirmsNothingStaysStale(t *testing.T) {
	book := database.Book{ID: "b1", Title: "Hush", Author: &database.Author{Name: "Bruce Wayne"}, Duration: new(36000)}
	cand := metafetch.MetadataCandidate{Title: "Knightfall", Author: "Bruce Wayne", Score: 0.95, DurationSec: 36600, Source: "Audible"}
	rt := database.ComputeBookRuntime(&book, nil)
	ts := TranscribedSearch{Query: "Hush Returns", Source: "transcribed_title", ExplainsStaleIdentity: true, OwnTitleSearchable: true}
	v := EvaluateTranscribed(&book, snap(&book), rt, &cand, metafetch.ErrStaleMetadataCache, nil, nil, ts, ManualOnlyGuard{})
	if v.Allowed || v.Reason != ReasonIdentityStale {
		t.Fatalf("verdict = allowed %v reason %q, want identity_stale", v.Allowed, v.Reason)
	}
}

// A misfiled transcript: the candidate confirms it but contradicts the stored
// title. The transcription lifts no title check for a book that has its own
// title, so the candidate is refused by that title, never applied.
func TestEvaluateTranscribed_MisfiledTranscriptCandidateStaysRefused(t *testing.T) {
	book := database.Book{ID: "b1", Title: "Year One", Author: &database.Author{Name: "Bruce Wayne"}, Duration: new(36000),
		TranscribedTitle: new("The Long Halloween"), TranscribedAuthor: new("Bruce Wayne")}
	cand := metafetch.MetadataCandidate{Title: "The Long Halloween", Author: "Bruce Wayne", Score: 0.95, DurationSec: 36600, Source: "Audible"}
	rt := database.ComputeBookRuntime(&book, nil)
	ts := TranscribedSearch{Query: "The Long Halloween", Author: "Bruce Wayne", Source: "transcribed_title", ExplainsStaleIdentity: true, OwnTitleSearchable: true}
	v := EvaluateTranscribed(&book, snap(&book), rt, &cand, metafetch.ErrStaleMetadataCache, nil, nil, ts, ManualOnlyGuard{})
	// identity_stale: the lift is withheld because the stored title blocks the
	// candidate, so the stale row identity is not explained. Either refusal is
	// correct; what must never happen is an apply.
	if v.Allowed || (v.Reason != ReasonIdentityStale && v.Reason != ReasonTitleDisagrees) {
		t.Fatalf("verdict = allowed %v reason %q (%s), want refused (identity_stale or title_disagrees)", v.Allowed, v.Reason, v.Detail)
	}
	// The public lift the maintenance apply paths use never lifts for such a book.
	if TranscribedIdentityLifts(&book, snap(&book), &cand, ts) {
		t.Fatal("TranscribedIdentityLifts lifted for a book with its own searchable title")
	}
}

// The marker is an explicit refusal, not only a side effect of the title
// check: a candidate the transcript rung found for a transcript naming another
// work than the book's title is review-only even when everything else about it
// passes (here it agrees with the stored title). The same candidate without
// the marker is applied, so the refusal is the marker's.
func TestEvaluateTranscribed_TranscriptDisagreesCandidateIsReviewOnly(t *testing.T) {
	book := database.Book{ID: "b1", Title: "Year One", Author: &database.Author{Name: "Bruce Wayne"}, Duration: new(36000)}
	rt := database.ComputeBookRuntime(&book, nil)
	cand := metafetch.MetadataCandidate{Title: "Year One", Author: "Bruce Wayne", Score: 0.95, DurationSec: 36600, Source: "Audible"}
	if v := EvaluateTranscribed(&book, snap(&book), rt, &cand, nil, nil, nil, TranscribedSearch{}, ManualOnlyGuard{}); !v.Allowed {
		t.Fatalf("control candidate refused: %s: %s", v.Reason, v.Detail)
	}
	marked := cand
	marked.TranscriptDisagrees = true
	v := EvaluateTranscribed(&book, snap(&book), rt, &marked, nil, nil, nil, TranscribedSearch{}, ManualOnlyGuard{})
	if v.Allowed || v.Reason != ReasonReviewOnlySource {
		t.Fatalf("verdict = allowed %v reason %q (%s), want review_only_source", v.Allowed, v.Reason, v.Detail)
	}
	if !ReviewOnlySource(&marked) || ReviewOnlySource(&cand) {
		t.Fatal("ReviewOnlySource must read the marker and nothing else on an Audible candidate")
	}
}

// A title block that is not a field conflict (the candidate's title is the
// book's series name) is one applyTranscribedTitle could lift. For a book with
// a searchable title of its own the transcript lifts no title check at all, so
// a transcript naming the series does not turn "Batman" into an apply for
// "Batman: Year One".
func TestEvaluateTranscribed_OwnTitleSearchableKeepsASeriesNameBlock(t *testing.T) {
	book := database.Book{ID: "b1", Title: "Batman: Year One", Author: &database.Author{Name: "Bruce Wayne"}, Duration: new(36000),
		Series: &database.Series{Name: "Batman"}, TranscribedTitle: new("Batman"), TranscribedAuthor: new("Bruce Wayne")}
	cand := metafetch.MetadataCandidate{Title: "Batman", Author: "Bruce Wayne", Score: 0.95, DurationSec: 36600, Source: "Audible"}
	rt := database.ComputeBookRuntime(&book, nil)
	base := EvaluateTranscribed(&book, snap(&book), rt, &cand, nil, nil, nil, TranscribedSearch{}, ManualOnlyGuard{})
	if base.Allowed {
		t.Fatalf("fixture: the own-title row must refuse the series-name candidate")
	}
	ts := TranscribedSearch{Query: "Batman", Author: "Bruce Wayne", Source: "transcribed_title", ExplainsStaleIdentity: true, OwnTitleSearchable: true}
	c2 := cand
	if v := EvaluateTranscribed(&book, snap(&book), rt, &c2, metafetch.ErrStaleMetadataCache, nil, nil, ts, ManualOnlyGuard{}); v.Allowed {
		t.Fatalf("a transcript lifted the series-name title block for a book with its own title")
	}
}
