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

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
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

// The walk resolves its root once and matches each directory it reaches against
// that resolved root plus the relative path. This is the leg that catches a
// walk made through a link when Deluge reports the real path: the spelled
// path of the directory matches nothing.
func TestCoversWalkedDir_UsesTheWalkRootResolvedOnce(t *testing.T) {
	base := evalBase(t)
	real := filepath.Join(base, "real-downloads")
	unfinished := filepath.Join(real, "Hush")
	finished := filepath.Join(real, "Knightfall")
	for _, d := range []string{unfinished, finished} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	link := filepath.Join(base, "link-to-downloads")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	set, _ := newUnfinishedSet([]string{unfinished}, nil)
	require.NotNil(t, set)

	// Deluge reports the real folder; the walk root is the link.
	assert.False(t, set.coversSpelled(filepath.Join(link, "Hush")),
		"precondition: the spelled path through the link matches nothing")
	assert.True(t, set.coversWalkedDir(filepath.Join(link, "Hush"), link, real),
		"the resolved root joined with the relative path names the unfinished folder")
	assert.True(t, set.coversWalkedDir(filepath.Join(link, "Hush", "CD2"), link, real))
	assert.False(t, set.coversWalkedDir(filepath.Join(link, "Knightfall"), link, real), "a finished sibling is not covered")
	assert.False(t, set.coversWalkedDir(link, link, real), "the root itself is the shared save path")
	// Without a resolved root, or for a path outside the walk root, it falls back
	// to resolving that path itself.
	assert.True(t, set.coversWalkedDir(filepath.Join(link, "Hush"), link, ""))
	assert.True(t, set.coversWalkedDir(filepath.Join(link, "Hush"), filepath.Join(base, "elsewhere"), real))
}

// End to end: a library root reached through a linked ANCESTOR (a mount
// point that is a link to the real volume), with Deluge reporting the real path.
func TestScanDirectoryParallel_WalkRootReachedThroughALinkedAncestor(t *testing.T) {
	base := evalBase(t)
	realParent := filepath.Join(base, "volume")
	unfinished := filepath.Join(realParent, "dl", "Hush")
	finished := filepath.Join(realParent, "dl", "Knightfall")
	for _, d := range []string{unfinished, finished} {
		touch(t, d, "01.mp3")
	}
	linkParent := filepath.Join(base, "mnt")
	if err := os.Symlink(realParent, linkParent); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{unfinished}, nil })
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	books, err := ScanDirectoryParallel(context.Background(), filepath.Join(linkParent, "dl"), 2, logger.New("test"))
	require.NoError(t, err)
	got := walked(books)
	assert.True(t, anyContains(got, "Knightfall"), "the finished torrent is scanned through the link: %v", got)
	assert.False(t, anyContains(got, "Hush"), "the unfinished torrent is skipped through the link: %v", got)
}
