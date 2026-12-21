// file: internal/server/handlers/versions_book_path_test.go
// guid: 678e390c-41c8-40de-bf5f-50c65278991b

package handlers

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

func TestBookPathForFiles(t *testing.T) {
	libroot.SetForTest(t, "/mnt/lib")
	for _, c := range []struct {
		name  string
		paths []string
		want  string
	}{
		{"one folder", []string{"/mnt/lib/A/Book/1.mp3", "/mnt/lib/A/Book/2.mp3"}, "/mnt/lib/A/Book"},
		{"disc folders", []string{"/mnt/lib/A/Book/CD1/1.mp3", "/mnt/lib/A/Book/CD2/1.mp3"}, "/mnt/lib/A/Book"},
		{"two authors", []string{"/mnt/lib/A/Book/1.mp3", "/mnt/lib/B/Book/1.m4b"}, "/mnt/lib/A/Book"},
		{"loose in the root", []string{"/mnt/lib/1.mp3", "/mnt/lib/2.mp3"}, "/mnt/lib/1.mp3"},
		{"common folder above the root", []string{"/mnt/lib/A/Book/1.mp3", "/mnt/other/1.mp3"}, "/mnt/lib/A/Book"},
	} {
		var files []database.BookFile
		for _, p := range c.paths {
			files = append(files, database.BookFile{FilePath: p})
		}
		if got := bookPathForFiles(files); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
