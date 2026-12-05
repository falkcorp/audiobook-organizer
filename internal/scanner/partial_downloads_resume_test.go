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

// The resume checkpoint is an index into the folder list, vouched for by a
// fingerprint of the folders up to it (ScanCheckpoint). A folder that is an
// unfinished torrent's content is skipped inside the loop, not removed from the
// list, so the index and the fingerprint keep describing the same folders.
//
// List here: [import path, torrent folder (unfinished), later folder]. Resuming
// at index 2 with the fingerprint of that list must scan the later folder; with
// the torrent folder removed from the list the list would have 2 entries and
// index 2 would run past the end (or, with the fingerprint recomputed over the
// shorter list, be discarded and restart from the first folder).
func TestPerformScan_ResumeIndexSurvivesAnUnfinishedFolderInTheList(t *testing.T) {
	st, root := installDirtyFoldersStore(t, "Hush", "Knightfall")
	unfinished, later := filepath.Join(root, "Hush"), filepath.Join(root, "Knightfall")
	touch(t, unfinished, "01.mp3")
	// The later folder holds no audio: the stub store implements only what a
	// scan of folders needs, and nothing here may reach book creation.
	require.NoError(t, os.MkdirAll(later, 0o755))
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{unfinished}, nil })
	ss := NewScanService(st)

	list := []string{root, unfinished, later}
	var mu sync.Mutex
	var checkpoints []ScanCheckpoint
	rec := newLevelRecorder()
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{
		ResumeFolderIdx:          2,
		ResumeFoldersFingerprint: fingerprintAt(folderPrefixFingerprints(list), 2),
		Checkpoint: func(c ScanCheckpoint) {
			mu.Lock()
			checkpoints = append(checkpoints, c)
			mu.Unlock()
		},
	}, rec))

	assert.False(t, anyContains(rec.infoLines(), "Discarding scan checkpoint"),
		"the fingerprint of the intact list must be accepted: %v", rec.infoLines())
	assert.True(t, anyContains(rec.infoLines(), "Scanning folder: "+later),
		"the folder at the resume index must be scanned; log: %v", rec.infoLines())
	assert.False(t, anyContains(rec.infoLines(), "Scanning folder: "+unfinished), "the unfinished torrent's folder is not walked")
	assert.True(t, anyContains(rec.infoLines(), "skipping folder 1/3"), "the list still has 3 entries: %v", rec.infoLines())
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, checkpoints)
	last := checkpoints[len(checkpoints)-1]
	assert.Equal(t, 3, last.FolderIdx, "the last folder finished at its own index")
	assert.Equal(t, fingerprintAt(folderPrefixFingerprints(list), 3), last.FoldersFingerprint)
}

// A skipped folder is recorded as completed, with the fingerprint of the
// unmodified list, and that checkpoint is accepted by a later resume: a restart
// after a deploy neither waits on the folder nor discards the position.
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
	list := []string{root, unfinished}
	want := ScanCheckpoint{FolderIdx: 2, FoldersFingerprint: fingerprintAt(folderPrefixFingerprints(list), 2)}
	assert.Contains(t, got, want, "folder index 1 (the torrent folder) is checkpointed as done: %v", got)
	assert.False(t, anyContains(rec.infoLines(), "Scanning folder: "+unfinished),
		"the torrent's folder is skipped before any walk of it starts: %v", rec.infoLines())

	// Feed that checkpoint back: it describes this run's list, so it is kept.
	rec2 := newLevelRecorder()
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{
		ResumeFolderIdx: want.FolderIdx, ResumeFoldersFingerprint: want.FoldersFingerprint,
	}, rec2))
	assert.False(t, anyContains(rec2.infoLines(), "Discarding scan checkpoint"), "%v", rec2.infoLines())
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
