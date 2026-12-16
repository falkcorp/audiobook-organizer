// file: internal/plugins/metafetch/explicit_backfill_test.go
// guid: 7d0c1f4e-5b8a-4b2e-9f61-3c2a8e7d4b19

package metafetch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

func runExplicitBackfill(t *testing.T, s *database.PebbleStore, fa *fakeAudible, live bool) explicitBackfillResult {
	t.Helper()
	env := explicitBackfillEnv{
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
	res, err := explicitBackfillCore(context.Background(), explicitBackfillParams{}, env)
	require.NoError(t, err)
	return res
}

func explicitOf(t *testing.T, s *database.PebbleStore, id string) *bool {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	return b.Explicit
}

func explicitFixture(t *testing.T) (*database.PebbleStore, *fakeAudible, map[string]string) {
	t.Helper()
	yes, no := true, false
	fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}}
	_, s := newASINTestPlugin(t, fa)
	fa.byASIN["B001"] = &metadata.AudibleIdentity{ASIN: "B001", Title: "Adult", Explicit: &yes}
	fa.byASIN["B002"] = &metadata.AudibleIdentity{ASIN: "B002", Title: "Clean", Explicit: &no}
	fa.byASIN["B003"] = &metadata.AudibleIdentity{ASIN: "B003", Title: "Current", Explicit: &yes}
	fa.byASIN["B004"] = &metadata.AudibleIdentity{ASIN: "B004", Title: "Owner", Explicit: &yes}
	fa.byASIN["B005"] = &metadata.AudibleIdentity{ASIN: "B005", Title: "Unknown"}
	ids := map[string]string{}
	for name, b := range map[string]*database.Book{
		"adult":   {Title: "Adult", ASIN: descStrPtr("B001")},
		"clean":   {Title: "Clean", ASIN: descStrPtr("B002")},
		"current": {Title: "Current", ASIN: descStrPtr("B003"), Explicit: &yes},
		"owner":   {Title: "Owner", ASIN: descStrPtr("B004"), Explicit: &no, ExplicitSetBy: database.ExplicitSetByOwner},
		"unknown": {Title: "Unknown", ASIN: descStrPtr("B005")},
		"noasin":  {Title: "No ASIN"},
	} {
		ids[name] = mkBook(t, s, b).ID
	}
	return s, fa, ids
}

func TestExplicitBackfill_PreviewWritesNothing(t *testing.T) {
	s, fa, ids := explicitFixture(t)
	res := runExplicitBackfill(t, s, fa, false)
	require.True(t, res.DryRun)
	require.EqualValues(t, 2, res.Rewritten, "adult and clean would be written")
	require.Nil(t, explicitOf(t, s, ids["adult"]))
}

func TestExplicitBackfill_LiveWritesAudibleFlag(t *testing.T) {
	s, fa, ids := explicitFixture(t)
	res := runExplicitBackfill(t, s, fa, true)
	require.EqualValues(t, 2, res.Rewritten)
	require.EqualValues(t, 2, res.Filled)
	require.EqualValues(t, 1, res.AlreadyCurrent)
	require.EqualValues(t, 1, res.SkippedOwnerSet)
	require.EqualValues(t, 1, res.NoFlag)
	require.EqualValues(t, 1, res.SkippedNoASIN)

	require.True(t, *explicitOf(t, s, ids["adult"]))
	require.False(t, *explicitOf(t, s, ids["clean"]))
	require.False(t, *explicitOf(t, s, ids["owner"]), "an owner-set flag is never overwritten")
	require.Nil(t, explicitOf(t, s, ids["unknown"]))

	again := runExplicitBackfill(t, s, fa, true)
	require.EqualValues(t, 0, again.Rewritten)
	require.EqualValues(t, 3, again.AlreadyCurrent)
}
