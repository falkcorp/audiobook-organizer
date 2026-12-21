// file: internal/scanner/partial_downloads_degraded_test.go
// guid: 0b86e3f4-92d1-4a7c-8e05-c41a7f9d3b68

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"

	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With Deluge unreachable nothing says which files belong to a download, so the
// walk holds back audio files written within the quiet window (a download in
// flight keeps writing) and still reads the ones that have been quiet. Files
// only: a folder's own mtime says nothing about the files inside it.
func TestScanDirectoryParallel_DelugeDownHoldsBackRecentlyWrittenFiles(t *testing.T) {
	l := newUnfinishedLayout(t)
	ageAll(t, l.root)
	fresh := filepath.Join(l.unfinished, "03.mp3")
	require.NoError(t, os.WriteFile(fresh, []byte("audio"), 0o644)) // mtime = now
	installUnfinished(t, func(context.Context) ([]string, error) { return nil, errors.New("deluge: connection refused") })

	rec := newLevelRecorder()
	books, err := ScanDirectoryParallel(context.Background(), l.root, 2, rec)
	require.NoError(t, err)
	got := walked(books)

	assert.NotContains(t, got, fresh, "a file written moments ago may be a download in flight: %v", got)
	assert.Contains(t, got, filepath.Join(l.unfinished, "01.mp3"), "a quiet file is still read (fail open): %v", got)
	assert.Contains(t, got, l.soloUnfin, got)
	require.True(t, anyContains(rec.warnLines(), "Held back 1 audio file(s) modified in the last"), rec.warnLines())
	assert.True(t, anyContains(rec.warnLines(), "03.mp3"), "the summary names a sample: %v", rec.warnLines())
}

// The quiet window belongs to the degraded case only. A working Deluge answers
// the question exactly, and no Deluge configured is a configuration: neither
// may hold back a freshly written file.
func TestScanDirectoryParallel_QuietWindowOnlyAppliesWhenDelugeIsDown(t *testing.T) {
	t.Run("deluge answers", func(t *testing.T) {
		l := newUnfinishedLayout(t) // every file is fresh
		installUnfinished(t, func(context.Context) ([]string, error) { return []string{l.unfinished}, nil })
		books, err := ScanDirectoryParallel(context.Background(), l.root, 2, newLevelRecorder())
		require.NoError(t, err)
		assert.True(t, under(walked(books), l.finished), "a fresh file of a finished torrent is scanned")
	})
	t.Run("no deluge configured", func(t *testing.T) {
		l := newUnfinishedLayout(t)
		SetUnfinishedDownloadsSource(nil)
		rec := newLevelRecorder()
		books, err := ScanDirectoryParallel(context.Background(), l.root, 2, rec)
		require.NoError(t, err)
		assert.True(t, under(walked(books), l.unfinished))
		assert.False(t, anyContains(rec.warnLines(), "Held back"), rec.warnLines())
	})
}

func TestHoldRecent_Boundaries(t *testing.T) {
	dir := evalBase(t)
	set := func(name string, age time.Duration) os.DirEntry {
		p := touch(t, dir, name)
		mt := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(p, mt, mt))
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			if e.Name() == name {
				return e
			}
		}
		t.Fatalf("no entry %s", name)
		return nil
	}
	down := &scanDeferrals{fetchFailed: true}
	up := &scanDeferrals{}

	assert.True(t, down.holdRecent(set("recent.mp3", time.Minute)))
	assert.False(t, down.holdRecent(set("old.mp3", degradedQuietWindow+time.Minute)), "past the window is read")
	assert.False(t, down.holdRecent(set("future.mp3", -time.Hour)), "a future mtime (clock skew) must not wedge a file forever")
	assert.False(t, up.holdRecent(set("recent2.mp3", time.Minute)), "never with a working or absent client")
	var nilD *scanDeferrals
	assert.False(t, nilD.holdRecent(set("recent3.mp3", time.Minute)))
}

// A fileSize / bitrate ESTIMATE is not the book's duration. A half-downloaded
// preallocated file reports one, and writing it made the partial file look
// like a measured book.
func TestScannedBookDuration_NeverTakesAnEstimate(t *testing.T) {
	d, ok := scannedBookDuration(&mediainfo.MediaInfo{Duration: 3600})
	assert.True(t, ok)
	assert.Equal(t, 3600, d)
	_, ok = scannedBookDuration(&mediainfo.MediaInfo{Duration: 3600, DurationEstimated: true})
	assert.False(t, ok, "an estimated duration is unknown")
	_, ok = scannedBookDuration(&mediainfo.MediaInfo{})
	assert.False(t, ok)
	_, ok = scannedBookDuration(nil)
	assert.False(t, ok)
}

// The 30 s bound on the one torrent-list call is HARD. The Deluge client holds
// its mutex across the round trip and is shared, so a call can ignore the
// context it was given; the scan must stop waiting anyway and fail open.
func TestEnsureFetched_TheTimeoutIsHardEvenWhenTheSourceIgnoresItsContext(t *testing.T) {
	old := unfinishedFetchTimeout
	unfinishedFetchTimeout = 50 * time.Millisecond
	t.Cleanup(func() { unfinishedFetchTimeout = old })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	installUnfinished(t, func(context.Context) ([]string, error) {
		<-release // ignores ctx, like a call stuck behind the client's mutex
		return nil, nil
	})

	rec := newLevelRecorder()
	d := &scanDeferrals{}
	done := make(chan struct{})
	go func() { d.ensureFetched(context.Background(), rec, nil); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ensureFetched waited on a source that ignores its context")
	}
	assert.True(t, d.fetchFailed, "a timeout is the degraded case")
	assert.Nil(t, d.unfinished())
	warns := rec.warnLines()
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "did not answer within")
}

func TestFetchBounded_ReturnsTheAnswerOfAFastSourceAndHonoursACancelledParent(t *testing.T) {
	paths, err := fetchBounded(context.Background(), nil, func(context.Context, logger.Logger) ([]string, error) { return []string{"/a"}, nil }, time.Second)
	require.NoError(t, err)
	assert.Equal(t, []string{"/a"}, paths)

	boom := errors.New("boom")
	_, err = fetchBounded(context.Background(), nil, func(context.Context, logger.Logger) ([]string, error) { return nil, boom }, time.Second)
	assert.ErrorIs(t, err, boom)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release := make(chan struct{})
	defer close(release)
	_, err = fetchBounded(ctx, nil, func(context.Context, logger.Logger) ([]string, error) { <-release; return nil, nil }, time.Hour)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestProcessFileStalled(t *testing.T) {
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	assert.False(t, processFileStalled(live, nil))
	assert.False(t, processFileStalled(live, errors.New("tag: unreadable")), "an ordinary read failure is not a stall")
	assert.True(t, processFileStalled(live, fmt.Errorf("x: %w", errProcessFileTimeout)))
	assert.True(t, processFileStalled(live, fmt.Errorf("x: %w", context.Canceled)))
	assert.True(t, processFileStalled(live, fmt.Errorf("x: %w", context.DeadlineExceeded)))
	assert.True(t, processFileStalled(cancelled, nil), "a cancelled scan asks nothing more of any file")
}

// A read that TIMES OUT is not followed by the audio probe (it would stall the
// same way), and a NEW file whose read stalled is still deferred like one whose
// audio is known unreadable: no book, no scan-cache entry, counted. The control
// is a read that fails outright, which is probed once and refused the same way.
func TestProcessBooksParallel_StalledReadOfANewFileIsDeferredWithoutASecondProbe(t *testing.T) {
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	_, bad := readableAndUnreadable(t)
	probes := fakeProbeCount(t)

	prevWork, prevTimeout := processFileWork, processFileTimeout
	t.Cleanup(func() { processFileWork, processFileTimeout = prevWork, prevTimeout })
	processFileWork = func(context.Context, string) (*metadata.Metadata, *mediainfo.MediaInfo, string, error) {
		return nil, nil, "", errors.New("tag: cannot read")
	}
	ctx, deferrals, _ := withScanDeferrals(context.Background())
	require.NoError(t, ProcessBooksParallel(ctx, []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil))
	assert.EqualValues(t, 1, probes.Load(), "a read that failed is followed by one audio probe")
	assert.EqualValues(t, 1, deferrals.unreadable.Load())
	assert.Empty(t, *saved)

	// The read stalls past its bound.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	processFileWork = func(context.Context, string) (*metadata.Metadata, *mediainfo.MediaInfo, string, error) {
		<-release
		return nil, nil, "", nil
	}
	processFileTimeout = 30 * time.Millisecond
	probes.Store(0)
	ctx, deferrals, _ = withScanDeferrals(context.Background())
	require.NoError(t, ProcessBooksParallel(ctx, []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil))
	assert.EqualValues(t, 0, probes.Load(), "a stalled read must not be probed a second time")
	assert.EqualValues(t, 1, deferrals.unreadable.Load(), "the stalled new file is deferred, not made into a book")
	assert.Empty(t, *saved, "no book for a new file whose read stalled")
	cache, err := store.GetScanCacheMap()
	require.NoError(t, err)
	_, stamped := cache[bad]
	assert.False(t, stamped, "no scan-cache entry, so the next scan reads it again")
}

// A file that already has a book keeps today's behaviour when its read stalls:
// the row is processed, not refused.
func TestProcessBooksParallel_StalledReadOfAKnownFileIsStillProcessed(t *testing.T) {
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	_, bad := readableAndUnreadable(t)
	_, err := store.CreateBook(&database.Book{FilePath: bad, Title: "Half Downloaded"})
	require.NoError(t, err)

	prevWork, prevTimeout := processFileWork, processFileTimeout
	t.Cleanup(func() { processFileWork, processFileTimeout = prevWork, prevTimeout })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	processFileWork = func(context.Context, string) (*metadata.Metadata, *mediainfo.MediaInfo, string, error) {
		<-release
		return nil, nil, "", nil
	}
	processFileTimeout = 30 * time.Millisecond
	ctx, deferrals, _ := withScanDeferrals(context.Background())
	require.NoError(t, ProcessBooksParallel(ctx, []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil))
	assert.Equal(t, []string{bad}, *saved)
	assert.EqualValues(t, 0, deferrals.unreadable.Load())
}

// A cancelled scan saves nothing for a new file and probes nothing.
func TestProcessBooksParallel_CancelledScanSavesAndProbesNothing(t *testing.T) {
	store := withProcessBooksStore(t)
	saved := stubSaver(t, store)
	_, bad := readableAndUnreadable(t)
	probes := fakeProbeCount(t)

	prevWork := processFileWork
	t.Cleanup(func() { processFileWork = prevWork })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	processFileWork = func(context.Context, string) (*metadata.Metadata, *mediainfo.MediaInfo, string, error) {
		<-release
		return nil, nil, "", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	_ = ProcessBooksParallel(ctx, []Book{{FilePath: bad, Format: ".mp3"}}, 1, nil, nil)
	assert.Empty(t, *saved, "nothing is saved for a file whose read was cancelled")
	assert.EqualValues(t, 0, probes.Load(), "and nothing is probed after the cancel")
}

func fakeProbeCount(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	restore := bookfileaudio.SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) {
		n.Add(1)
		return &mediainfo.MediaInfo{}, nil // reads as 0 s: the file's fault
	})
	t.Cleanup(restore)
	return &n
}

// Deluge reports paths as IT sees them. When none of them exists on this
// machine (a container mount, another host) the set can never match a file, so
// the run says so once instead of quietly scanning partial downloads.
func TestEnsureFetched_WarnsOnceWhenNoContentPathExistsOnDisk(t *testing.T) {
	base := evalBase(t)
	present := filepath.Join(base, "dl", "Hush")
	touch(t, present, "01.mp3")
	missing := filepath.Join(base, "elsewhere", "Knightfall")

	run := func(paths ...string) []string {
		installUnfinished(t, func(context.Context) ([]string, error) { return paths, nil })
		rec := newLevelRecorder()
		d := &scanDeferrals{}
		d.ensureFetched(context.Background(), rec, nil)
		d.ensureFetched(context.Background(), rec, nil) // the fetch, and so the warning, happens once
		return rec.warnLines()
	}

	warns := run(missing)
	require.Len(t, warns, 1, "%v", warns)
	assert.Contains(t, warns[0], "none of the 1 unfinished torrent content path(s) exists")

	assert.Empty(t, run(present), "a path that exists is the normal case")
	assert.Empty(t, run(present, missing), "one of two existing is a torrent that has not written its first piece, not a mismatch")
	assert.Empty(t, run(), "no unfinished torrents, nothing to compare")
}
