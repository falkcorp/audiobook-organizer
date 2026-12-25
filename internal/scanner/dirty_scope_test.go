// file: internal/scanner/dirty_scope_test.go
// guid: 0c9a4e6d-83b5-4f27-a1d8-52e7b9f3c614

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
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
	warns []string
}

func newInfoRecorder() *infoRecorder { return &infoRecorder{Logger: logger.New("test")} }

func (l *infoRecorder) Info(format string, args ...any) {
	l.mu.Lock()
	l.infos = append(l.infos, fmt.Sprintf(format, args...))
	l.mu.Unlock()
	l.Logger.Info(format, args...)
}

func (l *infoRecorder) Warn(format string, args ...any) {
	l.mu.Lock()
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
	l.mu.Unlock()
	l.Logger.Warn(format, args...)
}

func (l *infoRecorder) warnLines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warns...)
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
	roots.SeedForTest(t, []roots.ImportRoot{
		{ID: 1, Path: f.importPath, Enabled: true},
		{ID: 2, Path: f.disabledPath, Enabled: false},
	}...)
	ss := NewScanService(&database.MockStore{})
	ss.cfg = f.source()
	return ss
}

// source pins the library and iTunes roots without touching the global config.
func (f scopeFixture) source() config.Source {
	libroot.SetDirForTest(f.libraryRoot)
	return config.Fixed(&config.Config{
		ITunes: config.GuardPaths{MediaRoot: f.itunesRoot},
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
	inLibrary := mkdir(t, f.libraryRoot, "Alfred Pennyworth", "The Dark Knight Returns")
	inITunes := mkdir(t, f.itunesRoot, "Music", "The Long Halloween")
	inDownloads := mkdir(t, f.downloads, "Hush")
	inDisabled := mkdir(t, f.disabledPath, "Knightfall")
	// Shares a name prefix with the library root but is a sibling, not a child.
	sibling := mkdir(t, f.libraryRoot+" Old", "A Death in the Family")
	missing := filepath.Join(f.importPath, "No Mans Land") // never created

	dirty := []string{inImport, inLibrary, inITunes, inDownloads, inDisabled, sibling, missing}
	got := ss.mergeDirtyFolders(nil, dirty, rootOrigin(nil, nil, false), logger.New("test"))

	assert.Equal(t, []string{inImport, inLibrary, inITunes}, got,
		"in-scope folders are kept in order; missing book folders are skipped")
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
		got := ss.mergeDirtyFolders(nil, []string{escaping, outside}, rootOrigin(nil, nil, false), logger.New("test"))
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
	}, rootOrigin(nil, nil, false), logger.New("test"))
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
	got := ss.mergeDirtyFolders(nil, []string{filepath.Join(linkRoot, "Batman Beyond")}, rootOrigin(nil, nil, false), logger.New("test"))
	assert.Equal(t, []string{filepath.Join(linkRoot, "Batman Beyond")}, got)
	require.DirExists(t, inside)
}

func TestMergeDirtyFolders_DotDotCannotClimbOut(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)

	climb := filepath.Join(f.importPath, "Batman Year One", "..", "..", "Joker Downloads", "incomplete")
	got := ss.mergeDirtyFolders(nil, []string{climb}, rootOrigin(nil, nil, false), logger.New("test"))
	assert.Empty(t, got)
}

func TestMergeDirtyFolders_RelativeAndEmptyDropped(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	got := ss.mergeDirtyFolders(nil, []string{"", "Batman Year One", "./Batman Year One"}, rootOrigin(nil, nil, false), logger.New("test"))
	assert.Empty(t, got)
}

func TestMergeDirtyFolders_NoDuplicateOfAnAlreadyListedFolder(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	listed := mkdir(t, f.importPath, "Batman Year One")
	fresh := mkdir(t, f.importPath, "Batman Year Two")

	got := ss.mergeDirtyFolders([]string{f.importPath, listed}, []string{listed, fresh, fresh}, rootOrigin(nil, nil, false), logger.New("test"))
	assert.Equal(t, []string{f.importPath, listed, fresh}, got)
}

// An import path (or library root) of "/" would admit every absolute path, so
// it admits nothing: the folders under the real roots are still kept.
func TestMergeDirtyFolders_FilesystemRootAdmitsNothing(t *testing.T) {
	f := newScopeFixture(t)
	roots.SeedForTest(t, []roots.ImportRoot{{ID: 1, Path: string(filepath.Separator), Enabled: true}}...)
	ss := NewScanService(&database.MockStore{})
	libroot.SetForTest(t, f.libraryRoot)
	ss.cfg = config.Fixed(&config.Config{})
	inLibrary := mkdir(t, f.libraryRoot, "Hush")
	inDownloads := mkdir(t, f.downloads, "Bane")

	got := ss.mergeDirtyFolders(nil, []string{inLibrary, inDownloads}, rootOrigin(nil, nil, false), logger.New("test"))
	assert.Equal(t, []string{inLibrary}, got)
}

func TestMergeDirtyFolders_UnreadableImportPathsFailsNarrow(t *testing.T) {
	f := newScopeFixture(t)
	roots.InstallForTest(t).FailListForTest(fmt.Errorf("db unavailable"))
	ss := NewScanService(&database.MockStore{})
	ss.cfg = f.source()
	inImport := mkdir(t, f.importPath, "Batman Year One")
	inLibrary := mkdir(t, f.libraryRoot, "Hush")

	got := ss.mergeDirtyFolders(nil, []string{inImport, inLibrary}, rootOrigin(nil, nil, false), logger.New("test"))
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
	ss.mergeDirtyFolders(nil, dirty, rootOrigin(nil, nil, false), rec)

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
	ss.mergeDirtyFolders(nil, []string{keep}, rootOrigin(nil, nil, false), rec)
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

	roots.SeedForTest(t, []roots.ImportRoot{{ID: 1, Path: f.importPath, Enabled: true}}...)
	mockDB := &database.MockStore{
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

// The three drop reasons are told apart, because each has a different remedy:
// add an import path, find the symlink, or fix the mount.
func TestClassify_SeparatesTheThreeDropReasons(t *testing.T) {
	f := newScopeFixture(t)
	scope := newDirtyFolderScope([]string{f.importPath}, nil)

	inside := mkdir(t, f.importPath, "Batman Year One")
	assert.Equal(t, scopeIn, scope.classify(inside))
	assert.Equal(t, scopeNoRootMatch, scope.classify(filepath.Join(f.downloads, "Hush")))
	assert.Equal(t, scopeNoRootMatch, scope.classify(""))
	assert.Equal(t, scopeNoRootMatch, scope.classify("Batman Year One"), "a relative folder matches no root")

	escape := filepath.Join(f.importPath, "Venom Link")
	if err := os.Symlink(f.downloads, escape); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	assert.Equal(t, scopeOutsideRoot, scope.classify(filepath.Join(escape, "Bane")),
		"under the root as spelled, resolving outside it")

	a, b := filepath.Join(f.importPath, "Two-Face A"), filepath.Join(f.importPath, "Two-Face B")
	require.NoError(t, os.Symlink(b, a))
	require.NoError(t, os.Symlink(a, b))
	assert.Equal(t, scopeUnresolvable, scope.classify(filepath.Join(a, "Harvey Dent")),
		"a link cycle cannot be resolved and fails closed")
}

// The per-reason counts are what tells an operator whether to add an import
// path, hunt a symlink or fix a mount, so each count must reach the log line.
func TestMergeDirtyFolders_LogsACountPerDropReason(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)

	noRoot1 := mkdir(t, f.downloads, "Hush")
	noRoot2 := mkdir(t, f.downloads, "Bane")
	noRoot3 := mkdir(t, f.disabledPath, "Knightfall")
	escape := filepath.Join(f.importPath, "Venom Link")
	if err := os.Symlink(f.downloads, escape); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	outside := filepath.Join(escape, "Bane")
	a, b := filepath.Join(f.libraryRoot, "Two-Face A"), filepath.Join(f.libraryRoot, "Two-Face B")
	require.NoError(t, os.Symlink(b, a))
	require.NoError(t, os.Symlink(a, b))
	unresolvable1 := filepath.Join(a, "Harvey Dent")
	unresolvable2 := filepath.Join(b, "Two-Face")
	keep := mkdir(t, f.importPath, "Batman Year One")

	rec := newInfoRecorder()
	got := ss.mergeDirtyFolders(nil, []string{noRoot1, noRoot2, noRoot3, outside, unresolvable1, unresolvable2, keep}, rootOrigin(nil, nil, false), rec)
	assert.Equal(t, []string{keep}, got)

	var summary string
	for _, l := range rec.lines() {
		if strings.Contains(l, "Dirty-folder scope: dropped") {
			summary = l
		}
	}
	require.NotEmpty(t, summary, "log: %v", rec.lines())
	assert.Contains(t, summary, "dropped 6 of 7")
	assert.Contains(t, summary, "3 under no enabled import path, library root or iTunes root as spelled")
	assert.Contains(t, summary, "1 resolving outside the root they are under")
	assert.Contains(t, summary, "2 that could not be resolved")
}

func TestScanRoots_WarnsWhenITunesMediaRootIsNotAnAbsoluteLocalPath(t *testing.T) {
	f := newScopeFixture(t)
	for _, tc := range []struct {
		name, mediaRoot string
		wantWarn        bool
	}{
		{"url", "smb://wayne-tower.example/Media", true},
		{"relative", "Wayne Tower Media", true},
		{"windows spelling", `D:\Wayne Tower Media`, true},
		{"absolute", f.itunesRoot, false},
		{"unset", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ss := f.apply(t)
			libroot.SetForTest(t, f.libraryRoot)
			ss.cfg = config.Fixed(&config.Config{ITunes: config.GuardPaths{MediaRoot: tc.mediaRoot}})
			rec := newInfoRecorder()
			ss.mergeDirtyFolders(nil, nil, rootOrigin(nil, nil, false), rec)

			var warned bool
			for _, w := range rec.warnLines() {
				if strings.Contains(w, "itunes.media_root") {
					warned = true
				}
			}
			assert.Equal(t, tc.wantWarn, warned, "warns: %v", rec.warnLines())
		})
	}
}

// DirtyFolderInScope is what the force-rescan endpoint asks before it flags a
// book. It must answer from the same roots the scan uses.
func TestDirtyFolderInScope(t *testing.T) {
	f := newScopeFixture(t)
	ss := f.apply(t)
	for dir, want := range map[string]bool{
		mkdir(t, f.importPath, "Batman Year One"):     true,
		mkdir(t, f.libraryRoot, "Hush"):               true,
		mkdir(t, f.itunesRoot, "Music", "Knightfall"): true,
		mkdir(t, f.downloads, "Bane"):                 false,
		mkdir(t, f.disabledPath, "Year Two"):          false,
		"":                                            false,
	} {
		got, err := ss.DirtyFolderInScope(dir)
		require.NoError(t, err)
		assert.Equal(t, want, got, "DirtyFolderInScope(%q)", dir)
	}
}

// An unreadable import-path list must surface as an error: reporting it as
// "out of scope" would tell the user their book is outside every root when the
// truth is that nobody knows.
func TestDirtyFolderInScope_ImportPathReadErrorIsAnError(t *testing.T) {
	f := newScopeFixture(t)
	roots.InstallForTest(t).FailListForTest(fmt.Errorf("db unavailable"))
	ss := NewScanService(&database.MockStore{})
	ss.cfg = f.source()
	inImport := mkdir(t, f.importPath, "Batman Year One")

	ok, err := ss.DirtyFolderInScope(inImport)
	require.Error(t, err)
	assert.False(t, ok)
}

// The default Source is a config.Snapshot copy: a later write to the live
// config must not be visible through a snapshot already taken, and the service
// must not hand out the address of the global itself.
func TestConfig_LiveSnapshotIsACopyNotTheGlobal(t *testing.T) {
	ss := NewScanService(&database.MockStore{})
	got := ss.config()
	assert.NotSame(t, &config.AppConfig, got, "config() must not return the legacy global's address")
}

func TestRemovedDirtyBookFolderSkippedAcrossScans(t *testing.T) {
	f := newScopeFixture(t)
	roots.SeedForTest(t, roots.ImportRoot{ID: 1, Path: f.importPath, Enabled: true})
	db, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ss := NewScanService(db)
	ss.cfg = f.source()
	dir := mkdir(t, f.libraryRoot, "Removed")
	book, err := db.CreateBook(&database.Book{Title: "Removed", FilePath: filepath.Join(dir, "book.mp3")})
	require.NoError(t, err)
	require.NoError(t, db.MarkNeedsRescan(book.ID))
	require.NoError(t, os.Remove(dir))
	for range 2 {
		rec := newInfoRecorder()
		require.NoError(t, ss.performScanInternal(t.Context(), "", &ScanRequest{}, rec))
		assert.NotContains(t, strings.Join(rec.lines(), "\n"), dir)
		assert.Equal(t, int64(1), ss.SkippedDirtyFolders())
		assert.Equal(t, 1, strings.Count(strings.Join(rec.lines(), "\n"), "missing or empty book folders"))
		result, err := ss.PerformFastScan(t.Context(), &ScanRequest{}, rec)
		require.NoError(t, err)
		assert.Empty(t, result.RootUnreadable)
		assert.Equal(t, int64(1), ss.SkippedDirtyFolders())
		assert.NotContains(t, strings.Join(rec.warnLines(), "\n"), dir)
	}
	// A temporary outage must not lose the request to rescan.
	require.NoError(t, os.Mkdir(dir, 0755))
	rec := newInfoRecorder()
	require.NoError(t, ss.performScanInternal(t.Context(), "", &ScanRequest{}, rec))
	assert.Contains(t, rec.lines(), "Scanning folder: "+dir)
	assert.Zero(t, ss.SkippedDirtyFolders())
}

// TestScan_OneFolderStaysInThatFolder: a manual import or a folder scan names
// one folder. Books flagged needs_rescan elsewhere in the library must not join
// it, in either scan, and the post-scan hook is told the folder. On 2026-12-24
// an import of one folder took in 12,149 flagged ones.
func TestScan_OneFolderStaysInThatFolder(t *testing.T) {
	f := newScopeFixture(t)
	named := mkdir(t, f.importPath, "Batman Year One")
	flagged := []string{mkdir(t, f.importPath, "Hush"), mkdir(t, f.libraryRoot, "Knightfall")}
	db := &fastFixture{dirty: flagged}
	for _, dir := range append([]string{named}, flagged...) {
		path := filepath.Join(dir, "book.mp3")
		require.NoError(t, os.WriteFile(path, []byte("audio"), 0o600))
	}
	ss := f.apply(t)
	ss.db = db
	ss.cfg = config.Fixed(&config.Config{SupportedExtensions: []string{".mp3"}})
	got, err := ss.PerformFastScan(t.Context(), &ScanRequest{FolderPath: &named}, newInfoRecorder())
	require.NoError(t, err)
	assert.Equal(t, 1, got.TotalOnDisk, "only the named folder is walked")

	oldExts := config.Get().SupportedExtensions
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = oldExts }) })
	pebble, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	SetStore(pebble)
	t.Cleanup(func() { SetStore(nil) })
	for _, dir := range flagged {
		book, err := pebble.CreateBook(&database.Book{Title: filepath.Base(dir), FilePath: filepath.Join(dir, "book.mp3")})
		require.NoError(t, err)
		require.NoError(t, pebble.MarkNeedsRescan(book.ID))
	}
	scan := func(req *ScanRequest) (walked, organized, scopes []string) {
		ss := NewScanService(pebble)
		ss.cfg = f.source()
		ss.PostScanFn = func(_ context.Context, folder string) { scopes = append(scopes, folder) }
		ss.AutoOrganizeFn = func(_ context.Context, books []Book, _ logger.Logger) {
			for i := range books {
				organized = append(organized, books[i].FilePath)
			}
		}
		rec := newInfoRecorder()
		require.NoError(t, ss.PerformScan(t.Context(), req, rec))
		for _, l := range rec.lines() {
			if dir, ok := strings.CutPrefix(l, "Scanning folder: "); ok {
				walked = append(walked, dir)
			}
		}
		return walked, organized, scopes
	}
	walked, organized, scopes := scan(&ScanRequest{FolderPath: &named})
	assert.Equal(t, []string{named}, walked)
	assert.Equal(t, []string{filepath.Join(named, "book.mp3")}, organized, "only the named folder's book is handed to organize")
	assert.Equal(t, []string{named}, scopes)

	walked, organized, scopes = scan(&ScanRequest{})
	assert.Subset(t, walked, flagged, "a library scan still takes in the flagged folders")
	assert.Subset(t, organized, []string{filepath.Join(flagged[1], "book.mp3")})
	assert.Equal(t, []string{""}, scopes)
}
