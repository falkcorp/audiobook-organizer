// file: internal/scanner/joined_books_test.go
// guid: 26052fbf-ea25-424d-955b-ab79e3d88581

package scanner

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// libraryState is everything a scan must leave alone in a library that was put
// right by hand: which books exist and are in the trash, their names and
// version groups, and which file belongs to which book, in what order.
func (li *layoutImport) libraryState() map[string]any {
	li.t.Helper()
	all, err := li.store.GetAllBooksCore(0, 0)
	require.NoError(li.t, err)
	out := map[string]any{"books": li.books()}
	for _, b := range all {
		rows, err := li.store.GetBookFiles(b.ID)
		require.NoError(li.t, err)
		files := map[string]string{}
		for _, r := range rows {
			files[r.ID] = r.FilePath
		}
		full, err := li.store.GetBookByID(b.ID)
		require.NoError(li.t, err)
		group := ""
		if full.VersionGroupID != nil {
			group = *full.VersionGroupID
		}
		out[b.ID] = []any{full.Title, full.IsSoftDeleted(), full.MergedIntoBookID, group, full.IsPrimaryVersion, files}
	}
	return out
}

func (li *layoutImport) bookIDs() []string {
	li.t.Helper()
	all, err := li.store.GetAllBooksCore(0, 0)
	require.NoError(li.t, err)
	ids := make([]string, len(all))
	for i, b := range all {
		ids[i] = b.ID
	}
	return ids
}

// scanAsBefore scans with the rules of 2026-12-24 switched off, which is how
// the library's existing books were imported.
func (li *layoutImport) scanAsBefore(perFolder bool) {
	prev := disabledGroupingRules.Load()
	defer disabledGroupingRules.Store(prev)
	disabledGroupingRules.Store(prev | uint32(ruleDiscFolders|ruleNumberedAlbums|rulePartPair|ruleWholeCopy|ruleChapterFolders|ruleLoosePieces))
	li.scan(perFolder)
}

// TestRescan_LeavesRepairedBooksAlone: books that were joined, linked or kept
// apart by hand come through full scans exactly as they were, whatever the
// grouping rules say about their files.
func TestRescan_LeavesRepairedBooksAlone(t *testing.T) {
	named := func(dir string, names ...string) []layoutFile {
		var out []layoutFile
		for _, n := range names {
			out = append(out, layoutFile{path: filepath.Join(dir, n+".mp3"), title: n, artist: "Mara Quill", sec: 5000})
		}
		return out
	}
	artistOnly := func(_ int, f *layoutFile) { f.artist = "Mara Quill" }
	layouts := []struct {
		name  string
		files []layoutFile
	}{
		{"files with names of their own", named(tideDir, "Prologue", "The Harbour", "Epilogue")},
		{"files of two folders", append(named(tideDir, "Prologue", "The Harbour"), named("Mara Quill/Rest of it", "Salt", "Epilogue")...)},
		{"two parts", tideFiles("The Copper Tide Part %d.mp3", 2, 5*3600, artistOnly)},
		{"parts, an album each", tideFiles("The Copper Tide Part %d.mp3", 3, 5*3600, numberedAlbum("The Copper Tide Part %d"))},
		{"chapters, an album each", tideFiles("%02d.mp3", 5, 300, numberedAlbum("%02d - The Copper Tide"))},
		{"disc folders", append(disc(tideDir+"/CD 1", 3, albumTag("The Copper Tide")), disc(tideDir+"/CD 2", 3, albumTag("The Copper Tide"))...)},
		{"a folder per chapter", chapterFolders(4, 300, nil)},
		{"numbered novels", tideFiles("Saltglass %d.m4b", 3, 9*3600, numberedAlbum("Saltglass %d"))},
	}
	repairs := []struct {
		name string
		run  func(t *testing.T, li *layoutImport)
	}{
		{"kept apart", func(*testing.T, *layoutImport) {}},
		{"joined", func(t *testing.T, li *layoutImport) {
			ids := li.bookIDs()
			_, err := merge.NewService(li.store).CombineBooks(ids, ids[0], &merge.CombineOverride{Title: "A Name Given By Hand"})
			require.NoError(t, err)
		}},
		{"joined onto the last file's book", func(t *testing.T, li *layoutImport) {
			ids := li.bookIDs()
			_, err := merge.NewService(li.store).CombineBooks(ids, ids[len(ids)-1], nil)
			require.NoError(t, err)
		}},
		{"linked as versions", func(t *testing.T, li *layoutImport) {
			ids := li.bookIDs()
			_, err := merge.NewService(li.store).MergeBooks(ids, ids[0])
			require.NoError(t, err)
		}},
	}
	for _, l := range layouts {
		for _, r := range repairs {
			bothScans(t, l.name+"/"+r.name, func(t *testing.T, perFolder bool) {
				li := newLayoutImport(t)
				li.add(l.files...)
				li.scanAsBefore(perFolder)
				require.Greater(t, len(li.bookIDs()), 1)
				r.run(t, li)
				before := li.libraryState()
				for range 2 {
					li.scan(perFolder)
					require.Equal(t, before, li.libraryState())
				}
			})
		}
	}
}
