// file: internal/scanner/partial_downloads_guards_test.go
// guid: 7d2b94e1-0c36-4f58-a1e9-35b6c80d4f72

package scanner

import (
	"context"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ageAll sets every file under root to an old mtime, past the quiet window.
func ageAll(t *testing.T, root string) {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, old, old)
	}))
}

// A torrent content path that equals or contains a configured root would
// suppress the scan of the whole root, so it is refused. One strictly below a
// root (a torrent downloading into an import path) is the normal case and
// stays. Each row kills a different mutant: dropped equality, flipped
// direction, a bare string prefix instead of a path boundary.
func TestNewUnfinishedSet_RefusesRootsThatEqualOrContainAGuard(t *testing.T) {
	base := evalBase(t)
	importPath := filepath.Join(base, "newbooks")
	libRoot := filepath.Join(base, "library", "audiobooks")
	guards := []string{importPath, libRoot}

	tests := []struct {
		name    string
		entry   string
		refused bool
	}{
		{"equals an import path", importPath, true},
		{"parent of an import path", base, true},
		{"equals the library root", libRoot, true},
		{"parent of the library root", filepath.Join(base, "library"), true},
		{"strictly inside an import path is kept", filepath.Join(importPath, "Hush"), false},
		{"two levels inside an import path is kept", filepath.Join(importPath, "Hush", "CD1"), false},
		{"strictly inside the library root is kept", filepath.Join(libRoot, "Bane", "Knightfall"), false},
		{"string prefix of an import path, not a parent, is kept", filepath.Join(base, "new"), false},
		{"sibling sharing a name prefix is kept", filepath.Join(base, "newbooks2"), false},
		{"unrelated is kept", filepath.Join(base, "elsewhere", "Hush"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			set, refused := newUnfinishedSet([]string{tc.entry}, guards)
			if tc.refused {
				assert.Nil(t, set, "a root that equals or contains a guard must not enter the skip set")
				assert.Equal(t, []string{filepath.Clean(tc.entry)}, refused)
				return
			}
			require.NotNil(t, set)
			assert.Empty(t, refused)
			assert.True(t, set.covers(filepath.Join(tc.entry, "01.mp3")))
		})
	}
}

// One bad entry does not take the good ones with it.
func TestNewUnfinishedSet_RefusalIsPerEntry(t *testing.T) {
	base := evalBase(t)
	importPath := filepath.Join(base, "newbooks")
	good := filepath.Join(importPath, "Hush")
	set, refused := newUnfinishedSet([]string{base, good}, []string{importPath})
	require.NotNil(t, set)
	assert.Len(t, set.roots, 1)
	assert.Equal(t, []string{base}, refused)
	assert.True(t, set.covers(filepath.Join(good, "01.mp3")))
	assert.False(t, set.covers(filepath.Join(importPath, "Bane", "01.mp3")), "the import path itself stays scannable")
}

// A symbolic link cannot hide a root: the guard is compared as spelled and as
// resolved, on both sides.
func TestNewUnfinishedSet_GuardMatchSeesThroughSymbolicLinks(t *testing.T) {
	base := evalBase(t)
	realLib := filepath.Join(base, "real", "lib")
	require.NoError(t, os.MkdirAll(realLib, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(filepath.Join(base, "real"), link))

	// Guard spelled through the link, entry spelled really: contains only once resolved.
	set, refused := newUnfinishedSet([]string{filepath.Join(base, "real")}, []string{filepath.Join(link, "lib")})
	assert.Nil(t, set)
	assert.Len(t, refused, 1)

	// Entry spelled through the link, guard spelled really.
	set, refused = newUnfinishedSet([]string{link}, []string{realLib})
	assert.Nil(t, set)
	assert.Len(t, refused, 1)
}

func TestNewUnfinishedSet_IgnoresEmptyAndRelativeGuards(t *testing.T) {
	base := evalBase(t)
	entry := filepath.Join(base, "Hush")
	set, refused := newUnfinishedSet([]string{entry}, []string{"", "relative/root", "Hush"})
	require.NotNil(t, set, "an empty or relative guard has no place on disk and must not refuse anything")
	assert.Empty(t, refused)
}

// End to end through ensureFetched: a source that reports the library root as
// "unfinished content" (a hostile or broken torrent name) leaves the skip set
// empty, says so at Warn with a sanitized sample, and the walk still reads the
// whole root. Without the guard the walk skips the root and finds nothing.
func TestScanDirectoryParallel_AContentPathEqualToTheLibraryRootSuppressesNothing(t *testing.T) {
	l := newUnfinishedLayout(t)
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(l.root) })
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{l.root}, nil })

	rec := newLevelRecorder()
	books, err := ScanDirectoryParallel(context.Background(), l.root, 2, rec)
	require.NoError(t, err)
	got := walked(books)
	assert.True(t, under(got, l.unfinished), "the library root must still be scanned: %v", got)
	assert.True(t, under(got, l.finished), got)
	assert.True(t, anyContains(rec.warnLines(), "equal or contain a library, import or iTunes root"), rec.warnLines())
}

func TestScanDirectoryParallel_AContentPathAboveTheLibraryRootSuppressesNothing(t *testing.T) {
	l := newUnfinishedLayout(t)
	lib := filepath.Join(l.root, "Hush Returns")
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(lib) })
	installUnfinished(t, func(context.Context) ([]string, error) { return []string{l.root}, nil })

	books, err := ScanDirectoryParallel(context.Background(), lib, 2, logger.New("test"))
	require.NoError(t, err)
	assert.True(t, under(walked(books), lib), "a parent of the library root must not suppress it")
}

func TestEnsureFetched_GuardsAreLazyAndRunOnlyWhenThereIsSomethingToCheck(t *testing.T) {
	base := evalBase(t)
	var asked int
	guards := func() []string { asked++; return []string{base} }

	installUnfinished(t, func(context.Context) ([]string, error) { return nil, nil })
	d := &scanDeferrals{}
	d.ensureFetched(context.Background(), logger.New("test"), guards)
	assert.Zero(t, asked, "nothing is downloading, so no import-path lookup")

	installUnfinished(t, func(context.Context) ([]string, error) { return []string{filepath.Join(base, "Hush")}, nil })
	d = &scanDeferrals{}
	for i := 0; i < 3; i++ {
		d.ensureFetched(context.Background(), logger.New("test"), guards)
	}
	assert.Equal(t, 1, asked, "one lookup per run")
	require.NotNil(t, d.unfinished())
}

type importPathStub struct {
	paths []database.ImportPath
	err   error
}

func (s importPathStub) GetAllImportPaths() ([]database.ImportPath, error) { return s.paths, s.err }

func TestUnfinishedGuardRoots_CollectsLibraryImportAndITunesRoots(t *testing.T) {
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, "/lib/audiobooks")
		c.ITunes.MediaRoot = "/it/Media"
		c.ITunes.LibraryITLPath = "/it/ao/iTunes Library.itl"
		c.ITunes.Libraries.Original.XMLPath = "/it/orig/iTunes Music Library.xml"
	})
	stub := importPathStub{paths: []database.ImportPath{
		{Path: "/imp/newbooks", Enabled: true},
		{Path: "/imp/disabled", Enabled: false},
	}}
	got := unfinishedGuardRoots(stub, logger.New("test"))
	assert.Subset(t, got, []string{
		"/lib/audiobooks", "/it/Media", "/it/ao", "/it/orig", "/imp/newbooks", "/imp/disabled",
	})
}

// A failed import-path lookup is logged and the configured roots still apply.
func TestUnfinishedGuardRoots_ImportPathErrorKeepsConfiguredRoots(t *testing.T) {
	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest("/lib/audiobooks") })
	rec := newLevelRecorder()
	got := unfinishedGuardRoots(importPathStub{err: errors.New("store closed")}, rec)
	assert.Contains(t, got, "/lib/audiobooks")
	assert.True(t, anyContains(rec.warnLines(), "could not list import paths"), rec.warnLines())

	// A store that cannot list import paths at all is not an error.
	assert.Contains(t, unfinishedGuardRoots(nil, rec), "/lib/audiobooks")
}
