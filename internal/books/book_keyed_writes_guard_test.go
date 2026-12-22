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
	// shared are key families of resources no book's lock covers that the
	// write must measurably commit, by prefix. Each writer must declare each
	// one (kind-wide: the guard checks the declaration, not its form).
	shared map[string]ops.Resource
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
	// version is a book version a setup created, for a write that updates it.
	version string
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
		// Each writes its book (ModifyBook, or ModifyBookFile, whose row is
		// the book write too) only while holding it.
		"books.dedup.publisher-merge",      // publishermerge: ModifyBook under booklock.HoldStable
		"books.dedup.series-dedup",         // dedup.DedupSeries: ModifyBook under holdBooks
		"books.library.ai-parse",           // scanner.saveAIFieldsLocked: ModifyBook under booklock.Hold
		"books.library.bulk-write-back",    // runBulkWriteBack: the RunBulkWriteBack row (ModifyBook, UpdateBookFile)
		"books.library.write-back-pending", // FinishApplyFileWorkTimed under lockApplyBook
		"books.library.transcode",          // transcodeLockedGroupWrite, EnsureSinglePrimary under lockApplyBook
		"books.metadata.batch-save",        // WriteBackBook, OrganizeAfterWriteBack under lockApplyBook
		"books.reconcile.apply",            // applyMatch: ModifyBook, ModifyBookFile under booklock.Hold
		// entities.ReclassifyAuthorAsNarrator: ModifyBook with LockBook
		// (holdBookFresh) on each book it moves.
		"books.entities.author-reclassify",
		"books.ai.author-scan-apply",
	}
	// credits are the kinds that rewrite a book's credits with its row
	// (ModifyBookCredits; authormerge.MoveCredits falls back to ModifyBook)
	// while holding the book.
	credits := []string{
		"books.ai.author-merge-apply", // reassignBooksFromAuthor: MoveCredits under holdBookFresh
		"books.ai.author-scan-apply",  // mergeAuthorsInto: MoveCredits under holdBookFresh / booklock.TryHold
		"books.entities.author-merge", // the same mergeAuthorsInto
		"books.dedup.narrator-merge",  // narratormerge.rewriteBook: ModifyBookCredits under HoldStable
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
			name: "ModifyBookCredits, a credit change with the book row",
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				_, _, err := st.ModifyBookCredits(f.cached, func(b *database.Book, _ *database.BookCreditsEdit) error {
					b.Title = "Recredited"
					return nil
				})
				require.NoError(t, err)
			},
			row:     table["ModifyBookCredits"],
			writers: credits,
		},
		{
			name: "DeleteBook",
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.DeleteBook(f.cached))
			},
			row: table["DeleteBook"],
			// audiobooks.RunPurge: the carry, then DeleteBook, per book under
			// booklock.Hold of the unit's books (purgeLockSet).
			writers: []string{"books.library.purge-soft-deleted"},
		},
		{
			name: "CreateBook",
			write: func(t *testing.T, st *database.PebbleStore, _ *bookKeyedFixture) {
				_, err := st.CreateBook(&database.Book{ID: ulid.Make().String(), Title: "New", Format: "m4b", FilePath: "/guard/new.m4b"})
				require.NoError(t, err)
			},
			row: table["CreateBook"],
			// The transcode records its output as a new book, under a hold
			// that names the new id before it exists (recordTranscodedVersion).
			writers: append(slices.Clone(scanner), "books.library.transcode"),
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
			row: table["MergeBooks"],
			// RecordSyncMerge mints the survivor's sync id and points the
			// loser's at it: sync_item: rows keyed by sync id, which no
			// book's lock covers (it can also rewrite the item the
			// survivor's sync id redirected to, another book's).
			shared:  map[string]ops.Resource{"sync_item:": ops.ResSyncIdentity},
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
	out, _ := measureKeys(t, path)
	return out
}

// measureKeys is measure, also returning every key the write committed.
func measureKeys(t *testing.T, path bookKeyedWritePath) ([]ops.Resource, []string) {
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
	keys := rec.take()
	var out []ops.Resource
	for _, k := range keys {
		if r, ok := bookKeyedResourceOf(k); ok && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out, keys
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
			wrote, keys := measureKeys(t, path)
			t.Logf("wrote %v", wrote)
			for prefix, r := range path.shared {
				require.True(t, slices.ContainsFunc(keys, func(k string) bool { return strings.HasPrefix(k, prefix) }),
					"the path wrote no %s key: the fixture or the table is wrong", prefix)
				for _, w := range path.writers {
					for _, k := range matching(t, w) {
						if !declares(k, r) {
							t.Errorf("%s writes %s (%s keys, %s) and does not declare it. No book's lock covers those rows: "+
								"declare it kind-wide (Effects.Writes)", k, r, prefix, path.name)
						}
					}
				}
			}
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

// tracedNeither starts the reason of a books writer that was traced and writes
// no book-keyed row: its book writes are all store paths of
// bookWritesWithoutBookKeyedRows, measured there to commit no metadata_cache
// and no ident: key.
const tracedNeither = "traced 2026-12-22, writes neither: "

// bookWritersWithoutBookKeyedRows are the kinds that write books/books but do
// not declare both metadata_cache and indexes, with why. Seeded 2026-12-22
// from the registered kinds; the list may only shrink. An entry whose reason
// starts with tracedNeither must be a writer of a measured path in
// bookWritesWithoutBookKeyedRows.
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
	"books.dedup.build-isbn-index":                 tracedNeither + "WriteISBNIndexForBook (book:isbn10:/isbn13:/asin: rows) and SetISBNIndexBuilt (settings)",
	"books.maintenance.chapters-backfill":          tracedNeither + "SaveChaptersForBook only (its one write)",
	"books.maintenance.booksig-sidecar-migrate":    tracedNeither + "MigrateBookSigToSidecar only: the stripped book: row and its book_sig: sidecar, not through the book write",
	"books.maintenance.prune-book-snapshots":       tracedNeither + "PruneBookSnapshots only (book_ver: rows; maintenance/jobs jobTraces)",
	"books.maintenance.trash-cleanup":              tracedNeither + "UpdateBookVersion (version rows) and the merge-stop streak raw key; no carry, no DeleteBook",
	"books.metadata.batch-apply-refusals-reset":    tracedNeither + "DeleteRawBatch of apply_refusal: rows only",
}

// bookWritesWithoutBookKeyedRows are the store write paths of the kinds listed
// tracedNeither: each must commit at least one key (so a write the recorder
// cannot see does not pass as writing nothing) and no book-keyed one.
func bookWritesWithoutBookKeyedRows() []bookKeyedWritePath {
	return []bookKeyedWritePath{
		{
			name: "WriteISBNIndexForBook",
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.WriteISBNIndexForBook(f.keep, "0123456789", "9780123456789", "B000000001"))
			},
			writers: []string{"books.dedup.build-isbn-index"},
		},
		{
			name: "SaveChaptersForBook",
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.SaveChaptersForBook(f.keep, []database.Chapter{{ID: 1, StartSec: 0, EndSec: 60, Title: "One", Source: "embedded"}}))
			},
			writers: []string{"books.maintenance.chapters-backfill"},
		},
		{
			// chapters-backfill clears a book's chapters with an empty set.
			name: "SaveChaptersForBook with no chapters (the delete)",
			setup: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.SaveChaptersForBook(f.keep, []database.Chapter{{ID: 1, StartSec: 0, EndSec: 60, Title: "One", Source: "embedded"}}))
			},
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.SaveChaptersForBook(f.keep, nil))
			},
			writers: []string{"books.maintenance.chapters-backfill"},
		},
		{
			name: "MigrateBookSigToSidecar, a row with an inline signature",
			setup: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				raw, err := st.GetRaw("book:" + f.keep)
				require.NoError(t, err)
				var row map[string]any
				require.NoError(t, json.Unmarshal(raw, &row))
				row["book_sig_v1"], row["book_sig_segments"] = "c2ln", 3
				out, err := json.Marshal(row)
				require.NoError(t, err)
				require.NoError(t, st.SetRaw("book:"+f.keep, out))
			},
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				got, err := st.MigrateBookSigToSidecar(f.keep, false)
				require.NoError(t, err)
				require.Equal(t, database.BookSigMigrateMigrated, got, "the fixture row was not a candidate")
			},
			writers: []string{"books.maintenance.booksig-sidecar-migrate"},
		},
		{
			name: "PruneBookSnapshots",
			setup: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				for i := range 3 {
					_, err := st.ModifyBook(f.keep, func(b *database.Book) error { b.Title = "Twin " + string(rune('a'+i)); return nil })
					require.NoError(t, err)
				}
			},
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				n, err := st.PruneBookSnapshots(f.keep, 0)
				require.NoError(t, err)
				require.Positive(t, n, "the fixture left no snapshot to prune")
			},
			writers: []string{"books.maintenance.prune-book-snapshots"},
		},
		{
			name: "UpdateBookVersion and the trash-cleanup streak key",
			setup: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				v, err := st.CreateBookVersion(&database.BookVersion{BookID: f.keep, Status: database.BookVersionStatusTrash, Format: "m4b"})
				require.NoError(t, err)
				f.version = v.ID
			},
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				v, err := st.GetBookVersion(f.version)
				require.NoError(t, err)
				v.Status = database.BookVersionStatusPurging
				require.NoError(t, st.UpdateBookVersion(v))
				require.NoError(t, st.SetRaw("versions:trash_cleanup:merge_stop_streak", []byte("1")))
			},
			writers: []string{"books.maintenance.trash-cleanup"},
		},
		{
			name: "DeleteRawBatch of apply_refusal: rows",
			setup: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.SetRaw("apply_refusal:"+f.keep, []byte(`{}`)))
			},
			write: func(t *testing.T, st *database.PebbleStore, f *bookKeyedFixture) {
				require.NoError(t, st.DeleteRawBatch([]string{"apply_refusal:" + f.keep}))
			},
			writers: []string{"books.metadata.batch-apply-refusals-reset"},
		},
	}
}

func TestBookKeyedWritesGuard_TracedWritersWriteNoBookKeyedRow(t *testing.T) {
	kinds := registeredBooksKinds(t)
	covered := map[string]bool{}
	for _, path := range bookWritesWithoutBookKeyedRows() {
		t.Run(path.name, func(t *testing.T) {
			wrote, keys := measureKeys(t, path)
			require.NotEmpty(t, keys, "the path committed no key the recorder saw: it proves nothing")
			require.Empty(t, wrote, "the path wrote book-keyed rows (keys %v): its writers must declare them, PerItem under the book's hold", keys)
			for _, w := range path.writers {
				if _, ok := kinds[tasks.Kind(w)]; !ok {
					t.Errorf("writer %q is not registered: fix the table", w)
				}
				if !strings.HasPrefix(bookWritersWithoutBookKeyedRows[w], tracedNeither) {
					t.Errorf("%s writes only this path's rows: list it in bookWritersWithoutBookKeyedRows with a %q reason", w, tracedNeither)
				}
				covered[w] = true
			}
		})
	}
	for k, why := range bookWritersWithoutBookKeyedRows {
		if strings.HasPrefix(why, tracedNeither) && !covered[k] {
			t.Errorf("bookWritersWithoutBookKeyedRows says %s was traced to write neither, but no measured path names it", k)
		}
	}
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
