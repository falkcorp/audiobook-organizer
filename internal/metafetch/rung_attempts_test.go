// file: internal/metafetch/rung_attempts_test.go
// version: 1.0.0
// guid: 8e3c5a17-2f94-4b60-b1d8-7a0c9e46d235
// last-edited: 2026-11-29

package metafetch

import (
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestRungAttemptsAfter(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Hour)
	stale := now.Add(-database.MetadataKnownEmptyTTL - time.Hour)
	row := &MetadataCandidateCache{
		SearchFingerprint: "fp1",
		RungAttempts:      map[string]time.Time{"title": fresh, "folder_title": stale},
	}

	got := rungAttemptsAfter(row, "fp1", "file_stem", now)
	if len(got) != 2 || !got["title"].Equal(fresh) || !got["file_stem"].Equal(now) {
		t.Fatalf("same question: want the fresh stamp kept, the expired one dropped and the new one added, got %v", got)
	}
	if got := rungAttemptsAfter(row, "fp2", "file_stem", now); len(got) != 1 || !got["file_stem"].Equal(now) {
		t.Fatalf("another question: want only the new stamp, got %v", got)
	}
	if got := rungAttemptsAfter(row, "fp1", "", now); len(got) != 1 || !got["title"].Equal(fresh) {
		t.Fatalf("a search that is no rung keeps the others, got %v", got)
	}
	if got := rungAttemptsAfter(nil, "fp1", "", now); got != nil {
		t.Fatalf("no row and no rung: want nil, got %v", got)
	}
}

func TestRungAnswered(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	row := &MetadataCandidateCache{RungAttempts: map[string]time.Time{
		"title":        now.Add(-time.Hour),
		"folder_title": now.Add(-database.MetadataKnownEmptyTTL - time.Hour),
	}}
	if !RungAnswered(row, "title", now) {
		t.Fatal("a fresh stamp is an answer")
	}
	if RungAnswered(row, "folder_title", now) || RungAnswered(row, "file_stem", now) || RungAnswered(nil, "title", now) {
		t.Fatal("an expired, missing or absent-row stamp is no answer")
	}
}
