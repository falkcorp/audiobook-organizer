// file: internal/plugins/maintenance/author_split_apply_test.go
// version: 1.1.5
// guid: 4e8a1c73-b5d2-49f6-8a0e-d37c9f12b6a5
// last-edited: 2026-11-19

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// splitDeps drives runAuthorSplitScan with a real store, a steerable scan
// stand-down gate and a count of dedup cache invalidations. The apply calls the
// gate from pool workers, so every recorded field is behind mu.
type splitDeps struct {
	fakeDeps

	// renewOK answers RenewScanStandDown (1-based call number); nil = always true.
	renewOK    func(call int) bool
	acquireErr error

	mu            sync.Mutex
	acquires      []string // holder op ids
	releases      int
	renews        int
	invalidations int
}

func (d *splitDeps) InvalidateDedupCache() {
	d.mu.Lock()
	d.invalidations++
	d.mu.Unlock()
}

func (d *splitDeps) AcquireScanStandDown(_ context.Context, holder, _ string) (func(), error) {
	if d.acquireErr != nil {
		return nil, d.acquireErr
	}
	d.mu.Lock()
	d.acquires = append(d.acquires, holder)
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		d.releases++
		d.mu.Unlock()
	}, nil
}

func (d *splitDeps) RenewScanStandDown(string) bool {
	d.mu.Lock()
	d.renews++
	n := d.renews
	d.mu.Unlock()
	return d.renewOK == nil || d.renewOK(n)
}

func (d *splitDeps) snapshot() (acquires []string, releases, invalidations int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.acquires...), d.releases, d.invalidations
}

func newSplitDeps(store database.Store) *splitDeps {
	return &splitDeps{store: store}
}

func runSplit(t *testing.T, d *splitDeps, body string) (*opIDReporter, error) {
	t.Helper()
	p := &Plugin{deps: d}
	rep := &opIDReporter{id: "op-split"}
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return rep, p.runAuthorSplitScan(context.Background(), raw, rep)
}

// mkSplitBooks creates n live books credited (junction + legacy primary) to the
// composite and returns their IDs.
func mkSplitBooks(t *testing.T, st database.Store, compositeID, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		b, err := st.CreateBook(&database.Book{
			Title:            fmt.Sprintf("split-apply-%d-%02d", compositeID, i),
			FilePath:         fmt.Sprintf("/split-apply/%d/%02d.m4b", compositeID, i),
			AuthorID:         new(compositeID),
			IsPrimaryVersion: new(true),
		})
		require.NoError(t, err)
		require.NoError(t, st.SetBookAuthors(b.ID, []database.BookAuthor{{BookID: b.ID, AuthorID: compositeID, Role: "author"}}))
		ids[i] = b.ID
	}
	return ids
}

func creditCounts(t *testing.T, st database.Store, bookID string) map[int]int {
	t.Helper()
	credits, err := st.GetBookAuthors(bookID)
	require.NoError(t, err)
	out := map[int]int{}
	for _, c := range credits {
		out[c.AuthorID]++
	}
	return out
}

// The preview takes no gate and invalidates nothing: a daily scheduled preview
// must not park the scan.
func TestAuthorSplitScan_PreviewTakesNoStandDown(t *testing.T) {
	st := newSplitRelinkStore(t)
	composite, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	mkSplitBooks(t, st, composite.ID, 2)
	d := newSplitDeps(st)

	for _, body := range []string{"", `{}`, `{"dry_run":true}`} {
		_, err := runSplit(t, d, body)
		require.NoError(t, err)
	}
	acquires, _, inv := d.snapshot()
	require.Empty(t, acquires, "a preview took the scan stand-down")
	require.Zero(t, inv)
	require.Zero(t, d.renews, "a preview renewed a lease")
}

// An apply that finds nothing to split must not park a running scan.
func TestAuthorSplitScan_ApplyWithNothingToSplitTakesNoStandDown(t *testing.T) {
	st := newSplitRelinkStore(t)
	_, err := st.CreateAuthor("Bruce Wayne")
	require.NoError(t, err)
	d := newSplitDeps(st)

	rep, err := runSplit(t, d, `{"dry_run":false}`)
	require.NoError(t, err)
	acquires, _, inv := d.snapshot()
	require.Empty(t, acquires)
	require.Zero(t, inv, "nothing was written, so the cache is not dropped")
	require.Contains(t, strings.Join(rep.logs, "\n"), "Split 0 composite authors")
}

// The apply holds the stand-down under the op's own id for the whole pass,
// releases it, and drops the dedup cache exactly once.
func TestAuthorSplitScan_ApplyHoldsStandDownAndInvalidatesOnce(t *testing.T) {
	st := newSplitRelinkStore(t)
	c1, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	c2, err := st.CreateAuthor("Selina Kyle & Tim Drake")
	require.NoError(t, err)
	mkSplitBooks(t, st, c1.ID, 3)
	mkSplitBooks(t, st, c2.ID, 3)
	d := newSplitDeps(st)

	rep, err := runSplit(t, d, `{"dry_run":false}`)
	require.NoError(t, err)
	acquires, releases, inv := d.snapshot()
	require.Equal(t, []string{"op-split"}, acquires)
	require.Equal(t, 1, releases)
	require.Equal(t, 1, inv)
	require.Contains(t, strings.Join(rep.logs, "\n"), "Split 2 composite authors, updated 6 books (0 errors")
}

// A scan that does not park fails the apply before its first write.
func TestAuthorSplitScan_ApplyRefusesWhenScanDoesNotStandDown(t *testing.T) {
	st := newSplitRelinkStore(t)
	composite, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	books := mkSplitBooks(t, st, composite.ID, 2)
	d := newSplitDeps(st)
	d.acquireErr = errors.New("scan did not park within 5m0s")

	_, err = runSplit(t, d, `{"dry_run":false}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "a library scan is running")
	require.Contains(t, err.Error(), "maintenance.author-split-scan apply")

	bruce, gerr := st.GetAuthorByName("Bruce Wayne")
	require.NoError(t, gerr)
	require.Nil(t, bruce, "a part was created without the stand-down")
	kept, gerr := st.GetAuthorByID(composite.ID)
	require.NoError(t, gerr)
	require.NotNil(t, kept)
	require.Equal(t, map[int]int{composite.ID: 1}, creditCounts(t, st, books[0]))
	_, _, inv := d.snapshot()
	require.Zero(t, inv)
}

// A lapsed lease between composites stops the apply before the next composite's
// parts are created, and the error names where it stopped. The first composite's
// parts were written, so the cache is still dropped.
func TestAuthorSplitScan_ApplyStopsBeforeNextCompositeWhenLeaseIsLost(t *testing.T) {
	st := newSplitRelinkStore(t)
	c1, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	c2, err := st.CreateAuthor("Selina Kyle & Tim Drake")
	require.NoError(t, err)
	mkSplitBooks(t, st, c1.ID, 1)
	mkSplitBooks(t, st, c2.ID, 1)
	d := newSplitDeps(st)
	d.renewOK = func(call int) bool { return call == 1 } // only the first composite's beat

	_, err = runSplit(t, d, `{"dry_run":false}`)
	require.ErrorIs(t, err, registry.ErrScanStandDownLost)
	require.ErrorContains(t, err, "stopped before creating the parts of")

	tim, gerr := st.GetAuthorByName("Tim Drake")
	require.NoError(t, gerr)
	require.Nil(t, tim, "a part of the second composite was created after the lease was lost")
	for _, c := range []*database.Author{c1, c2} {
		kept, gerr := st.GetAuthorByID(c.ID)
		require.NoError(t, gerr)
		require.NotNil(t, kept, "no composite may be deleted when the apply stops before the pool")
	}
	_, releases, inv := d.snapshot()
	require.Equal(t, 1, releases)
	require.Equal(t, 1, inv, "the first composite's parts were created; the cache must be dropped")
}

// A lapsed lease inside the pool stops it before the next book's write: not
// every book is relinked, the composite is not deleted, and the error says how
// far the apply got.
func TestAuthorSplitScan_ApplyStopsInPoolWhenLeaseIsLost(t *testing.T) {
	st := newSplitRelinkStore(t)
	composite, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	books := mkSplitBooks(t, st, composite.ID, 24)
	d := newSplitDeps(st)
	d.renewOK = func(call int) bool { return call <= 3 }

	_, err = runSplit(t, d, `{"dry_run":false}`)
	require.ErrorIs(t, err, registry.ErrScanStandDownLost)
	require.ErrorContains(t, err, "author-split-scan stopped after")

	kept, gerr := st.GetAuthorByID(composite.ID)
	require.NoError(t, gerr)
	require.NotNil(t, kept, "the composite was deleted by an apply that lost its lease")
	untouched := 0
	for _, id := range books {
		if creditCounts(t, st, id)[composite.ID] == 1 {
			untouched++
		}
	}
	require.Positive(t, untouched, "every book was relinked after the lease was lost")
	_, _, inv := d.snapshot()
	require.Equal(t, 1, inv, "books written before the stop changed credits; the cache must be dropped")
}

// CLAUDE.md concurrency rule: the apply runs on a bounded pool. Each credit
// write blocks until a second is in flight; a sequential loop never starts the
// second and the wait times out. Run under -race: the counters, the Label
// closure and the fakes are shared across workers.
func TestAuthorSplitScan_ApplyRelinksConcurrently(t *testing.T) {
	st := newSplitRelinkStore(t)
	composite, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	books := mkSplitBooks(t, st, composite.ID, 16)

	var inFlight, peak atomic.Int64
	both := make(chan struct{})
	var closeOnce sync.Once
	store := splitFaultStore{PebbleStore: st}
	store.beforeCommit = func(string) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n >= 2 {
			closeOnce.Do(func() { close(both) })
		}
		select {
		case <-both:
		case <-time.After(2 * time.Second):
		}
	}
	d := newSplitDeps(store)

	rep, err := runSplit(t, d, `{"dry_run":false}`)
	require.NoError(t, err)
	require.GreaterOrEqual(t, peak.Load(), int64(2), "the apply relinked one book at a time")
	require.LessOrEqual(t, peak.Load(), int64(authorSplitScanWorkers), "the pool must stay bounded")
	require.Contains(t, strings.Join(rep.logs, "\n"), "Split 1 composite authors, updated 16 books")
	bruce, err := st.GetAuthorByName("Bruce Wayne")
	require.NoError(t, err)
	require.NotNil(t, bruce)
	for _, id := range books {
		require.Equal(t, 1, creditCounts(t, st, id)[bruce.ID])
	}
}

// splitWriteCounter counts the per-book writes the split makes through the store
// it is handed: the apply must make exactly one, ModifyBookCredits, for each book.
type splitWriteCounter struct {
	*database.PebbleStore
	credits, authors, rows atomic.Int64
}

func (c *splitWriteCounter) ModifyBookCredits(id string, fn func(*database.Book, *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	c.credits.Add(1)
	return c.PebbleStore.ModifyBookCredits(id, fn)
}

func (c *splitWriteCounter) ModifyBookAuthors(id string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error) {
	c.authors.Add(1)
	return c.PebbleStore.ModifyBookAuthors(id, fn)
}

func (c *splitWriteCounter) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	c.rows.Add(1)
	return c.PebbleStore.ModifyBook(id, fn)
}

// Each book is written once: its credits and its primary author are the same
// commit, so no lock or crash can find the book between the two.
func TestAuthorSplitScan_WritesEachBookInOneCommit(t *testing.T) {
	st := newSplitRelinkStore(t)
	composite, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	books := mkSplitBooks(t, st, composite.ID, 4)
	counter := &splitWriteCounter{PebbleStore: st}

	_, err = runSplit(t, newSplitDeps(counter), `{"dry_run":false}`)
	require.NoError(t, err)

	require.EqualValues(t, len(books), counter.credits.Load(), "one commit per book")
	require.Zero(t, counter.authors.Load(), "a separate credits write per book")
	require.Zero(t, counter.rows.Load(), "a separate primary-author write per book")
}

// A book credited to two composites is one work item, and a part the composites
// share is created once. Both substitutions land, the primary follows the
// composite it named, and each person is credited once.
func TestAuthorSplitScan_BookUnderTwoCompositesAndSharedPart(t *testing.T) {
	st := newSplitRelinkStore(t)
	c1, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	c2, err := st.CreateAuthor("Bruce Wayne & Selina Kyle")
	require.NoError(t, err)
	only1 := mkSplitBooks(t, st, c1.ID, 3)
	only2 := mkSplitBooks(t, st, c2.ID, 3)
	both, err := st.CreateBook(&database.Book{
		Title: "split-apply-both", FilePath: "/split-apply/both.m4b",
		AuthorID: new(c1.ID), IsPrimaryVersion: new(true),
	})
	require.NoError(t, err)
	require.NoError(t, st.SetBookAuthors(both.ID, []database.BookAuthor{
		{BookID: both.ID, AuthorID: c1.ID, Role: "author"},
		{BookID: both.ID, AuthorID: c2.ID, Role: "author", Position: 1},
	}))

	_, err = runSplit(t, newSplitDeps(st), `{"dry_run":false}`)
	require.NoError(t, err)

	all, err := st.GetAllAuthors()
	require.NoError(t, err)
	byName := map[string]int{}
	for _, a := range all {
		byName[a.Name]++
	}
	require.Equal(t, map[string]int{"Bruce Wayne": 1, "Dick Grayson": 1, "Selina Kyle": 1}, byName,
		"each part exists exactly once and both composites are gone")
	bruce, _ := st.GetAuthorByName("Bruce Wayne")
	dick, _ := st.GetAuthorByName("Dick Grayson")
	barbara, _ := st.GetAuthorByName("Selina Kyle")

	require.Equal(t, map[int]int{bruce.ID: 1, dick.ID: 1, barbara.ID: 1}, creditCounts(t, st, both.ID))
	full, err := st.GetBookByID(both.ID)
	require.NoError(t, err)
	require.NotNil(t, full.AuthorID)
	require.Equal(t, bruce.ID, *full.AuthorID)
	for _, id := range only1 {
		require.Equal(t, map[int]int{bruce.ID: 1, dick.ID: 1}, creditCounts(t, st, id))
	}
	for _, id := range only2 {
		require.Equal(t, map[int]int{bruce.ID: 1, barbara.ID: 1}, creditCounts(t, st, id))
	}
}

// The split decides on the fresh row and credit list inside its one commit, so a
// book another writer moved off the composite between the listing and the commit
// is left as that writer left it: no parts are resurrected on it and its new
// credit survives. Here the other writer re-credits the book to a different
// author and repoints its primary just before the split's commit.
func TestAuthorSplitScan_LeavesBookAnotherWriterMovedOffTheComposite(t *testing.T) {
	st := newSplitRelinkStore(t)
	composite, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	other, err := st.CreateAuthor("Zed Other")
	require.NoError(t, err)
	books := mkSplitBooks(t, st, composite.ID, 2)
	moved, kept := books[0], books[1]

	store := splitFaultStore{PebbleStore: st}
	store.beforeCommit = func(id string) {
		if id != moved {
			return
		}
		_, merr := st.ModifyBook(id, func(b *database.Book) error {
			b.AuthorID = new(other.ID)
			return nil
		})
		require.NoError(t, merr)
		require.NoError(t, st.SetBookAuthors(id, []database.BookAuthor{{BookID: id, AuthorID: other.ID, Role: "author"}}))
	}

	_, err = runSplit(t, newSplitDeps(store), `{"dry_run":false}`)
	require.NoError(t, err)

	require.Equal(t, map[int]int{other.ID: 1}, creditCounts(t, st, moved), "the other writer's credit was overwritten")
	full, err := st.GetBookByID(moved)
	require.NoError(t, err)
	require.NotNil(t, full.AuthorID)
	require.Equal(t, other.ID, *full.AuthorID)

	bruce, err := st.GetAuthorByName("Bruce Wayne")
	require.NoError(t, err)
	require.NotNil(t, bruce)
	dick, err := st.GetAuthorByName("Dick Grayson")
	require.NoError(t, err)
	require.Equal(t, map[int]int{bruce.ID: 1, dick.ID: 1}, creditCounts(t, st, kept))
	gone, err := st.GetAuthorByID(composite.ID)
	require.NoError(t, err)
	require.Nil(t, gone, "nothing credits the composite any more, so it is deleted")
}

// A book that credits the composite only through Book.AuthorID (no junction row,
// the default shape CreateBook leaves) or through both, whose one commit fails on
// the first pass. Nothing may be lost or half moved: the book is left exactly as
// it was (still credited to and pointing at the composite), the composite
// survives because the book is still listed under it, and a healthy rerun
// credits both parts exactly once, repoints the primary and only then deletes the
// composite.
func TestAuthorSplitScan_NoCreditLostWhenTheCommitFails(t *testing.T) {
	for _, shape := range []string{"legacy-only", "junction-and-legacy"} {
		t.Run(shape, func(t *testing.T) {
			st := newSplitRelinkStore(t)
			composite, err := st.CreateAuthor("Jason Todd & Damian Wayne")
			require.NoError(t, err)
			b, err := st.CreateBook(&database.Book{
				Title:            "split-crash-safe",
				FilePath:         "/split-crash-safe/book.m4b",
				AuthorID:         new(composite.ID),
				IsPrimaryVersion: new(true),
			})
			require.NoError(t, err)
			before := creditCounts(t, st, b.ID)
			if shape == "junction-and-legacy" {
				require.NoError(t, st.SetBookAuthors(b.ID, []database.BookAuthor{{BookID: b.ID, AuthorID: composite.ID, Role: "author"}}))
				before = creditCounts(t, st, b.ID)
			}

			rep, err := runSplit(t, newSplitDeps(splitFaultStore{PebbleStore: st, failCommit: b.ID}), `{"dry_run":false}`)
			require.NoError(t, err)
			// Two errors: the book whose commit failed, and the composite the run
			// refused to delete while that book still names it.
			require.Contains(t, strings.Join(rep.logs, "\n"), "(2 errors, 1 books not relinked due to credit-list errors,", "the failed commit was not counted against the book")

			kept, gerr := st.GetAuthorByID(composite.ID)
			require.NoError(t, gerr)
			require.NotNil(t, kept, "the composite was deleted while the book was not split; logs: %v", rep.logs)
			jason, gerr := st.GetAuthorByName("Jason Todd")
			require.NoError(t, gerr)
			require.NotNil(t, jason)
			damian, gerr := st.GetAuthorByName("Damian Wayne")
			require.NoError(t, gerr)
			require.NotNil(t, damian)
			mid, gerr := st.GetBookByID(b.ID)
			require.NoError(t, gerr)
			require.NotNil(t, mid.AuthorID)
			require.Equal(t, composite.ID, *mid.AuthorID, "the primary moved although the commit failed")
			require.Equal(t, before, creditCounts(t, st, b.ID), "the credits moved although the commit failed")

			_, err = runSplit(t, newSplitDeps(st), `{"dry_run":false}`)
			require.NoError(t, err)

			gone, gerr := st.GetAuthorByID(composite.ID)
			require.NoError(t, gerr)
			require.Nil(t, gone, "the rerun should finish the split")
			require.Equal(t, map[int]int{jason.ID: 1, damian.ID: 1}, creditCounts(t, st, b.ID))
			full, gerr := st.GetBookByID(b.ID)
			require.NoError(t, gerr)
			require.NotNil(t, full.AuthorID)
			require.Equal(t, jason.ID, *full.AuthorID)
		})
	}
}

// Listing a composite's books can fall back to a Pebble scan, and the parts are
// already created by then, so the lease is checked before each composite's
// listing: a lease that lapsed after the first beat stops the apply there, names
// the composite, and deletes nothing.
func TestAuthorSplitScan_ApplyStopsBeforeListingWhenLeaseIsLost(t *testing.T) {
	st := newSplitRelinkStore(t)
	composite, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	books := mkSplitBooks(t, st, composite.ID, 2)
	d := newSplitDeps(st)
	d.renewOK = func(call int) bool { return call == 1 } // the part-creation beat only

	_, err = runSplit(t, d, `{"dry_run":false}`)
	require.ErrorIs(t, err, registry.ErrScanStandDownLost)
	require.ErrorContains(t, err, `stopped before listing books of "Bruce Wayne & Dick Grayson"`)

	kept, gerr := st.GetAuthorByID(composite.ID)
	require.NoError(t, gerr)
	require.NotNil(t, kept)
	require.Equal(t, map[int]int{composite.ID: 1}, creditCounts(t, st, books[0]), "a book was relinked after the lease was lost")
	_, releases, inv := d.snapshot()
	require.Equal(t, 1, releases)
	require.Equal(t, 1, inv, "the parts were created before the stop; the cache must be dropped")
}

// A store that cannot write a book's credits and row as one commit is refused
// ONCE, before anything is written: no part of any composite is created, no lock
// is taken and no composite is touched. Refusing per book would first create every
// part author and then fail each book, leaving rows nothing credits.
func TestAuthorSplitScan_ApplyOnAStoreWithoutTheCreditsCommitIsRefusedBeforeAnyWrite(t *testing.T) {
	st := newSplitRelinkStore(t)
	c1, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	c2, err := st.CreateAuthor("Selina Kyle & Tim Drake")
	require.NoError(t, err)
	mkSplitBooks(t, st, c1.ID, 2)
	mkSplitBooks(t, st, c2.ID, 1)
	before, err := st.GetAllAuthors()
	require.NoError(t, err)
	d := newSplitDeps(noCreditsStore{Store: st, pebble: st})

	rep, err := runSplit(t, d, `{"dry_run":false}`)

	require.ErrorIs(t, err, database.ErrBookCreditsUnsupported)
	require.ErrorContains(t, err, "author-split-scan")
	// the refusal names the store the server built, not the adapter around it
	require.ErrorContains(t, err, "store is maintenance.noCreditsStore", "HEAD's %T text")
	after, gerr := st.GetAllAuthors()
	require.NoError(t, gerr)
	require.Len(t, after, len(before), "an author row was created before the refusal")
	for _, name := range []string{"Bruce Wayne", "Dick Grayson", "Selina Kyle", "Tim Drake"} {
		part, perr := st.GetAuthorByName(name)
		require.NoError(t, perr)
		require.Nil(t, part, "part %q was created by a run that could not credit it", name)
	}
	for _, c := range []*database.Author{c1, c2} {
		kept, perr := st.GetAuthorByID(c.ID)
		require.NoError(t, perr)
		require.NotNil(t, kept)
	}
	acquires, _, invalidations := d.snapshot()
	require.Empty(t, acquires, "the scan stand-down was taken for a run that refused")
	require.Zero(t, invalidations, "the duplicate-author cache was dropped though nothing was written; logs: %v", rep.logs)
}

// The refusal belongs to the apply: a dry run only reads and still lists the
// composites on a store without the credits commit.
func TestAuthorSplitScan_DryRunOnAStoreWithoutTheCreditsCommitStillPreviews(t *testing.T) {
	st := newSplitRelinkStore(t)
	c, err := st.CreateAuthor("Bruce Wayne & Dick Grayson")
	require.NoError(t, err)
	mkSplitBooks(t, st, c.ID, 1)

	_, err = runSplit(t, newSplitDeps(noCreditsStore{Store: st, pebble: st}), `{"dry_run":true}`)

	require.NoError(t, err)
}
