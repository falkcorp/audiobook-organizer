// file: internal/scanner/scan_resume_test.go
// version: 1.0.0
// guid: 8b2d4f61-0c7a-4e93-b5d8-6a1f3e9c7240
// last-edited: 2026-12-03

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
	"/gotham/Batman Year Three",
	"/gotham/Hush",
	"/gotham/Knightfall",
}

// resumeAt is a request that resumes in folders[idx] with the fingerprint a
// checkpoint taken against folders would carry.
func resumeAt(folders []string, idx, offset int) *ScanRequest {
	return &ScanRequest{
		ResumeFolderIdx:          idx,
		ResumeItemOffset:         offset,
		ResumeFoldersFingerprint: fingerprintAt(folderPrefixFingerprints(folders), idx),
	}
}

func TestResolveResume_NoResumeIsUntouched(t *testing.T) {
	req := &ScanRequest{}
	assert.Same(t, req, resolveResume(req, gothamFolders, logger.New("test")))
}

func TestResolveResume_MatchingCheckpointIsKept(t *testing.T) {
	for _, idx := range []int{0, 1, 3, len(gothamFolders) - 1, len(gothamFolders)} {
		req := resumeAt(gothamFolders, idx, 7)
		got := resolveResume(req, gothamFolders, logger.New("test"))
		assert.Same(t, req, got, "idx %d: a checkpoint taken against this very list must be honoured", idx)
	}
}

// The case this exists for. A checkpoint written by the build that scanned a
// list of thousands of folders carries an index and no fingerprint. Applied to
// the list the dirty-folder scope now builds it would skip every folder and the
// scan would still report success.
func TestResolveResume_OldIndexAgainstAShorterListRescansFromTheStart(t *testing.T) {
	shorter := gothamFolders[:2]
	legacy := &ScanRequest{ResumeFolderIdx: 4000, ResumeItemOffset: 120}

	rec := newInfoRecorder()
	got := resolveResume(legacy, shorter, rec)

	assert.Zero(t, got.ResumeFolderIdx)
	assert.Zero(t, got.ResumeItemOffset)
	assert.Empty(t, got.ResumeFoldersFingerprint)
	assert.Equal(t, 4000, legacy.ResumeFolderIdx, "the caller's request is not mutated")
	require.Len(t, rec.lines(), 1)
	assert.Contains(t, rec.lines()[0], "Discarding scan checkpoint")
}

// An index that is within the new list is no safer without a fingerprint: it
// may name a different folder than it did.
func TestResolveResume_LegacyCheckpointWithoutFingerprintIsDiscardedEvenInRange(t *testing.T) {
	for _, req := range []*ScanRequest{
		{ResumeFolderIdx: 2},
		{ResumeFolderIdx: 0, ResumeItemOffset: 500},
	} {
		rec := newInfoRecorder()
		got := resolveResume(req, gothamFolders, rec)
		assert.Zero(t, got.ResumeFolderIdx)
		assert.Zero(t, got.ResumeItemOffset)
		require.Len(t, rec.lines(), 1)
		assert.Contains(t, rec.lines()[0], "no folder-list fingerprint", "the log says why a position was thrown away")
	}
}

func TestResolveResume_DiscardsWhenTheFoldersBeforeThePositionChanged(t *testing.T) {
	req := resumeAt(gothamFolders, 3, 10)

	changed := append([]string(nil), gothamFolders...)
	changed[1] = "/gotham/Batman Beyond"
	assert.Zero(t, resolveResume(req, changed, logger.New("test")).ResumeFolderIdx, "a folder before the position was replaced")

	reordered := append([]string(nil), gothamFolders...)
	reordered[0], reordered[1] = reordered[1], reordered[0]
	assert.Zero(t, resolveResume(req, reordered, logger.New("test")).ResumeFolderIdx, "folders before the position were reordered")

	inserted := append([]string{"/gotham/Robin"}, gothamFolders...)
	assert.Zero(t, resolveResume(req, inserted, logger.New("test")).ResumeFolderIdx, "a folder was inserted ahead of the position, so the index points at another folder")

	inFlightGone := append(append([]string(nil), gothamFolders[:3]...), gothamFolders[4:]...)
	assert.Zero(t, resolveResume(req, inFlightGone, logger.New("test")).ResumeFolderIdx, "the folder in flight is no longer at that index")
}

// The tail of the list is dirty-book folders, which an interrupted run clears
// as it goes: a restart sees a shorter tail and must still resume. A digest of
// the whole list would throw away nearly every real checkpoint.
func TestResolveResume_ShrunkOrGrownTailStillResumes(t *testing.T) {
	req := resumeAt(gothamFolders, 1, 10)

	shrunk := gothamFolders[:2]
	assert.Same(t, req, resolveResume(req, shrunk, logger.New("test")))

	grown := append(append([]string(nil), gothamFolders...), "/gotham/Robin")
	assert.Same(t, req, resolveResume(req, grown, logger.New("test")))
}

func TestResolveResume_IndexPastTheListIsDiscarded(t *testing.T) {
	req := resumeAt(gothamFolders, len(gothamFolders), 0)
	got := resolveResume(req, gothamFolders[:2], logger.New("test"))
	assert.Zero(t, got.ResumeFolderIdx)
}

func TestFolderPrefixFingerprints_AreOrderedAndUnambiguous(t *testing.T) {
	a := folderPrefixFingerprints([]string{"ab", "c"})
	b := folderPrefixFingerprints([]string{"a", "bc"})
	assert.NotEqual(t, a[1], b[1], "path boundaries are part of the digest")
	assert.NotEqual(t, a[0], a[1])
	assert.Equal(t, a[0], folderPrefixFingerprints([]string{"ab", "z"})[0], "a digest covers only its own prefix")
	assert.Empty(t, fingerprintAt(nil, 0))
}

func TestFolderCheckpointer_CarriesTheFingerprintOfThePosition(t *testing.T) {
	var got []ScanCheckpoint
	cp := folderCheckpointer(func(c ScanCheckpoint) { got = append(got, c) }, gothamFolders)
	require.NotNil(t, cp)

	cp(2, 500)                // mid-folder
	cp(len(gothamFolders), 0) // the last folder just finished
	require.Len(t, got, 2)
	assert.Equal(t, 2, got[0].FolderIdx)
	assert.Equal(t, 500, got[0].ItemOffset)
	assert.Equal(t, fingerprintAt(folderPrefixFingerprints(gothamFolders), 2), got[0].FoldersFingerprint)
	assert.NotEmpty(t, got[1].FoldersFingerprint)
	assert.NotEqual(t, got[0].FoldersFingerprint, got[1].FoldersFingerprint)

	assert.Nil(t, folderCheckpointer(nil, gothamFolders), "no callback, no wrapper")
}

// The two wire shapes are merged by JSON field name (resumeRestart merges the
// checkpoint blob into the params object); a name that differs resumes from
// zero without any error.
func TestLibraryScanCheckpoint_FieldNamesMatchParams(t *testing.T) {
	blob, err := json.Marshal(LibraryScanCheckpoint{ResumeFolderIdx: 3, ResumeItemOffset: 9, ResumeFoldersFingerprint: "fp"})
	require.NoError(t, err)
	var p LibraryScanParams
	require.NoError(t, json.Unmarshal(blob, &p))
	assert.Equal(t, LibraryScanParams{ResumeFolderIdx: 3, ResumeItemOffset: 9, ResumeFoldersFingerprint: "fp"}, p)
}

// scanWalkedFolders runs the real scan entry point over the given import-path
// folders and returns the folders the scan walked and the ones it skipped as
// "already completed".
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
		if strings.HasPrefix(l, "Resuming: skipping folder") {
			skipped = append(skipped, l)
		}
	}
	return walked, skipped, rec
}

func scanFolders(t *testing.T) []string {
	t.Helper()
	return []string{mkdir(t, t.TempDir(), "Batman Year One"), mkdir(t, t.TempDir(), "Hush"), mkdir(t, t.TempDir(), "Knightfall")}
}

// End to end: an old-style position (an index, no fingerprint) against a list
// that is shorter than the index must walk every folder, not none.
func TestScan_OldIndexCheckpointRescansEveryFolder(t *testing.T) {
	folders := scanFolders(t)

	walked, skipped, rec := scanWalkedFolders(t, folders, &ScanRequest{ResumeFolderIdx: 8000, ResumeItemOffset: 40})

	assert.Equal(t, folders, walked, "every folder is scanned; log: %v", rec.lines())
	assert.Empty(t, skipped)
}

// A checkpoint taken against this very list still resumes: the discard is not
// a switch that turns resuming off.
func TestScan_MatchingCheckpointStillSkipsFinishedFolders(t *testing.T) {
	folders := scanFolders(t)

	walked, skipped, _ := scanWalkedFolders(t, folders, resumeAt(folders, 1, 0))

	assert.Equal(t, folders[1:], walked)
	assert.Len(t, skipped, 1)
}

// The fingerprint a real scan hands to Checkpoint is accepted when fed back.
func TestScan_CheckpointRoundTripResumes(t *testing.T) {
	folders := scanFolders(t)
	var cps []ScanCheckpoint
	scanWalkedFolders(t, folders, &ScanRequest{Checkpoint: func(c ScanCheckpoint) { cps = append(cps, c) }})
	require.NotEmpty(t, cps)

	// The checkpoint after the first folder finished.
	first := cps[0]
	require.Equal(t, 1, first.FolderIdx)
	walked, _, _ := scanWalkedFolders(t, folders, &ScanRequest{
		ResumeFolderIdx:          first.FolderIdx,
		ResumeItemOffset:         first.ItemOffset,
		ResumeFoldersFingerprint: first.FoldersFingerprint,
	})
	assert.Equal(t, folders[1:], walked)
}
