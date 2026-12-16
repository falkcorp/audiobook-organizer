// file: internal/util/genres_test.go
// guid: c45cf4e8-e752-4ffc-bb9c-7af2716b6d3b

package util

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJoinAndSplitGenresRoundTrip(t *testing.T) {
	for _, genres := range [][]string{
		{"Science Fiction & Fantasy"},
		{"Mystery, Thriller & Suspense"},
		{"Mystery, Thriller & Suspense", "Literature & Fiction"},
		{"Science Fiction & Fantasy", "Teen & Young Adult"},
	} {
		require.Equal(t, genres, SplitGenres(JoinGenres(genres)), "%v", genres)
	}
}

func TestJoinGenresDropsEmptyAndRepeats(t *testing.T) {
	require.Equal(t, "Romance; Erotica", JoinGenres([]string{" Romance ", "", "romance", "Erotica"}))
	require.Equal(t, "", JoinGenres(nil))
}

func TestSplitGenresReadsLegacyCommaLists(t *testing.T) {
	require.Equal(t, []string{"Fantasy", "Adventure"}, SplitGenres("Fantasy, Adventure"))
	require.Equal(t, []string{"Fiction"}, SplitGenres("Fiction"))
	require.Equal(t, []string{}, SplitGenres("  "))
}
