// file: internal/scanner/partial_downloads_test.go
// guid: 61b0d9e7-3c42-4a85-b7f1-d58e2a09c346

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// levelRecorder keeps every Info and Warn line so a summary can be asserted on
// rather than merely having been emitted.
type levelRecorder struct {
	logger.Logger
	mu    sync.Mutex
	infos []string
	warns []string
}

func newLevelRecorder() *levelRecorder { return &levelRecorder{Logger: logger.New("test")} }

func (l *levelRecorder) Info(format string, args ...any) {
	l.mu.Lock()
	l.infos = append(l.infos, fmt.Sprintf(format, args...))
	l.mu.Unlock()
	l.Logger.Info(format, args...)
}

func (l *levelRecorder) Warn(format string, args ...any) {
	l.mu.Lock()
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
	l.mu.Unlock()
	l.Logger.Warn(format, args...)
}

func (l *levelRecorder) infoLines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.infos...)
}

func (l *levelRecorder) warnLines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.warns...)
}

// installUnfinished sets the scanner's lookup of unfinished torrents for one
// test and restores "none" afterwards. calls counts how often it was asked.
func installUnfinished(t *testing.T, fn func(context.Context) ([]string, error)) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	SetUnfinishedDownloadsSource(func(ctx context.Context, _ logger.Logger) ([]string, error) {
		calls.Add(1)
		return fn(ctx)
	})
	t.Cleanup(func() { SetUnfinishedDownloadsSource(nil) })
	return &calls
}

// evalBase is a temp dir with its symlinks resolved (t.TempDir sits under
// /var -> /private/var on darwin, and a resolved spelling is what Deluge-style
// paths and the resolved leg of the match compare).
func evalBase(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return base
}

func touch(t *testing.T, parts ...string) string {
	t.Helper()
	p := filepath.Join(parts...)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte("audio-"+filepath.Base(p)), 0o644))
	return p
}

func TestUnfinishedSet_Matching(t *testing.T) {
	base := evalBase(t)
	folder := filepath.Join(base, "Hush")
	file := filepath.Join(base, "Batman Beyond.m4b")
	set, _ := newUnfinishedSet([]string{folder, file}, nil)
	require.NotNil(t, set)

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"the folder itself", folder, true},
		{"a file inside", filepath.Join(folder, "01.mp3"), true},
		{"a nested folder", filepath.Join(folder, "CD2", "02.mp3"), true},
		{"the single-file content path", file, true},
		// Component boundary: a prefix match would skip a FINISHED torrent that
		// merely shares the first letters of an unfinished one.
		{"a sibling sharing a name prefix", filepath.Join(base, "Hush Returns", "01.mp3"), false},
		{"a sibling file sharing a name prefix", filepath.Join(base, "Batman Beyond Returns.m4b"), false},
		{"the shared save path itself", base, false},
		{"an unrelated folder", filepath.Join(base, "Bane", "01.mp3"), false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, set.covers(tc.path))
		})
	}
	assert.False(t, (*unfinishedSet)(nil).covers(folder), "no set means nothing is covered")
}

// A link into a half-downloaded folder IS that half-downloaded content, whether
// the link is the walked path or the unfinished torrent's own path.
func TestUnfinishedSet_ResolvesSymbolicLinks(t *testing.T) {
	base := evalBase(t)
	real := filepath.Join(base, "Joker Downloads", "Hush")
	require.NoError(t, os.MkdirAll(real, 0o755))
	link := filepath.Join(base, "Gotham Imports", "Hush Link")
	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Deluge reports the real folder; the walk arrives through the link.
	set, _ := newUnfinishedSet([]string{real}, nil)
	require.NotNil(t, set)
	assert.True(t, set.covers(filepath.Join(link, "01.mp3")), "a file reached through a link into the unfinished folder")
	assert.True(t, set.covers(link))

	// And the other way round: Deluge reports the link spelling.
	bySpelling, _ := newUnfinishedSet([]string{link}, nil)
	require.NotNil(t, bySpelling)
	assert.True(t, bySpelling.covers(filepath.Join(real, "01.mp3")), "the real path of a folder Deluge reports by a link")
}

func TestUnfinishedSet_IgnoresEntriesThatWouldMatchTooMuch(t *testing.T) {
	none, _ := newUnfinishedSet(nil, nil)
	assert.Nil(t, none)
	none, _ = newUnfinishedSet([]string{"", "relative/Hush", string(filepath.Separator)}, nil)
	assert.Nil(t, none, "empty, relative and filesystem-root entries are not content paths")
	base := evalBase(t)
	set, _ := newUnfinishedSet([]string{"relative/Hush", filepath.Join(base, "Hush"), filepath.Join(base, "Hush")}, nil)
	require.NotNil(t, set)
	assert.Len(t, set.roots, 1, "the relative entry is dropped and the duplicate folded")
}

// FAIL OPEN: a download client that does not answer must not stop a scan, and
// the log must say that files are NOT being skipped on this account.
func TestEnsureFetched_FailsOpenAndSaysSo(t *testing.T) {
	installUnfinished(t, func(context.Context) ([]string, error) {
		return nil, errors.New("deluge: connection refused")
	})
	rec := newLevelRecorder()
	d := &scanDeferrals{}
	d.ensureFetched(context.Background(), rec, nil)

	assert.Nil(t, d.unfinished(), "an unreachable client leaves nothing to skip")
	assert.False(t, d.unfinished().covers("/anywhere/01.mp3"))
	warns := rec.warnLines()
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "NOT being skipped")
	assert.Contains(t, warns[0], "connection refused")
}

func TestEnsureFetched_NoSourceIsSilentAndFetchesNothing(t *testing.T) {
	SetUnfinishedDownloadsSource(nil)
	rec := newLevelRecorder()
	d := &scanDeferrals{}
	d.ensureFetched(context.Background(), rec, nil)
	assert.Nil(t, d.unfinished())
	assert.Empty(t, rec.warnLines(), "no download client configured is a configuration, not a fault")
}

// The torrent list is one network round trip per RUN, however many folders or
// worker goroutines ask: it must never become N sequential Deluge calls.
func TestEnsureFetched_AsksOncePerRunEvenFromManyWorkers(t *testing.T) {
	base := evalBase(t)
	calls := installUnfinished(t, func(context.Context) ([]string, error) {
		return []string{filepath.Join(base, "Hush")}, nil
	})
	d := &scanDeferrals{}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.ensureFetched(context.Background(), logger.New("test"), nil)
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, calls.Load())
	require.NotNil(t, d.unfinished())
	assert.True(t, d.unfinished().covers(filepath.Join(base, "Hush", "01.mp3")))
}

func TestWithScanDeferrals_SharesOneTallyAcrossNestedCalls(t *testing.T) {
	ctx, outer, own := withScanDeferrals(context.Background())
	require.True(t, own)
	ctx2, inner, ownInner := withScanDeferrals(ctx)
	assert.False(t, ownInner, "an inner call must not report its own summary")
	assert.Same(t, outer, inner)
	assert.Equal(t, ctx, ctx2)
}

// unfinishedLayout is a scan root holding the shapes that matter:
//
//	Batman Year One/     a finished multi-file torrent
//	Hush/                an UNFINISHED multi-file torrent (its content path)
//	Hush Returns/        a finished torrent whose name starts like Hush
//	Solo Unfinished.m4b  an unfinished single-file torrent
//	Solo Finished.m4b    a finished single-file torrent in the same save path
type unfinishedLayout struct {
	root                                                   string
	finished, unfinished, lookalike, soloUnfin, soloFinish string
}

func newUnfinishedLayout(t *testing.T) unfinishedLayout {
	t.Helper()
	root := evalBase(t)
	l := unfinishedLayout{
		root:       root,
		finished:   filepath.Join(root, "Batman Year One"),
		unfinished: filepath.Join(root, "Hush"),
		lookalike:  filepath.Join(root, "Hush Returns"),
		soloUnfin:  filepath.Join(root, "Solo Unfinished.m4b"),
		soloFinish: filepath.Join(root, "Solo Finished.m4b"),
	}
	for _, n := range []string{"01.mp3", "02.mp3"} {
		touch(t, l.finished, n)
		touch(t, l.unfinished, n)
		touch(t, l.lookalike, n)
	}
	touch(t, l.soloUnfin)
	touch(t, l.soloFinish)

	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3", ".m4b"} })
	return l
}

func (l unfinishedLayout) paths() []string { return []string{l.unfinished, l.soloUnfin} }

// walked returns every audio path the walk produced, flattened.
func walked(books []Book) []string {
	var out []string
	for _, b := range books {
		out = append(out, b.FilePath)
		out = append(out, b.SegmentFiles...)
	}
	return out
}

func under(paths []string, root string) bool {
	for _, p := range paths {
		if p == root || strings.HasPrefix(p, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func TestScanDirectoryParallel_SkipsFilesOfUnfinishedTorrents(t *testing.T) {
	l := newUnfinishedLayout(t)
	installUnfinished(t, func(context.Context) ([]string, error) { return l.paths(), nil })

	rec := newLevelRecorder()
	books, err := ScanDirectoryParallel(context.Background(), l.root, 2, rec)
	require.NoError(t, err)
	got := walked(books)

	assert.False(t, under(got, l.unfinished), "the unfinished multi-file torrent was walked: %v", got)
	assert.False(t, under(got, l.soloUnfin), "the unfinished single-file torrent was read: %v", got)
	assert.True(t, under(got, l.finished), "a finished torrent in the same save path must still be scanned: %v", got)
	assert.True(t, under(got, l.soloFinish), "a finished single file beside an unfinished one must still be scanned: %v", got)
	assert.True(t, under(got, l.lookalike), "a finished torrent whose name merely starts like an unfinished one must still be scanned: %v", got)

	// A direct walk (the folder watcher, library.import) reports its own summary.
	require.True(t, anyContains(rec.infoLines(), "belong to Deluge torrents still below 100%"),
		"the skip must be logged: %v", rec.infoLines())
}

// FAIL OPEN, end to end: with the download client unreachable the walk reads
// every file that has been quiet for a while, as it did before this check
// existed (the files here are aged past the quiet window; see
// partial_downloads_degraded_test.go for the ones that are not).
func TestScanDirectoryParallel_FailsOpenWhenDelugeUnreachable(t *testing.T) {
	l := newUnfinishedLayout(t)
	ageAll(t, l.root)
	installUnfinished(t, func(context.Context) ([]string, error) { return nil, errors.New("deluge: timeout") })

	rec := newLevelRecorder()
	books, err := ScanDirectoryParallel(context.Background(), l.root, 2, rec)
	require.NoError(t, err)
	got := walked(books)

	assert.True(t, under(got, l.unfinished), "fail open: the walk reads everything when Deluge cannot be asked: %v", got)
	assert.True(t, under(got, l.soloUnfin), got)
	assert.True(t, anyContains(rec.warnLines(), "NOT being skipped"), "the warning names the consequence: %v", rec.warnLines())
}

func TestScanDirectoryParallel_NoSourceWalksEverything(t *testing.T) {
	l := newUnfinishedLayout(t)
	SetUnfinishedDownloadsSource(nil)
	books, err := ScanDirectoryParallel(context.Background(), l.root, 2, logger.New("test"))
	require.NoError(t, err)
	got := walked(books)
	assert.True(t, under(got, l.unfinished), got)
	assert.True(t, under(got, l.soloUnfin), got)
}

// A scan run asks once even though it walks several folders, and the walk does
// not ask again when the run already did.
func TestScanDirectoryParallel_UsesTheRunsOneFetch(t *testing.T) {
	l := newUnfinishedLayout(t)
	calls := installUnfinished(t, func(context.Context) ([]string, error) { return l.paths(), nil })

	ctx, d, _ := withScanDeferrals(context.Background())
	d.ensureFetched(ctx, logger.New("test"), nil)
	for i := 0; i < 3; i++ {
		_, err := ScanDirectoryParallel(ctx, l.root, 2, logger.New("test"))
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, calls.Load(), "three walks of one run must share one torrent-list fetch")
	// Each walk skips the unfinished folder and the unfinished single file.
	assert.EqualValues(t, 3, d.partialFolders.Load(), "the run's one tally accumulates across its walks")
	assert.EqualValues(t, 3, d.partialFiles.Load())
}

func TestSkipFolder_ByContentPathNeverBySharedSavePath(t *testing.T) {
	l := newUnfinishedLayout(t)
	installUnfinished(t, func(context.Context) ([]string, error) { return l.paths(), nil })
	d := &scanDeferrals{}
	d.ensureFetched(context.Background(), logger.New("test"), nil)

	assert.False(t, d.skipFolder(l.finished))
	assert.True(t, d.skipFolder(l.unfinished))
	assert.False(t, d.skipFolder(l.lookalike), "a name that merely starts alike is a different torrent")
	assert.True(t, d.skipFolder(filepath.Join(l.unfinished, "CD2")))
	assert.False(t, d.skipFolder(l.root), "the shared save path stays")
	assert.EqualValues(t, 2, d.partialFolders.Load())
	assert.False(t, (&scanDeferrals{}).skipFolder(l.unfinished), "no set, no skip")
}

// Through the real scan: a folder that is an unfinished torrent's content is not
// walked, and the run says why.
func TestPerformScan_NeverWalksTheFolderOfAnUnfinishedTorrent(t *testing.T) {
	l := newUnfinishedLayout(t)
	installUnfinished(t, func(context.Context) ([]string, error) { return l.paths(), nil })

	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	t.Cleanup(func() { SetStore(nil) })

	rec := newLevelRecorder()
	ss := NewScanService(store)
	folder := l.unfinished
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{FolderPath: &folder}, rec))

	assert.False(t, anyContains(rec.infoLines(), "Scanning folder: "+l.unfinished),
		"the unfinished torrent's folder was walked; log: %v", rec.infoLines())
	assert.True(t, anyContains(rec.infoLines(), "folder(s) that belong to Deluge torrents still below 100%"),
		"the run's summary names what it left: %v", rec.infoLines())
	books, err := store.GetAllBooksCore(100, 0)
	require.NoError(t, err)
	assert.Empty(t, books, "nothing from an unfinished torrent becomes a book")
}

func TestPerformScan_ScansTheFolderOfAFinishedTorrent(t *testing.T) {
	l := newUnfinishedLayout(t)
	installUnfinished(t, func(context.Context) ([]string, error) { return l.paths(), nil })

	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	SetStore(store)
	t.Cleanup(func() { SetStore(nil) })

	rec := newLevelRecorder()
	ss := NewScanService(store)
	folder := l.lookalike
	require.NoError(t, ss.PerformScan(context.Background(), &ScanRequest{FolderPath: &folder}, rec))
	assert.True(t, anyContains(rec.infoLines(), "Scanning folder: "+l.lookalike),
		"a finished torrent sharing a name prefix with an unfinished one is still scanned; log: %v", rec.infoLines())
}

// readableAndUnreadable lays out one real tiny MP3 (its tags read) and one file
// of placeholder bytes (neither its tags nor its audio read), both new to the
// store.
func readableAndUnreadable(t *testing.T) (good, bad string) {
	t.Helper()
	dir := t.TempDir()
	good = writeReadableSegments(t, dir, "Batman Year One.mp3")[0]
	bad = touch(t, dir, "Half Downloaded.mp3")
	return good, bad
}

func withProcessBooksStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	store, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	// Until the in-memory copy is loaded the store cannot say which files have
	// a book, and the missing-audio check then leaves the file alone.
	store.WaitForWarmup()
	origStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	SetStore(store)
	t.Cleanup(func() { database.SetGlobalStore(origStore); SetStore(nil) })

	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3", ".m4b"} })
	return store
}

// stubSaver replaces saveBook with one that records paths and gives each book
// its one book_file row (the scan cache is keyed on book_file rows).
func stubSaver(t *testing.T, store *database.PebbleStore) *[]string {
	t.Helper()
	var mu sync.Mutex
	var saved []string
	old := saveBook
	t.Cleanup(func() { saveBook = old })
	saveBook = func(_ context.Context, book *Book) (*ownershipSkip, error) {
		mu.Lock()
		saved = append(saved, book.FilePath)
		mu.Unlock()
		if existing, err := store.GetBookByFilePath(book.FilePath); err == nil && existing != nil {
			return nil, nil
		}
		created, err := store.CreateBook(&database.Book{FilePath: book.FilePath, Title: book.Title})
		if err != nil {
			return nil, err
		}
		return nil, store.CreateBookFile(&database.BookFile{
			BookID: created.ID, FilePath: created.FilePath, TrackNumber: 1,
		})
	}
	return &saved
}

// (b): a NEW single file whose tags and audio both fail to read gets no book.
// The twin is a readable file in the same call: it must be saved and stamped, so
// the assertions about the unreadable one cannot pass because the harness saved
// nothing at all.
func TestProcessBooksParallel_DefersANewFileWhoseTagsAndAudioDoNotRead(t *testing.T) {
	tooltest.RequireAll(t, "ffprobe")
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	good, bad := readableAndUnreadable(t)

	ctx, deferrals, _ := withScanDeferrals(context.Background())
	books := []Book{
		{FilePath: good, Format: ".mp3"},
		{FilePath: bad, Format: ".mp3"},
	}
	// Not an error: an unreadable new file is "come back later", and must never
	// abort the scan that found it.
	require.NoError(t, ProcessBooksParallel(ctx, books, 2, nil, nil))

	assert.Equal(t, []string{good}, *saved, "only the readable file becomes a book")
	assert.EqualValues(t, 1, deferrals.unreadable.Load(), "the refusal is counted")
	assert.Len(t, deferrals.unreadableSamples, 1)

	cache, err := store.GetScanCacheMap()
	require.NoError(t, err)
	_, goodStamped := cache[good]
	require.Truef(t, goodStamped, "the readable twin was not stamped, so this query cannot see a stamp at all: %v", cache)
	_, badStamped := cache[bad]
	assert.False(t, badStamped, "a deferred file must have NO scan-cache entry, or the next scan would skip it and it would never be retried")

	got, err := store.GetBookByFilePath(bad)
	require.NoError(t, err)
	assert.Nil(t, got, "no book row for the deferred file")
}

func TestProcessBooksParallel_DeferredFileIsRetriedAndSummaryNamesIt(t *testing.T) {
	tooltest.RequireAll(t, "ffprobe")
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	_, bad := readableAndUnreadable(t)

	rec := newLevelRecorder()
	require.NoError(t, ProcessBooksParallel(context.Background(), []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, rec))
	assert.Empty(t, *saved)
	assert.True(t, anyContains(rec.warnLines(), "Deferred 1 new file(s) whose tags and audio could not be read"),
		"a direct caller reports the run summary: %v", rec.warnLines())

	// The file finishes downloading: same path, now real audio. The next scan
	// reads it afresh and makes the book.
	data, err := os.ReadFile(filepath.Join(testdataDir(t), "test_sample.mp3"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(bad, data, 0o644))
	require.NoError(t, ProcessBooksParallel(context.Background(), []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil))
	assert.Equal(t, []string{bad}, *saved, "once the file reads, the next scan creates its book")
}

// A file that already has a book keeps the old behaviour: the row is updated,
// the file is not refused. (b) is about creating a book, not about demoting one.
func TestProcessBooksParallel_AKnownFileWhoseTagsFailIsStillProcessed(t *testing.T) {
	tooltest.RequireAll(t, "ffprobe")
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	_, bad := readableAndUnreadable(t)
	_, err := store.CreateBook(&database.Book{FilePath: bad, Title: "Half Downloaded"})
	require.NoError(t, err)

	ctx, deferrals, _ := withScanDeferrals(context.Background())
	require.NoError(t, ProcessBooksParallel(ctx, []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil))
	assert.Equal(t, []string{bad}, *saved, "an existing book's file is processed as before")
	assert.EqualValues(t, 0, deferrals.unreadable.Load())
}

// A probe that could not RUN (ffprobe missing, an unreachable mount) says
// nothing about the file, so it must not stop a book being made: otherwise a
// missing ffprobe would refuse every file whose tags are unreadable.
func TestProcessBooksParallel_ProbeThatCannotRunDoesNotRefuseTheFile(t *testing.T) {
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	_, bad := readableAndUnreadable(t)
	t.Setenv("PATH", t.TempDir()) // no ffprobe

	ctx, deferrals, _ := withScanDeferrals(context.Background())
	require.NoError(t, ProcessBooksParallel(ctx, []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil))
	assert.Equal(t, []string{bad}, *saved, "an environment failure is not the file's fault")
	assert.EqualValues(t, 0, deferrals.unreadable.Load())
}

// missingAudio gives path a blank stretch at its end, as a download that never
// finished leaves it: the size of a whole file, tags that read, no sound there.
func missingAudio(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(path, fi.Size()+4<<20))
	if err := fileops.CheckNoGap(path); !errors.Is(err, fileops.ErrAudioGap) {
		t.Skipf("the test folder's file system does not report holes: %v", err)
	}
}

// A new file with part of its audio missing gets no book, whatever the download
// client says about it: the torrent may be gone from the client or wrongly shown
// as finished. Once the rest arrives the next scan makes the book.
func TestProcessBooksParallel_DefersANewFileWithMissingAudio(t *testing.T) {
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	files := writeReadableSegments(t, t.TempDir(), "Batman Year One.mp3", "Half Downloaded.mp3")
	good, bad := files[0], files[1]
	whole, err := os.ReadFile(bad)
	require.NoError(t, err)
	missingAudio(t, bad)

	rec := newLevelRecorder()
	books := []Book{{FilePath: good, Format: ".mp3"}, {FilePath: bad, Format: ".mp3"}}
	require.NoError(t, ProcessBooksParallel(context.Background(), books, 1, nil, rec))
	assert.Equal(t, []string{good}, *saved, "only the whole file becomes a book")
	assert.True(t, anyContains(rec.warnLines(), "Deferred 1 new book(s) with part of their audio missing"), "%v", rec.warnLines())
	cache, err := store.GetScanCacheMap()
	require.NoError(t, err)
	assert.Contains(t, cache, good)
	assert.NotContains(t, cache, bad, "a stamp would keep the next scan from looking again")

	require.NoError(t, os.WriteFile(bad, whole, 0o644))
	require.NoError(t, ProcessBooksParallel(context.Background(), []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil))
	assert.Equal(t, []string{good, bad}, *saved)
}

// One missing chapter defers the whole book: a book short of it is the defect.
func TestProcessBooksParallel_DefersANewBookWithOneIncompleteFile(t *testing.T) {
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	files := writeReadableSegments(t, t.TempDir(), "01.mp3", "02.mp3", "03.mp3")
	missingAudio(t, files[1])

	ctx, deferrals, _ := withScanDeferrals(context.Background())
	require.NoError(t, ProcessBooksParallel(ctx, []Book{{FilePath: files[0], SegmentFiles: files, Format: ".mp3"}}, 1, nil, nil))
	assert.Empty(t, *saved)
	assert.Equal(t, 1, deferrals.tally().MissingAudioNew)
}

// Books the app already has, and files already in the library, are never hidden
// for it: they mostly play, and taking them out of a scan would repair nothing.
func TestProcessBooksParallel_MissingAudioDoesNotHideWhatIsAlreadyThere(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, store *database.PebbleStore, dir, path string)
	}{
		{"the file has a book", func(t *testing.T, store *database.PebbleStore, _, path string) {
			_, err := store.CreateBook(&database.Book{FilePath: path, Title: "Half Downloaded"})
			require.NoError(t, err)
		}},
		{"the file is one of a book's files", func(t *testing.T, store *database.PebbleStore, dir, path string) {
			b, err := store.CreateBook(&database.Book{FilePath: dir, Title: "Half Downloaded"})
			require.NoError(t, err)
			require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path, TrackNumber: 1}))
		}},
		{"the file is in the library", func(t *testing.T, _ *database.PebbleStore, dir, _ string) {
			libroot.SetForTest(t, dir)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := withProcessBooksStore(t)
			saved := stubSaver(t, store)
			dir := t.TempDir()
			path := writeReadableSegments(t, dir, "Half Downloaded.mp3")[0]
			missingAudio(t, path)
			tc.setup(t, store, dir, path)
			require.NoError(t, ProcessBooksParallel(context.Background(), []Book{{FilePath: path, Format: ".mp3"}}, 1, nil, nil))
			assert.Equal(t, []string{path}, *saved)
		})
	}
}

// ignoreMissingAudio turns the missing-audio check off for a test whose books
// are empty files given a real book's size.
func ignoreMissingAudio(t *testing.T) {
	t.Helper()
	old := checkNoGap
	t.Cleanup(func() { checkNoGap = old })
	checkNoGap = func(string) error { return nil }
}
