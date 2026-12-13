// file: internal/books/searchindex/searchindextest/docs.go
// guid: 745f8cf9-bbff-478e-8762-7361615fbec1

package searchindextest

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/falkcorp/mediacore/coretest"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/index"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// DocEngine is books' full-text index on core's real engine, fed with HEAD's
// flat search.BookDocument directly rather than from a store: the harness the
// translator's and the search consumers' tests use where they seeded HEAD's
// BleveIndex with IndexBook. Its spec is books' own (fields, analyzers,
// mapping version); only the document source differs.
//
// Put and Delete change the source, mark the ids dirty in a batch of their own
// (the way a books write's stager does) and run the engine's reconciler, so
// the index answers for them when they return.
type DocEngine struct {
	Store    *coretest.Store
	Engine   *coretest.IndexEngine
	Index    index.Index
	Searcher *searchindex.Searcher

	mu   sync.Mutex
	docs map[string]index.Doc
}

// OpenDocs opens a DocEngine holding docs, rebuilt and Ready. engineOpts
// sets the engine's own options (MaxTermSearchers, for a too-broad test).
func OpenDocs(t testing.TB, docs []search.BookDocument, engineOpts ...coretest.IndexEngineOptions) *DocEngine {
	t.Helper()
	var eo coretest.IndexEngineOptions
	if len(engineOpts) > 0 {
		eo = engineOpts[0]
	}
	d := &DocEngine{docs: map[string]index.Doc{}}
	for _, b := range docs {
		d.docs[b.BookID] = searchindex.FromBookDocument(b)
	}
	d.Store = coretest.NewStore(t, OwnerSpec(), coretest.IndexOwner())
	d.Engine = coretest.NewIndexEngine(t, d.Store, eo)
	ix, err := d.Engine.Opener(searchindex.Module).Open(t.Context(), d.spec())
	if err != nil {
		t.Fatalf("open the books index: %v", err)
	}
	d.Index = ix
	d.Searcher = searchindex.NewSearcher(ix)
	if _, err := d.Engine.Rebuild(t.Context(), searchindex.Module, searchindex.Name); err != nil {
		t.Fatalf("rebuild the books index: %v", err)
	}
	return d
}

func (d *DocEngine) spec() index.Spec {
	return index.Spec{
		Name:           searchindex.Name,
		MappingVersion: searchindex.MappingVersion,
		Fields:         searchindex.Fields(),
		Analyzers:      searchindex.Analyzers(),
		Rebuild: func(_ context.Context, w index.RebuildWriter) error {
			d.mu.Lock()
			docs := maps.Clone(d.docs)
			d.mu.Unlock()
			for _, id := range slices.Sorted(maps.Keys(docs)) {
				if err := w.Put(id, docs[id]); err != nil {
					return err
				}
			}
			return nil
		},
		Document: func(_ context.Context, id string) (index.Doc, bool, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			doc, ok := d.docs[id]
			return doc, ok, nil
		},
	}
}

// Put indexes docs (an existing id is replaced).
func (d *DocEngine) Put(t testing.TB, docs ...search.BookDocument) {
	t.Helper()
	ids := make([]string, 0, len(docs))
	d.mu.Lock()
	for _, b := range docs {
		d.docs[b.BookID] = searchindex.FromBookDocument(b)
		ids = append(ids, b.BookID)
	}
	d.mu.Unlock()
	d.sync(t, ids)
}

// Delete removes ids from the index.
func (d *DocEngine) Delete(t testing.TB, ids ...string) {
	t.Helper()
	d.mu.Lock()
	for _, id := range ids {
		delete(d.docs, id)
	}
	d.mu.Unlock()
	d.sync(t, ids)
}

// sync marks ids dirty in one batch and drains the dirty set.
func (d *DocEngine) sync(t testing.TB, ids []string) {
	t.Helper()
	if len(ids) == 0 {
		return
	}
	ctx := t.Context()
	err := storage.RetryOnConflict(ctx, 5, func(ctx context.Context) error {
		b := d.Store.Keyspace(storage.Owner(searchindex.Module)).NewBatch()
		defer func() { _ = b.Close() }()
		for _, id := range ids {
			if err := d.Index.MarkDirty(b, id); err != nil {
				return err
			}
		}
		return b.Commit(ctx, storage.Sync)
	})
	if err != nil {
		t.Fatalf("mark %d documents dirty: %v", len(ids), err)
	}
	if err := d.Engine.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile the books index: %v", err)
	}
}

// IDs runs a bleve query (the translator's output) through the Searcher and
// returns one page of IDs and the total, failing the test on an error.
func (d *DocEngine) IDs(t testing.TB, q query.Query, from, size int) ([]string, uint64) {
	t.Helper()
	ids, total, err := d.Searcher.IDs(t.Context(), q, from, size)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	return ids, total
}

// Index is a DocEngine behind the write methods HEAD's tests called on
// search.BleveIndex (IndexBook, IndexBookBatch, DeleteBook), so a consumer's
// fixture seeds books' real index the way it seeded HEAD's. Each write reaches
// the index before it returns; Searcher is what the consumer searches.
type Index struct {
	t testing.TB
	*DocEngine
}

// NewIndex opens an empty, Ready Index.
func NewIndex(t testing.TB) *Index {
	t.Helper()
	return &Index{t: t, DocEngine: OpenDocs(t, nil)}
}

// IndexBook indexes one document.
func (x *Index) IndexBook(doc search.BookDocument) error {
	x.Put(x.t, doc)
	return nil
}

// IndexBookBatch indexes docs as one batch of marks.
func (x *Index) IndexBookBatch(docs []search.BookDocument) error {
	x.Put(x.t, docs...)
	return nil
}

// DeleteBook removes one document.
func (x *Index) DeleteBook(id string) error {
	x.Delete(x.t, id)
	return nil
}
