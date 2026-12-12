// file: internal/books/searchindex/stager_test.go
// guid: 8b2e5d14-3c97-4fa0-9d61-2e7a4c8f1b05

package searchindex

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/index"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type markIndex struct {
	index.Index
	ids []string
}

func (m *markIndex) MarkDirty(_ *storage.Batch, id string) error {
	m.ids = append(m.ids, id)
	return nil
}

type touchCount struct{ n int }

func (t *touchCount) Touch(context.Context, *storage.Batch) error {
	t.n++
	return nil
}

// TestStager_MarksBookRowsAndTouchesEmbeddings: a book row write or delete
// marks its id once per batch; a book index key is not a document; an
// embedding write touches hnsw and chromem once; a range delete that may
// hold book rows is refused, one inside a sub-family is not.
func TestStager_MarksBookRowsAndTouchesEmbeddings(t *testing.T) {
	idx, hnsw, chromem := &markIndex{}, &touchCount{}, &touchCount{}
	s := Stager{Books: idx, HNSW: hnsw, Chromem: chromem}
	writes := []database.IndexWrite{
		{Kind: database.IndexWriteSet, Key: []byte("book:01JOKER")},
		{Kind: database.IndexWriteSet, Key: []byte("book:path:/library/joker")},
		{Kind: database.IndexWriteSet, Key: []byte("book:01JOKER")},
		{Kind: database.IndexWriteDelete, Key: []byte("book:01RIDDLER")},
		{Kind: database.IndexWriteSet, Key: []byte("emb:book:01JOKER")},
		{Kind: database.IndexWriteSet, Key: []byte("emb:book:01RIDDLER")},
		{Kind: database.IndexWriteDeleteRange, Key: []byte("book:hash:"), End: []byte("book:hash;")},
		{Kind: database.IndexWriteSet, Key: []byte("author:7")},
	}
	if err := s.StageIndex(context.Background(), nil, writes); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(idx.ids, []string{"01JOKER", "01RIDDLER"}) {
		t.Errorf("marked %v, want each book row once", idx.ids)
	}
	if hnsw.n != 1 || chromem.n != 1 {
		t.Errorf("touches hnsw=%d chromem=%d, want one each", hnsw.n, chromem.n)
	}
	for _, r := range [][2]string{{"book:", "book;"}, {"book:01A", "book:01Z"}, {"a", "z"}} {
		err := s.StageIndex(context.Background(), nil, []database.IndexWrite{{Kind: database.IndexWriteDeleteRange, Key: []byte(r[0]), End: []byte(r[1])}})
		if !errors.Is(err, errRangeOverBooks) {
			t.Errorf("DeleteRange [%q,%q) = %v, want refused", r[0], r[1], err)
		}
	}
	hnsw.n = 0
	if err := s.StageIndex(context.Background(), nil, []database.IndexWrite{{Kind: database.IndexWriteSet, Key: []byte("series:1")}}); err != nil || hnsw.n != 0 {
		t.Errorf("an unrelated write: err %v, touches %d", err, hnsw.n)
	}
}

// TestStager_MarksBooksWhoseTagsChange: a book's tags are part of its
// document, so a tag row write or delete marks the book once; a range delete
// inside one book's tag rows marks that book, one across several books' tags
// is refused, and the reverse tag index (tag_idx:) marks nothing.
func TestStager_MarksBooksWhoseTagsChange(t *testing.T) {
	idx := &markIndex{}
	s := Stager{Books: idx}
	writes := []database.IndexWrite{
		{Kind: database.IndexWriteSet, Key: []byte("book_tag:01JOKER:villain")},
		{Kind: database.IndexWriteSet, Key: []byte("tag_idx:villain:01JOKER")},
		{Kind: database.IndexWriteSet, Key: []byte("book_tag:01JOKER:clown")},
		{Kind: database.IndexWriteDelete, Key: []byte("book_tag:01RIDDLER:puzzles")},
		{Kind: database.IndexWriteDeleteRange, Key: []byte("book_tag:01PENGUIN:"), End: []byte("book_tag:01PENGUIN;")},
		{Kind: database.IndexWriteSet, Key: []byte("book_tag:")},
	}
	if err := s.StageIndex(context.Background(), nil, writes); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(idx.ids, []string{"01JOKER", "01RIDDLER", "01PENGUIN"}) {
		t.Errorf("marked %v, want each tagged book once", idx.ids)
	}
	for _, r := range [][2]string{{"book_tag:", "book_tag;"}, {"book_tag:01A:", "book_tag:01Z:"}} {
		err := s.StageIndex(context.Background(), nil, []database.IndexWrite{{Kind: database.IndexWriteDeleteRange, Key: []byte(r[0]), End: []byte(r[1])}})
		if !errors.Is(err, errRangeOverBooks) {
			t.Errorf("DeleteRange [%q,%q) = %v, want refused", r[0], r[1], err)
		}
	}
	if err := s.StageIndex(context.Background(), nil, []database.IndexWrite{{Kind: database.IndexWriteDeleteRange, Key: []byte("tag_idx:"), End: []byte("tag_idx;")}}); err != nil {
		t.Errorf("a range outside book tags: %v", err)
	}
}
