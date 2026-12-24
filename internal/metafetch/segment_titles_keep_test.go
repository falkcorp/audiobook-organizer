// file: internal/metafetch/segment_titles_keep_test.go
// guid: cd72e9a8-5790-47c7-8785-7f0053750ba0

package metafetch

import (
	"fmt"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// Players name the chapters of a multi-file book after these titles, so an
// apply must not flatten real ones to "Book - 1_59".
func TestGenerateSegmentTitles_KeepsRealChapterNames(t *testing.T) {
	cases := []struct {
		name    string
		current []string
		count   int // the stored track count of every row
		want    []string
	}{
		{"chapter names", []string{"Prologue", "Chapter 1: Home", "Epilogue"}, 3,
			[]string{"Prologue", "Chapter 1: Home", "Epilogue"}},
		{"numbered with the book title", []string{"Ch01  New Book", "Ch02  New Book"}, 0,
			[]string{"Ch01  New Book", "Ch02  New Book"}},
		{"no titles", []string{"", ""}, 0,
			[]string{"New Book - 1_2", "New Book - 2_2"}},
		{"one missing", []string{"Prologue", " ", "Epilogue"}, 0,
			[]string{"Prologue", "New Book - 2_3", "Epilogue"}},
		{"the book title on every file", []string{"New Book", "New Book"}, 0,
			[]string{"New Book - 1_2", "New Book - 2_2"}},
		{"the old book title on every file", []string{"Old Book", "Old Book"}, 0,
			[]string{"New Book - 1_2", "New Book - 2_2"}},
		{"the old book title with numbers", []string{"01 - Old Book", "02 - Old Book"}, 0,
			[]string{"New Book - 1_2", "New Book - 2_2"}},
		{"our own from an earlier apply", []string{"Old Book - 1_2", "Old Book - 2_2"}, 2,
			[]string{"New Book - 1_2", "New Book - 2_2"}},
		{"our own, and one real name", []string{"Old Book - 1_3", "The Storm", "Old Book - 3_3"}, 3,
			[]string{"New Book - 1_3", "The Storm", "New Book - 3_3"}},
		{"our own with a slash", []string{"Old Book - 1/3", "The Storm", "Old Book - 3/3"}, 3,
			[]string{"New Book - 1_3", "The Storm", "New Book - 3_3"}},
		{"one file takes the book title", []string{"Side A"}, 1, []string{"New Book"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := database.NewPebbleStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			book, err := s.CreateBook(&database.Book{Title: "New Book", FilePath: "/library/book", Format: "mp3"})
			require.NoError(t, err)
			for i, title := range tc.current {
				require.NoError(t, s.CreateBookFile(&database.BookFile{
					BookID: book.ID, FilePath: fmt.Sprintf("/library/book/%02d.mp3", i+1), Format: "mp3",
					TrackNumber: i + 1, TrackCount: tc.count, Title: title,
				}))
			}
			// The second pass is the next apply: nothing drifts.
			for range 2 {
				require.NoError(t, NewService(s).generateSegmentTitles(book.ID, "New Book"))
				files, err := s.GetBookFiles(book.ID)
				require.NoError(t, err)
				got := make([]string, len(files))
				for _, f := range files {
					got[f.TrackNumber-1] = f.Title
					require.Equal(t, len(files), f.TrackCount)
				}
				require.Equal(t, tc.want, got)
			}
		})
	}
}
