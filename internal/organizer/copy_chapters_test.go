// file: internal/organizer/copy_chapters_test.go
// guid: 4c8f5f26-6431-4eed-bcba-50cd2dd76113

package organizer

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

// The copy organize makes is the row listeners see, so it must have the chapters
// the scan read from the file.
func TestCreateOrganizedVersion_CopiesTheChapters(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		want         int
	}{
		{"markers of the file", chaptersource.Embedded, 2},
		{"set of unknown origin", chaptersource.Unknown, 2},
		{"one chapter per file", chaptersource.Synthesized, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newListenerFixture(t)
			set := []database.Chapter{
				{ID: 0, StartSec: 0, EndSec: 1800, Title: "Lieutenant Gordon", Source: tc.source},
				{ID: 1, StartSec: 1800, EndSec: 3600, Title: "War Is Declared", Source: tc.source},
			}
			require.NoError(t, f.store.SaveChaptersForBook(f.source.ID, set))

			created, err := NewService(f.store).CreateOrganizedVersion(f.source, f.landing, "", &noopLogger{})
			require.NoError(t, err)

			got, err := f.store.GetChaptersForBook(created.ID)
			require.NoError(t, err)
			require.Len(t, got, tc.want)
			if tc.want > 0 {
				require.Equal(t, set, got)
			}
			left, err := f.store.GetChaptersForBook(f.source.ID)
			require.NoError(t, err)
			require.Equal(t, set, left, "the source keeps its own set")
		})
	}
}

// A copy that lacks some of the source's files must not get chapter times that
// count them.
func TestCopyChapters_SkipsACopyWithFewerFiles(t *testing.T) {
	f := newListenerFixture(t)
	require.NoError(t, f.store.SaveChaptersForBook(f.source.ID, []database.Chapter{
		{ID: 0, EndSec: 1800, Source: chaptersource.Embedded},
		{ID: 1, StartSec: 1800, EndSec: 3600, Source: chaptersource.Embedded},
	}))
	NewService(f.store).copyChapters(f.source.ID, "copy", false, &noopLogger{})
	got, err := f.store.GetChaptersForBook("copy")
	require.NoError(t, err)
	require.Empty(t, got)
}
