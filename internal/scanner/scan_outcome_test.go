// file: internal/scanner/scan_outcome_test.go
// guid: 10d08bf8-3746-415f-a5b6-93934938a464

package scanner

import (
	"context"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

// importAt runs a manual import of path below the import folder.
func (li *layoutImport) importAt(path string) ScanOutcome {
	li.t.Helper()
	var got *ScanOutcome
	path = filepath.Join(li.root, path)
	err := NewScanService(li.store).PerformScan(WithPersonalImport(context.Background()),
		&ScanRequest{FolderPath: &path, OnOutcome: func(o ScanOutcome) { got = &o }}, logger.New("test"))
	require.NoError(li.t, err)
	require.NotNil(li.t, got, "no outcome was reported")
	return *got
}

// A manual import of a larger tree finds each book in it, leaves the unfinished
// download out with its reason, and says so (issue #5917).
func TestImportOutcome_OfATree(t *testing.T) {
	li := newLayoutImport(t)
	li.add(
		layoutFile{path: "Mara Quill/Night Falls/01.mp3", title: "Chapter 1", artist: "Mara Quill", album: "Night Falls", track: "1", sec: 3000},
		layoutFile{path: "Mara Quill/Night Falls/02.mp3", title: "Chapter 2", artist: "Mara Quill", album: "Night Falls", track: "2", sec: 3000},
		layoutFile{path: "Mara Quill/Night Falls/03.mp3", title: "Chapter 3", artist: "Mara Quill", album: "Night Falls", track: "3", sec: 3000},
		layoutFile{path: "Tobin Marsh/The Copper Tide/tide.mp3", title: "The Copper Tide", artist: "Tobin Marsh", album: "The Copper Tide", sec: 9 * 3600},
		layoutFile{path: "Tobin Marsh/Still Coming/coming.mp3", title: "Still Coming", artist: "Tobin Marsh", album: "Still Coming", sec: 9 * 3600},
	)
	unfinished := filepath.Join(li.root, "Tobin Marsh/Still Coming/coming.mp3")
	SetUnfinishedDownloadsSource(func(context.Context, logger.Logger) ([]string, error) { return []string{unfinished}, nil })
	t.Cleanup(func() { SetUnfinishedDownloadsSource(nil) })

	first := li.importAt("")
	require.Equal(t, 2, first.Found)
	require.Equal(t, 2, first.Created)
	require.Zero(t, first.Known)
	var titles []string
	for _, b := range first.Books {
		require.NotEmpty(t, b.ID)
		titles = append(titles, b.Title)
	}
	require.Equal(t, []string{"Night Falls", "The Copper Tide"}, titles)
	require.Equal(t, 1, first.HeldFiles)
	require.Len(t, first.Held, 1)
	require.Equal(t, filepath.Dir(unfinished), first.Held[0].Folder)
	require.Equal(t, []database.HeldNote{{Kind: database.HeldDownloading, Files: []string{"coming.mp3"}, FileCount: 1}}, first.Held[0].Notes)

	// It is on the Review page too.
	listed, err := li.store.ListHeldImports(context.Background())
	require.NoError(t, err)
	require.Len(t, listed, 1)

	again := li.importAt("")
	require.Equal(t, 2, again.Found)
	require.Zero(t, again.Created)
	require.Equal(t, 2, again.Known)
	require.Empty(t, again.Books)
	require.Len(t, li.books(), 2)
}

func TestImportOutcome_OfOneFile(t *testing.T) {
	li := newLayoutImport(t)
	li.add(
		layoutFile{path: "loose/one.mp3", title: "Night Falls", artist: "Mara Quill", album: "Night Falls", sec: 9 * 3600},
		layoutFile{path: "loose/two.mp3", title: "The Copper Tide", artist: "Tobin Marsh", album: "The Copper Tide", sec: 9 * 3600},
	)
	got := li.importAt("loose/one.mp3")
	require.Equal(t, 1, got.Created)
	require.Len(t, li.books(), 1)
	b, err := li.store.GetBookByID(got.Books[0].ID)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(li.root, "loose/one.mp3"), b.FilePath)
	require.Equal(t, filepath.Join(li.root, "loose"), *b.SourceImportPath)

	// A second import of it adds nothing.
	require.Zero(t, li.importAt("loose/one.mp3").Created)
}
