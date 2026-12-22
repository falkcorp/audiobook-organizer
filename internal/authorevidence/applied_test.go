// file: internal/authorevidence/applied_test.go
// guid: 4101b306-3dca-40e2-8fd9-6dc44ac54eb6

package authorevidence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const testASIN = "B00TEST001"

func newStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// appliedBook is a book with a provider match written to it by a standing apply.
func appliedBook(t *testing.T, st *database.PebbleStore) *database.Book {
	t.Helper()
	asin, src := testASIN, "audible"
	b, err := st.CreateBook(&database.Book{Title: "A Book", Format: "m4b", FilePath: "/lib/a.m4b", ASIN: &asin, MetadataSource: &src})
	require.NoError(t, err)
	recordChange(t, st, b.ID, "title", "fetched", "batch-1", time.Now().Add(-time.Hour))
	return b
}

func recordChange(t *testing.T, st *database.PebbleStore, bookID, field, kind, batch string, at time.Time) {
	t.Helper()
	require.NoError(t, st.RecordMetadataChange(&database.MetadataChangeRecord{BookID: bookID, Field: field,
		ChangeType: kind, Source: "Audible", BatchID: batch, ChangedAt: at}))
}

func catalogEntry(t *testing.T, st *database.PebbleStore, asin string, authors ...database.CatalogEntryAuthor) {
	t.Helper()
	_, err := database.NewCatalogStoreFromStore(st).UpsertEntries([]database.CatalogUpsert{{Entry: database.CatalogEntry{
		Provider: "audible", Marketplace: "us", ProviderID: asin, Title: "A Book", Authors: authors}}}, "k")
	require.NoError(t, err)
}

func cacheCandidate(t *testing.T, st *database.PebbleStore, bookID, asin string, authors ...string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"title": "A Book", "asin": asin, "source": "Audible", "authors": authors})
	require.NoError(t, err)
	require.NoError(t, st.PutMetadataCache(&database.MetadataCandidateCache{BookID: bookID,
		Candidates: []json.RawMessage{raw}, FetchedAt: time.Now()}))
}

func TestApplied_ReadsTheCatalogEntryOfTheAppliedASIN(t *testing.T) {
	st := newStore(t)
	b := appliedBook(t, st)
	catalogEntry(t, st, testASIN, database.CatalogEntryAuthor{Name: "Ann Leckie", ProviderAuthorID: "b000aaa111"},
		database.CatalogEntryAuthor{Name: "Zed Person - translator", ProviderAuthorID: "B000AAA222"},
		database.CatalogEntryAuthor{Name: "Bob Stone"})
	got, err := Applied(st, b)
	require.NoError(t, err)
	require.Equal(t, []Listed{{Name: "Ann Leckie", ASIN: "B000AAA111"}, {Name: "Bob Stone"}}, got.Authors)
	require.Empty(t, got.Missing)
}

func TestApplied_FallsBackToTheCachedCandidateWithTheAppliedASIN(t *testing.T) {
	st := newStore(t)
	b := appliedBook(t, st)
	cacheCandidate(t, st, b.ID, testASIN, "Ann Leckie")
	got, err := Applied(st, b)
	require.NoError(t, err)
	require.Equal(t, []Listed{{Name: "Ann Leckie"}}, got.Authors)
}

func TestApplied_ACandidateWithAnotherASINIsNoEvidence(t *testing.T) {
	st := newStore(t)
	b := appliedBook(t, st)
	cacheCandidate(t, st, b.ID, "B00OTHER01", "Ann Leckie")
	got, err := Applied(st, b)
	require.NoError(t, err)
	require.Empty(t, got.Authors)
	require.Contains(t, got.Missing, "no author list")
}

func TestApplied_NothingAppliedOrUndoneIsNoEvidence(t *testing.T) {
	noMatch := "no_match"
	for name, tc := range map[string]struct {
		change func(*testing.T, *database.PebbleStore, *database.Book)
		want   string
	}{
		"no source": {func(_ *testing.T, _ *database.PebbleStore, b *database.Book) { b.MetadataSource = nil }, "no applied metadata"},
		"no asin":   {func(_ *testing.T, _ *database.PebbleStore, b *database.Book) { b.ASIN = nil }, "no ASIN"},
		"rejected":  {func(_ *testing.T, _ *database.PebbleStore, b *database.Book) { b.MetadataReviewStatus = &noMatch }, "no match"},
		"undone": {func(t *testing.T, st *database.PebbleStore, b *database.Book) {
			recordChange(t, st, b.ID, "title", "undo", "batch-1", time.Now())
		}, "undone"},
		"author undo": {func(t *testing.T, st *database.PebbleStore, b *database.Book) {
			recordChange(t, st, b.ID, database.HistoryFieldAuthor, "undo", "", time.Now())
		}, "undone"},
	} {
		t.Run(name, func(t *testing.T) {
			st := newStore(t)
			b := appliedBook(t, st)
			catalogEntry(t, st, testASIN, database.CatalogEntryAuthor{Name: "Ann Leckie"})
			tc.change(t, st, b)
			got, err := Applied(st, b)
			require.NoError(t, err)
			require.Empty(t, got.Authors)
			require.Contains(t, got.Missing, tc.want)
		})
	}
}

func TestApplied_NoApplyRowIsNoEvidence(t *testing.T) {
	st := newStore(t)
	asin, src := testASIN, "audible"
	b, err := st.CreateBook(&database.Book{Title: "A Book", Format: "m4b", FilePath: "/lib/a.m4b", ASIN: &asin, MetadataSource: &src})
	require.NoError(t, err)
	catalogEntry(t, st, testASIN, database.CatalogEntryAuthor{Name: "Ann Leckie"})
	got, err := Applied(st, b)
	require.NoError(t, err)
	require.Empty(t, got.Authors)
	require.Contains(t, got.Missing, "history")
}
