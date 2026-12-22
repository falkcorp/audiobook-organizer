// file: internal/books/store/book_file_copies_cd_test.go
// guid: c722a817-19f9-45ae-86bf-303e724d35c7

package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// cdRipRows is an organized CD rip: discs of three tracks each in one library
// folder, original names Track01.mp3 to Track03.mp3 on every disc. Track01 is
// the same 2-second announcement length on every disc.
func cdRipRows(discs int) []BookFile {
	const dir = "/lib/Isaac Asimov/Second Foundation"
	var rows []BookFile
	for d := range discs {
		for tr := 1; tr <= 3; tr++ {
			n := d*3 + tr
			f := BookFile{
				ID:               fmt.Sprintf("%03d", n),
				FilePath:         fmt.Sprintf("%s/Second Foundation - %03d.mp3", dir, n),
				OriginalFilename: fmt.Sprintf("Track%02d.mp3", tr),
				TrackNumber:      n,
				FileSize:         20_480,
				Duration:         Secs(2),
				FileHash:         fmt.Sprintf("hash-%03d", n),
			}
			if tr > 1 {
				f.FileSize = int64(3_000_000 + n*1000)
				f.Duration = Secs(180 + n)
			}
			rows = append(rows, f)
		}
	}
	return rows
}

func countedIDs(rows []BookFile) []string {
	var ids []string
	for _, f := range OwnFolderFiles(&Book{FilePath: "/lib/Isaac Asimov/Second Foundation"}, rows) {
		ids = append(ids, f.ID)
	}
	return ids
}

func TestSplitOwnFolderFiles_CDRipShortTracksAllCount(t *testing.T) {
	rows := cdRipRows(7)
	assert.Len(t, countedIDs(rows), 21, "the seven same-size Track01 files are different tracks")
}

// The CD exemption must not bring back double counting for true copies in the
// same folder.
func TestSplitOwnFolderFiles_CDRipTrueCopiesStillFound(t *testing.T) {
	cases := []struct {
		name string
		edit func(twin *BookFile)
	}{
		{"_copyN twin", func(f *BookFile) {
			f.FilePath = "/lib/Isaac Asimov/Second Foundation/Second Foundation - 005_copy1.mp3"
			f.TrackNumber = 99
		}},
		{"shared hash under another name", func(f *BookFile) {
			f.FilePath = "/lib/Isaac Asimov/Second Foundation/05.mp3"
			f.TrackNumber = 99
			f.FileHash = "hash-005"
		}},
		{"other name, same track number", func(f *BookFile) {
			f.FilePath = "/lib/Isaac Asimov/Second Foundation/05.mp3"
		}},
		{"other name, no track number", func(f *BookFile) {
			f.FilePath = "/lib/Isaac Asimov/Second Foundation/05.mp3"
			f.TrackNumber = 0
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := cdRipRows(7)
			twin := rows[4]
			twin.ID, twin.FileHash = "twin", "retagged"
			tc.edit(&twin)
			ids := countedIDs(append(rows, twin))
			assert.Len(t, ids, 21)
			assert.NotContains(t, ids, "twin")
		})
	}
}

// Two sizes under one original name is what a retagged older copy looks like,
// not a CD layout: the renamed same-size twin is still a copy there.
func TestSplitOwnFolderFiles_RetaggedCopiesAreNotACDRip(t *testing.T) {
	const dir = "/lib/Isaac Asimov/Second Foundation/"
	rows := []BookFile{
		{ID: "a", FilePath: dir + "Second Foundation - 1.mp3", OriginalFilename: "01.mp3", TrackNumber: 1, FileSize: 5000, Duration: Secs(600)},
		{ID: "b", FilePath: dir + "01 Second Foundation.mp3", OriginalFilename: "01.mp3", TrackNumber: 2, FileSize: 5000, Duration: Secs(600)},
		{ID: "c", FilePath: dir + "old 01.mp3", OriginalFilename: "01.mp3", TrackNumber: 3, FileSize: 5400, Duration: Secs(600)},
	}
	assert.Equal(t, []string{"a", "c"}, countedIDs(rows))
}
