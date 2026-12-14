// file: internal/books/searchindex/rebuild.go
// guid: 0c7e1604-8236-4812-b668-60aedc41cda0

package searchindex

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/falkcorp/mediacore/storage/index"
	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

const (
	// DefaultPageSize is how many books one keyset page reads.
	DefaultPageSize = 500
	// DefaultChunkSize is how many books one worker resolves and indexes at a
	// time: three batch reads of relations per chunk, never one per book.
	DefaultChunkSize = 100
)

// Options tune a Spec; the zero value is production's.
type Options struct {
	// Workers bounds the rebuild's worker pool; 0 means runtime.NumCPU().
	Workers int
	// PageSize and ChunkSize: 0 means the defaults. ChunkSize is clamped to
	// PageSize.
	PageSize, ChunkSize int
	// DescriptionMaxChars reports how many runes of a book's description its
	// document holds, 0 for all of it; nil is 0. It is read for every document
	// the index builds, as HEAD read its global setting, so the books setting
	// modules.books.search.bleve_description_max_chars (which the caller
	// reads, through DescriptionLimit) applies to the next document built
	// once it changes, with no restart; documents already indexed keep their
	// length until rewritten or rebuilt.
	DescriptionMaxChars func() int
	// OnDocument, when set, is told each book id whose document (or delete)
	// the reconciler has written, once searches can see it (index.Spec.
	// Applied): the server's search result cache records it, so a cached
	// result that read the book's old document is not served as current.
	// Recording at load time, before the write, let an answer computed in
	// the gap be stamped current with the old document.
	OnDocument func(id string)
}

// applied is the spec's Applied hook for OnDocument, nil when unset.
func (o Options) applied() func(ids []string) {
	if o.OnDocument == nil {
		return nil
	}
	return func(ids []string) {
		for _, id := range ids {
			o.OnDocument(id)
		}
	}
}

// DescriptionLimit is Options.DescriptionMaxChars for a setting's value: a
// negative value is HEAD's default (search.DefaultDescriptionMaxChars).
func DescriptionLimit(setting int) int {
	if setting < 0 {
		return search.DefaultDescriptionMaxChars
	}
	return setting
}

// descMax is the description limit now.
func (o Options) descMax() int {
	if o.DescriptionMaxChars == nil {
		return 0
	}
	return max(o.DescriptionMaxChars(), 0)
}

func (o Options) resolved() (workers, page, chunk int) {
	workers, page, chunk = o.Workers, o.PageSize, o.ChunkSize
	if workers < 1 {
		workers = runtime.NumCPU()
	}
	if page < 1 {
		page = DefaultPageSize
	}
	if chunk < 1 || chunk > page {
		chunk = min(DefaultChunkSize, page)
	}
	return workers, page, chunk
}

// NewSpec is the books full-text index declaration over src.
func NewSpec(src Source, opts Options) index.Spec {
	return index.Spec{
		Name:           Name,
		MappingVersion: MappingVersion,
		Fields:         Fields(),
		Analyzers:      Analyzers(),
		Rebuild: func(ctx context.Context, w index.RebuildWriter) error {
			return rebuild(ctx, src, w, opts)
		},
		Document: func(ctx context.Context, id string) (index.Doc, bool, error) {
			return document(ctx, src, id, opts.descMax())
		},
		Applied: opts.applied(),
	}
}

// rebuild walks the whole library and writes every live book's document.
//
// Shape (repo CLAUDE.md, "Concurrency"): one producer pages the keyset cursor
// serially and hands each page's chunks to an errgroup bounded at workers; g.Go
// blocks while every worker is busy, so paging never runs ahead of indexing and
// at most a few pages are resident. A worker does three batch relation reads for
// its chunk, builds the documents with no store call, and Puts them
// (RebuildWriter.Put is concurrency-safe). Chunks are disjoint slices of one
// page and a book ID is in exactly one chunk, so two workers never write the
// same document.
//
// A failed relation read fails the rebuild rather than indexing books without
// their author, series or tags: a rebuild is retryable, and a document built
// from partial relations is wrong with no signal. (HEAD's startup backfill logs
// and indexes the chunk; it has the dirty-set reconciler behind it, which the
// rebuild does not.)
func rebuild(ctx context.Context, src Source, w index.RebuildWriter, opts Options) error {
	workers, pageSize, chunkSize := opts.resolved()
	// One limit for the whole rebuild, so every document of one rebuild has
	// the same description length.
	descMax := opts.descMax()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)

	var pageErr error
	afterID := ""
producer:
	for {
		if err := gctx.Err(); err != nil {
			pageErr = err
			break
		}
		books, err := src.GetAllBooksFullFrom(afterID, pageSize)
		if err != nil {
			pageErr = fmt.Errorf("searchindex: read books after %q: %w", afterID, err)
			break
		}
		if len(books) == 0 {
			break
		}
		for lo := 0; lo < len(books); lo += chunkSize {
			hi := min(lo+chunkSize, len(books))
			chunk := books[lo:hi:hi]
			g.Go(func() error { return indexChunk(gctx, src, w, chunk, descMax) })
			if gctx.Err() != nil {
				break producer
			}
		}
		afterID = books[len(books)-1].ID
		if len(books) < pageSize {
			break
		}
	}
	err := g.Wait()
	if err != nil {
		// A worker's error is the cause; the producer's context error is its
		// echo.
		return err
	}
	return pageErr
}

func indexChunk(ctx context.Context, src Source, w index.RebuildWriter, books []database.Book, descMax int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	live := books[:0:0]
	for i := range books {
		if !books[i].IsSoftDeleted() {
			live = append(live, books[i])
		}
	}
	if len(live) == 0 {
		return nil
	}
	rel, err := search.LoadBookRelations(src, live)
	if err != nil {
		return fmt.Errorf("searchindex: relations of %d books from %q: %w", len(live), live[0].ID, err)
	}
	for i := range live {
		if err := w.Put(live[i].ID, Document(&live[i], rel, descMax)); err != nil {
			return fmt.Errorf("searchindex: put %q: %w", live[i].ID, err)
		}
	}
	return nil
}

// document is Spec.Document: one book's document, or false when the book is
// gone or soft-deleted, which makes the reconciler delete it from the index.
func document(ctx context.Context, src Source, id string, descMax int) (index.Doc, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	b, err := src.GetBookByID(id)
	if err != nil {
		return nil, false, fmt.Errorf("searchindex: read book %q: %w", id, err)
	}
	if b == nil || b.IsSoftDeleted() {
		return nil, false, nil
	}
	rel, err := search.LoadBookRelations(src, []database.Book{*b})
	if err != nil {
		return nil, false, errors.Join(fmt.Errorf("searchindex: relations of book %q", id), err)
	}
	return Document(b, rel, descMax), true, nil
}
