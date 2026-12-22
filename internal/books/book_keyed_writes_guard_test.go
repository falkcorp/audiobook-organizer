// file: internal/books/book_keyed_writes_guard_test.go
// guid: 870f49a9-8903-477f-9581-0278305f435e

package books

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// THE BOOK-KEYED WRITES GUARD.
//
// BookKeyedRowsGuard checks how a kind declares metadata_cache and indexes
// (per item, or kind-wide with a reason); it cannot see a kind that writes
// those rows and declares neither. Kinds did: the apply-path kinds, organize,
// the dedup merges, the catalog harvest and every Repairs fixer wrote ident:
// rows (indexes) they never declared, and refetch-lost-candidates wrote the
// shared provider answers (provider_answers) undeclared, so the dispatcher let
// them run beside a whole-run writer of the same rows.
//
// Why this guard is a table and not a run-time fence: nothing at the write
// knows which kind is writing. The t7 kinds' gated writer stamps each call with
// the run's own declared write set (internal/server/books_t7_deps.go), so it
// cannot refuse an under-declared call by construction; the store's methods
// take no context, so a store-level fence has no run to check against; and
// tasklint's writer-bypass rule looks one call deep, while these writes sit
// several calls under a service (organize, merge, the metadata fetch). So:
//
//   - what each store write path writes is MEASURED here, from the keys a real
//     store commits (a recording index stager sees every key of every batch),
//     mapped to resources by key family (writer.RawFamilies, plus the
//     candidate row metadata_cache: and the ident: rows);
//   - which kinds reach each path is the table below, each row with the call
//     that reaches it. Every such kind must declare every measured resource
//     (BookKeyedRowsGuard then decides per item or whole run).
//
// A kind that starts calling one of these paths joins its row. A kind that
// cannot declare what it writes without a new whole-run exception (over the
// caps of BookKeyedRowsGuard) is listed in bookKeyedWriteGaps instead, with
// why; that list may only shrink, and an entry the kind has since fixed fails
// until it is removed.
//
// The table is hand-kept, so it cannot catch a NEW kind that nobody added to
// it. TestBookKeyedWritesGuard_BookWritersDeclareTheBookRows is the default
// that does: every kind that writes books/books declares metadata_cache and
// indexes too (the book write's row in the method table: ModifyBook,
// UpdateBook, CreateBook and DeleteBook all stage them), unless it is listed
// in bookWritersWithoutBookKeyedRows saying why. That list may only shrink.

// bookKeyedWritePath is one store write path: a representative write, the
// row of the method table it is (nil when the method has none), and the kinds
// that reach it.
type bookKeyedWritePath struct {
	name string
	// write performs the write; setup, if set, runs first and is not
	// recorded.
	setup func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture)
	write func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture)
	// row is the method's row in the shared table, which must cover what the
	// write measurably wrote of the book-keyed resources.
	row []ops.Resource
	// writers are the kinds that reach the path, by exact kind or, ending in
	// "*", by prefix. Each must be registered (a prefix must match one).
	writers []string
}

// bookKeyedWriteGaps are kinds that write a book-keyed resource they do not
// declare, by kind and resource, with why the declaration is not made. The
// list may only shrink.
var bookKeyedWriteGaps = map[string]map[ops.Resource]string{
	// The scan batch creates books (CreateBook stages their ident: rows),
	// rewrites them on a rescan (the stale stamp and ident: rows of a title or
	// author change) and marks changed primaries dirty
	// (internal/scanner/scanner.go markNewPrimaryIdentDirty,
	// markRescanIdentDirty). It is a whole-run books writer narrowed by
	// Subjects (WholeKind "scan batch"), and a book it creates is not among
	// the subjects computed at enqueue, so the rows cannot be declared per
	// item; declared for the whole run they would put it over the caps of
	// BookKeyedRowsGuard (metadata_cache 7, indexes 4), which only the owner
	// may raise.
	"books.library.scan-process": {
		ops.ResIndexes:       "scan batch creates books outside its Subjects; whole-run would exceed the indexes cap (owner decision)",
		ops.ResMetadataCache: "scan batch rewrites books outside its Subjects; whole-run would exceed the metadata_cache cap (owner decision)",
	},
	// The same folder scanner, run by an import (WholeKind: the scanner locks
	// books with the scan lock only).
	"books.library.import": {
		ops.ResIndexes:       "runs the folder scanner (scan lock only); whole-run would exceed the indexes cap (owner decision)",
		ops.ResMetadataCache: "runs the folder scanner (scan lock only); whole-run would exceed the metadata_cache cap (owner decision)",
	},
}

// bookKeyedFixture is the books a path writes: one with a candidate row (so a
// search-identity change stamps it stale), and a duplicate pair to merge.
type bookKeyedFixture struct {
	cached, keep, loser string
}

func bookKeyedWritePaths() []bookKeyedWritePath {
	table := resources.Table()
	metafetch := writer.MetafetchApplyRows()
	raw := writer.RawRows()
	// apply is every kind that writes a book through the apply path or the
	// organizer: ModifyBook/UpdateBook of a book they hold.
	apply := []string{
		"books.metadata.batch-apply-cached",
		"books.metadata.apply-when-scanned",
		"books.library.organize-when-scanned",
		"books.entities.resolve-production-author",
		"books.library.organize",
	}
	// fetchers are the kinds that run the metadata fetch for a book they
	// hold: its candidate row (PutMetadataCache) and the shared answers.
	fetchers := []string{
		"books.repairs.maintenance.refetch-lost-candidates", // RefetchMetadataCandidates -> fetchCandidateForBook
		"books.metadata.candidate-fetch",
		"books.metadata.stale-refetch",
		"books.identification.advance",
		"books.library.organize",            // FetchMetadataFirst
		"books.metadata.apply-when-scanned", // QueuedFetch
	}
	scanner := []string{"books.library.scan-process", "books.library.import"}
	merges := []string{"books.dedup.book-merge", "books.dedup.book-combine", "books.dedup.candidate-merge"}
	return []bookKeyedWritePath{
		{
			name: "ModifyBook, a search-identity change of a book with a candidate row",
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				_, err := st.ModifyBook(f.cached, func(b *database.Book) error { b.Title = "Retitled"; return nil })
				require.NoError(t, err)
			},
			row: table["ModifyBook"],
			// Every Repairs fixer writes through repairs.Writer.Modify, which
			// is ModifyBook.
			writers: append(append([]string{"books.repairs.*"}, apply...), scanner...),
		},
		{
			name: "PutMetadataCache",
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.PutMetadataCache(&database.MetadataCandidateCache{
					BookID: f.keep, FetchedAt: time.Now(), Candidates: []json.RawMessage{json.RawMessage(`{"title":"x"}`)},
				}))
			},
			row:     metafetch["PutMetadataCache"],
			writers: fetchers,
		},
		{
			name: "the shared provider answers (pcache:q:, pcache:asin:)",
			write: func(t *testing.T, st *database.PebbleStore, _ *bookKeyedFixture) {
				require.NoError(t, st.SetRaw("pcache:q:audible:search:0123", []byte(`{}`)))
				require.NoError(t, st.SetRaw("pcache:asin:audible:B000000000", []byte(`{}`)))
			},
			row:     resources.Union(raw[writer.RawMethod("SetRaw", "pcache:q:")], raw[writer.RawMethod("SetRaw", "pcache:asin:")]),
			writers: append(slices.Clone(fetchers), "books.library.bulk-metadata-fetch"),
		},
		{
			name: "MarkIdentDirty",
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.True(t, database.MarkIdentDirtyBestEffort(st, f.keep, "guard"))
			},
			writers: append([]string{
				"books.catalog.harvest-authors",  // harvestMarksIdentDirty
				"books.metadata.candidate-fetch", // the safety net
			}, scanner...),
		},
		{
			name: "CreateBook",
			write: func(t *testing.T, st *database.PebbleStore, _ *bookKeyedFixture) {
				_, err := st.CreateBook(&database.Book{ID: ulid.Make().String(), Title: "New", Format: "m4b", FilePath: "/guard/new.m4b"})
				require.NoError(t, err)
			},
			row:     table["CreateBook"],
			writers: scanner,
		},
		{
			name: "merge.Service.MergeBooksWithOptions",
			setup: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.PutMetadataCache(&database.MetadataCandidateCache{BookID: f.loser, FetchedAt: time.Now()}))
			},
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				_, err := merge.NewService(st).MergeBooksWithOptions([]string{f.keep, f.loser}, f.keep, merge.MergeOptions{})
				require.NoError(t, err)
			},
			row:     table["MergeBooks"],
			writers: merges,
		},
	}
}

// keyRecorder is an index stager that stages nothing and records every key a
// batch commits.
type keyRecorder struct {
	mu   sync.Mutex
	keys []string
}

func (r *keyRecorder) StageIndex(_ context.Context, _ *storage.Batch, ws []database.IndexWrite) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range ws {
		r.keys = append(r.keys, string(w.Key))
	}
	return nil
}

func (r *keyRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.keys
	r.keys = nil
	return out
}

// bookKeyedResourceOf is the book-keyed resource a key is, by family: the raw
// families of the metadata cache (writer.RawFamilies: a book's fetch rows and
// pointer row, metadata_cache; the shared answers, provider_answers), a book's
// candidate row metadata_cache:<id> (metadata_cache) and the identification
// rows ident: (indexes). false for every other key.
func bookKeyedResourceOf(key string) (ops.Resource, bool) {
	families := append(writer.RawFamilies(),
		writer.RawFamily{Prefix: "metadata_cache:", Resource: ops.ResMetadataCache},
		writer.RawFamily{Prefix: "ident:", Resource: ops.ResIndexes},
	)
	best := -1
	var out ops.Resource
	for _, f := range families {
		if strings.HasPrefix(key, f.Prefix) && len(f.Prefix) > best {
			best, out = len(f.Prefix), f.Resource
		}
	}
	return out, best >= 0
}

// measure runs path on a fresh store and returns the book-keyed resources its
// write committed.
func measure(t *testing.T, path bookKeyedWritePath) []ops.Resource {
	t.Helper()
	st, err := database.NewPebbleStore(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	st.WaitForWarmup()
	f := &bookKeyedFixture{cached: ulid.Make().String(), keep: ulid.Make().String(), loser: ulid.Make().String()}
	for id, b := range map[string]*database.Book{
		f.cached: {Title: "Cached", Format: "m4b", FilePath: "/guard/cached.m4b"},
		f.keep:   {Title: "Twin", Format: "m4b", FilePath: "/guard/keep.m4b"},
		f.loser:  {Title: "Twin", Format: "mp3", FilePath: "/guard/loser.mp3"},
	} {
		b.ID = id
		_, err := st.CreateBook(b)
		require.NoError(t, err)
	}
	require.NoError(t, st.PutMetadataCache(&database.MetadataCandidateCache{
		BookID: f.cached, FetchedAt: time.Now(), Candidates: []json.RawMessage{json.RawMessage(`{"title":"x"}`)},
	}))
	if path.setup != nil {
		path.setup(t, st, f)
	}
	rec := &keyRecorder{}
	require.NoError(t, st.DB().SetIndexStager(rec))
	path.write(t, st, f)
	require.NoError(t, st.DB().SetIndexStager(nil))
	var out []ops.Resource
	for _, k := range rec.take() {
		if r, ok := bookKeyedResourceOf(k); ok && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

func TestBookKeyedWritesGuard_EveryWriterDeclaresWhatItWrites(t *testing.T) {
	kinds := registeredBooksKinds(t)
	declares := func(k tasks.Kind, r ops.Resource) bool {
		return slices.Contains(tasks.CommonOf(kinds[k]).Effects.WriteSet(), tasks.Res("books", string(r)))
	}
	matching := func(t *testing.T, w string) []tasks.Kind {
		var out []tasks.Kind
		for k := range kinds {
			if prefix, ok := strings.CutSuffix(w, "*"); ok && strings.HasPrefix(string(k), prefix) || string(k) == w {
				out = append(out, k)
			}
		}
		if len(out) == 0 {
			t.Errorf("writer %q names no registered kind: fix the table", w)
		}
		slices.Sort(out)
		return out
	}
	usedGaps := map[string]map[ops.Resource]bool{}
	for _, path := range bookKeyedWritePaths() {
		t.Run(path.name, func(t *testing.T) {
			wrote := measure(t, path)
			t.Logf("wrote %v", wrote)
			require.NotEmpty(t, wrote, "the path wrote no book-keyed row: the fixture or the recorder is broken")
			if path.row != nil {
				for _, r := range wrote {
					require.Contains(t, path.row, r, "the method table's row (THE RULE) misses a resource the store writes")
				}
			}
			for _, w := range path.writers {
				for _, k := range matching(t, w) {
					for _, r := range wrote {
						if declares(k, r) {
							continue
						}
						if why := bookKeyedWriteGaps[string(k)][r]; why != "" {
							if usedGaps[string(k)] == nil {
								usedGaps[string(k)] = map[ops.Resource]bool{}
							}
							usedGaps[string(k)][r] = true
							continue
						}
						t.Errorf("%s writes %s (%s) and does not declare it. Declare it: PerItem when the kind writes it only "+
							"while holding the book (internal/booklock), else kind-wide with Effects.WholeKindOf(reason)", k, r, path.name)
					}
				}
			}
		})
	}
	for k, rs := range bookKeyedWriteGaps {
		for r := range rs {
			if declares(tasks.Kind(k), r) {
				t.Errorf("%s now declares %s: remove it from bookKeyedWriteGaps (the list may only shrink)", k, r)
			} else if !usedGaps[k][r] {
				t.Errorf("bookKeyedWriteGaps lists %s for %s, but no path in the table has it writing that: remove it", r, k)
			}
		}
	}
}

// The mapping from keys to resources is the writer's own (RawFamilies) plus
// the two families it does not list; pin the ones the guard depends on.
func TestBookKeyedWritesGuard_KeyFamilies(t *testing.T) {
	for key, want := range map[string]ops.Resource{
		"metadata_cache:01B":               ops.ResMetadataCache,
		"metadata_fetch_cache:01B:audible": ops.ResMetadataCache,
		"pcache:book:01B":                  ops.ResMetadataCache,
		"pcache:q:audible:search:ab":       ops.ResProviderAnswers,
		"pcache:asin:audible:B00":          ops.ResProviderAnswers,
		"ident:dirty:01B":                  ops.ResIndexes,
		"ident:state:01B":                  ops.ResIndexes,
	} {
		got, ok := bookKeyedResourceOf(key)
		require.True(t, ok, key)
		require.Equal(t, want, got, key)
	}
	_, ok := bookKeyedResourceOf("book:01B")
	require.False(t, ok, "a book row is not a book-keyed cache or index row")
}

// notTraced is the reason of a books writer nobody has traced yet: it may
// write its books through ModifyBook/UpdateBook/DeleteBook, which stage the
// book's stale stamp (metadata_cache) and ident: rows (indexes), without
// declaring them. Tracing one means finding its book writes and whether each
// is under the book's hold; then it declares them (PerItem when held) and
// leaves this list.
const notTraced = "not yet traced: writes books/books; may stage the stale stamp and ident: rows its Effects omit"

// bookWritersWithoutBookKeyedRows are the kinds that write books/books but do
// not declare both metadata_cache and indexes, with why. Seeded 2026-12-22
// from the registered kinds; the list may only shrink.
var bookWritersWithoutBookKeyedRows = map[string]string{
	// Listed in bookKeyedWriteGaps: declaring them needs a whole-run exception.
	"books.library.scan-process": "see bookKeyedWriteGaps",
	"books.library.import":       "see bookKeyedWriteGaps",
	// Index passes and housekeeping whose own WholeKind reason says they write
	// keys under the books resource, not book rows.
	"books.maintenance.ident-index-rebuild":        "rebuilds the ident: index itself (declares indexes); writes no candidate row",
	"books.maintenance.book-atpath-index-backfill": "whole-keyspace index pass: writes index keys, not book rows (its WholeKind reason)",
	"books.maintenance.book-hash-index-repair":     "whole-keyspace index pass: writes index keys, not book rows (its WholeKind reason)",
	"books.maintenance.retention-and-hygiene":      "deletes dead book-prefix keys and old operations, no live book row (its WholeKind reason); not traced further",
	"books.maintenance.purge-empty-narrators":      "deletes only narrators no book links (its WholeKind reason); not traced further",
	"books.ai.author-merge-apply":                  notTraced,
	"books.ai.author-scan-apply":                   notTraced,
	"books.dedup.build-isbn-index":                 notTraced,
	"books.dedup.narrator-merge":                   notTraced,
	"books.dedup.publisher-merge":                  notTraced,
	"books.dedup.series-dedup":                     notTraced,
	"books.entities.author-merge":                  notTraced,
	"books.entities.author-reclassify":             notTraced,
	"books.library.ai-parse":                       notTraced,
	"books.library.bulk-write-back":                notTraced,
	"books.library.purge-soft-deleted":             notTraced,
	"books.library.transcode":                      notTraced,
	"books.library.write-back-pending":             notTraced,
	"books.maintenance.booksig-sidecar-migrate":    notTraced,
	"books.maintenance.chapters-backfill":          notTraced,
	"books.maintenance.prune-book-snapshots":       notTraced,
	"books.maintenance.trash-cleanup":              notTraced,
	"books.metadata.batch-apply-refusals-reset":    notTraced,
	"books.metadata.batch-save":                    notTraced,
	"books.reconcile.apply":                        notTraced,
}

// Every kind that writes books/books declares the rows its book writes stage
// with the book row (metadata_cache and indexes), or is listed in
// bookWritersWithoutBookKeyedRows saying why. A new kind is held to this by
// default; it needs no row in bookKeyedWritePaths to be caught.
func TestBookKeyedWritesGuard_BookWritersDeclareTheBookRows(t *testing.T) {
	books := tasks.Res("books", string(ops.ResBooks))
	keyed := []entity.Ref{tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResIndexes))}
	kinds := registeredBooksKinds(t)
	for k, d := range kinds {
		ws := tasks.CommonOf(d).Effects.WriteSet()
		if !slices.Contains(ws, books) {
			continue
		}
		var missing []string
		for _, r := range keyed {
			if !slices.Contains(ws, r) {
				missing = append(missing, r.Kind)
			}
		}
		_, listed := bookWritersWithoutBookKeyedRows[string(k)]
		switch {
		case len(missing) > 0 && !listed:
			t.Errorf("%s writes books/books but not %v. A book write (ModifyBook, UpdateBook, CreateBook, DeleteBook) stages "+
				"the book's stale stamp (metadata_cache) and its ident: rows (indexes) in the same batch: declare them, "+
				"PerItem when the kind writes the book only while holding it (internal/booklock)", k, missing)
		case len(missing) == 0 && listed:
			t.Errorf("%s now declares metadata_cache and indexes: remove it from bookWritersWithoutBookKeyedRows (the list may only shrink)", k)
		}
	}
	for k := range bookWritersWithoutBookKeyedRows {
		if _, ok := kinds[tasks.Kind(k)]; !ok {
			t.Errorf("bookWritersWithoutBookKeyedRows lists %s, which is not registered: remove it", k)
		}
	}
}
