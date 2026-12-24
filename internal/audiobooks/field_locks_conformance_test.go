// file: internal/audiobooks/field_locks_conformance_test.go
// guid: 8517d74f-37bb-483a-8f1a-ac589f71c89f

package audiobooks

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The writer's keys must all be in the shared lock vocabulary. This is the
// writer-side half of the contract; internal/metafetch and internal/scanner
// hold the reader-side halves (every vocabulary key blocks its column). A key
// written here that is NOT in database.UserLockableFields would be a lock no
// guard consults -- exactly the 2026-08 author/series/series_sequence hole,
// from the other direction.
func TestUserEditFieldExtractorsAreInTheLockVocabulary(t *testing.T) {
	vocab := map[string]bool{}
	for _, f := range database.UserLockableFields {
		vocab[f.Key] = true
	}

	// A fully populated payload, so every extractor yields a value: an
	// extractor that returned (nil,false) here would never write a lock, and
	// this test would be asserting on a key that is never used.
	book := &database.Book{
		Title:                "T",
		Narrator:             new("N"),
		Publisher:            new("P"),
		Language:             new("en"),
		AudiobookReleaseYear: new(2020),
		ISBN10:               new("1111111111"),
		ISBN13:               new("9781111111111"),
		ASIN:                 new("B000000000"),
		Genre:                new("G"),
		Description:          new("D"),
		SeriesSequence:       new(3),
	}
	extractors := userEditFieldExtractors(&AudiobookUpdate{Book: book}, "Author", "Series")

	if len(extractors) == 0 {
		t.Fatal("no extractors: the writer writes nothing, so nothing can ever be locked")
	}
	for key, extract := range extractors {
		if !vocab[key] {
			t.Errorf("writer key %q is not in database.UserLockableFields: a lock under this "+
				"key is consulted by no guard", key)
		}
		if _, ok := extract(); !ok {
			t.Errorf("extractor for %q yielded nothing on a fully populated payload", key)
		}
	}

	// The other direction, and the one that matters for a field added later: a
	// lockable field with NO extractor is a field the user can edit through
	// this handler without any lock row being written, so the next background
	// apply overwrites the edit. That was true of description, genre, asin and
	// series_position until 2026-09-02 -- the UI offered a lock for them and
	// the write path recorded none.
	for _, f := range database.UserLockableFields {
		if _, ok := extractors[f.Key]; !ok {
			t.Errorf("lockable field %q has no user-edit extractor: editing it records no lock, "+
				"so the next fetch/scan overwrites the user's value", f.Key)
		}
	}

}

// The edit dialog can lock exactly the keys the backend honours. The frontend
// cannot be compile-tied to the Go constants, so this reads FIELD_TO_API. A
// list pinned by hand here is how the dialog came to lock 12 keys while the
// backend honoured 13 (no padlock for ASIN).
func TestEditDialogLockKeysMatchTheVocabulary(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "components", "audiobooks", "editOverrides.ts"))
	if err != nil {
		t.Fatalf("read editOverrides.ts: %v", err)
	}
	block := regexp.MustCompile(`FIELD_TO_API[^=]*= \{([^}]*)\}`).FindSubmatch(src)
	if block == nil {
		t.Fatal("FIELD_TO_API not found in editOverrides.ts")
	}
	var web []string
	for _, m := range regexp.MustCompile(`:\s*'([a-z0-9_]+)'`).FindAllSubmatch(block[1], -1) {
		web = append(web, string(m[1]))
	}
	want := database.UserLockableFieldKeys()
	slices.Sort(web)
	slices.Sort(want)
	if !slices.Equal(web, want) {
		t.Errorf("edit dialog lock keys = %v, want database.UserLockableFields = %v", web, want)
	}
}

// ApplyOverrideToPayload projects an override onto the row using the same
// vocabulary. Every key it handles must set the payload field the vocabulary
// names, and an unknown key must be a no-op (stored as state, not applied).
func TestApplyOverrideToPayloadUsesTheLockVocabulary(t *testing.T) {
	cases := []struct {
		key   string
		value any
		check func(p *AudiobookUpdate) bool
	}{
		{database.FieldKeyTitle, "T", func(p *AudiobookUpdate) bool { return p.Title == "T" }},
		{database.FieldKeyAuthorName, "A", func(p *AudiobookUpdate) bool { return p.AuthorName != nil && *p.AuthorName == "A" }},
		{database.FieldKeySeriesName, "S", func(p *AudiobookUpdate) bool { return p.SeriesName != nil && *p.SeriesName == "S" }},
		{database.FieldKeyNarrator, "N", func(p *AudiobookUpdate) bool { return p.Narrator != nil && *p.Narrator == "N" }},
		{database.FieldKeyPublisher, "P", func(p *AudiobookUpdate) bool { return p.Publisher != nil && *p.Publisher == "P" }},
		{database.FieldKeyLanguage, "de", func(p *AudiobookUpdate) bool { return p.Language != nil && *p.Language == "German" }}, // stored spelling (langnorm.Name)
		{database.FieldKeyAudiobookReleaseYear, float64(2019), func(p *AudiobookUpdate) bool {
			return p.AudiobookReleaseYear != nil && *p.AudiobookReleaseYear == 2019
		}},
		{database.FieldKeyISBN10, "1111111111", func(p *AudiobookUpdate) bool { return p.ISBN10 != nil && *p.ISBN10 == "1111111111" }},
		{database.FieldKeyISBN13, "9781111111111", func(p *AudiobookUpdate) bool { return p.ISBN13 != nil && *p.ISBN13 == "9781111111111" }},
		{database.FieldKeyASIN, "B000000000", func(p *AudiobookUpdate) bool { return p.ASIN != nil && *p.ASIN == "B000000000" }},
		{database.FieldKeyGenre, "Sci-Fi", func(p *AudiobookUpdate) bool { return p.Genre != nil && *p.Genre == "Sci-Fi" }},
		{database.FieldKeyDescription, "About a book", func(p *AudiobookUpdate) bool {
			return p.Description != nil && *p.Description == "About a book"
		}},
		{database.FieldKeySeriesPosition, float64(3), func(p *AudiobookUpdate) bool {
			return p.SeriesSequence != nil && *p.SeriesSequence == 3
		}},
		{database.FieldKeySeriesPosition, "4", func(p *AudiobookUpdate) bool {
			return p.SeriesSequence != nil && *p.SeriesSequence == 4
		}},
	}

	// Completeness, checked against the vocabulary rather than against this
	// table: a key in UserLockableFields that this switch ignores is a lock
	// the user can set and a value the same request can never write.
	covered := map[string]bool{}
	for _, tc := range cases {
		covered[tc.key] = true
	}
	for _, f := range database.UserLockableFields {
		if !covered[f.Key] {
			t.Errorf("lockable field %q is not projected by ApplyOverrideToPayload "+
				"(or the case is untested): an override on it would be stored but never applied", f.Key)
		}
	}

	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			p := &AudiobookUpdate{Book: &database.Book{}}
			ApplyOverrideToPayload(p, tc.key, tc.value)
			if !tc.check(p) {
				t.Errorf("override %q=%v was not projected onto the payload", tc.key, tc.value)
			}
		})
	}

	t.Run("unknown key is a no-op", func(t *testing.T) {
		p := &AudiobookUpdate{Book: &database.Book{Title: "keep"}}
		ApplyOverrideToPayload(p, "not_a_field", "x")
		if p.Title != "keep" || p.Narrator != nil || p.ASIN != nil {
			t.Errorf("unknown key mutated the payload: %+v", p.Book)
		}
	})
}
