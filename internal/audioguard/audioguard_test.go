// file: internal/audioguard/audioguard_test.go
// guid: 448c024d-6b23-43c1-8b86-7bba7197088f

package audioguard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const chapterLimit = 2 * 3600

func TestMaybeWholeBook(t *testing.T) {
	for _, c := range []struct {
		name string
		sec  int
		size int64
		held bool
	}{
		{"a chapter", 1800, 30 << 20, false},
		{"exactly the limit", chapterLimit, 0, true},
		{"a novel", 9 * 3600, 0, true},
		{"unknown length, book-sized", 0, 300 << 20, true},
		{"unknown length, small", 0, 5 << 20, false},
		{"a known short length wins over a big size", 1800, 300 << 20, false},
	} {
		if got := MaybeWholeBook(c.sec, c.size, chapterLimit) != ""; got != c.held {
			t.Errorf("%s: held = %v, want %v", c.name, got, c.held)
		}
	}
}

func TestTotal_OneUnknownLengthMakesTheSumUnknown(t *testing.T) {
	sec, size := Total([]database.BookFile{
		{Duration: database.Secs(600), FileSize: 10}, {FileSize: 300},
	})
	if sec != 0 || size != 310 {
		t.Errorf("Total = %d s, %d bytes; want unknown (0) and 310", sec, size)
	}
}

type lookup struct {
	rows []database.BookFile
	err  error
}

func (l lookup) BookFilesAtPath(p string) ([]database.BookFile, error) {
	if l.err != nil {
		return nil, l.err
	}
	var out []database.BookFile
	for _, r := range l.rows {
		if r.FilePath == p {
			out = append(out, r)
		}
	}
	return out, nil
}

func (l lookup) GetBookFileByPath(p string) (*database.BookFile, error) {
	at, err := l.BookFilesAtPath(p)
	if err != nil || len(at) == 0 {
		return nil, err
	}
	return &at[0], nil
}

func write(t *testing.T, p string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestUnrecorded(t *testing.T) {
	dir := t.TempDir()
	file := write(t, filepath.Join(dir, "Book", "book.m4b"))
	stale := []database.BookFile{{ID: "f", BookID: "b", FilePath: filepath.Join(dir, "old", "book.m4b")}}

	for _, c := range []struct {
		name string
		path string
		rows []database.BookFile // b's own rows
		all  []database.BookFile // every row in the store
		want string
	}{
		{"its only row names an old path", file, stale, stale, file},
		{"no rows at all", file, nil, nil, file},
		{"its row names the file", file, nil, []database.BookFile{{BookID: "b", FilePath: file}}, ""},
		{"another book's row names the file", file, stale, []database.BookFile{{BookID: "x", FilePath: file}}, ""},
		{"the file is gone", filepath.Join(dir, "nope.m4b"), stale, stale, ""},
		{"a path below a file", filepath.Join(file, "x.m4b"), stale, stale, ""},
		{"a folder with unrecorded audio", filepath.Dir(file), stale, stale, file},
		{"a folder, one recorded file on disk", filepath.Dir(file), []database.BookFile{{FilePath: file}}, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Unrecorded(lookup{rows: c.all}, &database.Book{ID: "b", FilePath: c.path}, c.rows)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("Unrecorded = %q, want %q", got, c.want)
			}
		})
	}
}

func TestCheckRecorded_ALookupThatCannotAnswerRefuses(t *testing.T) {
	file := write(t, filepath.Join(t.TempDir(), "book.m4b"))
	boom := errors.New("index not loaded")
	err := CheckRecorded(lookup{err: boom}, &database.Book{ID: "b", FilePath: file}, nil)
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want the lookup's error", err)
	}
	var unrecorded *UnrecordedAudioError
	if err := CheckRecorded(lookup{}, &database.Book{ID: "b", FilePath: file}, nil); !errors.As(err, &unrecorded) || unrecorded.Path != file {
		t.Errorf("err = %v, want an UnrecordedAudioError for %s", err, file)
	}
}

func TestNotHeldBy(t *testing.T) {
	own := write(t, filepath.Join(t.TempDir(), "own.m4b"))
	keep := []database.BookFile{{FilePath: "/k/1.mp3", FileHash: "h1"}, {FilePath: "/k/2.mp3", OriginalFileHash: "h2"}}
	for _, c := range []struct {
		name string
		path string
		rows []database.BookFile
		want string
	}{
		{"same path", "", []database.BookFile{{FilePath: "/k/1.mp3"}}, ""},
		{"same content", "", []database.BookFile{{FilePath: "/b/2.mp3", FileHash: "h2"}}, ""},
		{"one file more", "", []database.BookFile{{FilePath: "/k/1.mp3"}, {FilePath: "/b/3.mp3", FileHash: "h3"}}, "/b/3.mp3"},
		{"a missing row still counts", "", []database.BookFile{{FilePath: "/b/3.mp3", Missing: true}}, "/b/3.mp3"},
		{"two files with no hash are not the same", "", []database.BookFile{{FilePath: "/b/4.mp3"}}, "/b/4.mp3"},
		{"own file no row names", own, nil, own},
		{"nothing at all", "/gone.m4b", nil, ""},
	} {
		if got := NotHeldBy(&database.Book{FilePath: c.path}, c.rows, &database.Book{}, keep); got != c.want {
			t.Errorf("%s: NotHeldBy = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestNotOnDisk(t *testing.T) {
	dir := t.TempDir()
	file := write(t, filepath.Join(dir, "book.m4b"))
	for _, c := range []struct {
		name string
		rows []database.BookFile
		ok   bool
	}{
		{"there at its size", []database.BookFile{{FilePath: file, FileSize: 5}}, true},
		{"there, size never recorded", []database.BookFile{{FilePath: file}}, true},
		{"another size", []database.BookFile{{FilePath: file, FileSize: 6}}, false},
		{"one of two is gone", []database.BookFile{{FilePath: file}, {FilePath: filepath.Join(dir, "no.m4b")}}, false},
		{"a folder", []database.BookFile{{FilePath: dir}}, false},
		{"no path", []database.BookFile{{}}, false},
		{"no rows", nil, false},
	} {
		if why := NotOnDisk(&database.Book{ID: "b"}, c.rows); (why == "") != c.ok {
			t.Errorf("%s: NotOnDisk = %q, want ok %v", c.name, why, c.ok)
		}
	}
}
