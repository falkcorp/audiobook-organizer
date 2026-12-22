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

// groupFixture is one work with Audible's adult flag in a version group with
// its organized copy (no ASIN, same title), an owner-cleared copy, and a
// different book grouped by mistake (other ASIN; other title).
func groupFixture(t *testing.T, flagged bool) (*database.PebbleStore, *fakeAudible, map[string]string) {
	t.Helper()
	yes, no := true, false
	fa := &fakeAudible{byASIN: map[string]*metadata.AudibleIdentity{}}
	_, s := newASINTestPlugin(t, fa)
	fa.byASIN["B010"] = &metadata.AudibleIdentity{ASIN: "B010", Title: "Night Work", Explicit: &yes}
	fa.byASIN["B011"] = &metadata.AudibleIdentity{ASIN: "B011", Title: "Other", Explicit: &no}
	g := descStrPtr("vg-1")
	var src *bool
	if flagged {
		src = &yes
	}
	ids := map[string]string{}
	for name, b := range map[string]*database.Book{
		"src":        {Title: "Night Work", ASIN: descStrPtr("B010"), VersionGroupID: g, Explicit: src},
		"organized":  {Title: "night  work", VersionGroupID: g},
		"owner":      {Title: "Night Work", VersionGroupID: g, Explicit: &no, ExplicitSetBy: database.ExplicitSetByOwner},
		"otherasin":  {Title: "Night Work", ASIN: descStrPtr("B011"), VersionGroupID: g},
		"othertitle": {Title: "Day Work", VersionGroupID: g},
	} {
		ids[name] = mkBook(t, s, b).ID
	}
	return s, fa, ids
}

func TestExplicitBackfill_SpreadsToSameWorkInGroup(t *testing.T) {
	s, fa, ids := groupFixture(t, false)
	res := runExplicitBackfill(t, s, fa, true)
	require.EqualValues(t, 1, res.Spread)
	require.True(t, *explicitOf(t, s, ids["src"]))
	require.True(t, *explicitOf(t, s, ids["organized"]), "the organized copy takes the mark")
	require.False(t, *explicitOf(t, s, ids["owner"]), "an owner-set flag is never overwritten")
	require.False(t, *explicitOf(t, s, ids["otherasin"]), "a different ASIN keeps its own flag")
	require.Nil(t, explicitOf(t, s, ids["othertitle"]), "a different title is a different book")
}

func TestExplicitBackfill_RerunRepairsGroupOfFlaggedBook(t *testing.T) {
	s, fa, ids := groupFixture(t, true)
	prev := runExplicitBackfill(t, s, fa, false)
	require.EqualValues(t, 1, prev.Spread, "preview counts the spread")
	require.Nil(t, explicitOf(t, s, ids["organized"]), "preview writes nothing")

	res := runExplicitBackfill(t, s, fa, true)
	require.EqualValues(t, 1, res.Spread)
	require.True(t, *explicitOf(t, s, ids["organized"]))

	again := runExplicitBackfill(t, s, fa, true)
	require.EqualValues(t, 0, again.Spread)
}
