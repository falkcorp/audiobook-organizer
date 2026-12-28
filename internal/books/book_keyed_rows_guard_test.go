// file: internal/books/book_keyed_rows_guard_test.go
// guid: 177f5c1e-dfed-4d73-992c-68310adec8c8

package books

import (
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
)

// The book-keyed row resources. Every row of metadata_cache (a book's
// candidate row metadata_cache:<id>, its per-source fetch rows
// metadata_fetch_cache:<id>:<source>, its answer-cache pointer row
// pcache:book:<id>) and every row of indexes (a book's ident: rows) is keyed
// by one book, and a book write stages its own rows of both in the same batch
// as the book row. So the book's lock (internal/booklock, core ref
// books/books#<id>) covers them: a kind that writes them only while holding
// the book declares them PerItem, as it does books, and then runs beside the
// scan and beside every other per-book job, waiting only for the books it
// touches. The shared provider answers (pcache:q:, pcache:asin:) are keyed by
// the question, not the book, and are their own resource, provider_answers,
// which stays kind-wide: no book's lock covers a row two books share.
//
// A kind that writes one of these resources for its whole run blocks every
// kind writing that resource per item, for its whole run, whatever books it
// touches: candidate-fetch did that to every maintenance kind until
// 2026-12-22. This guard fails such a kind unless it says why, with
// Effects.WholeKindOf(reason, ref) for that resource (or Effects.WholeKind for
// all its writes), and caps how many may say so. The caps may only go down.

// maxWholeKindBookKeyedWriters is, per book-keyed resource, how many
// registered kinds may write it for their whole run. Lower a cap when a kind
// is converted to PerItem; raising one needs the owner's OK.
var maxWholeKindBookKeyedWriters = map[bookres.Resource]int{
	// acoustid.reset-all, maintenance.purge-empty-authors, operations.revert
	// (WholeKind); metafetch.asin-backfill, metafetch.asin-backfill-books;
	// metafetch.pcache-sweep (a batched delete across many books' pointer
	// rows). scheduler.metadata-upgrade left 2026-12-22: its search runs under
	// the book's lock.
	bookres.MetadataCache: 6,
	// acoustid.reset-all, maintenance.ident-index-rebuild,
	// maintenance.purge-empty-authors, operations.revert (WholeKind).
	bookres.Indexes: 4,
}

func TestBookKeyedRowsGuard_PerBookIsTheDefault(t *testing.T) {
	kinds := registeredBooksKinds(t)
	for res, limit := range maxWholeKindBookKeyedWriters {
		ref := tasks.Res("books", string(res))
		whole := 0
		for k, d := range kinds {
			e := tasks.CommonOf(d).Effects
			writes := slices.Contains(e.WriteSet(), ref)
			perItem := slices.Contains(e.PerItemSet(), ref)
			reason := e.WholeKindReasonOf(ref)
			switch {
			case writes && perItem && reason != "":
				t.Errorf("%s declares both PerItem(%s) and a whole-run reason %q: pick one", k, res, reason)
			case writes && !perItem && reason == "":
				t.Errorf("%s writes %s for its whole run, so every kind writing it per book waits for it, whatever books they touch. "+
					"Write the book's %s rows only while holding the book (internal/booklock) and declare Effects.PerItem(%s), "+
					"or declare Effects.WholeKindOf(reason, %s) saying why it cannot", k, res, res, res, res)
			}
			if writes && !perItem && reason != "" {
				whole++
			}
		}
		if whole > limit {
			t.Errorf("%d kinds write %s for their whole run, over the cap of %d. The number may only go down: "+
				"give the new kind PerItem(%s) instead; raising the cap needs the owner's OK", whole, res, limit, res)
		}
	}
}

// TestBookKeyedRowsGuard_CandidateFetchBesideMaintenance is the prod case: a
// running metadata.candidate-fetch held books.maintenance.movement-atom-cleanup
// and books.maintenance.malformed-m4b-remux in the queue ("deferred:
// writeset"), because it wrote metadata_cache for its whole run and both
// maintenance kinds write it (with books and indexes) per book. Checked with
// the dispatcher's own rule (tasks.WriteSetsConflict) on the registered
// declarations, both ways round, for every book-keyed cache writer the
// candidate fetches run beside.
func TestBookKeyedRowsGuard_CandidateFetchBesideMaintenance(t *testing.T) {
	kinds := registeredBooksKinds(t)
	effects := func(k tasks.Kind) tasks.Effects {
		t.Helper()
		d, ok := kinds[k]
		if !ok {
			t.Fatalf("%s is not registered", k)
		}
		return tasks.CommonOf(d).Effects
	}
	fetchers := []tasks.Kind{
		"books.metadata.candidate-fetch",
		"books.metadata.stale-refetch",
		"books.identification.advance",
		"books.library.bulk-metadata-fetch",
	}
	others := []tasks.Kind{
		"books.maintenance.movement-atom-cleanup",
		"books.maintenance.malformed-m4b-remux",
		"books.maintenance.metadata-cache-reap",
	}
	for _, f := range fetchers {
		fe := effects(f)
		for _, o := range others {
			oe := effects(o)
			if tasks.WriteSetsConflict(fe.WriteSet(), fe.PerItemSet(), oe.WriteSet(), oe.PerItemSet()) {
				t.Errorf("%s and %s defer each other on their write sets (%v / %v vs %v / %v)",
					f, o, fe.WriteSet(), fe.PerItemSet(), oe.WriteSet(), oe.PerItemSet())
			}
			if tasks.WriteSetsConflict(oe.WriteSet(), oe.PerItemSet(), fe.WriteSet(), fe.PerItemSet()) {
				t.Errorf("%s and %s defer each other on their write sets (reversed)", o, f)
			}
		}
	}
	// The shared answers stay kind-wide: two fetchers still take turns, and
	// a whole-run cache writer still waits for a per-book one.
	cf, sr := effects("books.metadata.candidate-fetch"), effects("books.metadata.stale-refetch")
	if !tasks.WriteSetsConflict(cf.WriteSet(), cf.PerItemSet(), sr.WriteSet(), sr.PerItemSet()) {
		t.Error("candidate-fetch and stale-refetch no longer conflict: provider_answers is shared and must stay kind-wide")
	}
	sweep := effects("books.metafetch.pcache-sweep")
	if !tasks.WriteSetsConflict(cf.WriteSet(), cf.PerItemSet(), sweep.WriteSet(), sweep.PerItemSet()) {
		t.Error("candidate-fetch and pcache-sweep no longer conflict: the sweep deletes across books for its whole run")
	}
}

// importStillTakesTurns are the whole-run refs on which the import still
// excludes a per-book writer (and is excluded by it): the import's files,
// authors and series are held for its whole run.
var importStillTakesTurns = map[tasks.Kind][]entity.Ref{
	"books.maintenance.movement-atom-cleanup": {tasks.Res("books", string(bookres.BookFiles)), tasks.Res("books", string(bookres.Files))},
	"books.scheduler.metadata-upgrade": {tasks.Res("books", string(bookres.BookFiles)), tasks.Res("books", string(bookres.Authors)),
		tasks.Res("books", string(bookres.Series))},
}

// TestBookKeyedRowsGuard_ScanBesidePerBookCacheWriters: a scan batch
// (books.library.scan-process) and a folder import (books.library.import)
// declare their books and the rows keyed by them per item, so neither defers a
// per-book writer (metadata.candidate-fetch, maintenance.movement-atom-cleanup,
// scheduler.metadata-upgrade) on those rows, nor is deferred by one; they still wait for a whole-run writer of the keyed
// rows (ident-index-rebuild, pcache-sweep), which writes across books with no
// book's lock. Checked with the dispatcher's own rule on each scan kind's
// whole dispatch write set: for scan-process the refs its Subjects return for a
// concrete batch (the dispatcher uses only those), for import its declared
// writes.
func TestBookKeyedRowsGuard_ScanBesidePerBookCacheWriters(t *testing.T) {
	kinds := registeredBooksKinds(t)
	effects := func(k tasks.Kind) tasks.Effects {
		t.Helper()
		d, ok := kinds[k]
		if !ok {
			t.Fatalf("%s is not registered", k)
		}
		return tasks.CommonOf(d).Effects
	}
	rows := []entity.Ref{tasks.Res("books", string(bookres.MetadataCache)), tasks.Res("books", string(bookres.Indexes))}
	require.NotNil(t, tasks.CommonOf(kinds["books.library.scan-process"]).Subjects, "scan-process no longer narrows with Subjects: update this test")
	// A concrete batch's Subjects (internal/server processSubjects, pinned by
	// TestScanProcessSubjects): its folders, the books already in them, and
	// the keyed rows kind-wide.
	batch := func(book string) []entity.Ref {
		return append([]entity.Ref{tasks.ResID("books", string(bookres.ScanPending), "folder-"+book),
			tasks.ResID("books", string(bookres.Books), book)}, rows...)
	}
	scans := map[tasks.Kind][]entity.Ref{
		"books.library.scan-process": batch("owner"),
		"books.library.import":       effects("books.library.import").WriteSet(),
	}
	for scan, sw := range scans {
		sp := effects(scan).PerItemSet()
		for _, r := range append(slices.Clone(rows), tasks.Res("books", string(bookres.Books))) {
			require.Contains(t, effects(scan).PerItemSet(), r, "%s does not declare %v per item", scan, r)
		}
		for _, row := range rows {
			require.Contains(t, sw, row, "%s's dispatch write set does not name %v: a whole-run writer of it would run beside it", scan, row)
		}
		for _, o := range []tasks.Kind{"books.metadata.candidate-fetch", "books.maintenance.movement-atom-cleanup", "books.scheduler.metadata-upgrade"} {
			oe := effects(o)
			ow := oe.WriteSet()
			if exp, ok := importStillTakesTurns[o]; ok && scan == "books.library.import" {
				// The import holds its files, authors and series for the
				// whole run (found as the walk goes): a kind writing those
				// still takes turns with it on them, never on the books or
				// their keyed rows. Pinned, then checked on the rest.
				var shared []entity.Ref
				for _, r := range ow {
					if !slices.Contains(sp, r) && slices.Contains(sw, r) {
						shared = append(shared, r)
					}
				}
				require.ElementsMatch(t, exp, shared, "the import's whole-run conflict with %s changed: update importStillTakesTurns", o)
				ow = slices.DeleteFunc(slices.Clone(ow), func(r entity.Ref) bool { return slices.Contains(shared, r) })
			}
			if tasks.WriteSetsConflict(sw, sp, ow, oe.PerItemSet()) || tasks.WriteSetsConflict(ow, oe.PerItemSet(), sw, sp) {
				t.Errorf("%s and %s defer each other (%v / %v vs %v / %v)", scan, o, sw, sp, ow, oe.PerItemSet())
			}
		}
		for _, o := range []tasks.Kind{"books.maintenance.ident-index-rebuild", "books.metafetch.pcache-sweep"} {
			oe := effects(o)
			if !tasks.WriteSetsConflict(sw, sp, oe.WriteSet(), oe.PerItemSet()) {
				t.Errorf("%s no longer waits for %s: a whole-run writer of the book-keyed rows must exclude the scan", scan, o)
			}
		}
	}
	// Per item is not "unlocked": two batches that name the same book still
	// take turns, and batches over different books run together.
	sp := effects("books.library.scan-process").PerItemSet()
	require.True(t, tasks.WriteSetsConflict(batch("x"), sp, batch("x"), sp), "two scan batches over the same book must not run together")
	require.False(t, tasks.WriteSetsConflict(batch("x"), sp, batch("y"), sp), "scan batches over different books must run together")
}
