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

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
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
	// degradedQuietWindow is how recently a file must have been written to be
	// held back when Deluge cannot be asked what is still downloading.
	degradedQuietWindow = 10 * time.Minute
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
//
// guards are the roots a scan is built on (library root, import paths, iTunes
// and other protected roots). An entry that EQUALS or CONTAINS one is refused
// and returned in refused, not matched: a torrent content path is one torrent's
// own file or folder, so one that sits above a configured root would suppress
// the scan of the whole library or import root. Deluge save paths and torrent
// names are not trusted to be sane, and the deluge package refuses unsafe names
// too, so this is the second layer. An entry strictly BELOW a guard (a torrent
// downloading into an import path, the normal case) is kept. Both the spelled
// and the symlink-resolved form of each side are compared, so a link cannot
// hide a root.
func newUnfinishedSet(paths, guards []string) (set *unfinishedSet, refused []string) {
	s := &unfinishedSet{}
	gs := make([]guardRoot, 0, len(guards))
	for _, g := range guards {
		if g == "" || !filepath.IsAbs(g) {
			continue
		}
		spelled := filepath.Clean(g)
		resolved, err := pathutil.ResolveExistingPrefix(spelled)
		if err != nil {
			resolved = spelled
		}
		gs = append(gs, guardRoot{spelled: spelled, resolved: resolved})
	}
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
		if containsGuard(gs, spelled, resolved) {
			refused = append(refused, spelled)
			continue
		}
		s.roots = append(s.roots, unfinishedRoot{spelled: spelled, resolved: resolved})
	}
	if len(s.roots) == 0 {
		return nil, refused
	}
	return s, refused
}

// unfinishedGuardRoots lists the roots a torrent content path must never equal
// or contain (newUnfinishedSet): the library root, every import path (enabled
// or not), the iTunes media root and the folders of the iTunes library files.
// It is deliberately configuration only: the folder a scan happens to be walking
// is not a guard, because a scan of one torrent's own folder should skip it. store is whatever the caller holds;
// it is asked for import paths only if it can say. An import-path lookup that
// fails is logged and the other roots still apply. Entries that are not
// absolute local paths (an iTunes file:// URL, a Windows path) are dropped by
// newUnfinishedSet.
func unfinishedGuardRoots(store any, log logger.Logger) []string {
	roots := config.ConfiguredScanRoots()
	if ips, ok := store.(interface {
		GetAllImportPaths() ([]database.ImportPath, error)
	}); ok {
		paths, err := ips.GetAllImportPaths()
		if err != nil {
			log.Warn("Partial-download check: could not list import paths (%v); torrent paths are checked against the library and iTunes roots only", err)
		}
		for _, ip := range paths {
			roots = append(roots, ip.Path)
		}
	}
	return roots
}

// guardRoot is one configured root as spelled and with symlinks resolved.
type guardRoot struct {
	spelled  string
	resolved string
}

// containsGuard reports whether a guard root equals or lies under the entry.
func containsGuard(gs []guardRoot, spelled, resolved string) bool {
	for _, g := range gs {
		if pathutil.IsWithin(g.spelled, spelled) || pathutil.IsWithin(g.resolved, resolved) {
			return true
		}
	}
	return false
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
	// fetchFailed is set when a source is installed but could not answer. It is
	// written inside fetchOnce.Do and read only after Do has returned (every
	// walk calls ensureFetched before it starts workers), so it needs no lock.
	fetchFailed bool

	partialFiles   atomic.Int64
	partialFolders atomic.Int64
	unreadable     atomic.Int64
	recentFiles    atomic.Int64

	mu                sync.Mutex
	partialSamples    []string
	unreadableSamples []string
	recentSamples     []string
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
// unfinished. guards lazily lists the configured roots the scan is built on
// (see newUnfinishedSet); it runs at most once per run, only when there is a
// path to check, and the first caller's is the run's.
//
// FAIL OPEN, with a short quiet window. With no source installed or no torrents
// unfinished the set stays nil and nothing is skipped on this account, so a scan
// still works without Deluge. A source that errors (Deluge down, wrong password,
// timeout) also leaves the set nil, because which files belong to a download is
// unknown; the scan then holds back audio files modified within
// degradedQuietWindow (holdRecent), the one cheap signal that a file is still
// being written. RESIDUAL RISK: a download that has stalled for longer than the
// window (no peers, paused) has an old mtime and is scanned while Deluge is
// down. The error case is warned about once per run, in words that say what
// that means; the no-source case is silent because it is a configuration, not
// a fault.
func (d *scanDeferrals) ensureFetched(ctx context.Context, log logger.Logger, guards func() []string) {
	d.fetchOnce.Do(func() {
		src := currentUnfinishedSource()
		if src == nil {
			return
		}
		fctx, cancel := context.WithTimeout(ctx, unfinishedFetchTimeout)
		defer cancel()
		paths, err := src(fctx)
		if err != nil {
			d.fetchFailed = true
			log.Warn("Partial-download check unavailable (%v): files in torrents that are still downloading are NOT being skipped on this scan; only audio files modified in the last %s are held back, so a download that has stalled longer than that will be scanned", err, degradedQuietWindow)
			return
		}
		var roots []string
		if len(paths) > 0 && guards != nil {
			roots = guards()
		}
		set, refused := newUnfinishedSet(paths, roots)
		d.set = set
		if len(refused) > 0 {
			sample := refused
			if len(sample) > deferralSampleSize {
				sample = sample[:deferralSampleSize]
			}
			for i := range sample {
				sample[i] = logger.SanitizeLogValue(sample[i])
			}
			log.Warn("Partial-download check: ignored %d unfinished torrent content path(s) that equal or contain a library, import or iTunes root, so they cannot be used to skip files (sample: %s)",
				len(refused), strings.Join(sample, "; "))
		}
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

// holdRecent reports whether e is an audio file to leave for the next scan
// because it was written within degradedQuietWindow while the download client
// could not be asked (fetchFailed). It is never true with a working or absent
// client, so a normal scan pays no stat per file. A file whose mtime cannot be
// read, or lies in the future (clock skew), is not held, so no file can be
// held forever. Files only: a directory's mtime does not move when a file
// inside it is written.
func (d *scanDeferrals) holdRecent(e fs.DirEntry) bool {
	if d == nil || !d.fetchFailed {
		return false
	}
	info, err := e.Info()
	if err != nil {
		return false
	}
	age := time.Since(info.ModTime())
	return age >= 0 && age < degradedQuietWindow
}

func (d *scanDeferrals) noteRecent(path string) {
	d.recentFiles.Add(1)
	d.mu.Lock()
	if len(d.recentSamples) < deferralSampleSize {
		d.recentSamples = append(d.recentSamples, logger.SanitizeLogValue(path))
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
	if n := d.recentFiles.Load(); n > 0 {
		d.mu.Lock()
		sample := strings.Join(d.recentSamples, "; ")
		d.mu.Unlock()
		log.Warn("Held back %d audio file(s) modified in the last %s because Deluge could not be asked whether they are still downloading; a later scan picks them up (sample: %s)",
			n, degradedQuietWindow, sample)
	}
	if n := d.unreadable.Load(); n > 0 {
		d.mu.Lock()
		sample := strings.Join(d.unreadableSamples, "; ")
		d.mu.Unlock()
		log.Warn("Deferred %d new file(s) whose tags and audio could not be read, so no book was created for them; a later scan tries them again (sample: %s)",
			n, sample)
	}
}
