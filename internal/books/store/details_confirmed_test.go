// file: internal/books/store/details_confirmed_test.go
// guid: 3b638f60-042c-407d-91ac-200b718b19dd

package store

import (
	"errors"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/metastate"
	"github.com/stretchr/testify/require"
)

func TestDetailsConfirmed(t *testing.T) {
	s, err := NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	state := func(id, field string, value *string, locked bool, source string) {
		require.NoError(t, s.UpsertMetadataFieldState(&MetadataFieldState{BookID: id, Field: field,
			OverrideValue: value, OverrideLocked: locked, LockSource: source}))
	}
	state("title", FieldKeyTitle, new(`"Mine"`), false, "")
	state("author", FieldKeyAuthorName, new(`"Me"`), true, "")
	state("series", FieldKeySeriesName, new(`"Ours"`), true, "")
	state("narrator", FieldKeyNarrator, new(`"Reader"`), true, "")
	state("repair", FieldKeyTitle, nil, true, RepairLockSource("op-1"))
	state("bare", FieldKeyTitle, nil, true, "")
	state("null", FieldKeyTitle, new("null"), false, "")
	require.NoError(t, s.UpsertMetadataFieldState(&MetadataFieldState{BookID: "fetched", Field: FieldKeyTitle, FetchedValue: new(`"X"`)}))
	require.NoError(t, s.SetUserPreference(metastate.Key("legacy"), `{"title":{"override_value":"Mine"}}`))
	require.NoError(t, s.SetUserPreference(metastate.Key("legacyfetch"), `{"title":{"fetched_value":"X"}}`))

	for _, c := range []struct {
		id     string
		status *string
		want   bool
	}{
		{"matched", new("matched"), true},
		{"heard", new("audio_confirmed"), true},
		{"filled", new(MetadataReviewAutoFilled), false},
		{"ruled", new("no_match"), false},
		{"nothing", nil, false},
		{"title", nil, true},
		{"title", new("no_match"), true},
		{"author", nil, true},
		{"series", nil, true},
		{"narrator", nil, false},
		{"repair", nil, false},
		{"bare", nil, false},
		{"null", nil, false},
		{"fetched", nil, false},
		{"legacy", nil, true},
		{"legacyfetch", nil, false},
	} {
		got, err := DetailsConfirmed(s, c.id, c.status)
		require.NoError(t, err, c.id)
		require.Equal(t, c.want, got, c.id)
	}
}

type brokenStates struct{ MetadataFieldStateReader }

func (brokenStates) GetMetadataFieldStates(id string) ([]MetadataFieldState, error) {
	if id == "bad" {
		return nil, errors.New("disk")
	}
	return []MetadataFieldState{{Field: FieldKeyTitle, OverrideValue: new(`"x"`)}}, nil
}

func TestDetailsConfirmedAll_AnUnreadableBookIsNotConfirmed(t *testing.T) {
	ids := []string{"a", "bad", "c"}
	got, err := DetailsConfirmedAll(brokenStates{}, len(ids), func(i int) (string, *string) { return ids[i], nil })
	require.ErrorContains(t, err, "disk")
	require.Equal(t, []bool{true, false, true}, got)
}
