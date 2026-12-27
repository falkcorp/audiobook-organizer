// file: internal/scanner/still_arriving.go
// guid: f4ba5000-39fe-4409-ba46-5b038532c9ee

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// arrivalQuiet is how long the new files of a folder must have been left alone
// before the queue reads the folder. A download client moves a finished torrent
// to its place itself. Between two disks that is a slow copy: the torrent counts
// as finished, so the torrent list does not name it, and a stalled copy looks the
// same at discovery and at the read. Half a file would then become a book, and
// auto-organize would copy it into the library. A variable for tests.
var arrivalQuiet = time.Hour

// SetArrivalQuietForTesting replaces arrivalQuiet and returns a func restoring
// it. Zero turns the check off: a test's files are always new.
func SetArrivalQuietForTesting(d time.Duration) (restore func()) {
	old := arrivalQuiet
	arrivalQuiet = d
	return func() { arrivalQuiet = old }
}

// stillArriving reports whether one of dirs, the folders of one book, holds an
// audio file that is new to the app and changed within arrivalQuiet, and when
// the youngest will be old enough. It reads the folders, not the queue's list,
// since a file can have come in after discovery.
//
// The change time counts as well as the modification time, which a copy may carry
// over. One ahead of the clock (a tagger that stamped the year 3870) says
// nothing. A file the app already has is not held: our own tag writes touch those.
func stillArriving(ctx context.Context, dirs []string, now time.Time) (until time.Time, arriving bool) {
	if arrivalQuiet <= 0 {
		return time.Time{}, false
	}
	cache := scanCacheFor(ctx)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // the scan reports it
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			if e.IsDir() || !config.SupportedExtensionSet().MatchPath(path) || isExcludedPath(path) {
				continue
			}
			if _, known := cache[path]; known {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			for _, at := range []time.Time{info.ModTime(), changeTime(info)} {
				if t := at.Add(arrivalQuiet); t.After(now) && !at.After(now.Add(pendingFutureSlack)) && t.After(until) {
					until = t
				}
			}
		}
	}
	return until, !until.IsZero()
}
