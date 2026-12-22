// file: internal/organizer/organized_copy_work_fields_test.go
// guid: 641714a4-8dd7-4dc5-9d05-85f1e06ec6e4

package organizer

import (
	"path/filepath"
	"reflect"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The organized copy replaces its source as the version everyone sees, so
// what the source row says about the WORK, and who may see it, must be on the
// copy. Until 2026-12-22 the copy was built from a hand-picked field list that
// left these out: a hidden or explicit book became visible to every user once
// it was organized, and a book at 5.5 in its series moved to 5.
func TestCreateOrganizedVersion_CopyKeepsWorkFieldsAndAudience(t *testing.T) {
	store := newAddedAtStore(t)
	src, err := store.CreateBook(&database.Book{
		Title:                    "Beneath the Surface",
		FilePath:                 filepath.Join(t.TempDir(), "newbooks", "beneath.m4b"),
		SeriesSequence:           new(5),
		SeriesPositionRaw:        new("5.5"),
		SeriesSecondary:          new("Second"),
		SeriesSecondaryPosition:  new("2"),
		WorkID:                   new("work-1"),
		Description:              new("A description."),
		Genre:                    new("Fantasy"),
		Subtitle:                 new("An Emperor's Edge Story"),
		Abridged:                 new(false),
		PageCount:                new(120),
		NarratorsJSON:            new(`["Kaleo Griffith"]`),
		Explicit:                 new(true),
		ExplicitSetBy:            database.ExplicitSetByOwner,
		HiddenFromOthers:         true,
		SharedWith:               []string{"user-1"},
		MetadataReviewStatus:     new("matched"),
		MetadataSource:           new("audible"),
		AudibleRuntimeMin:        new(300),
		AudibleRatingOverall:     new(4.5),
		AudibleRatingPerformance: new(4.6),
		AudibleRatingStory:       new(4.4),
		AudibleRatingCount:       new(10),
		AudibleNumReviews:        new(3),
		GoogleRatingAverage:      new(4.1),
		GoogleRatingCount:        new(7),
		UserRatingOverall:        new(5.0),
		UserRatingStory:          new(4.0),
		UserRatingPerformance:    new(3.0),
		UserRatingNotes:          new("good"),
	})
	if err != nil {
		t.Fatalf("CreateBook: %v", err)
	}
	stored, err := store.GetBookByID(src.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetBookByID(source): %v", err)
	}

	got := organizeCopyOf(t, store, src)

	want, have := reflect.ValueOf(*stored), reflect.ValueOf(*got)
	for _, name := range []string{
		"SeriesSequence", "SeriesPositionRaw", "SeriesSecondary", "SeriesSecondaryPosition",
		"WorkID", "Description", "Genre", "Subtitle", "Abridged", "PageCount", "NarratorsJSON",
		"Explicit", "ExplicitSetBy", "HiddenFromOthers", "SharedWith",
		"MetadataReviewStatus", "MetadataSource", "AudibleRuntimeMin",
		"AudibleRatingOverall", "AudibleRatingPerformance", "AudibleRatingStory",
		"AudibleRatingCount", "AudibleNumReviews", "GoogleRatingAverage", "GoogleRatingCount",
		"UserRatingOverall", "UserRatingStory", "UserRatingPerformance", "UserRatingNotes",
	} {
		w, h := want.FieldByName(name), have.FieldByName(name)
		if w.IsZero() {
			t.Errorf("%s: the source row did not store a value, so the test proves nothing", name)
			continue
		}
		if !reflect.DeepEqual(w.Interface(), h.Interface()) {
			t.Errorf("%s on the organized copy = %v, want the source's %v", name, reflect.Indirect(h), reflect.Indirect(w))
		}
	}
}
