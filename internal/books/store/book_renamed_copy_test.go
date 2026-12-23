// file: internal/books/store/book_renamed_copy_test.go
// guid: f9af1396-3961-4205-ae9e-8df12efe578b

package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The names, sizes and lengths of the "true" cases are prod rows of 2026-12-22.
func TestIsBookFileCopy_RenamedWholeFile(t *testing.T) {
	type file struct {
		name string
		size int64
		sec  int
	}
	for name, c := range map[string]struct {
		a, b file
		want bool
	}{
		"author and narrator added": {file{"Galaxy.m4b", 662706984, 40975},
			file{"Galaxy - Christopher Johns - read by narrator.m4b", 662706984, 40975}, true},
		"copy suffix, retagged": {file{"Kiki's Delivery Service.m4b", 277770513, 17120},
			file{"Kiki's Delivery Service_copy1.m4b", 277763875, 17120}, true},
		"copy suffix beside the long name": {file{"Ravaged Land_copy1.m4b", 1025566887, 63421},
			file{"Ravaged Land - C. M. Carney - read by narrator.m4b", 1025565863, 63421}, true},
		"two narrator names": {file{"By the Grace of the Gods, Vol. 05 - Unknown Author - read by Ray Greenley.m4b", 395085874, 24269},
			file{"By the Grace of the Gods, Vol. 05 - Unknown Author - read by PZG.m4b", 395091353, 24269}, true},
		"under an hour, equal size": {file{"Infidel's Comet - Unknown Author.m4b", 51295714, 3269},
			file{"Infidel's Comet - Unknown Author - read by narrator.m4b", 51295714, 3269}, true},

		"cover rewritten": {file{"Grilled Armageddon.m4b", 787113633, 49518},
			file{"Grilled Armageddon - Dakota Krout - read by MacLeod Andrews.m4b", 785965411, 49518}, true},

		"under an hour, sizes differ": {file{"Short.m4b", 51295714, 3269}, file{"Short_copy1.m4b", 51295000, 3269}, false},
		"a minute-long pair":          {file{"Intro.mp3", 5000, 60}, file{"Intro - Author.mp3", 5000, 60}, false},
		"sizes too far apart":         {file{"Title.m4b", 400_000_000, 20000}, file{"Title - Author.m4b", 404_000_000, 20000}, false},
		"lengths apart":               {file{"Title.m4b", 400_000_000, 20000}, file{"Title - Author.m4b", 400_000_000, 20002}, false},
		"part two in words":           {file{"Title.m4b", 400_000_000, 20000}, file{"Title - Part Two.m4b", 400_000_000, 20000}, false},
		"numbered parts":              {file{"Title - 1.m4b", 400_000_000, 20000}, file{"Title - 2.m4b", 400_000_000, 20000}, false},
		"parts in words":              {file{"Title - Part One.m4b", 400_000_000, 20000}, file{"Title - Part Two.m4b", 400_000_000, 20000}, false},
		"number glued on":             {file{"Title.m4b", 400_000_000, 20000}, file{"Title 2.m4b", 400_000_000, 20000}, false},
		"another title":               {file{"Eclipse.m4b", 400_000_000, 20000}, file{"Eclipsed.m4b", 400_000_000, 20000}, false},
		"parts with a narrator": {file{"Title Part 1 - A - read by B.m4b", 400_000_000, 20000},
			file{"Title Part 2 - A - read by B.m4b", 400_000_000, 20000}, false},
		"another format": {file{"Title.m4b", 400_000_000, 20000}, file{"Title - Author.mp3", 400_000_000, 20000}, false},
	} {
		t.Run(name, func(t *testing.T) {
			row := func(f file, track int) BookFile {
				return BookFile{FilePath: "/lib/A/B/" + f.name, FileSize: f.size, Duration: Secs(f.sec), TrackNumber: track}
			}
			a, b := row(c.a, 1), row(c.b, 2)
			assert.Equal(t, c.want, IsBookFileCopy(a, b))
			assert.Equal(t, c.want, IsBookFileCopy(b, a), "symmetric")
			want := 2
			if c.want {
				want = 1
			}
			assert.Len(t, OwnFolderFiles(&Book{FilePath: a.FilePath}, []BookFile{a, b}), want)

			b.FilePath = "/lib/A/Other/" + c.b.name
			assert.False(t, renamedWholeFile(a, b), "another folder")
		})
	}
}

// Eclipse, 2026-12-22: both rows carry one hash, but a tag edit changed one size.
func TestIsBookFileCopy_SharedHashOverTwoSizes(t *testing.T) {
	a := BookFile{FilePath: "/lib/A/B/Eclipse_copy1.m4b", FileSize: 496850896, Duration: Secs(30719), TrackNumber: 1, FileHash: "62fa400f1db2"}
	b := BookFile{FilePath: "/lib/A/B/Eclipse.m4b", FileSize: 496852508, Duration: Secs(30719), TrackNumber: 2, FileHash: "62fa400f1db2"}
	assert.True(t, IsBookFileCopy(a, b))
	b.FilePath = "/lib/A/B/Another Title.m4b"
	assert.False(t, IsBookFileCopy(a, b), "a shared hash alone does not outweigh two sizes")
}

// Only the matching pair counts once; the rest of the book is untouched.
func TestOwnFolderFiles_RenamedCopyInALargerBook(t *testing.T) {
	rows := []BookFile{
		{ID: "whole", FilePath: "/lib/A/B/Title.m4b", FileSize: 400_000_000, Duration: Secs(20000), TrackNumber: 1},
		{ID: "copy", FilePath: "/lib/A/B/Title - A - read by B.m4b", FileSize: 400_000_900, Duration: Secs(20001), TrackNumber: 2},
		{ID: "bonus", FilePath: "/lib/A/B/Bonus.m4b", FileSize: 90_000_000, Duration: Secs(5000), TrackNumber: 3},
	}
	counted := OwnFolderFiles(&Book{FilePath: rows[0].FilePath}, rows)
	require.Len(t, counted, 2)
	assert.Equal(t, "whole", counted[0].ID)
	assert.Equal(t, "bonus", counted[1].ID)
}
