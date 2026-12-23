// file: internal/metabatch/search_folder_climb_test.go
// guid: 9e3ee1b4-c763-49a1-96eb-d99f36801c2c

package metabatch

import (
	"slices"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// climbLadder resolves a two-file book of the given hours filed in dir.
func climbLadder(t *testing.T, title, author, dir string, hours float64, known ...string) []string {
	t.Helper()
	sec := int(hours * 1800)
	files := fakeBookFiles{raw: knownPeople(t, known...), importRoots: []string{"/srv/shelf"}}
	for i, name := range []string{"01.mp3", "02.mp3"} {
		files.files = append(files.files, database.BookFile{
			TrackNumber: i + 1, FilePath: dir + "/" + name, Duration: database.Secs(sec), FileSize: int64(sec) * 8000,
		})
	}
	r := fakeBookFilesAuthors{fakeBookFiles: files, links: []database.BookAuthor{{AuthorID: 1}}, authors: map[int]string{1: author}}
	book := database.Book{ID: "b1", Title: title, FilePath: dir, Author: &database.Author{Name: author}}
	return ladderSources(ResolveBatchSearchLadder(r, &book, nil, true))
}

// A work folder that repeats a title naming no book ("Book 3", the author)
// says nothing; the folder above it names the book. Made-up names.
func TestSearchLadder_ClimbsAFolderThatNamesNothing(t *testing.T) {
	withFolderParse(t, true)
	const src, vol, person = SearchQuerySourceFolderTitle, SearchQuerySourceFolderVolume, SearchQuerySourceFolderPersonTitle
	for _, c := range []struct {
		name, title, dir string
		known            []string
		want             []string
	}{
		{"a labelled number keeps its number, then goes without", "Book 3", "/srv/shelf/Mara Quill/The Paper Garden/Book 3", nil,
			[]string{vol + "=The Paper Garden Book 3", src + "=The Paper Garden"}},
		{"volume", "Vol. 02", "/srv/shelf/Mara Quill/The Paper Garden/Vol. 02", nil,
			[]string{vol + "=The Paper Garden Book 2", src + "=The Paper Garden"}},
		{"a folder with its own number gets no second one", "Book 3", "/srv/shelf/Mara Quill/Paper Garden 3/Book 3", nil,
			[]string{src + "=Paper Garden 3"}},
		{"a position out of a count is no volume", "01 of 22", "/srv/shelf/Mara Quill/The Paper Garden/01 of 22", nil,
			[]string{src + "=The Paper Garden"}},
		{"the author, known to the authority lists", "Mara Quill", "/srv/shelf/Mara Quill/The Paper Garden/Mara Quill", []string{"Mara Quill"},
			[]string{src + "=The Paper Garden"}},
		{"the author, unknown to them", "Mara Quill", "/srv/shelf/Mara Quill/The Paper Garden/Mara Quill", nil,
			[]string{person + "=The Paper Garden"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := climbLadder(t, c.title, "Mara Quill", c.dir, 9, c.known...); !slices.Equal(got, c.want) {
				t.Fatalf("ladder = %v, want %v", got, c.want)
			}
		})
	}
}

// A rung whose source already has an answer on the row is not asked again, so
// two rungs of one ladder never share a source: with one, the plain folder
// name was never asked once the numbered question had found nothing.
func TestSearchLadder_EachRungHasItsOwnSource(t *testing.T) {
	withFolderParse(t, true)
	seen := map[string]bool{}
	for _, r := range climbLadder(t, "Book 3", "Mara Quill", "/srv/shelf/Mara Quill/The Paper Garden/Book 3", 9) {
		source, _, _ := strings.Cut(r, "=")
		if seen[source] {
			t.Errorf("source %s is on two rungs", source)
		}
		seen[source] = true
	}
}

// Folders above that name no book, and pieces too short to be one.
func TestSearchLadder_DoesNotClimbToAPersonARootOrFromAPiece(t *testing.T) {
	withFolderParse(t, true)
	for _, c := range []struct {
		name, title, dir string
		hours            float64
	}{
		{"the author folder", "Book 3", "/srv/shelf/x/Mara Quill/Book 3", 9},
		{"a folder straight under a root is an author", "Book 3", "/srv/shelf/Someone Else/Book 3", 9},
		{"the root itself", "Book 3", "/srv/shelf/Book 3", 9},
		{"a known person", "Book 3", "/srv/shelf/x/Ivor Penn/Book 3", 9},
		{"last, first", "Book 3", "/srv/shelf/x/Penn, Ada/Book 3", 9},
		{"a download folder", "Book 3", "/srv/shelf/x/incomplete/Book 3", 9},
		{"a genre", "Book 3", "/srv/shelf/x/Science Fiction/Book 3", 9},
		{"another number", "Book 3", "/srv/shelf/x/02/Book 3", 9},
		{"one disc of a book", "Book 3", "/srv/shelf/Mara Quill/The Paper Garden/Book 3", 1.2},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := climbLadder(t, c.title, "Mara Quill", c.dir, c.hours, "Ivor Penn"); len(got) != 0 {
				t.Fatalf("ladder = %v, want none", got)
			}
		})
	}
}

// A real title in a folder of its own name is asked as it is: nothing climbs.
func TestSearchLadder_ARealTitleNeverClimbs(t *testing.T) {
	withFolderParse(t, true)
	got := climbLadder(t, "The Paper Garden", "Mara Quill", "/srv/shelf/Mara Quill/Garden Books/The Paper Garden", 9)
	if want := []string{SearchQuerySourceTitle + "=The Paper Garden"}; !slices.Equal(got, want) {
		t.Fatalf("ladder = %v, want %v", got, want)
	}
}
