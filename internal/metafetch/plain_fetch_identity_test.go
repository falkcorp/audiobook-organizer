// file: internal/metafetch/plain_fetch_identity_test.go
// guid: 545d791f-71c6-439a-bb40-00cab7218e94

package metafetch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// plainFetch is the search dialog's own search: nothing typed.
func plainFetch(f *verdictFixture, id string) {
	f.t.Helper()
	_, err := f.mfs.FetchAndCache(context.Background(), id, "", "", "", "", SearchOptions{})
	require.NoError(f.t, err)
}

func valisFixture(t *testing.T) (*verdictFixture, *database.Book, *verdictSource) {
	t.Helper()
	f := newVerdictFixture(t)
	pkd, err := f.store.CreateAuthor("Philip K. Dick")
	require.NoError(t, err)
	b, err := f.store.CreateBook(&database.Book{Title: "Valis", FilePath: "/lib/v/valis.m4b", AuthorID: &pkd.ID})
	require.NoError(t, err)
	src := &verdictSource{name: "Src", results: []metadata.BookMetadata{{Title: "Valis", Author: "Philip K. Dick"}}}
	f.mfs.SetOverrideSources([]metadata.MetadataSource{src})
	return f, b, src
}

// applyIdentity is the bulk apply's identity check of the book's cached row.
func applyIdentity(f *verdictFixture, id string) error {
	f.t.Helper()
	book := f.book(id)
	live, err := database.LiveBookAuthorNames(f.store, book)
	require.NoError(f.t, err)
	entry, err := f.store.GetMetadataCache(id)
	require.NoError(f.t, err)
	require.NotNil(f.t, entry)
	return f.mfs.ValidateCachedIdentityForBook(entry, book, live)
}

// A row the search dialog fetched is the book's own, so a bulk apply takes it;
// it stops being so when the book gets another title.
func TestPlainFetchRowPassesTheApplyIdentityCheck(t *testing.T) {
	f, b, _ := valisFixture(t)
	plainFetch(f, b.ID)
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.Equal(t, BatchSourceHash(b.ID, "Valis", "Philip K. Dick"), entry.SourceHash, "the batch fetch's shape")
	require.NoError(t, applyIdentity(f, b.ID))

	book := f.book(b.ID)
	book.Title = "Ubik"
	require.ErrorIs(t, f.mfs.ValidateCachedIdentityForBook(entry, book, []string{"Philip K. Dick"}), ErrStaleMetadataCache)
	require.ErrorIs(t, f.mfs.ValidateCachedIdentityForBook(entry, f.book(b.ID), []string{"Stephen King"}), ErrStaleMetadataCache)
}

// Rows written before the plain fetch recorded its inputs carry the hash of
// nothing. Their search fingerprint names the book, so they pass on that alone.
func TestPlainFetchRowWithoutInputsPassesByItsFingerprint(t *testing.T) {
	f, b, _ := valisFixture(t)
	plainFetch(f, b.ID)
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	entry.SourceHash = hashSearchInputs(b.ID, "", "", "", "")
	require.NoError(t, f.store.PutMetadataCache(entry))
	require.NoError(t, applyIdentity(f, b.ID))
	_, verdict, _ := f.mfs.CachedBatchVerdict(f.book(b.ID), "Valis", "Philip K. Dick")
	require.Equal(t, BatchVerdictFreshCandidates, verdict, "the batch fetch and the apply agree")

	book := f.book(b.ID)
	book.Title = "Ubik"
	require.ErrorIs(t, f.mfs.ValidateCachedIdentityForBook(entry, book, []string{"Philip K. Dick"}), ErrStaleMetadataCache)
	require.ErrorIs(t, f.mfs.ValidateCachedIdentityForBook(entry, f.book(b.ID), []string{"Stephen King"}), ErrStaleMetadataCache)

	entry.SearchFingerprint = ""
	require.ErrorIs(t, f.mfs.ValidateCachedIdentityForBook(entry, f.book(b.ID), []string{"Philip K. Dick"}), ErrStaleMetadataCache)
}

// A dialog refresh that finds nothing keeps the candidates the book already
// has, whichever search found them.
func TestEmptyPlainFetchKeepsTheRowsCandidates(t *testing.T) {
	for name, hash := range map[string]func(id string) string{
		"batch row":           func(id string) string { return BatchSourceHash(id, "Valis", "Philip K. Dick") },
		"old plain-fetch row": func(id string) string { return hashSearchInputs(id, "", "", "", "") },
	} {
		t.Run(name, func(t *testing.T) {
			f, b, src := valisFixture(t)
			plainFetch(f, b.ID)
			entry, err := f.store.GetMetadataCache(b.ID)
			require.NoError(t, err)
			require.Len(t, entry.Candidates, 1)
			entry.SourceHash = hash(b.ID)
			require.NoError(t, f.store.PutMetadataCache(entry))

			src.results = nil
			_, err = f.mfs.FetchAndCache(context.Background(), b.ID, "", "", "", "", SearchOptions{BypassFetchCache: true})
			require.NoError(t, err)
			entry, err = f.store.GetMetadataCache(b.ID)
			require.NoError(t, err)
			require.Len(t, entry.Candidates, 1)
			require.NotNil(t, entry.LastEmptyFetchAt)
		})
	}
}
