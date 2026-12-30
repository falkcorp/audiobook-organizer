// file: internal/plugins/metafetch/audible_fill_asked_test.go
// guid: a09bea7f-c72c-44ab-8b58-924ccf2eabc2

package metafetch

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// Every value of Audible's record is filled, or listed with the reason it is
// not. A new value in AudibleIdentity fails here until one of the two is done.
func TestFillFields_CoverEverythingAudibleSends(t *testing.T) {
	series := 4
	full := fullProduct("C001", "Glass Harbor")
	planned := func(id *metadata.AudibleIdentity) map[string]string {
		out := map[string]string{}
		for _, p := range planFill(&database.Book{SeriesID: &series}, "Harbor Cycle", database.FieldLocks{}, fillFields, id, id.CoverURL) {
			out[p.field.key] = p.value
		}
		return out
	}
	all := planned(full)
	require.Len(t, all, len(fillFields), "a field no record can fill")

	names := map[string]bool{}
	for f := range reflect.TypeFor[metadata.AudibleIdentity]().Fields() {
		names[f.Name] = true
		require.False(t, reflect.ValueOf(*full).FieldByIndex(f.Index).IsZero(), "fullProduct has no %s, so this test cannot see it", f.Name)
		without := *full
		reflect.ValueOf(&without).Elem().FieldByIndex(f.Index).SetZero()
		fills := !reflect.DeepEqual(all, planned(&without))
		reason, listed := identityNotFilled[f.Name]
		require.NotEqual(t, fills, listed, "Audible's %s is neither filled nor listed in identityNotFilled (or it is both)", f.Name)
		if listed {
			require.NotEmpty(t, reason, f.Name)
		}
	}
	for name := range identityNotFilled {
		require.True(t, names[name], "%s is not a value of AudibleIdentity", name)
	}
}

func TestAudibleFill_AsksOnceAboutWhatAudibleCannotFill(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	run := func(p audibleFillParams) (audibleFillResult, int64) {
		before := fa.lookups.Load()
		res := runAudibleFill(t, s, fa, fc, true, p)
		return res, int64(fa.lookups.Load() - before)
	}
	preview := runAudibleFill(t, s, fa, fc, false, audibleFillParams{})
	require.EqualValues(t, 6, preview.Lookups)

	res, n := run(audibleFillParams{})
	require.EqualValues(t, 6, n, "a preview leaves no memory")
	require.Zero(t, res.SkippedAsked)
	res, n = run(audibleFillParams{})
	require.Zero(t, n, "every book was asked about")
	require.EqualValues(t, 6, res.SkippedAsked)

	// A named book, and recheck, ask anyway.
	_, n = run(audibleFillParams{BookIDs: []string{ids["fill"]}})
	require.EqualValues(t, 1, n)
	_, n = run(audibleFillParams{Recheck: true})
	require.EqualValues(t, 6, n)

	edit := func(name string, f func(*database.Book)) {
		_, err := s.ModifyBook(ids[name], func(b *database.Book) error { f(b); return nil })
		require.NoError(t, err)
	}
	// A book that gains an ASIN, one whose ASIN changed, one with another
	// title, and one with a new blank, are new questions.
	fa.byASIN["D001"] = fullProduct("D001", "Quiet Hills")
	fa.byASIN["D002"] = fullProduct("D002", "Salt Marsh")
	edit("noasin", func(b *database.Book) { b.ASIN = new("D001") })
	edit("replaced", func(b *database.Book) { b.ASIN = new("D002") })
	edit("othertitle", func(b *database.Book) { b.Title = "A Different Book" })
	edit("covered", func(b *database.Book) { b.CoverURL = nil })
	res, n = run(audibleFillParams{})
	require.EqualValues(t, 4, n)
	require.EqualValues(t, 4, res.Filled)
	require.Equal(t, "A long story.", *blankOf(t, s, ids["noasin"]).Description)
	require.Equal(t, "Ann Reader, Bob Voice", *blankOf(t, s, ids["replaced"]).Narrator)

	// An old answer is asked for again, and a metadata apply forgets it.
	raw, err := s.GetRaw(fillAskedKey(ids["piece"]))
	require.NoError(t, err)
	var m fillAskedMarker
	require.NoError(t, json.Unmarshal(raw, &m))
	m.At = m.At.Add(-audibleFillAskAgain - time.Minute)
	raw, err = json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, s.SetRaw(fillAskedKey(ids["piece"]), raw))
	clearBackfillMarkers(s, ids["noimage"])
	_, n = run(audibleFillParams{})
	require.EqualValues(t, 2, n)
}

// A cover that could not be downloaded is tried again next run.
func TestAudibleFill_AFailureIsNotAnAnswer(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fc.err = errors.New("status 503")
	runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
	require.Empty(t, coverOf(t, s, ids["fill"]))
	fc.err = nil
	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
	require.EqualValues(t, 1, res.Lookups)
	require.NotEmpty(t, coverOf(t, s, ids["fill"]))
}

// What a person undid stays blank in a run they did not ask for.
func TestAudibleFill_AnUndoneValueStaysAway(t *testing.T) {
	for _, changeType := range []string{metafetch.ChangeTypeApplyUndo, "clear"} {
		s, fa, fc, ids := coverFixture(t)
		id := ids["fill"]
		fa.byASIN["C001"] = fullProduct("C001", "Glass Harbor")
		runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
		require.NotNil(t, blankOf(t, s, id).Publisher)

		_, err := s.ModifyBook(id, func(b *database.Book) error { b.Publisher, b.Description = nil, new(""); return nil })
		require.NoError(t, err)
		require.NoError(t, s.RecordMetadataChange(&database.MetadataChangeRecord{
			BookID: id, Field: "publisher", ChangeType: changeType, ChangedAt: time.Now().Add(time.Second),
		}))
		clearBackfillMarkers(s, id)
		res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
		require.Equal(t, map[string]int64{"description": 1}, res.FilledFields)
		require.Nil(t, blankOf(t, s, id).Publisher)

		clearBackfillMarkers(s, id)
		before := fa.lookups.Load()
		require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, true, audibleFillParams{}).ClearedByPerson)
		runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
		require.EqualValues(t, 1, fa.lookups.Load()-before, "one look at the ASIN itself, then none")
		require.Nil(t, blankOf(t, s, id).Publisher)

		runAudibleFill(t, s, fa, fc, true, audibleFillParams{BookIDs: []string{id}})
		require.Equal(t, "Harbor Audio", *blankOf(t, s, id).Publisher, "naming the book fills it")
	}
}

// The explicit flag reaches the other copies in the book's version group, and
// never replaces the owner's.
func TestAudibleFill_ExplicitFlag(t *testing.T) {
	s, fa, fc, ids := coverFixture(t)
	fa.byASIN["C001"] = fullProduct("C001", "Glass Harbor")
	fa.byASIN["C004"].Explicit = new(true) // refused: a piece of the book
	src := blankOf(t, s, ids["fill"])
	copyID := mkBook(t, s, &database.Book{Title: src.Title, AuthorID: src.AuthorID, FilePath: "/x/copy.m4b"}).ID
	for _, id := range []string{src.ID, copyID} {
		_, err := s.ModifyBook(id, func(b *database.Book) error { b.VersionGroupID = new("g1"); return nil })
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, runAudibleFill(t, s, fa, fc, false, audibleFillParams{}).ExplicitSpread)
	require.Nil(t, blankOf(t, s, copyID).Explicit)

	res := runAudibleFill(t, s, fa, fc, true, audibleFillParams{})
	require.EqualValues(t, 1, res.ExplicitSpread)
	require.EqualValues(t, 1, res.FilledFields["explicit"])
	require.True(t, *blankOf(t, s, src.ID).Explicit)
	require.True(t, *blankOf(t, s, copyID).Explicit)
	require.Nil(t, blankOf(t, s, ids["piece"]).Explicit)

	other := &database.Book{ExplicitSetBy: database.ExplicitSetByOwner}
	for _, f := range openFields(other, database.FieldLocks{}, fillFields) {
		require.NotEqual(t, fillKeyExplicit, f.key)
	}
}
