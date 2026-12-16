// file: internal/server/reviewed_transcript_explains_test.go
// guid: 625ae7b2-d71d-4c0b-b47a-8cf783d5c9e8

package server

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// The owner's 2026-12-16 picks: rows fetched by the transcribed title, which
// reads the series before or after the title, stayed identity_stale on every
// apply. An owner-reviewed apply now treats such a transcription as naming the
// candidate; anything short of that proof keeps the refusal.
func TestReviewedTranscriptExplains(t *testing.T) {
	cand := &metafetch.MetadataCandidate{Title: "Transformation", Author: "Jane Writer", Series: "Battlemage Farmer", SeriesPosition: "5"}
	ts := applygate.TranscribedSearch{Query: "Battlemage Farmer Book 5 Transformation", ExplainsStaleIdentity: true}
	if !reviewedTranscriptExplains(ts, cand) {
		t.Fatal("series + volume + title must explain the stale query")
	}
	unproven := ts
	unproven.ExplainsStaleIdentity = false
	if reviewedTranscriptExplains(unproven, cand) {
		t.Fatal("a row not proven to be fetched for the transcript query must not be explained")
	}
	otherAuthor := ts
	otherAuthor.Author = "Someone Else"
	if reviewedTranscriptExplains(otherAuthor, cand) {
		t.Fatal("a heard author that disagrees must keep the refusal")
	}
	wrongVolume := *cand
	wrongVolume.SeriesPosition = "4"
	if reviewedTranscriptExplains(ts, &wrongVolume) {
		t.Fatal("a heard volume that is not the candidate's position must keep the refusal")
	}
}
