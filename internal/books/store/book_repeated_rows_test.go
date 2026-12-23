// file: internal/books/store/book_repeated_rows_test.go
// guid: 8c41e6d7-05b2-4f9a-93ce-6a7d20f8b154

package store

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

// lengthRow is one file of a test book: its length in seconds, and whether it is gone.
type lengthRow struct {
	sec     int
	missing bool
}

func countedRows(runtimeMin int, rows ...lengthRow) []string {
	book := &Book{FilePath: "/lib/A/B"}
	if runtimeMin > 0 {
		book.AudibleRuntimeMin = &runtimeMin
	}
	var files []BookFile
	for i, r := range rows {
		f := BookFile{ID: fmt.Sprint(i), FilePath: fmt.Sprintf("/lib/A/B/%02d.mp3", i), FileSize: int64(r.sec)*8000 + int64(i), TrackNumber: i + 1, Missing: r.missing}
		if r.sec > 0 {
			f.Duration = Secs(r.sec)
		}
		files = append(files, f)
	}
	var got []string
	for _, f := range OwnFolderFiles(book, files) {
		got = append(got, f.ID)
	}
	return got
}

func TestOwnFolderFiles_WholeFileBesideItsParts(t *testing.T) {
	r := func(sec int) lengthRow { return lengthRow{sec: sec} }
	gone := func(sec int) lengthRow { return lengthRow{sec: sec, missing: true} }
	all := func(n int) (ids []string) {
		for i := range n {
			ids = append(ids, fmt.Sprint(i))
		}
		return ids
	}
	for name, c := range map[string]struct {
		runtimeMin int
		rows       []lengthRow
		want       []string
	}{
		"whole last, no runtime":                 {0, []lengthRow{r(3000), r(3100), r(2900), r(3200), r(2800), r(15010)}, []string{"5"}},
		"whole first, no runtime":                {0, []lengthRow{r(15010), r(3000), r(3100), r(2900), r(3200), r(2800)}, []string{"0"}},
		"two parts, the runtime agrees":          {283, []lengthRow{r(17000), r(8000), r(9000)}, []string{"0"}},
		"The Churn: a part equals the rest":      {0, []lengthRow{r(40), r(4148), r(4060), r(35)}, all(4)},
		"Firestarter: two halves":                {0, []lengthRow{r(26441), r(338), r(26634)}, all(3)},
		"Firestarter, runtime known":             {893, []lengthRow{r(26441), r(338), r(26634)}, all(3)},
		"cut into equal pieces":                  {547, []lengthRow{r(4322), r(4322), r(4322), r(4321), r(4321), r(4321), r(4321), r(2570)}, all(8)},
		"an omnibus: its first book as one file": {900, []lengthRow{r(15010), r(3000), r(3100), r(2900), r(3200), r(2800)}, all(6)},
		"the runtime says all of it":             {500, []lengthRow{r(15010), r(3000), r(3100), r(2900), r(3200), r(2800)}, all(6)},
		"the rest is 2% short":                   {0, []lengthRow{r(15300), r(3000), r(3100), r(2900), r(3200), r(2800)}, all(6)},
		"a part is gone":                         {0, []lengthRow{r(15010), r(3000), gone(3100), r(2900), r(3200), r(2800)}, all(6)},
		"a length is unknown":                    {0, []lengthRow{r(15010), r(3000), r(3100), r(2900), r(3200), r(2800), r(0)}, all(7)},
		"under an hour":                          {0, []lengthRow{r(1500), r(300), r(310), r(290), r(320), r(280)}, all(6)},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, c.want, countedRows(c.runtimeMin, c.rows...)) })
	}
}

func TestOwnFolderFiles_MissingRowOfACompleteBook(t *testing.T) {
	here, gone := func(sec int) lengthRow { return lengthRow{sec: sec} }, func(sec int) lengthRow { return lengthRow{sec: sec, missing: true} }
	chapters := func(n int, more ...lengthRow) (rows []lengthRow) {
		for range n {
			rows = append(rows, here(720))
		}
		return append(rows, more...)
	}
	for name, c := range map[string]struct {
		runtimeMin int
		rows       []lengthRow
		dropped    []int
	}{
		"one good file, one gone":            {531, []lengthRow{gone(31900), here(31869)}, []int{0}},
		"stale chapters beside a full set":   {600, chapters(50, gone(1800), gone(1750), gone(0)), []int{50, 51, 52}},
		"a stale whole file beside the set":  {600, chapters(50, gone(36000)), []int{50}},
		"one chapter of 50 gone":             {600, chapters(49, gone(720)), nil},
		"the same, its length unknown":       {600, chapters(49, gone(0)), nil},
		"the same, a stale whole file too":   {600, chapters(49, gone(720), gone(36000)), []int{50}},
		"two short chapters gone":            {600, chapters(49, gone(350), gone(370)), nil},
		"the present files are not the book": {600, chapters(40, gone(36000)), nil},
		"one gone, the catalog is too short": {598, chapters(49, gone(720)), nil},
		"no stated runtime":                  {0, []lengthRow{gone(31900), here(31869)}, nil},
		"every file is gone":                 {500, []lengthRow{gone(15000), gone(14900)}, nil},
		"a present length is not known":      {531, []lengthRow{here(31869), here(0), gone(900)}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			want := []string{}
			for i := range c.rows {
				if !slices.Contains(c.dropped, i) {
					want = append(want, fmt.Sprint(i))
				}
			}
			assert.Equal(t, want, countedRows(c.runtimeMin, c.rows...))
		})
	}
}

// "Relic of Sorrows" and four more visible books (2026-12-23): the book's path is
// a folder none of its files is in, and the library copy and the iTunes copy each
// last the stated runtime. The library copy alone counts.
func TestOwnFolderFiles_WholeBookTwinsWithoutAnOwnFolderRow(t *testing.T) {
	const lib, itunes = "/lib/A/Relic of Sorrows/Relic of Sorrows/Relic.m4b", "/mnt/books/itunes/iTunes Media/A/01 Relic.m4b"
	counted := func(runtimeMin, sec int) (paths []string) {
		book := &Book{FilePath: "/lib/A/Fallen Empire 4", AudibleRuntimeMin: &runtimeMin}
		for _, f := range OwnFolderFiles(book, []BookFile{
			{ID: "itunes", FilePath: itunes, FileSize: 297_253_646, TrackNumber: 1, Duration: Secs(sec - 1)},
			{ID: "lib", FilePath: lib, FileSize: 297_253_646, TrackNumber: 1, Duration: Secs(sec)},
		}) {
			paths = append(paths, f.FilePath)
		}
		return paths
	}
	assert.Equal(t, []string{lib}, counted(624, 37_451))
	assert.Len(t, counted(1248, 37_451), 2, "two halves of the stated runtime both count")
}
