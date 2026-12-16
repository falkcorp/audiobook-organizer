// file: internal/plugins/metafetch/genre_backfill_test.go
// guid: 50878e08-87f2-4380-9688-db5bc5b9cd75

package metafetch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

func runGenreBackfill(t *testing.T, s *database.PebbleStore, fa *fakeAudible, live bool, params genreBackfillParams) genreBackfillResult {
	t.Helper()
	env := genreBackfillEnv{
		kindEnv: kindEnv{
			Live:       live,
			Progress:   func(int, int, string) {},
			Items:      descSerialItems,
			Checkpoint: func(any) error { return nil },
		},
		Store:     s,
		NewClient: func() audibleIdentitySearcher { return fa },
	}
	if live {
		env.Writer = s
	}
	res, err := genreBackfillCore(context.Background(), params, env)
	require.NoError(t, err)
	return res
}

func genreOf(t *testing.T, s *database.PebbleStore, id string) string {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	if b.Genre == nil {
		return ""
	}
	return *b.Genre
}

func genreFixture(t *testing.T) (*database.PebbleStore, *fakeAudible, map[string]string) {
	t.Helper()
	fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}}
	_, s := newASINTestPlugin(t, fa)
	two := []string{"Mystery, Thriller & Suspense", "Literature & Fiction"}
	fa.byASIN["B001"] = &metadata.AudibleIdentity{ASIN: "B001", Title: "Empty", Genres: two}
	fa.byASIN["B002"] = &metadata.AudibleIdentity{ASIN: "B002", Title: "Tagged", Genres: two}
	fa.byASIN["B003"] = &metadata.AudibleIdentity{ASIN: "B003", Title: "Current", Genres: two}
	fa.byASIN["B004"] = &metadata.AudibleIdentity{ASIN: "B004", Title: "No categories"}
	fa.byASIN["B005"] = &metadata.AudibleIdentity{ASIN: "B999", Title: "Replaced", Genres: two}
	ids := map[string]string{}
	for name, b := range map[string]*database.Book{
		"empty":   {Title: "Empty", ASIN: descStrPtr("B001")},
		"tagged":  {Title: "Tagged", ASIN: descStrPtr("B002"), Genre: descStrPtr("Fiction")},
		"current": {Title: "Current", ASIN: descStrPtr("B003"), Genre: descStrPtr("literature & fiction; mystery, thriller & suspense")},
		"nocat":   {Title: "No categories", ASIN: descStrPtr("B004"), Genre: descStrPtr("Fiction")},
		"moved":   {Title: "Replaced", ASIN: descStrPtr("B005")},
		"noasin":  {Title: "No ASIN"},
	} {
		ids[name] = mkBook(t, s, b).ID
	}
	return s, fa, ids
}

func TestGenreBackfill_PreviewWritesNothing(t *testing.T) {
	s, fa, ids := genreFixture(t)
	res := runGenreBackfill(t, s, fa, false, genreBackfillParams{})
	require.True(t, res.DryRun)
	require.EqualValues(t, 2, res.Rewritten, "empty and tagged would be rewritten")
	require.Equal(t, "", genreOf(t, s, ids["empty"]))
}

func TestGenreBackfill_LiveWritesAudibleGenres(t *testing.T) {
	s, fa, ids := genreFixture(t)
	res := runGenreBackfill(t, s, fa, true, genreBackfillParams{})
	require.EqualValues(t, 2, res.Rewritten)
	require.EqualValues(t, 1, res.Filled, "the empty genre")
	require.EqualValues(t, 1, res.AlreadyCurrent, "same genres in another case and order")
	require.EqualValues(t, 1, res.NoGenre)
	require.EqualValues(t, 1, res.NotOnAudible)
	require.EqualValues(t, 1, res.SkippedNoASIN)

	want := "Mystery, Thriller & Suspense; Literature & Fiction"
	require.Equal(t, want, genreOf(t, s, ids["empty"]))
	require.Equal(t, want, genreOf(t, s, ids["tagged"]))
	require.Equal(t, "Fiction", genreOf(t, s, ids["nocat"]), "no Audible category leaves the genre alone")
	require.Equal(t, "", genreOf(t, s, ids["moved"]))

	hist, err := s.GetMetadataChangeHistory(ids["tagged"], "genre", 10)
	require.NoError(t, err)
	require.NotEmpty(t, hist, "the rewrite records a history row")

	again := runGenreBackfill(t, s, fa, true, genreBackfillParams{})
	require.EqualValues(t, 0, again.Rewritten)
	require.EqualValues(t, 3, again.AlreadyCurrent)
}

func TestGenreBackfill_LockedGenreIsLeftAlone(t *testing.T) {
	s, fa, ids := genreFixture(t)
	require.NoError(t, s.UpsertMetadataFieldState(&database.MetadataFieldState{
		BookID: ids["tagged"], Field: database.FieldKeyGenre, OverrideValue: new(`"Fiction"`), OverrideLocked: true,
	}))
	res := runGenreBackfill(t, s, fa, true, genreBackfillParams{})
	require.EqualValues(t, 1, res.SkippedLocked)
	require.Equal(t, "Fiction", genreOf(t, s, ids["tagged"]))
}
