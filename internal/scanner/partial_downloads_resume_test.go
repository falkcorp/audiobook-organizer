// file: internal/scanner/partial_downloads_resume_test.go
// version: 2.0.0
// guid: 4a7d1e92-b603-4c85-9d2f-8e51c0a3f764
// last-edited: 2026-12-07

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

// A folder that is an unfinished torrent's content is skipped inside the loop
// and checkpointed as done. Resuming at a cursor past it scans the later folder
// and never walks the torrent folder.
//
// List here (sorted): [import path, torrent folder (unfinished), later folder].
func TestPerformScan_ResumeCursorPastAnUnfinishedFolder(t *testing.T) {
	st, root := installDirtyFoldersStore(t, "Hush", "Knightfall")
	unfinished, later := filepath.Join(root, "Hush"), filepath.Join(root, "Knightfall")
	touch(t, unfinished, "01.mp3")
	// The later folder holds no audio: the stub store implements only what a
	// scan of folders needs, and nothing here may reach book creation.
	require.NoError(t, os.MkdirAll(later, 0o755))
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{unfinished}, nil })
	ss := NewScanService(st)

	var mu sync.Mutex
	var checkpoints []ScanCheckpoint
	rec := newLevelRecorder()
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{
		ResumeFolderPath: later,
		Checkpoint: func(c ScanCheckpoint) {
			mu.Lock()
			checkpoints = append(checkpoints, c)
			mu.Unlock()
		},
	}, rec))

	assert.True(t, anyContains(rec.infoLines(), "Scanning folder: "+later),
		"the folder at the cursor must be scanned; log: %v", rec.infoLines())
	assert.False(t, anyContains(rec.infoLines(), "Scanning folder: "+unfinished), "the unfinished torrent's folder is not walked")
	assert.True(t, anyContains(rec.infoLines(), "skipped 2 finished folders"), "%v", rec.infoLines())
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, checkpoints)
	assert.Equal(t, ScanCheckpoint{FolderPath: doneCursor(later)}, checkpoints[len(checkpoints)-1], "the last folder finished")
}

// A skipped folder is recorded as completed, and that checkpoint is accepted by
// a later resume: a restart after a deploy neither waits on the folder nor
// discards the position.
func TestPerformScan_SkippedFolderAdvancesTheCheckpointAndItRoundTrips(t *testing.T) {
	st, root := installDirtyFoldersStore(t, "Hush")
	unfinished := filepath.Join(root, "Hush")
	touch(t, unfinished, "01.mp3")
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{unfinished}, nil })
	ss := NewScanService(st)

	var got []ScanCheckpoint
	rec := newLevelRecorder()
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{
		Checkpoint: func(c ScanCheckpoint) { got = append(got, c) },
	}, rec))
	want := ScanCheckpoint{FolderPath: doneCursor(unfinished)}
	assert.Contains(t, got, want, "the torrent folder is checkpointed as done: %v", got)
	assert.False(t, anyContains(rec.infoLines(), "Scanning folder: "+unfinished),
		"the torrent's folder is skipped before any walk of it starts: %v", rec.infoLines())

	// Feed that checkpoint back: it is kept, and everything up to it is skipped.
	rec2 := newLevelRecorder()
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{ResumeFolderPath: want.FolderPath}, rec2))
	assert.False(t, anyContains(rec2.infoLines(), "Discarding scan checkpoint"), "%v", rec2.infoLines())
	assert.False(t, anyContains(rec2.infoLines(), "Scanning folder: "), "every folder is already done: %v", rec2.infoLines())
}

// installDirtyFoldersStore installs the startup-only stub with an import path
// and dirty folders named under it (a dirty folder joins a scan only when it is
// under an import path), and returns the store and the import path.
func installDirtyFoldersStore(t *testing.T, dirtyNames ...string) (*dirtyFoldersStore, string) {
	t.Helper()
	slow := installSlowWorksStore(t, 0)
	root, err := filepath.EvalSymlinks(slow.importPath)
	require.NoError(t, err)
	slow.importPath = root
	var dirty []string
	for _, n := range dirtyNames {
		dirty = append(dirty, filepath.Join(root, n))
	}
	st := &dirtyFoldersStore{slowWorksStore: slow, dirty: dirty}
	SetStore(st)
	return st, root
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
