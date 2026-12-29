// file: internal/scanner/organize_round_trip_test.go
// guid: 5458320d-57e0-4185-bb78-ad26993c1fc0

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// organizeAll runs the organize pass that follows a scan, over every book.
func (li *layoutImport) organizeAll() {
	li.t.Helper()
	require.NoError(li.t, organizer.NewService(li.store).PerformOrganize(context.Background(),
		&organizer.Request{BookIDs: li.bookIDs(), LockBooksAgainstScan: true, KeepPlacedBooks: true}, logger.New("test")))
}

// scanLibrary scans the library root the way a full scan does.
func (li *layoutImport) scanLibrary() {
	li.t.Helper()
	books, err := ScanDirectoryParallel(context.Background(), libroot.Dir(), 2, logger.New("test"))
	require.NoError(li.t, err)
	require.NoError(li.t, ProcessBooksParallel(context.Background(), books, 2, nil, logger.New("test")))
}

// requireSound checks what every import must leave behind, and returns the
// listed books (one per version group) with their files in play order.
func (li *layoutImport) requireSound() []layoutBook {
	li.t.Helper()
	all, err := li.store.GetAllBooksCore(0, 0)
	require.NoError(li.t, err)
	owner := map[string]string{}
	var listed []layoutBook
	for _, core := range all {
		b, err := li.store.GetBookByID(core.ID)
		require.NoError(li.t, err)
		if b.IsSoftDeleted() {
			continue
		}
		rows, err := li.store.GetBookFiles(b.ID)
		require.NoError(li.t, err)
		require.NotEmpty(li.t, rows, "%s has no file record", b.FilePath)
		database.SortBookFilesForPlay(rows)
		lb := layoutBook{Title: b.Title}
		places := map[[2]int]bool{}
		for _, r := range rows {
			fi, err := os.Stat(r.FilePath)
			require.NoError(li.t, err, "dead file record")
			require.True(li.t, fi.Mode().IsRegular(), "file record on a folder: %s", r.FilePath)
			require.Empty(li.t, owner[r.FilePath], "two books share %s", r.FilePath)
			owner[r.FilePath] = b.ID
			place := [2]int{r.DiscNumber, r.TrackNumber}
			require.False(li.t, len(rows) > 1 && (r.TrackNumber == 0 || places[place]), "%s: track %v is missing or used twice", r.FilePath, place)
			places[place] = true
			data, err := os.ReadFile(r.FilePath)
			require.NoError(li.t, err)
			_, src, _ := strings.Cut(string(data), "audio of ")
			src, _, _ = strings.Cut(src, "\x00")
			lb.Files = append(lb.Files, src)
		}
		if database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
			listed = append(listed, lb)
		}
	}
	return listed
}

// TestImportOrganizeRescan: import, organize and scan everything again. Each
// layout is listed once, whole, in order, and every file record names one real
// file of one book.
func TestImportOrganizeRescan(t *testing.T) {
	short := func(files []layoutFile) []layoutFile {
		for i := range files {
			files[i].artist = "Mara Quill"
		}
		return files
	}
	for _, c := range []struct {
		name  string
		files []layoutFile
		late  int          // how many of the files arrive after the first organize
		early []layoutFile // files that arrive after the first organize and play before others
		title string       // when it is not the book's own
	}{
		{name: "chapters", files: short(tideFiles("The Copper Tide - %02d.mp3", 6, 300, nil))},
		{name: "chapters tagged track 0", files: short(tideFiles("The Copper Tide - %02d.mp3", 6, 300, func(_ int, f *layoutFile) { f.album, f.track = "The Copper Tide", "0" }))},
		{name: "two parts", files: short(tideFiles("The Copper Tide Part %d.mp3", 2, 4000, nil))},
		{name: "an album per chapter", files: short(tideFiles("%02d.mp3", 6, 300, numberedAlbum("%02d - The Copper Tide")))},
		{name: "disc folders", files: append(disc(tideDir+"/CD 1", 3, albumTag("The Copper Tide")), disc(tideDir+"/CD 2", 3, albumTag("The Copper Tide"))...)},
		{name: "a folder per chapter", files: chapterFolders(6, 300, nil)},
		{name: "the last chapters come later", files: short(tideFiles("The Copper Tide - %02d.mp3", 6, 300, nil)), late: 2},
		{name: "the second part comes later", files: short(tideFiles("The Copper Tide Part %d.mp3", 2, 4000, nil)), late: 1, title: "The Copper Tide Part 1"}, // one part alone is titled by its file
		{name: "the second disc comes later", files: append(disc(tideDir+"/CD 1", 3, albumTag("The Copper Tide")), disc(tideDir+"/CD 2", 3, albumTag("The Copper Tide"))...), late: 3},
		{name: "the first disc comes later", early: disc(tideDir+"/CD 1", 3, albumTag("The Copper Tide")), files: disc(tideDir+"/CD 2", 3, albumTag("The Copper Tide"))},
		{name: "the first chapters come later", early: short(tideFiles("The Copper Tide - %02d.mp3", 6, 300, nil))[:2], files: short(tideFiles("The Copper Tide - %02d.mp3", 6, 300, nil))[2:]},
		{name: "chapters in the middle come later", early: short(tideFiles("The Copper Tide - %02d.mp3", 7, 300, nil))[3:4], files: slices.Delete(short(tideFiles("The Copper Tide - %02d.mp3", 7, 300, nil)), 3, 4)},
		{name: "the first part comes later", early: short(tideFiles("The Copper Tide Part %d.mp3", 2, 4000, nil))[:1], files: short(tideFiles("The Copper Tide Part %d.mp3", 2, 4000, nil))[1:], title: "The Copper Tide Part 2"}, // one part alone is titled by its file
		{name: "a longer first disc comes later", early: disc(tideDir+"/CD 1", 5, albumTag("The Copper Tide")), files: disc(tideDir+"/CD 2", 3, albumTag("The Copper Tide"))},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			root := filepath.Join(t.TempDir(), "library")
			require.NoError(t, os.MkdirAll(root, 0o755))
			libroot.SetForTest(t, root)
			strategy := config.Get().OrganizationStrategy
			t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = strategy }) })
			config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = "copy" })

			want := layoutBook{Title: "The Copper Tide"}
			if c.title != "" {
				want.Title = c.title
			}
			for _, f := range append(slices.Clone(c.early), c.files...) {
				want.Files = append(want.Files, f.path)
			}
			if len(c.early) > 0 {
				slices.SortFunc(want.Files, util.CompareNatural)
			}
			li.add(c.files[:len(c.files)-c.late]...)
			li.scan(perFolder)
			li.organizeAll()
			if c.late > 0 || len(c.early) > 0 {
				li.requireSound()
				li.add(c.files[len(c.files)-c.late:]...)
				li.add(c.early...)
				li.scan(perFolder)
				li.organizeAll()
			}
			for range 2 {
				require.Equal(t, []layoutBook{want}, li.requireSound())
				li.scan(perFolder)
				li.scanLibrary()
			}
			require.Equal(t, []layoutBook{want}, li.requireSound())
		})
	}
}

// TestScanLeavesHiddenOriginalAlone: the library copy of an import is trashed,
// as a duplicate is. Reading the import folder again must not bring the book
// back: neither its hidden original nor a new library copy is listed.
func TestScanLeavesHiddenOriginalAlone(t *testing.T) {
	bothScans(t, "library copy trashed", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		root := filepath.Join(t.TempDir(), "library")
		require.NoError(t, os.MkdirAll(root, 0o755))
		libroot.SetForTest(t, root)
		strategy := config.Get().OrganizationStrategy
		t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = strategy }) })
		config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = "copy" })

		files := tideFiles("The Copper Tide - %02d.mp3", 6, 300, nil)
		for i := range files {
			files[i].artist = "Mara Quill"
		}
		li.add(files...)
		li.scan(perFolder)
		li.organizeAll()
		require.Len(t, li.requireSound(), 1)

		trash, yes := 0, true
		for _, id := range li.bookIDs() {
			b, err := li.store.GetBookByID(id)
			require.NoError(t, err)
			if database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
				b.MarkedForDeletion = &yes
				_, err = li.store.UpdateBook(id, b)
				require.NoError(t, err)
				trash++
			}
		}
		require.Equal(t, 1, trash)
		before := len(li.bookIDs())

		li.scan(perFolder)
		li.organizeAll()
		require.Empty(t, li.requireSound(), "a trashed book is listed again")
		require.Len(t, li.bookIDs(), before, "a new library copy was made")

		// Nor does the library organize a person starts.
		require.NoError(t, organizer.NewService(li.store).PerformOrganize(context.Background(), &organizer.Request{}, logger.New("test")))
		require.Empty(t, li.requireSound(), "a trashed book is listed again")
		require.Len(t, li.bookIDs(), before, "a new library copy was made")
	})
}
