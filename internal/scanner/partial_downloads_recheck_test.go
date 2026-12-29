// file: internal/scanner/partial_downloads_recheck_test.go
// guid: c52e8a17-0d4b-4f93-b6a8-71e3d09f2c45

package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// freezeScanClock pins the clock the last-known list's age is judged by, and
// returns a func that moves it forward.
func freezeScanClock(t *testing.T) (advance func(time.Duration)) {
	t.Helper()
	prev := scanNow
	var mu sync.Mutex
	now := time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC)
	scanNow = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	t.Cleanup(func() { scanNow = prev; forgetLastKnownUnfinished(false) })
	return func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
}

// scheduledScanLayout is an import path holding one real audiobook folder, the
// shape a Deluge download lands in, and the store a default scan walks it with.
type scheduledScanLayout struct {
	store   *database.PebbleStore
	root    string
	torrent string // the folder Deluge reports as the torrent's content path
	file    string
}

func newScheduledScanLayout(t *testing.T) scheduledScanLayout {
	t.Helper()
	tooltest.RequireAll(t, "ffprobe")
	store := withProcessBooksStore(t)
	root := evalBase(t)
	torrent := filepath.Join(root, "Batman Year One")
	require.NoError(t, os.MkdirAll(torrent, 0o755))
	file := writeReadableSegments(t, torrent, "Batman Year One.mp3")[0]
	ageAll(t, root) // the quiet window is not what these tests are about
	roots.AddImportRootForTest(t, root, "downloads")
	return scheduledScanLayout{store: store, root: root, torrent: torrent, file: file}
}

// scan runs what scheduled.library_scan runs: a default scan with no folder, so
// every enabled import path is walked, and returns the tally the run reported.
func (l scheduledScanLayout) scan(t *testing.T) DeferralTally {
	t.Helper()
	var got DeferralTally
	ss := NewScanService(l.store)
	require.NoError(t, ss.PerformScan(context.Background(),
		&ScanRequest{OnDeferrals: func(d DeferralTally) { got = d }}, newLevelRecorder()))
	return got
}

func (l scheduledScanLayout) bookCount(t *testing.T) int {
	t.Helper()
	books, err := l.store.GetAllBooksCore(100, 0)
	require.NoError(t, err)
	return len(books)
}

// The question this change was opened on: a torrent that finishes AFTER the scan
// that skipped it. The skip persists nothing (no book, no book_file, no scan-cache
// entry), so there is nothing to be "dirty" and nothing to re-arm; what brings it
// back is that the scheduled scan walks every enabled import path every run, and
// the file is a cache miss there. This pins that, end to end, through a default
// scan: held while unfinished (on EVERY scan, not just the first), imported by
// the first scan after it finishes, and the counts reach the run's result.
func TestScheduledScan_FinishedLaterTorrentIsImportedStillPartialStaysHeld(t *testing.T) {
	l := newScheduledScanLayout(t)
	finished := false
	installUnfinished(t, func(context.Context) ([]string, error) {
		if finished {
			return nil, nil
		}
		return []string{l.torrent}, nil
	})

	for i := 1; i <= 2; i++ {
		tally := l.scan(t)
		assert.Zerof(t, l.bookCount(t), "scan %d: a torrent still below 100%% must not become a book", i)
		assert.Positivef(t, tally.PartialFiles+tally.PartialFolders,
			"scan %d: what was left for later reaches the run's result: %+v", i, tally)
		_, stamped := mustScanCache(t, l.store)[l.file]
		assert.Falsef(t, stamped, "scan %d: a skipped file must have no scan-cache entry or the next scan would skip it too", i)
	}

	finished = true // Deluge now reports 100%
	tally := l.scan(t)
	assert.True(t, tally.Empty(), "nothing is deferred once the torrent finished: %+v", tally)
	assert.Equal(t, 1, l.bookCount(t), "the first scan after the torrent finishes imports it, with no dirty flag and no manual step")
	book, err := l.store.GetBookByFilePath(l.file)
	require.NoError(t, err)
	if book == nil { // a single-file book may be recorded under its folder
		book, err = l.store.GetBookByFilePath(l.torrent)
		require.NoError(t, err)
	}
	require.NotNil(t, book)
}

func mustScanCache(t *testing.T, store *database.PebbleStore) map[string]database.ScanCacheEntry {
	t.Helper()
	m, err := store.GetScanCacheMap()
	require.NoError(t, err)
	return m
}

// Deluge down for longer than the quiet window used to mean a stalled partial
// download (old mtime, no peers) was read as a finished book. The last
// successful answer now stands in, so the file is still skipped; the stand-in
// expires so a torrent that finished or was removed during a long outage is not
// skipped forever; and the run says it used a remembered list.
func TestScheduledScan_DelugeOutageUsesTheLastKnownListUntilItExpires(t *testing.T) {
	advance := freezeScanClock(t)
	l := newScheduledScanLayout(t)
	down := false
	installUnfinished(t, func(context.Context) ([]string, error) {
		if down {
			return nil, errors.New("deluge: connection refused")
		}
		return []string{l.torrent}, nil
	})

	tally := l.scan(t) // Deluge answers: the torrent is unfinished
	require.Positive(t, tally.PartialFiles+tally.PartialFolders)
	require.False(t, tally.UsedLastKnownList)

	down = true
	advance(6 * time.Hour) // the file is long past the quiet window, as a stalled download is
	tally = l.scan(t)
	assert.Zero(t, l.bookCount(t), "a stalled partial download must not be imported just because Deluge is down")
	assert.True(t, tally.UsedLastKnownList, "the run says its skip list is a remembered one: %+v", tally)
	assert.Positive(t, tally.PartialFiles+tally.PartialFolders, "%+v", tally)

	advance(lastKnownUnfinishedMaxAge) // the outage outlasts the remembered answer
	tally = l.scan(t)
	assert.False(t, tally.UsedLastKnownList, "an expired answer is not used: %+v", tally)
	assert.Equal(t, 1, l.bookCount(t), "past the bound the old fail-open behaviour applies, so nothing is skipped forever on a stale list")
}

// An empty answer is an answer: "nothing is downloading" must replace an older,
// longer list, or an outage would revive torrents that finished long ago.
func TestEnsureFetched_AnEmptyAnswerReplacesTheRememberedList(t *testing.T) {
	freezeScanClock(t)
	base := evalBase(t)
	torrent := filepath.Join(base, "Hush")
	require.NoError(t, os.MkdirAll(torrent, 0o755))
	var mu sync.Mutex
	answer, fail := []string{torrent}, false
	installUnfinished(t, func(context.Context) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return nil, errors.New("deluge: timeout")
		}
		return answer, nil
	})
	fetch := func() *scanDeferrals {
		d := &scanDeferrals{}
		d.ensureFetched(context.Background(), newLevelRecorder(), nil)
		return d
	}

	require.NotNil(t, fetch().unfinished())
	mu.Lock()
	answer = nil
	mu.Unlock()
	require.Nil(t, fetch().unfinished(), "Deluge says nothing is downloading")
	mu.Lock()
	fail = true
	mu.Unlock()
	d := fetch()
	assert.Nil(t, d.unfinished(), "the outage must not bring back the list the empty answer replaced")
	assert.True(t, d.usedLastKnown, "the empty answer is the remembered one, and the run says it fell back to it")
}

// Installing a source starts from nothing: what a previous client last said
// describes another Deluge.
func TestSetUnfinishedDownloadsSource_ForgetsTheRememberedList(t *testing.T) {
	freezeScanClock(t)
	rememberUnfinished(t.Context(), []string{"/downloads/Hush"}, defaultLog)
	_, _, ok := recallUnfinished(context.Background())
	require.True(t, ok)
	SetUnfinishedDownloadsSource(nil)
	_, _, ok = recallUnfinished(context.Background())
	assert.False(t, ok)
}
