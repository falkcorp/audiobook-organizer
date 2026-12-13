// file: internal/books/searchindex/searchindextest/live.go
// guid: a7284407-b52f-44a7-b6e1-e4fd9cf7f790

package searchindextest

import (
	"context"
	"testing"

	"github.com/falkcorp/mediacore/coretest"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/index"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// LiveStore is books' store on core storage with the full-text index open on
// core's real engine and books' searchindex.Stager installed, as the flip
// wires them (derived_flip.go openBooksIndex): a write through Store stages
// its books' dirty marks into its own batch, and Drain runs the reconciler
// that indexes them. It is the harness for "a write reaches the index".
type LiveStore struct {
	Store    *database.PebbleStore
	Core     *coretest.Store
	Engine   *coretest.IndexEngine
	Index    index.Index
	Searcher *searchindex.Searcher
}

// BooksOwnerSpec is books' storage owner as the flip declares it: its claims
// and its derived indexes.
func BooksOwnerSpec() storage.OwnerSpec {
	return storage.OwnerSpec{
		Owner:   database.BooksOwner,
		Enabled: true,
		Spec:    storage.Spec{Claims: database.BooksClaims(), Derived: searchindex.DerivedIndexes()},
	}
}

// OpenLive boots the store, opens the index over it with opts, installs the
// stager and runs the rebuild, so the index is Ready and empty.
func OpenLive(t testing.TB, opts searchindex.Options) *LiveStore {
	t.Helper()
	core := coretest.NewStore(t, BooksOwnerSpec(), coretest.IndexOwner())
	engine := coretest.NewIndexEngine(t, core, coretest.IndexEngineOptions{})
	lr, ok := core.DB().Legacy(database.BooksOwner)
	if !ok {
		t.Fatal("searchindextest: the core store has no books LegacyRange")
	}
	st, err := database.NewBooksStore(lr, nil)
	if err != nil {
		t.Fatalf("searchindextest: open books' store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ix, err := engine.Opener(searchindex.Module).Open(t.Context(), searchindex.NewSpec(st, opts))
	if err != nil {
		t.Fatalf("searchindextest: open the books index: %v", err)
	}
	if err := st.DB().SetIndexStager(searchindex.Stager{Books: ix}); err != nil {
		t.Fatalf("searchindextest: install the stager: %v", err)
	}
	if _, err := engine.Rebuild(t.Context(), searchindex.Module, searchindex.Name); err != nil {
		t.Fatalf("searchindextest: rebuild the books index: %v", err)
	}
	return &LiveStore{Store: st, Core: core, Engine: engine, Index: ix, Searcher: searchindex.NewSearcher(ix)}
}

// Drain runs the reconciler until the dirty set is empty.
func (l *LiveStore) Drain(t testing.TB) {
	t.Helper()
	if err := l.Engine.Reconcile(context.Background()); err != nil {
		t.Fatalf("searchindextest: reconcile: %v", err)
	}
}

// Marks is how many books are marked dirty and not yet indexed.
func (l *LiveStore) Marks(t testing.TB) int {
	t.Helper()
	ds, err := index.NewDirtySet(l.Core.Keyspace(index.Owner), l.derived(t), searchindex.Module, searchindex.Name)
	if err != nil {
		t.Fatalf("searchindextest: dirty set: %v", err)
	}
	n, err := ds.Count(context.Background())
	if err != nil {
		t.Fatalf("searchindextest: count the dirty set: %v", err)
	}
	return n
}

func (l *LiveStore) derived(t testing.TB) storage.Derived {
	t.Helper()
	d, err := l.Core.DB().Derived(database.BooksOwner, searchindex.Name)
	if err != nil {
		t.Fatalf("searchindextest: derived handle: %v", err)
	}
	return d
}

// Marker is server.WithBookIndexMarks over the live store (the flip's
// bookIndexMarks): each call marks ids dirty in one core batch of its own.
func (l *LiveStore) Marker() func(ctx context.Context, ids []string) error {
	return func(_ context.Context, ids []string) error {
		return l.Store.DB().StageCoreBatch(func(b *storage.Batch) error {
			for _, id := range ids {
				if err := l.Index.MarkDirty(b, id); err != nil {
					return err
				}
			}
			return nil
		})
	}
}
