// file: internal/books/store/pebble_store_author_books_trust_test.go
// guid: 9a4d2f71-0c3b-4e86-b5d9-6e72a1c8f043

package store

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/mediacore/storage"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// abTrustedStore is a store whose reconcile has just trusted the index: Bruce
// Wayne is credited on Batman: Year One, Selina Kyle exists with no books.
func abTrustedStore(t *testing.T) (p *PebbleStore, bruce, selina int, yearOne *Book) {
	t.Helper()
	p = newAuthorBooksPebble(t)
	bruce, selina = abMakeAuthor(t, p, "Bruce Wayne"), abMakeAuthor(t, p, "Selina Kyle")
	yearOne = abMakeBook(t, p, "Batman: Year One", bruce)
	require.NoError(t, p.SetBookAuthors(yearOne.ID, abCredits(yearOne.ID, bruce)))
	abRequireTrusted(t, p)
	return p, bruce, selina, yearOne
}

// abRequireTrusted reconciles and requires a clean, trusted result.
func abRequireTrusted(t *testing.T, p *PebbleStore) {
	t.Helper()
	rep, err := p.ReconcileAuthorBooksIndex(context.Background())
	require.NoError(t, err)
	require.True(t, rep.Trusted)
}

func abTrusted(t *testing.T, p *PebbleStore) bool {
	t.Helper()
	trusted, err := p.AuthorBooksIndexTrusted()
	require.NoError(t, err)
	return trusted
}

// abRequireListingMatchesScan requires the UseMemDB=false listing (the index
// when trusted, else the scan) to equal both the full scan
// (getBooksByAuthorIDFull) and what memdb lists, which links Book.AuthorID as
// well as the credit row. Callers run it before asserting on the trust flag,
// so a missed link fails here on the listing itself.
func abRequireListingMatchesScan(t *testing.T, p *PebbleStore, authorID int, want ...string) {
	t.Helper()
	mem, err := p.GetBooksByAuthorIDCore(authorID)
	require.NoError(t, err)
	require.ElementsMatch(t, want, abIDs(mem), "precondition: memdb lists the book through its AuthorID")
	p.UseMemDB = false
	defer func() { p.UseMemDB = true }()
	got, err := p.GetBooksByAuthorIDCore(authorID)
	require.NoError(t, err)
	require.ElementsMatch(t, abIDs(mem), abIDs(got), "the UseMemDB=false listing drops a book memdb lists")
	was := p.authorBooksVerifiedThisBoot.Swap(false) // the scan itself, not the index again
	scan, err := p.getBooksByAuthorIDFull(authorID)
	p.authorBooksVerifiedThisBoot.Store(was)
	require.NoError(t, err)
	scanIDs := make([]string, 0, len(scan))
	for _, b := range scan {
		scanIDs = append(scanIDs, b.ID)
	}
	require.ElementsMatch(t, scanIDs, abIDs(got), "the UseMemDB=false listing differs from the scan")
}

// TestAuthorBooksTrust_BookWriteThatUncoversIsStillListed: after a clean
// reconcile, a book-row write that leaves a listable book with an AuthorID its
// credit row lacks keeps the trust, and the index still lists the book.
func TestAuthorBooksTrust_BookWriteThatUncoversIsStillListed(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, p *PebbleStore, selina int, yearOne *Book) string
	}{
		{"UpdateBook moves the AuthorID off the credits", func(t *testing.T, p *PebbleStore, selina int, yearOne *Book) string {
			b, err := p.GetBookByID(yearOne.ID)
			require.NoError(t, err)
			b.AuthorID = &selina
			_, err = p.UpdateBook(b.ID, b)
			require.NoError(t, err)
			return b.ID
		}},
		{"ModifyBook moves the AuthorID off the credits", func(t *testing.T, p *PebbleStore, selina int, yearOne *Book) string {
			_, err := p.ModifyBook(yearOne.ID, func(b *Book) error { b.AuthorID = &selina; return nil })
			require.NoError(t, err)
			return yearOne.ID
		}},
		{"ModifyBookCredits moves the AuthorID off the list it writes", func(t *testing.T, p *PebbleStore, selina int, yearOne *Book) string {
			_, _, err := p.ModifyBookCredits(yearOne.ID, func(b *Book, _ *BookCreditsEdit) error { b.AuthorID = &selina; return nil })
			require.NoError(t, err)
			return yearOne.ID
		}},
		{"CreateBook that leaves its AuthorID uncredited", func(t *testing.T, p *PebbleStore, selina int, _ *Book) string {
			return abMakeLegacyBook(t, p, "Batman: The Long Halloween", selina).ID
		}},
		{"a trashed uncredited book restored", func(t *testing.T, p *PebbleStore, selina int, _ *Book) string {
			b := abMakeLegacyBook(t, p, "Batman: Dark Victory", selina)
			b.MarkedForDeletion = &yes
			_, err := p.UpdateBook(b.ID, b)
			require.NoError(t, err)
			abRequireTrusted(t, p) // trashed: not listable, so trusted
			b.MarkedForDeletion = &no
			_, err = p.UpdateBook(b.ID, b)
			require.NoError(t, err)
			return b.ID
		}},
		{"a non-primary uncredited book made primary", func(t *testing.T, p *PebbleStore, selina int, _ *Book) string {
			b := abMakeLegacyBook(t, p, "Batman: Haunted Knight", selina)
			b.IsPrimaryVersion = &no
			_, err := p.UpdateBook(b.ID, b)
			require.NoError(t, err)
			abRequireTrusted(t, p)
			b.IsPrimaryVersion = &yes
			_, err = p.UpdateBook(b.ID, b)
			require.NoError(t, err)
			return b.ID
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, selina, yearOne := abTrustedStore(t)
			id := tc.write(t, p, selina, yearOne)
			abRequireListingMatchesScan(t, p, selina, id)
			require.True(t, abTrusted(t, p))
		})
	}
}

// TestAuthorBooksTrust_BookWriteThatKeepsCoverageKeepsTrust: writes that cannot
// uncover a book cost no revocation, so the index keeps serving.
func TestAuthorBooksTrust_BookWriteThatKeepsCoverageKeepsTrust(t *testing.T) {
	yes := true
	p, bruce, selina, yearOne := abTrustedStore(t)

	b, err := p.GetBookByID(yearOne.ID)
	require.NoError(t, err)
	b.Title = "Batman: Year One (Deluxe)"
	_, err = p.UpdateBook(b.ID, b)
	require.NoError(t, err)
	require.True(t, abTrusted(t, p), "a write that leaves the AuthorID alone")

	abMakeBook(t, p, "Batman: Arkham Asylum", 0)
	require.True(t, abTrusted(t, p), "a create without an AuthorID")

	tr := &Book{Title: "Batman: Knightfall", FilePath: "/lib/batman/knightfall", AuthorID: &selina, MarkedForDeletion: &yes}
	_, err = p.CreateBook(tr)
	require.NoError(t, err)
	require.True(t, abTrusted(t, p), "a trashed create is not listable")

	_, _, err = p.ModifyBookCredits(yearOne.ID, func(bk *Book, c *BookCreditsEdit) error {
		bk.AuthorID = &selina
		c.Authors = abCredits(bk.ID, bruce, selina)
		return nil
	})
	require.NoError(t, err)
	require.True(t, abTrusted(t, p), "the AuthorID moves onto an author the same batch credits")
}

// TestAuthorBooksTrust_CreditRowDroppingAnAuthorIsStillListed: a credit writer
// that removes the author Book.AuthorID names leaves the book listed under it,
// from the index, as the scan and memdb list it.
func TestAuthorBooksTrust_CreditRowDroppingAnAuthorIsStillListed(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop func(t *testing.T, p *PebbleStore, yearOne *Book, bruce, selina int)
	}{
		{"SetBookAuthors", func(t *testing.T, p *PebbleStore, yearOne *Book, _, selina int) {
			require.NoError(t, p.SetBookAuthors(yearOne.ID, abCredits(yearOne.ID, selina)))
		}},
		{"ModifyBookAuthors", func(t *testing.T, p *PebbleStore, yearOne *Book, _, _ int) {
			_, err := p.ModifyBookAuthors(yearOne.ID, func([]BookAuthor) ([]BookAuthor, error) { return nil, nil })
			require.NoError(t, err)
		}},
		{"ModifyBookCredits", func(t *testing.T, p *PebbleStore, yearOne *Book, _, selina int) {
			_, _, err := p.ModifyBookCredits(yearOne.ID, func(_ *Book, c *BookCreditsEdit) error {
				c.Authors = abCredits(yearOne.ID, selina)
				return nil
			})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, bruce, selina, yearOne := abTrustedStore(t)
			require.NoError(t, p.SetBookAuthors(yearOne.ID, abCredits(yearOne.ID, bruce, selina)))
			require.True(t, abTrusted(t, p), "adding an author keeps the trust")

			tc.drop(t, p, yearOne, bruce, selina)
			abRequireListingMatchesScan(t, p, bruce, yearOne.ID)
			require.True(t, abTrusted(t, p))
		})
	}
}

// TestAuthorBooksTrust_UncoveringWriteDuringReconcileIsListed: a write that
// uncovers a book while the reconcile runs, after its scans read the rows, is
// listed all the same: the write records the link itself.
func TestAuthorBooksTrust_UncoveringWriteDuringReconcileIsListed(t *testing.T) {
	p, _, selina, yearOne := abTrustedStore(t)

	var hookRan bool
	authorBooksBeforeTrustHook = func() {
		hookRan = true
		_, err := p.ModifyBook(yearOne.ID, func(b *Book) error { b.AuthorID = &selina; return nil })
		require.NoError(t, err)
	}
	defer func() { authorBooksBeforeTrustHook = nil }()

	rep, err := p.ReconcileAuthorBooksIndex(context.Background())
	require.NoError(t, err)
	require.True(t, hookRan)
	require.Zero(t, rep.UncoveredBooks, "the scans ran before the write")
	require.True(t, rep.Trusted)
	require.False(t, rep.RevokedDuringRun)
	abRequireListingMatchesScan(t, p, selina, yearOne.ID)
	require.True(t, abTrusted(t, p))
}

// TestAuthorBooksTrust_ReplacedUndecodableCreditRowRevokes: a credit write over
// a row that does not decode cannot say which authors it dropped, so it revokes,
// also under a reconcile whose scans read the row before it broke.
func TestAuthorBooksTrust_ReplacedUndecodableCreditRowRevokes(t *testing.T) {
	p, _, selina, yearOne := abTrustedStore(t)
	breakAndReplace := func() {
		require.NoError(t, p.db.Set(bookAuthorsKey(yearOne.ID), []byte("{not json"), pebble.Sync))
		require.NoError(t, p.SetBookAuthors(yearOne.ID, abCredits(yearOne.ID, selina)))
	}
	breakAndReplace()
	require.False(t, abTrusted(t, p))

	authorBooksBeforeTrustHook = breakAndReplace
	defer func() { authorBooksBeforeTrustHook = nil }()
	rep, err := p.ReconcileAuthorBooksIndex(context.Background())
	require.NoError(t, err)
	require.False(t, rep.Trusted)
	require.True(t, rep.RevokedDuringRun)
}

// TestAuthorBooksTrust_TooManyUncoveredLinksRevokes: the links kept in memory
// are capped; past the cap the listings scan instead.
func TestAuthorBooksTrust_TooManyUncoveredLinksRevokes(t *testing.T) {
	p, bruce, _, _ := abTrustedStore(t)
	p.authorBooksUncovered.max = 2
	for _, id := range []string{"a", "b", "a"} {
		p.noteAuthorBooksUncovered(id, bruce)
	}
	require.True(t, abTrusted(t, p), "a repeated link counts once")
	p.noteAuthorBooksUncovered("c", bruce)
	require.False(t, abTrusted(t, p))
	rep, err := p.ReconcileAuthorBooksIndex(context.Background())
	require.NoError(t, err)
	require.False(t, rep.Trusted, "links were lost, so this process never trusts the index again")
}

// TestAuthorBooksTrust_UnpublishedWarmupWithdrawsTrustForGood: once the memdb
// warmup ends without publishing, reads stay on Pebble for the process, so the
// trust is withdrawn and no later reconcile grants it again.
func TestAuthorBooksTrust_UnpublishedWarmupWithdrawsTrustForGood(t *testing.T) {
	hold := make(chan struct{})
	restore := SetWarmupStartHookForTest(func() { <-hold })
	defer restore()
	// OpenStandalone, not NewPebbleStoreInMemory: that one waits for the
	// warmup to publish, which the held hook never lets it do.
	p, err := OpenStandalone("test_pebble_"+ulid.Make().String(), StandaloneOptions{FS: storage.MemFS()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })

	bruce := abMakeAuthor(t, p, "Bruce Wayne")
	b := abMakeBook(t, p, "Batman: The Killing Joke", bruce)
	require.NoError(t, p.SetBookAuthors(b.ID, abCredits(b.ID, bruce)))
	abRequireTrusted(t, p) // memdb not serving yet: exactly what the index covers

	require.NotNil(t, p.warmupCancel)
	p.warmupCancel() // the warmup now fails on its cancelled context
	close(hold)
	p.WaitForWarmup()
	require.Nil(t, p.memPtr.Load(), "precondition: memdb never published")
	require.False(t, abTrusted(t, p))

	rep, err := p.ReconcileAuthorBooksIndex(context.Background())
	require.NoError(t, err)
	require.Zero(t, rep.UncoveredBooks)
	require.False(t, rep.Trusted)
	require.True(t, rep.RevokedDuringRun)
	require.False(t, abTrusted(t, p))
}

// TestRunOpenRepairs_DropsTheV1AuthorBooksSentinel: the pre-F5-18j sentinel is
// gone before the store serves a write, not only once the background reconcile
// gets to it.
func TestRunOpenRepairs_DropsTheV1AuthorBooksSentinel(t *testing.T) {
	p := newAuthorBooksPebble(t)
	require.NoError(t, p.db.Set([]byte(authorBooksIndexSentinelV1), []byte("old-build"), pebble.Sync))
	require.NoError(t, p.runOpenRepairs())
	_, closer, err := p.db.Get([]byte(authorBooksIndexSentinelV1))
	if err == nil {
		closer.Close()
	}
	require.ErrorIs(t, err, pebble.ErrNotFound)
}
