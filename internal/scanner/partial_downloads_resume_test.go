// file: internal/scanner/partial_downloads_resume_test.go
// version: 1.0.0
// guid: 4a7d1e92-b603-4c85-9d2f-8e51c0a3f764
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dirtyFoldersStore is the startup-only stub with a list of folders flagged for
// rescan, which a scan appends after the import paths.
type dirtyFoldersStore struct {
	*slowWorksStore
	dirty []string
}

func (s *dirtyFoldersStore) GetDirtyBookFolders() ([]string, error) { return s.dirty, nil }
func (s *dirtyFoldersStore) GetDirtyBookFoldersContext(context.Context) ([]string, error) {
	return s.dirty, nil
}

// The resume checkpoint is an index into the folder list. A folder that is an
// unfinished torrent's content is skipped inside the loop, not removed from the
// list, so a resumed run's index still names the folder it was saved for.
//
// List here: [import path, torrent folder (unfinished), later folder]. Resuming
// at index 2 must scan the later folder; with the torrent folder removed from
// the list the list would have 2 entries and index 2 would run past the end.
func TestPerformScan_ResumeIndexSurvivesAnUnfinishedFolderInTheList(t *testing.T) {
	base := evalBase(t)
	unfinished := filepath.Join(base, "dl", "Hush")
	later := filepath.Join(base, "dl", "Knightfall")
	touch(t, unfinished, "01.mp3")
	// The later folder holds no audio: the stub store implements only what a
	// scan of folders needs, and nothing here may reach book creation.
	require.NoError(t, os.MkdirAll(later, 0o755))
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{unfinished}, nil })

	slow := installSlowWorksStore(t, 0)
	st := &dirtyFoldersStore{slowWorksStore: slow, dirty: []string{unfinished, later}}
	SetStore(st)
	ss := NewScanService(st)

	var mu sync.Mutex
	var checkpoints [][2]int
	rec := newLevelRecorder()
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{
		ResumeFolderIdx: 2,
		Checkpoint: func(folderIdx, itemOffset int) {
			mu.Lock()
			checkpoints = append(checkpoints, [2]int{folderIdx, itemOffset})
			mu.Unlock()
		},
	}, rec))

	assert.True(t, anyContains(rec.infoLines(), "Scanning folder: "+later),
		"the folder at the resume index must be scanned; log: %v", rec.infoLines())
	assert.False(t, anyContains(rec.infoLines(), "Scanning folder: "+unfinished), "the unfinished torrent's folder is not walked")
	assert.True(t, anyContains(rec.infoLines(), "skipping folder 1/3"), "the list still has 3 entries: %v", rec.infoLines())
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, checkpoints)
	assert.Equal(t, [2]int{3, 0}, checkpoints[len(checkpoints)-1], "the last folder finished at its own index")
}

// A skipped folder is recorded as completed, so a restart does not wait on it.
func TestPerformScan_SkippedFolderAdvancesTheCheckpoint(t *testing.T) {
	base := evalBase(t)
	unfinished := filepath.Join(base, "dl", "Hush")
	touch(t, unfinished, "01.mp3")
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{unfinished}, nil })
	slow := installSlowWorksStore(t, 0)
	st := &dirtyFoldersStore{slowWorksStore: slow, dirty: []string{unfinished}}
	SetStore(st)
	ss := NewScanService(st)

	var got [][2]int
	rec := newLevelRecorder()
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{
		Checkpoint: func(i, o int) { got = append(got, [2]int{i, o}) },
	}, rec))
	assert.Contains(t, got, [2]int{2, 0}, "folder index 1 (the torrent folder) is checkpointed as done: %v", got)
	assert.False(t, anyContains(rec.infoLines(), "Scanning folder: "+unfinished),
		"the torrent's folder is skipped before any walk of it starts: %v", rec.infoLines())
}
