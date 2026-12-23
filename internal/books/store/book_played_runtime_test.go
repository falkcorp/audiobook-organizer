// file: internal/books/store/book_played_runtime_test.go
// guid: d553d602-1176-468e-9884-f656bd81a0e3

package store

import "testing"

type rowsOf []BookFile

func (r rowsOf) GetBookFiles(string) ([]BookFile, error) { return r, nil }

// Two files that each hold the whole book used to add up to twice its length,
// so the right match was refused as "50% off". Made-up names.
func TestLoadBookRuntime_CountsACopyOnce(t *testing.T) {
	const dir = "/srv/shelf/Mara Quill/The Paper Garden/"
	row := func(name, hash string, sec int, missing bool) BookFile {
		return BookFile{FilePath: dir + name, FileHash: hash, FileSize: int64(sec) * 8000, Duration: Secs(sec), Missing: missing}
	}
	book := func() *Book { return &Book{ID: "b1", FilePath: dir} }
	stated := book()
	stated.AudibleRuntimeMin = new(600)
	for _, c := range []struct {
		name  string
		book  *Book
		files rowsOf
		want  int
		known bool
	}{
		{"the same bytes twice", book(), rowsOf{row("a.m4b", "h1", 36000, false), row("a_copy1.m4b", "h1", 36000, false)}, 36000, true},
		{"two whole files, as the stated length shows", stated,
			rowsOf{row("The Paper Garden - 01.m4b", "h1", 36000, false), row("The Paper Garden - 02.m4b", "h2", 36001, false)}, 36000, true},
		{"two parts of one book", book(),
			rowsOf{row("The Paper Garden - 01.m4b", "h1", 18000, false), row("The Paper Garden - 02.m4b", "h2", 17000, false)}, 35000, true},
		{"a chapter that is gone still counts", book(), rowsOf{row("01.mp3", "h1", 1800, false), row("02.mp3", "h2", 1700, true)}, 3500, true},
		{"one file", book(), rowsOf{row("a.m4b", "h1", 36000, false)}, 36000, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt, err := LoadBookRuntime(c.files, c.book)
			if err != nil {
				t.Fatal(err)
			}
			got, known := rt.KnownSeconds()
			if known != c.known || got < c.want || got > c.want+1 {
				t.Fatalf("runtime = %d (known %v), want about %d (known %v)", got, known, c.want, c.known)
			}
		})
	}
}

// Several rows of which one or none counts are still not a single-file book:
// its stored length says nothing about them.
func TestPlayedRuntime_DoesNotFallBackToTheStoredLength(t *testing.T) {
	const dir = "/srv/shelf/Mara Quill/The Paper Garden/"
	book := &Book{ID: "b1", FilePath: dir, Duration: new(72000)}
	for name, files := range map[string][]BookFile{
		"copies of unknown length": {{FilePath: dir + "a.m4b", FileHash: "h1", FileSize: 9}, {FilePath: dir + "a_copy1.m4b", FileHash: "h1", FileSize: 9}},
		"only other versions":      {{FilePath: dir + ".versions/v1/a.m4b", VersionID: "v1", FileSize: 9}, {FilePath: dir + ".versions/v2/a.m4b", VersionID: "v2", FileSize: 9}},
	} {
		if sec, known := PlayedRuntime(book, files).KnownSeconds(); known {
			t.Errorf("%s: runtime = %d, want unknown", name, sec)
		}
	}
}
