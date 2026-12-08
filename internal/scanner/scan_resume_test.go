// file: internal/scanner/scan_resume_test.go
// version: 2.0.0
// guid: 8b2d4f61-0c7a-4e93-b5d8-6a1f3e9c7240
// last-edited: 2026-12-07

package scanner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var gothamFolders = []string{
	"/gotham/Batman Year One",
	"/gotham/Batman Year Two",
	"/gotham/Hush",
	"/gotham/Knightfall",
}

func TestOrderFoldersForResume_SortsAndDropsDuplicates(t *testing.T) {
	in := []string{"/b", "/a", "/c", "/a"}
	assert.Equal(t, []string{"/a", "/b", "/c"}, orderFoldersForResume(in))
	assert.Equal(t, []string{"/b", "/a", "/c", "/a"}, in, "the caller's list is not mutated")
}

func TestDoneCursor_SortsRightAfterItsFolder(t *testing.T) {
	c := doneCursor("/gotham/Batman Year One")
	assert.Greater(t, c, "/gotham/Batman Year One")
	assert.Less(t, c, "/gotham/Batman Year One/CD1", "a subfolder of the finished folder is not skipped")
	assert.Less(t, c, "/gotham/Batman Year Two")
}

func TestResolveResume_NoResumeIsUntouched(t *testing.T) {
	req := &ScanRequest{}
	assert.Same(t, req, resolveResume(req, logger.New("test")))
	withPath := &ScanRequest{ResumeFolderPath: "/gotham/Hush", ResumeItemOffset: 7}
	assert.Same(t, withPath, resolveResume(withPath, logger.New("test")))
}

// A checkpoint written by the index-based build carries an offset and no path
// (its resume_folder_idx no longer decodes). The offset cannot be placed, so it
// is dropped with a log line and the scan starts from the first folder.
func TestResolveResume_OffsetWithoutAPathIsDiscarded(t *testing.T) {
	legacy := &ScanRequest{ResumeItemOffset: 12000}
	rec := newInfoRecorder()
	got := resolveResume(legacy, rec)
	assert.Zero(t, got.ResumeItemOffset)
	assert.Equal(t, 12000, legacy.ResumeItemOffset, "the caller's request is not mutated")
	require.Len(t, rec.lines(), 1)
	assert.Contains(t, rec.lines()[0], "Discarding scan checkpoint")
}

func TestResumeSkipsAndOffset(t *testing.T) {
	req := &ScanRequest{ResumeFolderPath: "/gotham/Hush", ResumeItemOffset: 500}
	assert.True(t, resumeSkips(req, "/gotham/Batman Year Two"))
	assert.False(t, resumeSkips(req, "/gotham/Hush"))
	assert.False(t, resumeSkips(req, "/gotham/Knightfall"))
	assert.Equal(t, 500, resumeOffset(req, "/gotham/Hush"))
	assert.Zero(t, resumeOffset(req, "/gotham/Knightfall"))
	assert.False(t, resumeSkips(&ScanRequest{}, "/a"), "no cursor, nothing skipped")
}

// The production failure (2026-12-06): the folder list changed between runs
// (40,078 -> 39,217 -> 39,144 folders) and the index-based checkpoint was thrown
// away each time. A path cursor survives folders being added or removed on
// either side of it.
func TestResume_SurvivesTheListChangingAroundTheCursor(t *testing.T) {
	cursor := &ScanRequest{ResumeFolderPath: "/gotham/Hush", ResumeItemOffset: 40}
	changed := orderFoldersForResume([]string{
		"/gotham/Arkham",          // added before the cursor
		"/gotham/Batman Year Two", // Year One removed (organize moved it)
		"/gotham/Hush",            // in flight
		"/gotham/Knightfall",
		"/gotham/No Man's Land", // added after the cursor
	})
	var scanned []string
	for _, f := range changed {
		if !resumeSkips(cursor, f) {
			scanned = append(scanned, f)
		}
	}
	assert.Equal(t, []string{"/gotham/Hush", "/gotham/Knightfall", "/gotham/No Man's Land"}, scanned)
	assert.Equal(t, 40, resumeOffset(cursor, "/gotham/Hush"))

	// The folder in flight vanished: the scan continues at the next folder.
	gone := []string{"/gotham/Batman Year Two", "/gotham/Knightfall"}
	assert.False(t, resumeSkips(cursor, gone[1]))
	assert.True(t, resumeSkips(cursor, gone[0]))
}

func TestFolderCheckpointers_NameTheFolderByPath(t *testing.T) {
	var got []ScanCheckpoint
	cb := func(c ScanCheckpoint) { got = append(got, c) }
	cp := folderCheckpointer(cb, gothamFolders)
	done := folderDoneCheckpointer(cb, gothamFolders)
	require.NotNil(t, cp)
	require.NotNil(t, done)

	cp(2, 500)
	done(2)
	require.Len(t, got, 2)
	assert.Equal(t, ScanCheckpoint{FolderPath: "/gotham/Hush", ItemOffset: 500}, got[0])
	assert.Equal(t, ScanCheckpoint{FolderPath: doneCursor("/gotham/Hush")}, got[1])

	assert.Nil(t, folderCheckpointer(nil, gothamFolders), "no callback, no wrapper")
	assert.Nil(t, folderDoneCheckpointer(nil, gothamFolders))
}

// The two wire shapes are merged by JSON field name (resumeRestart merges the
// checkpoint blob into the params object); a name that differs resumes from
// zero without any error.
func TestLibraryScanCheckpoint_FieldNamesMatchParams(t *testing.T) {
	blob, err := json.Marshal(LibraryScanCheckpoint{ResumeFolderPath: "/gotham/Hush", ResumeItemOffset: 9})
	require.NoError(t, err)
	var p LibraryScanParams
	require.NoError(t, json.Unmarshal(blob, &p))
	assert.Equal(t, LibraryScanParams{ResumeFolderPath: "/gotham/Hush", ResumeItemOffset: 9}, p)
}

// Params merged from an index-based checkpoint still carry its keys; they
// decode to nothing rather than failing the run.
func TestLibraryScanParams_LegacyIndexKeysAreIgnored(t *testing.T) {
	var p LibraryScanParams
	require.NoError(t, json.Unmarshal([]byte(`{"resume_folder_idx":29676,"resume_item_offset":0,"resume_folders_fingerprint":"ab"}`), &p))
	assert.Empty(t, p.ResumeFolderPath)
	assert.Zero(t, p.ResumeItemOffset)
}

// scanWalkedFolders runs the real scan entry point over the given import-path
// folders and returns the folders the scan walked and the resume summary line
// (if any) saying how many finished folders it skipped.
func scanWalkedFolders(t *testing.T, folders []string, req *ScanRequest) (walked, skipped []string, rec *infoRecorder) {
	t.Helper()
	mockDB := &database.MockStore{
		GetAllImportPathsFunc: func() ([]database.ImportPath, error) {
			ips := make([]database.ImportPath, len(folders))
			for i, f := range folders {
				ips[i] = database.ImportPath{ID: i + 1, Path: f, Enabled: true}
			}
			return ips, nil
		},
		GetScanCacheMapFunc: func() (map[string]database.ScanCacheEntry, error) {
			return map[string]database.ScanCacheEntry{}, nil
		},
		GetDirtyBookFoldersContextFunc: func(context.Context) ([]string, error) { return nil, nil },
	}
	rec = newInfoRecorder()
	ss := NewScanService(mockDB)
	ss.cfg = newScopeFixture(t).source()
	require.NoError(t, ss.performScanInternal(context.Background(), "", req, rec))
	for _, l := range rec.lines() {
		if p, ok := strings.CutPrefix(l, "Scanning folder: "); ok {
			walked = append(walked, p)
		}
		if strings.HasPrefix(l, "Resuming: skipped ") {
			skipped = append(skipped, l)
		}
	}
	return walked, skipped, rec
}

func scanFolders(t *testing.T) []string {
	t.Helper()
	return orderFoldersForResume([]string{mkdir(t, t.TempDir(), "Batman Year One"), mkdir(t, t.TempDir(), "Hush"), mkdir(t, t.TempDir(), "Knightfall")})
}

// End to end: an offset without a folder path walks every folder.
func TestScan_LegacyOffsetCheckpointRescansEveryFolder(t *testing.T) {
	folders := scanFolders(t)

	walked, skipped, rec := scanWalkedFolders(t, folders, &ScanRequest{ResumeItemOffset: 40})

	assert.Equal(t, folders, walked, "every folder is scanned; log: %v", rec.lines())
	assert.Empty(t, skipped)
}

// A cursor at the second folder skips the first and walks the rest.
func TestScan_CursorSkipsFinishedFolders(t *testing.T) {
	folders := scanFolders(t)

	walked, skipped, _ := scanWalkedFolders(t, folders, &ScanRequest{ResumeFolderPath: folders[1]})

	assert.Equal(t, folders[1:], walked)
	require.Len(t, skipped, 1)
	assert.Contains(t, skipped[0], "skipped 1 finished folders")
}

// The checkpoint a real scan hands to Checkpoint resumes when fed back, and it
// still resumes after a folder before it disappeared and a new one appeared.
func TestScan_CheckpointRoundTripResumesAcrossAChangedList(t *testing.T) {
	folders := scanFolders(t)
	var cps []ScanCheckpoint
	scanWalkedFolders(t, folders, &ScanRequest{Checkpoint: func(c ScanCheckpoint) { cps = append(cps, c) }})
	require.NotEmpty(t, cps)

	// The checkpoint after the first folder finished.
	first := cps[0]
	require.Equal(t, doneCursor(folders[0]), first.FolderPath)
	walked, _, _ := scanWalkedFolders(t, folders, &ScanRequest{ResumeFolderPath: first.FolderPath, ResumeItemOffset: first.ItemOffset})
	assert.Equal(t, folders[1:], walked)

	// The list changed: the finished folder is gone and a new one exists.
	changed := orderFoldersForResume(append(append([]string(nil), folders[1:]...), mkdir(t, t.TempDir(), "No Man's Land")))
	walked, _, rec := scanWalkedFolders(t, changed, &ScanRequest{ResumeFolderPath: first.FolderPath})
	assert.False(t, anyContains(rec.lines(), "Discarding scan checkpoint"), "%v", rec.lines())
	for _, f := range folders[1:] {
		assert.Contains(t, walked, f, "an unfinished folder is still scanned after the list changed")
	}
}
