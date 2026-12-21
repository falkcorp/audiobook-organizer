// file: internal/books/derived_flip.go
// guid: 216b5ffb-1f68-4b11-a80d-9fcdbfd00302

package books

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/index"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/server"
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
		return serverVector{srv: srv, e: srv.DedupEngine()}
	}
	builds := searchindex.BuildTasks(searchindex.BuildRuns{
		MemDB: func(rc *tasks.RC) error {
			st := m.store.Load()
			if st == nil {
				return errNoBooksStore
			}
			began := time.Now()
			if err := st.BuildMemDB(rc.Context()); err != nil {
				return err
			}
			rc.Progress().Summary(fmt.Sprintf("in-memory query layer loaded and serving reads (%s)",
				time.Since(began).Round(time.Second)))
			return nil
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
func openBooksIndex(ctx context.Context, deps module.Deps, store *database.PebbleStore, onDocument func(id string)) (index.Index, error) {
	if deps.Storage.Indexes == nil {
		return nil, nil
	}
	opts := searchindex.Options{
		DescriptionMaxChars: func() int { return descriptionMaxChars(deps.Config) },
		OnDocument:          onDocument,
	}
	idx, err := deps.Storage.Indexes.Open(ctx, searchindex.NewSpec(store, opts))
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

// descriptionMaxCharsKey is the books setting that caps a document's
// description (rename row bleve_description_max_chars).
const descriptionMaxCharsKey coreconfig.Path = "modules.books.search.bleve_description_max_chars"

// descriptionMaxChars is the description limit the index builds documents
// with, read live from the config store (Lookup is lock-free) so a change
// applies to the next document, as HEAD's global setting did. A missing or
// unreadable key is HEAD's default (searchindex.DescriptionLimit(-1)).
func descriptionMaxChars(acc module.ConfigReads) int {
	v := -1
	if acc != nil {
		if ks, ok := acc.Lookup(descriptionMaxCharsKey); ok && len(ks.Effective) > 0 {
			if err := json.Unmarshal(ks.Effective, &v); err != nil {
				v = -1
			}
		}
	}
	return searchindex.DescriptionLimit(v)
}

// bookIndexMarks is server.WithBookIndexMarks over store and idx: each call
// marks ids dirty in one core batch of its own (store.StageCoreBatch, retried
// on conflict), for the rename fan-out, whose books are not written.
func bookIndexMarks(store *database.PebbleStore, idx index.Index) func(ctx context.Context, ids []string) error {
	return func(_ context.Context, ids []string) error {
		return store.DB().StageCoreBatch(func(b *storage.Batch) error {
			for _, id := range ids {
				if err := idx.MarkDirty(b, id); err != nil {
					return fmt.Errorf("mark book %s dirty: %w", id, err)
				}
			}
			return nil
		})
	}
}

// serverVector is searchindex.Vector over the dedup engine HEAD's server built:
// its vector ANN store, the server's deferred snapshot import
// (Server.LoadVectorANN), and BuildANN.
type serverVector struct {
	srv *server.Server
	e   *dedup.Engine
}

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

func (v serverVector) Load(ctx context.Context) bool { return v.srv.LoadVectorANN(ctx) }

func (v serverVector) Ready() bool { return v.e.ANNReady() }

func (v serverVector) Build(ctx context.Context) error { return v.e.BuildANN(ctx) }

var _ searchindex.Vector = serverVector{}
