// file: internal/plugins/dedup/deps_books_spy_test.go
// version: 0.1.0
// guid: 9c4f2a71-3d85-4b06-a1e9-5f7b0d3c8e62
// last-edited: 2026-11-28

package dedup

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
)

// recLog records the store calls the builder's writers and reads make, in order,
// as "Method(args)".
type recLog struct {
	mu    sync.Mutex
	calls []string
}

func (r *recLog) add(format string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprintf(format, a...))
}

// take returns the calls made since the last take.
func (r *recLog) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

// recIndexSpy is the index store of a builder under test. It records the calls the
// writer and the reads make and runs none of them, so a writer method that
// reached a SIBLING store method (SetISBNIndexBuilt for SetWindowIndexBuilt: the
// same signature on the same store) shows as the wrong name.
type recIndexSpy struct {
	IndexSource
	rec *recLog
}

func (s *recIndexSpy) SetISBNIndexBuilt() error   { s.rec.add("idx.SetISBNIndexBuilt"); return nil }
func (s *recIndexSpy) SetWindowIndexBuilt() error { s.rec.add("idx.SetWindowIndexBuilt"); return nil }
func (s *recIndexSpy) SetLSHIndexBuilt() error    { s.rec.add("idx.SetLSHIndexBuilt"); return nil }
func (s *recIndexSpy) WriteISBNIndexForBook(bookID, isbn10, isbn13, asin string) error {
	s.rec.add("idx.WriteISBNIndexForBook(%s,%s,%s,%s)", bookID, isbn10, isbn13, asin)
	return nil
}
func (s *recIndexSpy) PutWindowIndex(fileID string) (int, error) {
	s.rec.add("idx.PutWindowIndex(%s)", fileID)
	return 0, nil
}
func (s *recIndexSpy) PutLSHEntries(fileID, bookID string, subs []fingerprint.Subprint, bands []byte) error {
	s.rec.add("idx.PutLSHEntries(%s,%s,%d,%d)", fileID, bookID, len(subs), len(bands))
	return nil
}
func (s *recIndexSpy) SweepBookFileSegDrop(_ context.Context, dryRun bool, batch int, _ func(int, int)) (database.SweepBookFileSegDropResult, error) {
	s.rec.add("idx.SweepBookFileSegDrop(dry=%t,%d)", dryRun, batch)
	return database.SweepBookFileSegDropResult{}, nil
}

// recSourceSpy is the library store behind SetSetting and ModifyBook.
type recSourceSpy struct {
	Source
	rec *recLog
}

func (s *recSourceSpy) SetSetting(key, value, typ string, secret bool) error {
	s.rec.add("src.SetSetting(%s,%s,%s,%t)", key, value, typ, secret)
	return nil
}
func (s *recSourceSpy) ModifyBook(id string, _ func(*database.Book) error) (*database.Book, error) {
	s.rec.add("src.ModifyBook(%s)", id)
	return &database.Book{ID: id}, nil
}

// Every writer method that reaches the library store or the index store reaches
// the method of the same name, with its arguments, on the store it belongs to.
// The embedding-store methods are not here: *database.EmbeddingStore is a
// concrete type the builder holds, so there is no interface to put a spy behind.
func TestBooksWriter_EveryDirectCallReachesTheStoreMethodOfTheSameName(t *testing.T) {
	f := newBooksFix(t)
	rec := &recLog{}
	f.in.Source = &recSourceSpy{Source: f.store, rec: rec}
	f.in.Indexes = &recIndexSpy{IndexSource: f.store, rec: rec}
	w := f.deps(t).Index.NewWriter(&gateRec{run: true}).(*booksWriter)
	calls := bwCalls(w)

	want := map[string]string{
		"SetSetting":            "src.SetSetting(dedup.test.key,v,string,false)",
		"ModifyBook":            "src.ModifyBook(bruce)",
		"SetISBNIndexBuilt":     "idx.SetISBNIndexBuilt",
		"WriteISBNIndexForBook": "idx.WriteISBNIndexForBook(bruce,,,B0TEST)",
		"SetWindowIndexBuilt":   "idx.SetWindowIndexBuilt",
		"PutWindowIndex":        "idx.PutWindowIndex(file-wayne)",
		"SetLSHIndexBuilt":      "idx.SetLSHIndexBuilt",
		"PutLSHEntries":         "idx.PutLSHEntries(file-wayne,bruce,1,1)",
		"SweepBookFileSegDrop":  "idx.SweepBookFileSegDrop(dry=false,10)",
	}
	for method, expect := range want {
		t.Run(method, func(t *testing.T) {
			rec.take()
			require.NoError(t, calls[method]())
			require.Equal(t, []string{expect}, rec.take())
		})
	}
}

// M8: the read side of the segment sweep is a dry run and the writer's is not. A
// swap of either shows in the flag, which an empty library's zero Rewrite cannot.
func TestBooksReads_TheSweepIsDryOnTheReadSideAndLiveOnTheWriteSide(t *testing.T) {
	f := newBooksFix(t)
	rec := &recLog{}
	f.in.Indexes = &recIndexSpy{IndexSource: f.store, rec: rec}
	d := f.deps(t)

	_, err := d.Index.Store.SweepBookFileSegDropDry(context.Background(), 7, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"idx.SweepBookFileSegDrop(dry=true,7)"}, rec.take())

	w := d.Index.NewWriter(&gateRec{run: true}).(*booksWriter)
	_, err = w.SweepBookFileSegDrop(context.Background(), 7, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"idx.SweepBookFileSegDrop(dry=false,7)"}, rec.take())
}
