// file: internal/scanner/partial_downloads.go
// version: 1.0.0
// guid: 3e7c91a4-5b20-4d68-8f13-a09c4d27b5e6
// last-edited: 2026-12-02

package scanner

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// UnfinishedDownloadsFunc reports where the content of every torrent still
// below 100% lives on disk: the file of a single-file torrent, the folder of a
// multi-file one. It is installed by the server (SetUnfinishedDownloadsSource)
// so the scanner needs no download-client dependency, and it is called once per
// scan, not once per folder or file.
//
// A nil error with no paths means "nothing is downloading" and also "no
// download client is configured"; the scan treats them alike.
type UnfinishedDownloadsFunc func(ctx context.Context) ([]string, error)

var (
	unfinishedMu     sync.RWMutex
	unfinishedSource UnfinishedDownloadsFunc
)

// SetUnfinishedDownloadsSource installs (or, with nil, clears) the lookup of
// unfinished torrent content. The scan reads it from worker goroutines, so it
// is guarded like SetScanHooks.
func SetUnfinishedDownloadsSource(fn UnfinishedDownloadsFunc) {
	unfinishedMu.Lock()
	defer unfinishedMu.Unlock()
	unfinishedSource = fn
}

func currentUnfinishedSource() UnfinishedDownloadsFunc {
	unfinishedMu.RLock()
	defer unfinishedMu.RUnlock()
	return unfinishedSource
}

const (
	// unfinishedFetchTimeout bounds the one torrent-list round trip a scan
	// makes. A Deluge that does not answer must cost a scan seconds, not the
	// download client's own transport timeout.
	unfinishedFetchTimeout = 30 * time.Second
	// deferralSampleSize bounds how many paths each summary line names.
	deferralSampleSize = 5
)

// unfinishedRoot is one unfinished torrent's content path as Deluge reported
// it and where it resolves on disk.
type unfinishedRoot struct {
	spelled  string
	resolved string
}

// unfinishedSet answers "does this path belong to a torrent that is not
// finished?". A path matches a content path when it is the content path or
// lies under it, on a path-component boundary, as spelled and with symbolic
// links resolved, as a union: a file reached through a link into a
// half-downloaded folder is that same half-downloaded file, and skipping it is
// the safe reading.
type unfinishedSet struct {
	roots []unfinishedRoot
}

// newUnfinishedSet builds the set, or returns nil when there is nothing to
// match. Relative entries and ones that resolve to the top of the filesystem
// are ignored: either would match far more than one torrent's content.
func newUnfinishedSet(paths []string) *unfinishedSet {
	s := &unfinishedSet{}
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		spelled := filepath.Clean(p)
		if _, dup := seen[spelled]; dup {
			continue
		}
		seen[spelled] = struct{}{}
		resolved, err := pathutil.ResolveExistingPrefix(spelled)
		if err != nil {
			resolved = spelled
		}
		if filepath.Dir(spelled) == spelled || filepath.Dir(resolved) == resolved {
			continue
		}
		s.roots = append(s.roots, unfinishedRoot{spelled: spelled, resolved: resolved})
	}
	if len(s.roots) == 0 {
		return nil
	}
	return s
}

func (s *unfinishedSet) coversSpelled(clean string) bool {
	for _, r := range s.roots {
		if pathutil.IsWithin(clean, r.spelled) {
			return true
		}
	}
	return false
}

func (s *unfinishedSet) coversResolved(resolved string) bool {
	for _, r := range s.roots {
		if pathutil.IsWithin(resolved, r.resolved) {
			return true
		}
	}
	return false
}

// covers reports whether path belongs to an unfinished torrent. A path that
// cannot be resolved is judged by its spelling alone.
func (s *unfinishedSet) covers(path string) bool {
	if s == nil || path == "" {
		return false
	}
	clean := filepath.Clean(path)
	if s.coversSpelled(clean) {
		return true
	}
	if resolved, err := pathutil.ResolveExistingPrefix(clean); err == nil {
		return s.coversResolved(resolved)
	}
	return false
}

// coversEntry is covers for one directory entry whose parent directory's
// resolved form the caller already holds, so a directory of N files costs one
// symlink resolution, not N. A symlinked entry is resolved on its own.
func (s *unfinishedSet) coversEntry(path, resolvedDir string, e fs.DirEntry) bool {
	if s == nil {
		return false
	}
	clean := filepath.Clean(path)
	if s.coversSpelled(clean) {
		return true
	}
	if e.Type()&fs.ModeSymlink != 0 {
		return s.covers(path)
	}
	if resolvedDir == "" {
		return false
	}
	return s.coversResolved(filepath.Join(resolvedDir, e.Name()))
}

// scanDeferrals is the run-wide tally of what a scan chose to leave for later,
// and the one fetch of what is still downloading. It rides on the context like
// FileFailures and OwnershipSkips, so every entry that walks or processes files
// (the library scan, library.import, the folder watcher and auto-scan) shares
// one view and one summary per run.
//
// Nothing here is an error: a deferred file is simply not read this time and
// has no scan-cache entry, so the next scan reads it afresh.
type scanDeferrals struct {
	fetchOnce sync.Once
	set       *unfinishedSet

	partialFiles   atomic.Int64
	partialFolders atomic.Int64
	unreadable     atomic.Int64

	mu                sync.Mutex
	partialSamples    []string
	unreadableSamples []string
}

type scanDeferralsKey struct{}

func scanDeferralsFrom(ctx context.Context) *scanDeferrals {
	d, _ := ctx.Value(scanDeferralsKey{}).(*scanDeferrals)
	return d
}

// withScanDeferrals returns ctx carrying a tally: the one already on ctx, or a
// new one. own reports whether this call made it, so the caller that did is the
// one that reports it.
func withScanDeferrals(ctx context.Context) (out context.Context, d *scanDeferrals, own bool) {
	if d = scanDeferralsFrom(ctx); d != nil {
		return ctx, d, false
	}
	d = &scanDeferrals{}
	return context.WithValue(ctx, scanDeferralsKey{}, d), d, true
}

// ensureFetched asks the installed source, once per run, which torrents are
// unfinished. FAIL OPEN: with no source installed, no torrents unfinished, or a
// source that errors (Deluge down, wrong password, timeout), the set stays nil
// and nothing is skipped on this account, so a scan still works without Deluge.
// The error case is warned about once per run, in words that say what that
// means; the no-source case is silent because it is a configuration, not a
// fault.
func (d *scanDeferrals) ensureFetched(ctx context.Context, log logger.Logger) {
	d.fetchOnce.Do(func() {
		src := currentUnfinishedSource()
		if src == nil {
			return
		}
		fctx, cancel := context.WithTimeout(ctx, unfinishedFetchTimeout)
		defer cancel()
		paths, err := src(fctx)
		if err != nil {
			log.Warn("Partial-download check unavailable, so files in torrents that are still downloading are NOT being skipped on this scan: %v", err)
			return
		}
		d.set = newUnfinishedSet(paths)
		if d.set != nil {
			log.Info("Partial-download check: %d unfinished torrent(s); files under their content are skipped on this scan", len(d.set.roots))
		}
	})
}

// unfinished is the set fetched by ensureFetched; nil when there is none.
func (d *scanDeferrals) unfinished() *unfinishedSet {
	if d == nil {
		return nil
	}
	return d.set
}

func (d *scanDeferrals) notePartial(path string, folder bool) {
	if folder {
		d.partialFolders.Add(1)
	} else {
		d.partialFiles.Add(1)
	}
	d.mu.Lock()
	if len(d.partialSamples) < deferralSampleSize {
		d.partialSamples = append(d.partialSamples, logger.SanitizeLogValue(path))
	}
	d.mu.Unlock()
}

func (d *scanDeferrals) noteUnreadable(path string) {
	d.unreadable.Add(1)
	d.mu.Lock()
	if len(d.unreadableSamples) < deferralSampleSize {
		d.unreadableSamples = append(d.unreadableSamples, logger.SanitizeLogValue(path))
	}
	d.mu.Unlock()
}

// dropUnfinishedFolders removes from folders every one that belongs to an
// unfinished torrent, so a folder the scan was about to walk is never walked
// while its torrent is still downloading. It keeps the input order.
//
// This is by content path, never by a torrent's save_path: a save_path is
// shared with every finished torrent saved beside it.
func (d *scanDeferrals) dropUnfinishedFolders(folders []string) []string {
	set := d.unfinished()
	if set == nil {
		return folders
	}
	kept := folders[:0:0]
	for _, f := range folders {
		if set.covers(f) {
			d.notePartial(f, true)
			continue
		}
		kept = append(kept, f)
	}
	return kept
}

// reportSummary logs what the run left for later: one line per kind, only when
// there is something to say.
func (d *scanDeferrals) reportSummary(log logger.Logger) {
	if files, folders := d.partialFiles.Load(), d.partialFolders.Load(); files > 0 || folders > 0 {
		d.mu.Lock()
		sample := strings.Join(d.partialSamples, "; ")
		d.mu.Unlock()
		log.Info("Skipped %d audio file(s) and %d folder(s) that belong to Deluge torrents still below 100%%; a later scan picks them up once the torrent finishes (sample: %s)",
			files, folders, sample)
	}
	if n := d.unreadable.Load(); n > 0 {
		d.mu.Lock()
		sample := strings.Join(d.unreadableSamples, "; ")
		d.mu.Unlock()
		log.Warn("Deferred %d new file(s) whose tags and audio could not be read, so no book was created for them; a later scan tries them again (sample: %s)",
			n, sample)
	}
}
