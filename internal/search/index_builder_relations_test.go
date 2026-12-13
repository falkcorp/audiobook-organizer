// file: internal/search/index_builder_relations_test.go
// guid: 1eddba97-38b6-4647-aaf6-6012f7a3c758

package search

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// TestBookToDocWithRelations_ResolvesEachRelation: the batch path fills a
// document's author, series and tags from the rows, with each of them present
// and absent. (HEAD held it to its per-book BookToDoc, which R20 deleted with
// its only caller, the server's index worker.)
func TestBookToDocWithRelations_ResolvesEachRelation(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("pebble: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	author, _ := store.CreateAuthor("Relations Author")
	series, _ := store.CreateSeries("Relations Series", &author.ID)
	seq := 2
	books := []database.Book{
		{ID: "r1", Title: "Both", FilePath: "/tmp/r1", Format: "m4b", AuthorID: &author.ID, SeriesID: &series.ID, SeriesSequence: &seq},
		{ID: "r2", Title: "Author only", FilePath: "/tmp/r2", Format: "mp3", AuthorID: &author.ID},
		{ID: "r3", Title: "Neither", FilePath: "/tmp/r3", Format: "m4b"},
	}
	for i := range books {
		if _, err := store.CreateBook(&books[i]); err != nil {
			t.Fatalf("create %s: %v", books[i].ID, err)
		}
	}
	if err := store.AddBookTag("r1", "fantasy"); err != nil {
		t.Fatalf("tag: %v", err)
	}
	if err := store.AddBookTag("r3", "untagged-author"); err != nil {
		t.Fatalf("tag: %v", err)
	}

	rel, err := LoadBookRelations(store, books)
	if err != nil {
		t.Fatalf("LoadBookRelations: %v", err)
	}
	want := map[string][3]any{
		"r1": {"Relations Author", "Relations Series", []string{"fantasy"}},
		"r2": {"Relations Author", "", []string(nil)},
		"r3": {"", "", []string{"untagged-author"}},
	}
	for i := range books {
		got := BookToDocWithRelations(&books[i], rel, 0)
		w := want[books[i].ID]
		if got.Author != w[0] || got.Series != w[1] || !reflect.DeepEqual(got.Tags, w[2]) {
			t.Errorf("%s: author/series/tags = %q/%q/%v, want %v", books[i].ID, got.Author, got.Series, got.Tags, w)
		}
	}
	if rel.Authors[author.ID] == nil || rel.Series[series.ID] == nil || len(rel.Tags["r1"]) != 1 {
		t.Fatalf("relations not resolved: %+v", rel)
	}
}

type failingRelationsStore struct{ err error }

func (f failingRelationsStore) GetAuthorsByIDs([]int) (map[int]*database.Author, error) {
	return nil, f.err
}
func (f failingRelationsStore) GetSeriesByIDs([]int) (map[int]*database.Series, error) {
	return map[int]*database.Series{9: {ID: 9, Name: "Still Resolved"}}, nil
}
func (f failingRelationsStore) GetBookTagsByBookIDs([]string) (map[string][]string, error) {
	return nil, f.err
}

// TestLoadBookRelations_PartialFailureIsReturnedNotSwallowed: a failed
// batch read leaves that relation empty, keeps the others, and surfaces
// the error instead of hiding it the way the point-read path did.
func TestLoadBookRelations_PartialFailureIsReturnedNotSwallowed(t *testing.T) {
	boom := errors.New("boom")
	aid, sid := 4, 9
	books := []database.Book{{ID: "p1", AuthorID: &aid, SeriesID: &sid}}
	rel, err := LoadBookRelations(failingRelationsStore{err: boom}, books)
	if !errors.Is(err, boom) {
		t.Fatalf("want wrapped boom, got %v", err)
	}
	if rel == nil {
		t.Fatal("relations must be non-nil on partial failure")
	}
	doc := BookToDocWithRelations(&books[0], rel, 0)
	if doc.Author != "" || doc.Series != "Still Resolved" || len(doc.Tags) != 0 {
		t.Fatalf("partial doc = %+v", doc)
	}
}
