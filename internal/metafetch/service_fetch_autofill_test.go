// file: internal/metafetch/service_fetch_autofill_test.go
// version: 1.0.0
// guid: 03488736-8380-407c-b257-81e360b5dc58
// last-edited: 2026-11-29

package metafetch

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// A plain fetch (FetchMetadataForBook, FetchMetadataForBookByTitle) records that
// it filled the book: review status "auto_filled", never "matched". Fixtures
// are Batman titles and characters only.

const autoFillTitle = "The Long Halloween"

func autoFillRecord(desc string) []metadata.BookMetadata {
	return []metadata.BookMetadata{{Title: autoFillTitle, Author: "Jeph Loeb", Description: desc}}
}

func autoFillBook(t *testing.T, f *verdictFixture, status *string) string {
	t.Helper()
	b, err := f.store.CreateBook(&database.Book{Title: autoFillTitle, FilePath: "/lib/tlh/book.m4b", MetadataReviewStatus: status})
	require.NoError(t, err)
	return b.ID
}

func autoFillStatus(f *verdictFixture, id string) string {
	b := f.book(id)
	if b.MetadataReviewStatus == nil {
		return ""
	}
	return *b.MetadataReviewStatus
}

type autoFillRun struct {
	label string
	run   func(*Service, string) (*FetchMetadataResponse, error)
}

func autoFillRuns() []autoFillRun {
	return []autoFillRun{
		{"FetchMetadataForBook", func(s *Service, id string) (*FetchMetadataResponse, error) {
			return s.FetchMetadataForBook(context.Background(), id, Unattended)
		}},
		{"FetchMetadataForBookByTitle", func(s *Service, id string) (*FetchMetadataResponse, error) {
			return s.FetchMetadataForBookByTitle(context.Background(), id, Unattended)
		}},
	}
}

func TestAutoFetch_RecordsAutoFilledStatus(t *testing.T) {
	for _, fetch := range autoFillRuns() {
		t.Run(fetch.label, func(t *testing.T) {
			f := newVerdictFixture(t)
			require.NoError(t, f.store.EnsureIdentIndex(t.Context()))
			f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("Harvey Dent falls")}})
			id := autoFillBook(t, f, nil)

			resp, err := fetch.run(f.mfs, id)
			require.NoError(t, err)
			require.Equal(t, "auto_filled", *resp.Book.MetadataReviewStatus)
			require.Equal(t, "auto_filled", autoFillStatus(f, id))
			require.NotNil(t, f.book(id).Description, "the fields were filled in the same commit")
			// Never the identity claim, and no provenance a kept title would falsify.
			require.Nil(t, f.book(id).MetadataSourceHash)
			require.Nil(t, f.book(id).MetadataSource)

			v, ok, err := f.store.IdentStateFor(id)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, database.IdentApplied, v.State, "the panel counts a filled book as applied")
		})
	}
}

// A "pending" status is nobody's ruling.
func TestAutoFetch_PendingStatusIsStamped(t *testing.T) {
	f := newVerdictFixture(t)
	f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("The Falcone family")}})
	pending := "pending"
	id := autoFillBook(t, f, &pending)
	_, err := f.mfs.FetchMetadataForBook(context.Background(), id, Unattended)
	require.NoError(t, err)
	require.Equal(t, "auto_filled", autoFillStatus(f, id))
}

// An already-applied or already-filled book keeps its status.
func TestAutoFetch_NeverDowngradesAStatus(t *testing.T) {
	for _, keep := range []string{"matched", "audio_confirmed", "auto_filled"} {
		for _, fetch := range autoFillRuns() {
			t.Run(keep+"/"+fetch.label, func(t *testing.T) {
				f := newVerdictFixture(t)
				f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("Two-Face")}})
				id := autoFillBook(t, f, &keep)
				_, err := fetch.run(f.mfs, id)
				require.NoError(t, err)
				require.Equal(t, keep, autoFillStatus(f, id))
				require.NotNil(t, f.book(id).Description, "the fill itself still lands")
			})
		}
	}
}

// A fetch that fills no field still records: the provider answered and the
// scorer accepted a record.
func TestAutoFetch_RecordsEvenWhenNoFieldChanges(t *testing.T) {
	f := newVerdictFixture(t)
	desc := "Bruce Wayne and Harvey Dent"
	f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible",
		results: []metadata.BookMetadata{{Title: autoFillTitle, Description: desc}}}})
	b, err := f.store.CreateBook(&database.Book{Title: autoFillTitle, FilePath: "/lib/tlh/book.m4b", Description: &desc})
	require.NoError(t, err)
	_, err = f.mfs.FetchMetadataForBook(context.Background(), b.ID, Unattended)
	require.NoError(t, err)
	require.Equal(t, "auto_filled", autoFillStatus(f, b.ID))
}

// Picks that are refused before the write record nothing.
func TestAutoFetch_RefusedPicksRecordNothing(t *testing.T) {
	f := newVerdictFixture(t)
	ro := &verdictSource{name: "Open Library", results: autoFillRecord("review only")}
	f.mfs.SetOverrideSources([]metadata.MetadataSource{ro})
	id := autoFillBook(t, f, nil)
	_, err := f.mfs.FetchMetadataForBook(context.Background(), id, Unattended)
	require.ErrorIs(t, err, ErrReviewOnlyCandidatesNotApplied)
	require.Empty(t, autoFillStatus(f, id))
}

// A no_match book is refused at the start.
func TestAutoFetch_NoMatchBookIsRefused(t *testing.T) {
	f := newVerdictFixture(t)
	f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("Scarecrow")}})
	nm := "no_match"
	id := autoFillBook(t, f, &nm)
	_, err := f.mfs.FetchMetadataForBook(context.Background(), id, Unattended)
	require.ErrorIs(t, err, ErrMarkedNoMatch)
	require.Equal(t, "no_match", autoFillStatus(f, id))
	require.Nil(t, f.book(id).Description)
}

// statusFlipSource rewrites the book's review status while the provider
// "answers", standing in for the owner (or a hand apply) acting during the
// seconds the search takes. The fetch read the book before this.
type statusFlipSource struct {
	verdictSource
	store  *database.PebbleStore
	bookID string
	to     string
	flips  atomic.Int64
}

func (s *statusFlipSource) flip() {
	s.flips.Add(1)
	_, err := s.store.ModifyBook(s.bookID, func(b *database.Book) error {
		b.MetadataReviewStatus = &s.to
		return nil
	})
	if err != nil {
		panic(err)
	}
}

func (s *statusFlipSource) SearchByTitle(ctx context.Context, title string) ([]metadata.BookMetadata, error) {
	s.flip()
	return s.verdictSource.SearchByTitle(ctx, title)
}

func (s *statusFlipSource) SearchByTitleAndAuthor(ctx context.Context, title, author string) ([]metadata.BookMetadata, error) {
	s.flip()
	return s.verdictSource.SearchByTitleAndAuthor(ctx, title, author)
}

func TestAutoFetch_NoMatchDuringTheSearchRefusesTheWrite(t *testing.T) {
	for _, fetch := range autoFillRuns() {
		t.Run(fetch.label, func(t *testing.T) {
			f := newVerdictFixture(t)
			id := autoFillBook(t, f, nil)
			src := &statusFlipSource{verdictSource: verdictSource{name: "Audible", results: autoFillRecord("Calendar Man")},
				store: f.store, bookID: id, to: "no_match"}
			f.mfs.SetOverrideSources([]metadata.MetadataSource{src})
			_, err := fetch.run(f.mfs, id)
			require.ErrorIs(t, err, ErrMarkedNoMatch)
			require.Equal(t, "no_match", autoFillStatus(f, id), "the owner's ruling stands")
			require.Nil(t, f.book(id).Description, "nothing is written onto a book the owner ruled out")
		})
	}
}

// A hand apply that lands while the fetch is searching must not be overwritten
// by auto_filled: the commit's merge copies no status over it.
func TestAutoFetch_HandApplyDuringTheSearchIsKept(t *testing.T) {
	for _, landed := range []string{"matched", "audio_confirmed"} {
		for _, fetch := range autoFillRuns() {
			t.Run(landed+"/"+fetch.label, func(t *testing.T) {
				f := newVerdictFixture(t)
				id := autoFillBook(t, f, nil)
				src := &statusFlipSource{verdictSource: verdictSource{name: "Audible", results: autoFillRecord("Poison Ivy")},
					store: f.store, bookID: id, to: landed}
				f.mfs.SetOverrideSources([]metadata.MetadataSource{src})
				_, err := fetch.run(f.mfs, id)
				require.NoError(t, err)
				require.Equal(t, landed, autoFillStatus(f, id))
				require.NotNil(t, f.book(id).Description)
			})
		}
	}
}

// A fetch and a hand apply racing on one book, in every interleaving the
// scheduler produces, always end on the hand apply's status: before the fetch
// read the row (the fetch sees "matched" and leaves it), during the search (the
// commit guard resets the status to what it read) or after the commit (the
// hand apply overwrites auto_filled). Run under -race.
func TestAutoFetch_ConcurrentHandApplyAlwaysWins(t *testing.T) {
	for _, fetch := range autoFillRuns() {
		t.Run(fetch.label, func(t *testing.T) {
			f := newVerdictFixture(t)
			f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("Scarecrow")}})
			for i := 0; i < 12; i++ {
				id := autoFillBook(t, f, nil)
				start := make(chan struct{})
				var wg sync.WaitGroup
				var fetchErr, applyErr error
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_, fetchErr = fetch.run(f.mfs, id)
				}()
				go func() {
					defer wg.Done()
					<-start
					matched := "matched"
					_, applyErr = f.store.ModifyBook(id, func(b *database.Book) error {
						b.MetadataReviewStatus = &matched
						return nil
					})
				}()
				close(start)
				wg.Wait()
				require.NoError(t, fetchErr)
				require.NoError(t, applyErr)
				require.Equal(t, "matched", autoFillStatus(f, id), "iteration %d", i)
			}
		})
	}
}

// The status is one history row of the fetch's batch: an undo of the batch puts
// the previous value back, and an undo after a hand apply replaced the status
// leaves the hand apply's value.
func TestAutoFetch_StatusIsUndoneWithTheBatch(t *testing.T) {
	f := newVerdictFixture(t)
	f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("The Riddler")}})
	id := autoFillBook(t, f, nil)
	_, err := f.mfs.FetchMetadataForBook(context.Background(), id, Unattended)
	require.NoError(t, err)
	require.Equal(t, "auto_filled", autoFillStatus(f, id))

	res, err := f.mfs.UndoLastApply(id)
	require.NoError(t, err)
	require.Contains(t, res.Reverted, "metadata_review_status")
	require.Empty(t, autoFillStatus(f, id))
}

func TestAutoFetch_UndoLeavesAStatusAHandApplyWrote(t *testing.T) {
	f := newVerdictFixture(t)
	f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("Killer Croc")}})
	id := autoFillBook(t, f, nil)
	_, err := f.mfs.FetchMetadataForBook(context.Background(), id, Unattended)
	require.NoError(t, err)

	matched := "matched"
	_, err = f.store.ModifyBook(id, func(b *database.Book) error {
		b.MetadataReviewStatus = &matched
		return nil
	})
	require.NoError(t, err)

	res, err := f.mfs.UndoLastApply(id)
	require.NoError(t, err)
	require.NotContains(t, res.Reverted, "metadata_review_status")
	require.Equal(t, "matched", autoFillStatus(f, id))
}

// A hand-picked apply over an auto-filled book records the real match.
func TestAutoFetch_HandPickedApplyPromotesToMatched(t *testing.T) {
	f := newVerdictFixture(t)
	f.mfs.SetOverrideSources([]metadata.MetadataSource{&verdictSource{name: "Audible", results: autoFillRecord("Solomon Grundy")}})
	id := autoFillBook(t, f, nil)
	_, err := f.mfs.FetchMetadataForBook(context.Background(), id, Unattended)
	require.NoError(t, err)
	require.Equal(t, "auto_filled", autoFillStatus(f, id))

	_, err = f.mfs.ApplyMetadataCandidate(id, MetadataCandidate{Title: autoFillTitle, Author: "Jeph Loeb", Source: "Audible", ASIN: "B000BATMAN"}, nil)
	require.NoError(t, err)
	require.Contains(t, []string{"matched", "audio_confirmed"}, autoFillStatus(f, id))
}
