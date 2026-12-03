// file: internal/scanner/dirty_scope_test.go
// version: 1.0.0
// guid: 0c9a4e6d-83b5-4f27-a1d8-52e7b9f3c614
// last-edited: 2026-12-02

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// infoRecorder keeps every Info line, so the drop summary can be asserted on
// instead of merely having been emitted.
type infoRecorder struct {
	logger.Logger
	mu    sync.Mutex
	infos []string
}

func newInfoRecorder() *infoRecorder { return &infoRecorder{Logger: logger.New("test")} }

func (l *infoRecorder) Info(format string, args ...any) {
	l.mu.Lock()
	l.infos = append(l.infos, fmt.Sprintf(format, args...))
	l.mu.Unlock()
	l.Logger.Info(format, args...)
}

func (l *infoRecorder) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.infos...)
}

// scopeFixture lays out the Batman-titled folders every case below uses:
// an enabled import path, a disabled one, the library root, the iTunes media
// root, and a download folder that is none of them.
type scopeFixture struct {
	importPath, disabledPath, libraryRoot, itunesRoot, downloads string
}

func newScopeFixture(t *testing.T) scopeFixture {
	t.Helper()
	// EvalSymlinks: t.TempDir sits under a symlink on darwin (/var ->
	// /private/var), and the resolved spelling is the one a root is held under.
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := scopeFixture{
		importPath:   filepath.Join(base, "Gotham Imports"),
		disabledPath: filepath.Join(base, "Arkham Imports"),
		libraryRoot:  filepath.Join(base, "Batcave Library"),
		itunesRoot:   filepath.Join(base, "Wayne Tower Media"),
		downloads:    filepath.Join(base, "Joker Downloads", "incomplete"),
	}
	for _, d := range []string{f.importPath, f.disabledPath, f.libraryRoot, f.itunesRoot, f.downloads} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	return f
}

func (f scopeFixture) apply(t *testing.T) *ScanService {
	t.Helper()
	ss := NewScanService(&database.MockStore{
		GetAllImportPathsFunc: func() ([]database.ImportPath, error) {
			return []database.ImportPath{
				{ID: 1, Path: f.importPath, Enabled: true},
				{ID: 2, Path: f.disabledPath, Enabled: false},
			}, nil
		},
	})
	ss.cfg = f.source()
	return ss
}

// source pins the library and iTunes roots without touching the global config.
func (f scopeFixture) source() config.Source {
	return config.Fixed(&config.Config{
		RootDir: f.libraryRoot,
		ITunes:  config.ITunesConfig{MediaRoot: f.itunesRoot},
	})
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	p := filepath.Join(parts...)
	require.NoError(t, os.MkdirAll(p, 0o755))
	return p
}

func TestMergeDirtyFolders_KeepsInScopeDropsTheRest(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)

	inImport := mkdir(t, f.importPath, "Batman Year One")
	inLibrary := mkdir(t, f.libraryRoot, "Frank Miller", "The Dark Knight Returns")
	inITunes := mkdir(t, f.itunesRoot, "Music", "The Long Halloween")
	inDownloads := mkdir(t, f.downloads, "Hush")
	inDisabled := mkdir(t, f.disabledPath, "Knightfall")
	// Shares a name prefix with the library root but is a sibling, not a child.
	sibling := mkdir(t, f.libraryRoot+" Old", "A Death in the Family")
	missing := filepath.Join(f.importPath, "No Mans Land") // never created

	dirty := []string{inImport, inLibrary, inITunes, inDownloads, inDisabled, sibling, missing}
	got := ss.mergeDirtyFolders(nil, dirty, logger.New("test"))

	assert.Equal(t, []string{inImport, inLibrary, inITunes, missing}, got,
		"in-scope folders are kept in order; a not-yet-existing one under a root is still in scope")
}

func TestMergeDirtyFolders_SymlinkEscapeDropped(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)

	outside := mkdir(t, f.downloads, "Bane")
	for _, root := range []string{f.importPath, f.libraryRoot} {
		link := filepath.Join(root, "Venom Link")
		if err := os.Symlink(f.downloads, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		// Lexically under the root, resolves into the download folder.
		escaping := filepath.Join(link, "Bane")
		require.DirExists(t, escaping)
		got := ss.mergeDirtyFolders(nil, []string{escaping, outside}, logger.New("test"))
		assert.Empty(t, got, "a link under %s that points outside it must be dropped", filepath.Base(root))
	}
}

// The lexical leg is not redundant with the resolved one. A folder spelled
// outside every root that merely resolves into one (a link in a download
// folder pointing at a library folder) is not "under" the root as the scan
// would walk and record it, and neither is a sibling whose name only extends a
// root's name.
func TestMergeDirtyFolders_SpelledOutsideButResolvesInsideDropped(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	target := mkdir(t, f.importPath, "Batman Year One")

	linkInDownloads := filepath.Join(f.downloads, "Batman Link")
	if err := os.Symlink(target, linkInDownloads); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// "<import path> Old" shares the import path's spelling as a string prefix.
	siblingLink := f.importPath + " Old"
	if err := os.Symlink(f.importPath, siblingLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	got := ss.mergeDirtyFolders(nil, []string{
		linkInDownloads,
		filepath.Join(siblingLink, "Batman Year One"),
	}, logger.New("test"))
	assert.Empty(t, got)
}

func TestMergeDirtyFolders_SymlinkedRootStillWorks(t *testing.T) {
	f := newScopeFixture(t)
	// The import path itself is a link to a real folder: both legs compare the
	// resolved root, so a folder reached through the link is in scope.
	realDir := mkdir(t, filepath.Dir(f.importPath), "Real Gotham")
	linkRoot := filepath.Join(filepath.Dir(f.importPath), "Linked Gotham")
	if err := os.Symlink(realDir, linkRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	f.importPath = linkRoot
	ss := f.apply(t)

	inside := mkdir(t, realDir, "Batman Beyond")
	got := ss.mergeDirtyFolders(nil, []string{filepath.Join(linkRoot, "Batman Beyond")}, logger.New("test"))
	assert.Equal(t, []string{filepath.Join(linkRoot, "Batman Beyond")}, got)
	require.DirExists(t, inside)
}

func TestMergeDirtyFolders_DotDotCannotClimbOut(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)

	climb := filepath.Join(f.importPath, "Batman Year One", "..", "..", "Joker Downloads", "incomplete")
	got := ss.mergeDirtyFolders(nil, []string{climb}, logger.New("test"))
	assert.Empty(t, got)
}

func TestMergeDirtyFolders_RelativeAndEmptyDropped(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	got := ss.mergeDirtyFolders(nil, []string{"", "Batman Year One", "./Batman Year One"}, logger.New("test"))
	assert.Empty(t, got)
}

func TestMergeDirtyFolders_NoDuplicateOfAnAlreadyListedFolder(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	listed := mkdir(t, f.importPath, "Batman Year One")
	fresh := mkdir(t, f.importPath, "Batman Year Two")

	got := ss.mergeDirtyFolders([]string{f.importPath, listed}, []string{listed, fresh, fresh}, logger.New("test"))
	assert.Equal(t, []string{f.importPath, listed, fresh}, got)
}

// An import path (or library root) of "/" would admit every absolute path, so
// it admits nothing: the folders under the real roots are still kept.
func TestMergeDirtyFolders_FilesystemRootAdmitsNothing(t *testing.T) {
	f := newScopeFixture(t)
	ss := NewScanService(&database.MockStore{
		GetAllImportPathsFunc: func() ([]database.ImportPath, error) {
			return []database.ImportPath{{ID: 1, Path: string(filepath.Separator), Enabled: true}}, nil
		},
	})
	ss.cfg = config.Fixed(&config.Config{RootDir: f.libraryRoot})
	inLibrary := mkdir(t, f.libraryRoot, "Hush")
	inDownloads := mkdir(t, f.downloads, "Bane")

	got := ss.mergeDirtyFolders(nil, []string{inLibrary, inDownloads}, logger.New("test"))
	assert.Equal(t, []string{inLibrary}, got)
}

func TestMergeDirtyFolders_UnreadableImportPathsFailsNarrow(t *testing.T) {
	f := newScopeFixture(t)
	ss := NewScanService(&database.MockStore{
		GetAllImportPathsFunc: func() ([]database.ImportPath, error) {
			return nil, fmt.Errorf("db unavailable")
		},
	})
	ss.cfg = f.source()
	inImport := mkdir(t, f.importPath, "Batman Year One")
	inLibrary := mkdir(t, f.libraryRoot, "Hush")

	got := ss.mergeDirtyFolders(nil, []string{inImport, inLibrary}, logger.New("test"))
	assert.Equal(t, []string{inLibrary}, got,
		"with the import paths unreadable only the library and iTunes roots admit folders")
}

func TestMergeDirtyFolders_LogsDropCountAndBoundedSample(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	keep := mkdir(t, f.importPath, "Batman Year One")
	dirty := []string{keep}
	for i := 0; i < dirtyScopeSampleSize+3; i++ {
		dirty = append(dirty, mkdir(t, f.downloads, fmt.Sprintf("Robin %d", i)))
	}

	rec := newInfoRecorder()
	ss.mergeDirtyFolders(nil, dirty, rec)

	var summary string
	for _, l := range rec.lines() {
		if strings.Contains(l, "Dirty-folder scope: dropped") {
			summary = l
		}
	}
	require.NotEmpty(t, summary, "the drop must be logged at Info; got %v", rec.lines())
	assert.Contains(t, summary, fmt.Sprintf("dropped %d of %d", dirtyScopeSampleSize+3, len(dirty)))
	assert.Equal(t, dirtyScopeSampleSize, strings.Count(summary, "Robin "),
		"the sample is bounded to %d folders", dirtyScopeSampleSize)
	assert.NotContains(t, summary, "Batman Year One", "a kept folder is not in the dropped sample")
}

func TestMergeDirtyFolders_NothingDroppedLogsNoDropLine(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	keep := mkdir(t, f.importPath, "Batman Year One")

	rec := newInfoRecorder()
	ss.mergeDirtyFolders(nil, []string{keep}, rec)
	for _, l := range rec.lines() {
		assert.NotContains(t, l, "dropped")
	}
}

// TestScan_DirtyFolderOutsideScopeIsNeverWalked drives the real scan entry
// point: a book flagged needs_rescan whose folder is a download folder must not
// become a folder the scan walks, while a dirty folder under an import path
// still does. A unit test of mergeDirtyFolders alone would stay green if the
// scan stopped calling it.
func TestScan_DirtyFolderOutsideScopeIsNeverWalked(t *testing.T) {
	f := newScopeFixture(t)
	inside := mkdir(t, f.importPath, "Batman Year One")
	outside := mkdir(t, f.downloads, "Hush")

	mockDB := &database.MockStore{
		GetAllImportPathsFunc: func() ([]database.ImportPath, error) {
			return []database.ImportPath{{ID: 1, Path: f.importPath, Enabled: true}}, nil
		},
		GetScanCacheMapFunc: func() (map[string]database.ScanCacheEntry, error) {
			return map[string]database.ScanCacheEntry{}, nil
		},
		GetDirtyBookFoldersContextFunc: func(context.Context) ([]string, error) {
			return []string{inside, outside}, nil
		},
	}
	rec := newInfoRecorder()
	ss := NewScanService(mockDB)
	ss.cfg = f.source()
	_ = ss.performScanInternal(context.Background(), "", &ScanRequest{}, rec)

	var walkedInside, walkedOutside bool
	for _, l := range rec.lines() {
		if !strings.HasPrefix(l, "Scanning folder: ") {
			continue
		}
		switch strings.TrimPrefix(l, "Scanning folder: ") {
		case inside:
			walkedInside = true
		case outside:
			walkedOutside = true
		}
	}
	assert.True(t, walkedInside, "a dirty folder under an enabled import path is still scanned; log: %v", rec.lines())
	assert.False(t, walkedOutside, "a dirty folder outside every root must not be scanned")
}
