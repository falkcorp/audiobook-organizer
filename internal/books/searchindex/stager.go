// file: internal/books/searchindex/stager.go
// guid: 4f81c2d7-9a3e-4b60-8e15-c7d2a9f04b38

package searchindex

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/index"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Toucher moves a derived index's storage generation inside a batch
// (storage.Derived.Touch).
type Toucher interface {
	Touch(ctx context.Context, b *storage.Batch) error
}

// Stager is books' index stager (store.IndexStager, ruling R18): installed
// on books' core-backend store (GatedDB.SetIndexStager), it stages, into the
// batch that carries the write,
//
//   - index.MarkDirty of the full-text index for every book row a batch
//     writes or deletes ("book:<id>", the row key; the "book:<family>:"
//     sub-families are not documents), once per id;
//   - one Touch of each embedding index (hnsw, chromem) when the batch writes
//     an embedding row ("emb:"), so their generation moves with the source.
//
// A DeleteRange that may hold book rows cannot be marked id by id without a
// read, so it is refused: no books write path deletes book rows by range
// today, and one that starts must mark what it deletes.
type Stager struct {
	Books   index.Index // nil: no full-text marks
	HNSW    Toucher     // nil: no hnsw touch
	Chromem Toucher     // nil: no chromem touch
}

var _ database.IndexStager = Stager{}

// errRangeOverBooks refuses a DeleteRange the stager cannot mark.
var errRangeOverBooks = errors.New("searchindex: a range delete over book rows cannot be marked for the full-text index; delete book rows by key")

const (
	bookRowPrefix = "book:"
	embPrefix     = "emb:"
)

// bookRowID is the id of a book row key, false for any other key (a
// "book:<family>:" index key has a second ':').
func bookRowID(key []byte) (string, bool) {
	rest, ok := bytes.CutPrefix(key, []byte(bookRowPrefix))
	if !ok || len(rest) == 0 || bytes.IndexByte(rest, ':') >= 0 {
		return "", false
	}
	return string(rest), true
}

// rangeMayHoldBookRows reports whether [start, end) may contain a book row
// key: false only when both ends lie inside one "book:<family>:" sub-family,
// or the range is wholly outside "book:".
func rangeMayHoldBookRows(start, end []byte) bool {
	lo, hi := []byte(bookRowPrefix), []byte("book;") // "book:" ... the next prefix
	if end != nil && bytes.Compare(end, lo) <= 0 || bytes.Compare(start, hi) >= 0 {
		return false
	}
	rest, ok := bytes.CutPrefix(start, lo)
	if !ok {
		return true
	}
	i := bytes.IndexByte(rest, ':')
	if i < 0 {
		return true
	}
	family := start[:len(lo)+i+1] // "book:<family>:"
	upper := append(bytes.Clone(family[:len(family)-1]), ':'+1)
	return end == nil || bytes.Compare(end, upper) > 0
}

// StageIndex implements store.IndexStager.
func (s Stager) StageIndex(ctx context.Context, b *storage.Batch, writes []database.IndexWrite) error {
	marked := map[string]bool{}
	emb := false
	for _, w := range writes {
		if w.Kind == database.IndexWriteDeleteRange {
			if s.Books != nil && rangeMayHoldBookRows(w.Key, w.End) {
				return fmt.Errorf("%w: [%q, %q)", errRangeOverBooks, w.Key, w.End)
			}
			emb = emb || bytes.HasPrefix(w.Key, []byte(embPrefix)) || bytes.HasPrefix(w.End, []byte(embPrefix))
			continue
		}
		if bytes.HasPrefix(w.Key, []byte(embPrefix)) {
			emb = true
			continue
		}
		if id, ok := bookRowID(w.Key); ok && s.Books != nil && !marked[id] {
			if err := s.Books.MarkDirty(b, id); err != nil {
				return fmt.Errorf("searchindex: mark book %s dirty: %w", id, err)
			}
			marked[id] = true
		}
	}
	if !emb {
		return nil
	}
	for _, t := range []Toucher{s.HNSW, s.Chromem} {
		if t == nil {
			continue
		}
		if err := t.Touch(ctx, b); err != nil {
			return fmt.Errorf("searchindex: touch an embedding index: %w", err)
		}
	}
	return nil
}
