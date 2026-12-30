// file: internal/metadata/numbered_album_test.go
// guid: 695ab26a-025b-4d8b-9a96-211cb2a3ae5d

package metadata

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNumberedAlbum(t *testing.T) {
	for album, want := range map[string]struct {
		series   string
		position int
		ok       bool
	}{
		"Book 03.5 - Night Falls - Tidewater Series":                {"Tidewater", 3, true},
		"Book 12 - Glass Harbour - The Tidewater Series":            {"The Tidewater", 12, true},
		"Book 08 Part 1 - Glass Harbour - Tidewater Series":         {"Tidewater", 8, true},
		"Book 16.2 - The Tidewater Compendium - Volume 03":          {"", 16, true},
		"Vol. 4 - Glass Harbour":                                    {"", 4, true},
		"Book Seven - Glass Harbour":                                {"", 7, true},
		"Tidewater - Glass Harbour":                                 {},
		"Book Club - Glass Harbour":                                 {},
		"The Book 12 - Glass Harbour":                               {},
		"Book 12":                                                   {},
		"Part of the Family - Glass Harbour - The Tidewater Series": {},
	} {
		series, position, ok := numberedAlbum(album)
		require.Equal(t, want.ok, ok, album)
		require.Equal(t, want.series, series, album)
		require.Equal(t, want.position, position, album)
	}
}

func TestPositionWithFraction(t *testing.T) {
	for _, c := range []struct {
		position int
		name     string
		want     string
	}{
		{3, "Ann Writer - Book 03.5 - Night Falls", "3.5"},
		{3, "Tidewater #3.50", "3.5"},
		{7, "07.5 Night Falls", "7.5"},
		{0, "Tidewater, Book 0.5", "0.5"},
		{3, "Ann Writer - Book 03 - Night Falls", ""},
		{3, "Book 3.0", ""},
		{16, "Tidewater, Book 0.5", ""},
		{1, "Night Falls v1.5", ""},
		{3, "Book 3.5.1", ""},
	} {
		require.Equal(t, c.want, PositionWithFraction(c.position, c.name), c.name)
	}
}

func TestTaglibMetadata_NumberedAlbum(t *testing.T) {
	m := BuildMetadataFromTaglibMap(map[string][]string{"ALBUM": {"Book 12 - Night Falls - Tidewater Series"}, "TITLE": {"Night Falls (Unabridged)"}}, "/lib/x/a.m4b", nil)
	require.Equal(t, "Tidewater", m.Series)
	require.Equal(t, 12, m.SeriesIndex)
	m = BuildMetadataFromTaglibMap(map[string][]string{"ALBUM": {"Book 12 - Night Falls"}, "SERIES": {"Tidewater Cycle"}}, "/lib/x/a.m4b", nil)
	require.Equal(t, "Tidewater Cycle", m.Series, "a series tag is kept")
	require.Equal(t, 12, m.SeriesIndex)
}
