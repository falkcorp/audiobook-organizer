// file: internal/metafetch/track_numbers_test.go
// guid: 4ab92b17-4e03-469a-8f43-195169c9dcd7

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// placedTags is a metadata extractor that answers with each file's own number.
type placedTags map[string]metadata.Metadata

func (p placedTags) ExtractMetadata(path string) (metadata.Metadata, error) {
	m, ok := p[path]
	if !ok {
		return metadata.Metadata{}, errors.New("no readable tags")
	}
	return m, nil
}

// tracksWritten writes a book's tags and returns the "track" value written to
// each file, by position; a file whose track was left alone has "(kept)".
func tracksWritten(t *testing.T, names []string, tags []metadata.Metadata, segments ...string) []string {
	t.Helper()
	svc, book, _ := dirBookFixture(t, 1)
	rows := make([]database.BookFile, len(names))
	placed := placedTags{}
	for i, n := range names {
		rows[i] = database.BookFile{ID: fmt.Sprintf("bf%d", i), BookID: book.ID, FilePath: filepath.Join(book.FilePath, n)}
		if tags != nil {
			placed[rows[i].FilePath] = tags[i]
		}
	}
	metadata.SetMetadataExtractor(placed)
	svc.db.(*database.MockStore).GetBookFilesFunc = func(string) ([]database.BookFile, error) { return rows, nil }
	var mu sync.Mutex
	got := map[string]string{}
	svc.fileTagWrite = func(path string, tm map[string]any) error {
		mu.Lock()
		defer mu.Unlock()
		if tr, ok := tm["track"].(string); ok {
			got[path] = tr
		} else {
			got[path] = "(kept)"
		}
		return nil
	}
	_, err := svc.writeBackForBook(context.Background(), book.ID, segments, book.ID, Unattended, nil)
	require.NoError(t, err)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if v, ok := got[r.FilePath]; ok {
			out = append(out, v)
		}
	}
	return out
}

func tagged(total int, numbers ...int) (names []string, tags []metadata.Metadata) {
	for i, n := range numbers {
		names = append(names, fmt.Sprintf("file %c.mp3", 'a'+i))
		tags = append(tags, metadata.Metadata{TrackNumber: n, TrackTotal: total, Title: "x"})
	}
	return names, tags
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// Parts 1-3 and 6-8 of 8 used to come out tagged 1/6 to 6/6.
func TestWriteBack_BookMissingPartsKeepsItsNumbers(t *testing.T) {
	for name, set := range map[string]struct {
		total   int
		numbers []int
	}{
		"gap, total known":   {8, []int{1, 2, 3, 6, 7, 8}},
		"gap, no total":      {0, []int{1, 2, 3, 6, 7, 8}},
		"end missing":        {8, []int{1, 2, 3, 4, 5, 6}},
		"start missing":      {0, []int{4, 5, 6, 7}},
		"two parts of forty": {40, []int{39, 40}},
	} {
		t.Run(name, func(t *testing.T) {
			names, tags := tagged(set.total, set.numbers...)
			require.Equal(t, repeat("(kept)", len(names)), tracksWritten(t, names, tags))
		})
	}
}

func TestWriteBack_BookMissingPartsKeepsNumbersFromNames(t *testing.T) {
	require.Equal(t, []string{"1/5", "2/5", "5/5"},
		tracksWritten(t, []string{"Book Part 1 of 5.mp3", "Book Part 2 of 5.mp3", "Book Part 5 of 5.mp3"}, nil))
	require.Equal(t, []string{"1", "2", "4"},
		tracksWritten(t, []string{"01 - Book.mp3", "02 - Book.mp3", "04 - Book.mp3"}, nil))
	require.Equal(t, []string{"1", "2", "4"},
		tracksWritten(t, []string{"Book - 01.mp3", "Book - 02.mp3", "Book - 04.mp3"}, nil))
	require.Equal(t, []string{"1", "2", "4"},
		tracksWritten(t, []string{"Book 1 - 01.mp3", "Book 1 - 02.mp3", "Book 1 - 04.mp3"}, nil), "a title ending in a number")
}

// One part of an incomplete set has no number at all: its place in the list is
// not its number, so none is written.
func TestWriteBack_UnnumberedFileOfAnIncompleteBookGetsNoNumber(t *testing.T) {
	names, tags := tagged(8, 1, 2, 3, 0, 7, 8)
	require.Equal(t, repeat("(kept)", 6), tracksWritten(t, names, tags))
}

// The files a segment filter leaves out still count.
func TestWriteBack_SelectedFileOfAnIncompleteBookKeepsItsNumber(t *testing.T) {
	names, tags := tagged(0, 1, 2, 5)
	require.Equal(t, []string{"(kept)"}, tracksWritten(t, names, tags, "bf2"))
}

func TestWriteBack_MultiDiscBookMissingPartsKeepsItsNumbers(t *testing.T) {
	names, tags := tagged(3, 1, 2, 3, 1, 3)
	for i := range tags {
		tags[i].DiscNumber = 1 + i/3
	}
	require.Equal(t, repeat("(kept)", 5), tracksWritten(t, names, tags))

	names, tags = tagged(2, 1, 2, 1, 2) // discs 1 and 3 of 3
	for i := range tags {
		tags[i].DiscNumber, tags[i].DiscTotal = 1+2*(i/2), 3
	}
	require.Equal(t, repeat("(kept)", 4), tracksWritten(t, names, tags))
}

// Everything that is not shown to be missing parts is numbered by place.
func TestWriteBack_OtherBooksAreNumberedByPlace(t *testing.T) {
	byPlace := []string{"1/3", "2/3", "3/3"}
	number := func(numbers ...int) []string {
		names, tags := tagged(0, numbers...)
		return tracksWritten(t, names, tags)
	}
	require.Equal(t, byPlace, number(1, 2, 3), "whole set without totals")
	require.Equal(t, byPlace, number(0, 0, 0), "no numbers")
	require.Equal(t, byPlace, number(1, 1, 1), "every file tagged 1")
	require.Equal(t, byPlace, number(5, 5, 9), "repeated numbers")
	require.Equal(t, byPlace, number(0, 0, 1999), "one file with a stray number")
	require.Equal(t, byPlace, number(101, 102, 201), "disc and track in one number")
	require.Equal(t, byPlace, tracksWritten(t, []string{"00 - Intro.mp3", "01 - One.mp3", "02 - Two.mp3"}, nil), "names from 00")
	require.Equal(t, byPlace, tracksWritten(t, []string{"Chapter 1-3.mp3", "Chapter 4-6.mp3", "Chapter 7-9.mp3"}, nil), "ranges")
	require.Equal(t, byPlace, tracksWritten(t, []string{"1-3.mp3", "4-6.mp3", "7-9.mp3"}, nil), "bare ranges")
	require.Equal(t, byPlace, tracksWritten(t, []string{"Alpha.mp3", "Beta.mp3", "Gamma.mp3"}, nil), "names without numbers")

	names, tags := tagged(2, 1, 2, 1, 2)
	for i := range tags {
		tags[i].DiscNumber, tags[i].DiscTotal = 1+i/2, 2
	}
	require.Equal(t, []string{"1/4", "2/4", "3/4", "4/4"}, tracksWritten(t, names, tags), "two whole discs")
}

// The stored file count of a book missing parts is the set's, not the number of
// files left: "Book - 5_3" is no title.
func TestGenerateSegmentTitles_BookMissingPartsCountsTheWholeSet(t *testing.T) {
	var got []database.BookFile
	store := &database.MockStore{
		GetBookFilesFunc: func(string) ([]database.BookFile, error) {
			return []database.BookFile{
				{ID: "a", FilePath: "/b/a.mp3", TrackNumber: 1},
				{ID: "b", FilePath: "/b/b.mp3", TrackNumber: 2},
				{ID: "c", FilePath: "/b/c.mp3", TrackNumber: 5},
			}, nil
		},
		PatchBookFileFieldsFunc: recordSegmentPatch(&got),
	}
	require.NoError(t, (&Service{db: store}).generateSegmentTitles("b1", "Book"))
	require.Len(t, got, 3)
	for _, row := range got {
		require.Equal(t, 5, row.TrackCount)
	}
	require.Equal(t, "Book - 5_5", got[2].Title)
}
