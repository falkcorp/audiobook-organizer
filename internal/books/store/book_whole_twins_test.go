// file: internal/books/store/book_whole_twins_test.go
// guid: 3f0c7b52-9a1e-4d68-b4f7-52c8e1d06a93

package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The "copy" and "parts" cases with real titles are prod rows of 2026-12-21.
func TestOwnFolderFiles_StatedRuntimeShowsAWholeFileTwice(t *testing.T) {
	type file struct {
		name  string
		size  int64
		sec   int
		track int
	}
	for name, c := range map[string]struct {
		runtimeMin int
		files      []file
		want       []string // the files that count
	}{
		"copy: numbered by a combine, equal sizes": {788, []file{
			{"A Better Man - 01.mp3", 568280960, 47354, 1}, {"A Better Man - 02.mp3", 568280960, 47354, 2}},
			[]string{"A Better Man - 01.mp3"}},
		"copy: numbered, sizes differ by a tag edit": {519, []file{
			{"City of Monsters - 01.m4b", 494466870, 31151, 1}, {"City of Monsters - 02.m4b", 494465205, 31151, 2}},
			[]string{"City of Monsters - 01.m4b"}},
		"copy: three times": {1383, []file{
			{"Chasm City - 01.m4a", 365294487, 84490, 1}, {"Chasm City - 02.m4a", 365294487, 84491, 2}, {"Chasm City - 03.m4a", 365294487, 84491, 3}},
			[]string{"Chasm City - 01.m4a"}},
		"copy: names of another form": {380, []file{
			{"Agent G - Assassin - 01.m4b", 185651610, 22833, 1}, {"1 - Agent G - Assassin.m4b", 185651610, 22833, 2}},
			[]string{"Agent G - Assassin - 01.m4b"}},
		"copy beside a bonus file": {519, []file{
			{"Title - 01.m4b", 494466870, 31151, 1}, {"Title - 02.m4b", 494465205, 31151, 2}, {"Bonus.m4b", 90000000, 5000, 3}},
			[]string{"Title - 01.m4b", "Bonus.m4b"}},

		"parts: two halves of equal size": {386, []file{
			{"Curious Wine - 01 - 01.mp3", 47081692, 11762, 1}, {"01 Curious Wine 3.mp3", 47081692, 11763, 2}},
			[]string{"Curious Wine - 01 - 01.mp3", "01 Curious Wine 3.mp3"}},
		"no stated runtime": {0, []file{
			{"Title - 01.mp3", 568280960, 47354, 1}, {"Title - 02.mp3", 568280960, 47354, 2}},
			[]string{"Title - 01.mp3", "Title - 02.mp3"}},
		"each file is far from the runtime": {1000, []file{
			{"Title - 01.mp3", 568280960, 47354, 1}, {"Title - 02.mp3", 568280960, 47354, 2}},
			[]string{"Title - 01.mp3", "Title - 02.mp3"}},
		"two recordings of the book, lengths apart": {519, []file{
			{"Title - 01.m4b", 494466870, 31151, 1}, {"Title - 02.m4b", 494465205, 31300, 2}},
			[]string{"Title - 01.m4b", "Title - 02.m4b"}},
		"a story under an hour": {40, []file{
			{"Title - 01.mp3", 40000000, 2400, 1}, {"Title - 02.mp3", 40000000, 2400, 2}},
			[]string{"Title - 01.mp3", "Title - 02.mp3"}},
	} {
		t.Run(name, func(t *testing.T) {
			book := &Book{FilePath: "/lib/A/B"}
			if c.runtimeMin != 0 {
				book.AudibleRuntimeMin = &c.runtimeMin
			}
			var rows []BookFile
			for _, f := range c.files {
				rows = append(rows, BookFile{ID: f.name, FilePath: "/lib/A/B/" + f.name, FileSize: f.size, Duration: Secs(f.sec), TrackNumber: f.track})
			}
			var got []string
			for _, r := range OwnFolderFiles(book, rows) {
				got = append(got, r.ID)
			}
			assert.Equal(t, c.want, got)
		})
	}
}

// A missing row never displaces the present one, whichever comes first.
func TestOwnFolderFiles_StatedRuntimeKeepsThePresentFile(t *testing.T) {
	minutes := 334
	rows := []BookFile{
		{ID: "gone", FilePath: "/lib/A/B/Title - 01.mp3", FileSize: 5, Duration: Secs(20040), Missing: true},
		{ID: "here", FilePath: "/lib/A/B/Title - 02.m4b", FileSize: 9, Duration: Secs(20040)},
	}
	counted := OwnFolderFiles(&Book{FilePath: "/lib/A/B", AudibleRuntimeMin: &minutes}, rows)
	if assert.Len(t, counted, 1) {
		assert.Equal(t, "here", counted[0].ID)
	}
}
