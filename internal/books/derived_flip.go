// file: internal/books/derived_flip.go
// guid: 216b5ffb-1f68-4b11-a80d-9fcdbfd00302

package books

import (
	"context"
	"errors"
	"fmt"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage/index"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// Books' derived indexes (F7-09 flip, stage 3d; 05-storage §5S.3.8-9):
//
//   - books: the full-text index at <db parent>/index/books/books.bleve, rebuilt
//     by core's core.index.rebuild (ruling R17), kept current by the index
//     stager's dirty marks in every book write's own batch (ruling R18);
//   - memdb: the in-memory query layer, rebuilt every boot by its warmup;
//   - hnsw and chromem: the vector ANN store (one backend is active), loaded by
//     HEAD's start and hydrated from Pebble by the build when it loaded nothing.
//
// They are declared and registered with the integrations flip, which builds the
// index engine and hands books Deps.Storage.Indexes and Deps.Storage.Derived.

// derivedIndexesOn reports whether books declares and registers its derived
// indexes: with the integrations flip, whose kernel switch builds the engine.
func derivedIndexesOn() bool { return integrationsFlipOn() }

// derivedTaskLedger is the TaskLedger rows of the three build kinds, none
// without the flip.
func derivedTaskLedger() []tasks.Kind {
	if !derivedIndexesOn() {
		return nil
	}
	return searchindex.BuildKinds()
}

// errNoBooksStore is a memdb build with no store behind it (an offline open).
var errNoBooksStore = errors.New("books: the memdb build ran with no books store")

// registerDerived registers the four indexes the manifest declares
// (searchindex.Catalog), with the build tasks of the three books rebuilds. It
// runs before Register's no-storage return, like the adapters: P7 checks every
// declared index against a registration whether or not a store was built, and
// the bodies read the store and server when they run, not now.
func (m *booksModule) registerDerived(r *module.Registrar) {
	vector := func() searchindex.Vector {
		srv := m.srv.Load()
		if srv == nil {
			return nil
		}
		return serverVector{e: srv.DedupEngine()}
	}
	builds := searchindex.BuildTasks(searchindex.BuildRuns{
		MemDB: func(rc *tasks.RC) error {
			st := m.store.Load()
			if st == nil {
				return errNoBooksStore
			}
			return st.BuildMemDB(rc.Context())
		},
		HNSW:    searchindex.VectorBuild(searchindex.BackendHNSW, vector),
		Chromem: searchindex.VectorBuild(searchindex.BackendChromem, vector),
	})
	for _, d := range searchindex.Catalog(vector) {
		if d.RebuiltBy != "" {
			r.DerivedIndexRebuiltBy(d.Index.Name, d.RebuiltBy)
			continue
		}
		r.DerivedIndex(d.Index.Name, d.Hooks, builds[d.Index.Name])
	}
}

// openBooksIndex opens the full-text index through Deps.Storage.Indexes and
// installs the index stager on the store, so every book write from here on
// marks its document dirty in its own batch and every emb: write moves the
// vector indexes' generation. A nil opener (a boot without the engine) opens
// nothing and installs nothing. A Degraded index (its directory failed to open)
// is returned as is: search falls back while it is degraded (searchindex.Dispose).
func openBooksIndex(ctx context.Context, deps module.Deps, store *database.PebbleStore) (index.Index, error) {
	if deps.Storage.Indexes == nil {
		return nil, nil
	}
	idx, err := deps.Storage.Indexes.Open(ctx, searchindex.NewSpec(store, searchindex.Options{}))
	if err != nil {
		return nil, fmt.Errorf("books: open the full-text index: %w", err)
	}
	stager := searchindex.Stager{Books: idx}
	if h, ok := deps.Storage.Derived[searchindex.DerivedHNSW]; ok {
		stager.HNSW = h
	}
	if h, ok := deps.Storage.Derived[searchindex.DerivedChromem]; ok {
		stager.Chromem = h
	}
	if err := store.DB().SetIndexStager(stager); err != nil {
		return nil, errors.Join(fmt.Errorf("books: install the index stager: %w", err), idx.Close())
	}
	return idx, nil
}

// serverVector is searchindex.Vector over the dedup engine HEAD's server built:
// its vector ANN store, PostInit's load of it, and BuildANN.
type serverVector struct{ e *dedup.Engine }

func (v serverVector) Backend() string {
	st := v.e.ANNStore()
	if st == nil {
		return ""
	}
	if _, ok := st.(*database.HNSWEmbeddingStore); ok {
		return searchindex.BackendHNSW
	}
	return searchindex.BackendChromem
}

func (v serverVector) Ready() bool { return v.e.ANNReady() }

func (v serverVector) Build(ctx context.Context) error { return v.e.BuildANN(ctx) }

var _ searchindex.Vector = serverVector{}
