// file: internal/scanner/replaced_trash_test.go
// guid: f7730d54-2a13-4ec1-a253-3f33945de670

package scanner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/stretchr/testify/require"
)

// lengths makes every probe answer by file name.
func lengths(t *testing.T, seconds map[string]int) {
	t.Helper()
	t.Cleanup(bookfileaudio.SetProbeForTesting(func(p string) (*mediainfo.MediaInfo, error) {
		return &mediainfo.MediaInfo{Duration: seconds[filepath.Base(p)], Codec: "MP3"}, nil
	}))
}

// trashedAt stores a trashed book with one row of 3,600 seconds and another size
// per file.
func (f trashedOwnerFixture) trashedAt(t *testing.T, path string, files ...string) string {
	t.Helper()
	hour := 3600
	at := time.Now().Add(-24 * time.Hour)
	b, err := f.store.CreateBook(&database.Book{Title: "Hush", FilePath: path, MarkedForDeletion: new(true), MarkedForDeletionAt: &at})
	require.NoError(t, err)
	for i, p := range files {
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: p, TrackNumber: i + 1, FileSize: 1, Duration: &hour}))
	}
	return b.ID
}

func TestScan_OtherAudioAtATrashedBooksPathIsImported(t *testing.T) {
	for name, stored := range map[string]func(p string) string{
		"stored at the file":   func(p string) string { return p },
		"stored at the folder": filepath.Dir,
		"stored elsewhere":     func(p string) string { return filepath.Join(filepath.Dir(p), "gone.mp3") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTrashedOwnerFixture(t)
			p := f.file(t, "Hush.mp3")
			id := f.trashedAt(t, stored(p), p)
			lengths(t, map[string]int{"Hush.mp3": 7200})

			f.run(t)

			b, err := f.store.GetBookByFilePath(p)
			require.NoError(t, err)
			require.NotNil(t, b, "the new file was not imported")
			require.NotEqual(t, id, b.ID)
			require.Nil(t, b.MarkedForDeletion)
			rows, err := f.store.GetBookFiles(b.ID)
			require.NoError(t, err)
			require.Len(t, rows, 1, "the new book cannot be played")
			require.Equal(t, p, rows[0].FilePath)
			require.False(t, rows[0].Missing)

			trashed, old := f.snapshot(t, id)
			require.True(t, database.IsInTrash(&trashed))
			require.NotEqual(t, p, trashed.FilePath)
			require.Len(t, old, 1)
			require.True(t, old[0].Missing, "a restore would play the new audio")
			require.NoFileExists(t, old[0].FilePath)
			require.Equal(t, 3600, *old[0].Duration)

			before := f.ids(t)
			f.run(t)
			require.ElementsMatch(t, before, f.ids(t), "the second scan made another book")
		})
	}
}

func TestScan_WhatMayBeTheTrashedAudioStaysThere(t *testing.T) {
	for name, tc := range map[string]struct {
		seconds map[string]int
		other   bool // the trashed book has a file elsewhere that is still there
		change  func(b *database.Book)
	}{
		"the same length, as after a tag write": {seconds: map[string]int{"Hush 1.mp3": 3600, "Hush 2.mp3": 3610}},
		"one of two files has the same length":  {seconds: map[string]int{"Hush 1.mp3": 7200, "Hush 2.mp3": 3600}},
		"a length that cannot be measured":      {seconds: map[string]int{"Hush 1.mp3": 7200}},
		"the book has another file on disk":     {seconds: map[string]int{"Hush 1.mp3": 7200, "Hush 2.mp3": 7200}, other: true},
		"the book was merged into another":      {seconds: map[string]int{"Hush 1.mp3": 7200, "Hush 2.mp3": 7200}, change: func(b *database.Book) { b.MergedIntoBookID = new("other") }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTrashedOwnerFixture(t)
			files := []string{f.file(t, "Hush 1.mp3"), f.file(t, "Hush 2.mp3")}
			if tc.other {
				elsewhere := filepath.Join(t.TempDir(), "Hush 3.mp3")
				require.NoError(t, os.WriteFile(elsewhere, []byte("x"), 0o600))
				files = append(files, elsewhere)
			}
			id := f.trashedAt(t, f.dir, files...)
			if tc.change != nil {
				_, err := f.store.ModifyBook(id, func(b *database.Book) error { tc.change(b); return nil })
				require.NoError(t, err)
			}
			lengths(t, tc.seconds)
			book, rows := f.snapshot(t, id)
			before := f.ids(t)

			skips := f.run(t)

			require.ElementsMatch(t, before, f.ids(t))
			gotBook, gotRows := f.snapshot(t, id)
			require.Equal(t, book, gotBook)
			require.Equal(t, rows, gotRows)
			require.Equal(t, 2, skips.left.ChangedHeld, "the files are not named for a person to look at")
		})
	}
}
