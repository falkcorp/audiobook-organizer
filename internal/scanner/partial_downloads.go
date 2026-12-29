// file: internal/scanner/partial_downloads.go
// guid: 3e7c91a4-5b20-4d68-8f13-a09c4d27b5e6

package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// UnfinishedDownloadsFunc reports where the content of every torrent still
// below 100% lives on disk: the file of a single-file torrent, the folder of a
// multi-file one. It is installed by the server (SetUnfinishedDownloadsSource)
// so the scanner needs no download-client dependency, and it is called once per
// scan, not once per folder or file.
//
// log is the scan run's own logger, for what the lookup has to say about the
// torrent list (torrents it cannot place, torrents that are stuck).
//
// A nil error with no paths means "nothing is downloading" and also "no
// download client is configured"; the scan treats them alike.
type UnfinishedDownloadsFunc func(ctx context.Context, log logger.Logger) ([]string, error)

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
	replaced := unfinishedSource != nil || fn == nil
	unfinishedSource = fn
	// What the previous source last reported describes another client. The first
	// source after a start is the one the kept answer came from.
	forgetLastKnownUnfinished(replaced)
}

func currentUnfinishedSource() UnfinishedDownloadsFunc {
	unfinishedMu.RLock()
	defer unfinishedMu.RUnlock()
	return unfinishedSource
}

const (
	// deferralSampleSize bounds how many paths each summary line names.
	deferralSampleSize = 5
	// degradedQuietWindow is how recently a file must have been written to be
	// held back when Deluge cannot be asked what is still downloading.
	degradedQuietWindow = 10 * time.Minute
)

// lastKnownUnfinishedMaxAge is how long the answer of the last successful torrent
// list stands in for a failed one. Long enough to ride out a Deluge restart or a
// night of downtime, short enough that a torrent which finished or was removed
// during an outage stops being skipped (it is only DELAYED while it is: the next
// scan with Deluge back reads it). A variable so the bound is testable. It is a
// constant of the scanner, not a setting: a new config field would be one more
// AppConfig read in this package.
var lastKnownUnfinishedMaxAge = 24 * time.Hour

// scanNow is the clock the last-known answer's age is judged by.
var scanNow = time.Now

// lastKnownUnfinished is the content paths the last SUCCESSFUL torrent-list call
// reported, shared by every scan in this process and kept in the store
// (unfinishedMemo), so a restart during an outage does not lose it.
// An empty list is a real answer ("nothing is downloading") and is kept, so an
// outage never revives an older, longer list.
var (
	lastKnownMu   sync.Mutex
	lastKnownPath []string
	lastKnownAt   time.Time
	// ignoreKeptUnfinished: the stored copy came from another client.
	ignoreKeptUnfinished bool
)

// unfinishedMemo names the stored copy of the last known answer.
const unfinishedMemo = "unfinished_torrents"

type unfinishedAnswer struct {
	Paths []string  `json:"paths"`
	At    time.Time `json:"at"`
}

func rememberUnfinished(ctx context.Context, paths []string, log logger.Logger) {
	lastKnownMu.Lock()
	defer lastKnownMu.Unlock()
	lastKnownPath = append([]string(nil), paths...)
	lastKnownAt = scanNow()
	ignoreKeptUnfinished = false
	if err := storeUnfinished(ctx, unfinishedAnswer{Paths: lastKnownPath, At: lastKnownAt}); err != nil {
		log.Warn("Partial-download check: the list of unfinished torrents could not be kept for the next start: %v", err)
	}
}

func storeUnfinished(ctx context.Context, a unfinishedAnswer) error {
	memos, ok := getStore().(database.ImportMemoStore)
	if !ok {
		return nil
	}
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return memos.PutImportMemo(ctx, unfinishedMemo, data)
}

// forgetLastKnownUnfinished drops the answer. With kept, the stored one is not
// read again either, until a successful call replaces it. It writes nothing: it
// runs while the server is being built, which commits no write.
func forgetLastKnownUnfinished(kept bool) {
	lastKnownMu.Lock()
	defer lastKnownMu.Unlock()
	lastKnownPath, lastKnownAt = nil, time.Time{}
	ignoreKeptUnfinished = ignoreKeptUnfinished || kept
}

// recallUnfinished returns the last known paths and their age, or ok=false when
// there is none or it is older than lastKnownUnfinishedMaxAge.
func recallUnfinished(ctx context.Context) (paths []string, age time.Duration, ok bool) {
	lastKnownMu.Lock()
	defer lastKnownMu.Unlock()
	if memos, has := getStore().(database.ImportMemoStore); has && lastKnownAt.IsZero() && !ignoreKeptUnfinished {
		var a unfinishedAnswer
		if raw, err := memos.GetImportMemo(ctx, unfinishedMemo); err == nil && raw != nil && json.Unmarshal(raw, &a) == nil {
			lastKnownPath, lastKnownAt = a.Paths, a.At
		}
	}
	if lastKnownAt.IsZero() {
		return nil, 0, false
	}
	age = scanNow().Sub(lastKnownAt)
	if age < 0 {
		age = 0 // the clock moved back; skipping is the safe direction
	}
	if age > lastKnownUnfinishedMaxAge {
		return nil, age, false
	}
	return append([]string(nil), lastKnownPath...), age, true
}

// unfinishedFetchTimeout bounds the one torrent-list round trip a scan makes. A
// Deluge that does not answer must cost a scan seconds, not the download
// client's own transport timeout. A variable so the bound is testable.
var unfinishedFetchTimeout = 30 * time.Second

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
// is not a guard, because a scan of one torrent's own folder should skip it. The
// import paths are books' import roots (roots.Installed()). An import-path lookup that
// fails is logged and the other roots still apply. Entries that are not
// absolute local paths (an iTunes file:// URL, a Windows path) are dropped by
// newUnfinishedSet.
func unfinishedGuardRoots(log logger.Logger) []string {
	out := config.ConfiguredScanRoots()
	paths, err := roots.Installed().List(context.Background())
	if err != nil {
		log.Warn("Partial-download check: could not list import paths (%v); torrent paths are checked against the library and iTunes roots only", err)
	}
	for _, ip := range paths {
		out = append(out, ip.Path)
	}
	return out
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

// coversWalkedDir is covers for a real (not symbolic-link) directory the walk of
// rootDir reached: its resolved form is the walk root's, resolved ONCE by the
// caller as resolvedRoot, joined with the path relative to rootDir. WalkDir does
// not follow links, so nothing between the root and such a directory is one;
// this replaces a symlink resolution per walked directory (tens of thousands on
// a library). An empty resolvedRoot, or a path that is not under rootDir, falls
// back to covers.
func (s *unfinishedSet) coversWalkedDir(path, rootDir, resolvedRoot string) bool {
	if s == nil || path == "" {
		return false
	}
	clean := filepath.Clean(path)
	if s.coversSpelled(clean) {
		return true
	}
	if resolvedRoot == "" {
		return s.covers(path)
	}
	rel, err := filepath.Rel(rootDir, clean)
	if err != nil || pathutil.RelEscapesBase(rel) || filepath.IsAbs(rel) {
		return s.covers(path)
	}
	return s.coversResolved(filepath.Join(resolvedRoot, rel))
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
	// usedLastKnown is set (inside fetchOnce.Do, read after it) when the skip
	// set came from the last successful answer because this run's call failed.
	usedLastKnown bool

	partialFiles   atomic.Int64
	partialFolders atomic.Int64
	unreadable     atomic.Int64
	missingAudio   atomic.Int64
	recentFiles    atomic.Int64

	mu                sync.Mutex
	partialSamples    []string
	unreadableSamples []string
	missingSamples    []string
	recentSamples     []string

	// held is what the run held back, by folder, for the Review page.
	held heldRun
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
// FAIL OPEN, but not blind. With no source installed or no torrents unfinished
// the set stays nil and nothing is skipped on this account, so a scan still
// works without Deluge. A source that errors (Deluge down, wrong password,
// timeout) leaves unknown which files belong to a download, and two things then
// stand in for the answer:
//
//   - the last SUCCESSFUL answer, kept across restarts for up to
//     lastKnownUnfinishedMaxAge. A torrent that was downloading when Deluge went
//     away is almost always still on that list, including one that has stalled for
//     hours, which is exactly what the quiet window below cannot see. Content
//     paths that finished meanwhile are skipped a little longer, never read
//     wrongly;
//   - the quiet window: audio files modified within degradedQuietWindow are held
//     back (holdRecent), the one cheap signal that a file is still being written.
//
// RESIDUAL RISK, narrower than it was: a torrent Deluge was never asked about
// (added during the outage, or an outage longer than the max age) that has stalled
// for longer than the quiet window is read. The audio gate then still holds the
// book unless its audio happens to read as complete (a fast-start, preallocated
// file can), so this is a reduction, not a proof. The error case is warned about
// once per run, in words that say which of these applies; the no-source case is
// silent because it is a configuration, not a fault.
func (d *scanDeferrals) ensureFetched(ctx context.Context, log logger.Logger, guards func() []string) {
	d.fetchOnce.Do(func() {
		src := currentUnfinishedSource()
		if src == nil {
			return
		}
		paths, err := fetchBounded(ctx, log, src, unfinishedFetchTimeout)
		if err != nil {
			d.fetchFailed = true
			prev, age, ok := recallUnfinished(ctx)
			if !ok {
				log.Warn("Partial-download check unavailable (%v): files in torrents that are still downloading are NOT being skipped on this scan, and there is no recent answer to fall back on; only audio files modified in the last %s are held back, so a download that has stalled longer than that will be scanned", err, degradedQuietWindow)
				return
			}
			d.usedLastKnown = true
			log.Warn("Partial-download check unavailable (%v): using the list of unfinished torrents from %s ago (%d torrent(s)); files under them are skipped, and audio files modified in the last %s are also held back. A torrent that was not on that list and has stalled longer than that will be scanned",
				err, age.Round(time.Second), len(prev), degradedQuietWindow)
			d.install(prev, guards, log)
			return
		}
		rememberUnfinished(ctx, paths, log)
		d.install(paths, guards, log)
	})
}

// install builds the run's skip set from content paths and reports what it
// found. Shared by a fresh answer and a remembered one.
func (d *scanDeferrals) install(paths []string, guards func() []string, log logger.Logger) {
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
		// Deluge reports paths as IT sees them. If none of them exists here
		// (a container's mount, a different host), the set can never match a
		// file, and the scan would quietly read the partial downloads.
		if n := len(d.set.roots); countExistingRoots(d.set) == 0 {
			log.Warn("Partial-download check: none of the %d unfinished torrent content path(s) exists on this machine, so nothing can be skipped; Deluge may see a different filesystem than the app does", n)
		}
	}
}

// countExistingRoots is how many of the set's content paths exist on disk. A
// torrent that has not written its first piece has no file yet, so zero of a
// few is a hint, not proof; it is only ever a warning.
func countExistingRoots(s *unfinishedSet) int {
	n := 0
	for _, r := range s.roots {
		if _, err := os.Lstat(r.spelled); err == nil {
			n++
		}
	}
	return n
}

// abandonableFetches counts the goroutines fetchBounded has started and that
// have not returned yet, including the ones it stopped waiting for.
var abandonableFetches sync.WaitGroup

// WaitAbandonedFetchesForTest blocks until every goroutine fetchBounded started
// has returned, or until timeout, and reports whether they all did. A fetch that
// ends by the caller's context or by its time bound leaves its goroutine behind
// by design (see fetchBounded), so a test that tears down shared state (the
// config, the store) must wait for it first or the goroutine reads that state
// while the test rewrites it. Production code never calls this.
func WaitAbandonedFetchesForTest(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		abandonableFetches.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// fetchBounded runs src under a HARD time bound. Passing the context down is not
// enough: the Deluge client holds its mutex across the login and list round
// trips and is shared process-wide, so a call can sit behind another caller's
// stalled request and ignore its context. The call runs in a goroutine and the
// caller stops waiting at the deadline, abandoning the goroutine (buffered
// channel, so it never blocks on send) the way bookfileaudio's boundedProbe
// abandons a stuck probe.
func fetchBounded(ctx context.Context, log logger.Logger, src UnfinishedDownloadsFunc, bound time.Duration) ([]string, error) {
	fctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	type result struct {
		paths []string
		err   error
	}
	ch := make(chan result, 1)
	// Counted so a test can wait for a fetch this call abandons
	// (WaitAbandonedFetchesForTest). The production bound is unchanged: nothing
	// in this function waits on the count.
	abandonableFetches.Add(1)
	go func() {
		defer abandonableFetches.Done()
		paths, err := src(fctx, log)
		ch <- result{paths, err}
	}()
	select {
	case r := <-ch:
		return r.paths, r.err
	case <-fctx.Done():
		return nil, fmt.Errorf("torrent list did not answer within %s: %w", bound, fctx.Err())
	}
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
		d.held.add(database.HeldNote{Kind: database.HeldDownloading}, path)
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
	d.held.add(database.HeldNote{Kind: database.HeldRecent}, path)
	d.mu.Lock()
	if len(d.recentSamples) < deferralSampleSize {
		d.recentSamples = append(d.recentSamples, logger.SanitizeLogValue(path))
	}
	d.mu.Unlock()
}

func (d *scanDeferrals) noteUnreadable(path string) {
	d.unreadable.Add(1)
	d.held.add(database.HeldNote{Kind: database.HeldUnreadable}, path)
	d.mu.Lock()
	if len(d.unreadableSamples) < deferralSampleSize {
		d.unreadableSamples = append(d.unreadableSamples, logger.SanitizeLogValue(path))
	}
	d.mu.Unlock()
}

func (d *scanDeferrals) noteMissingAudio(files []string, why error) {
	d.missingAudio.Add(1)
	d.held.add(database.HeldNote{Kind: database.HeldMissingAudio, Reason: why.Error()}, files...)
	d.mu.Lock()
	if len(d.missingSamples) < deferralSampleSize {
		d.missingSamples = append(d.missingSamples, logger.SanitizeLogValue(why.Error()))
	}
	d.mu.Unlock()
}

// checkNoGap is fileops.CheckNoGap; a variable for tests whose books are empty
// files given a real book's size.
var checkNoGap = fileops.CheckNoGap

// newBookMissingAudio reports, as an error wrapping fileops.ErrAudioGap, that a
// book the scan is about to create has a file with part of its audio missing.
//
// It is the check that needs no download client. The torrent list says nothing
// about a torrent that was removed half way, is wrongly shown as finished, was
// uploaded with the gaps in it, or whose files were copied somewhere else, and
// such a file reads as whole: its tags are there and so is its full length. Found on prod 2026-12-22 in 121
// books.
//
// Only new books outside the library are judged. A book or file the app already
// has, or one already in the library, mostly plays, and leaving it out of a scan
// would hide it without repairing it. A lookup that fails counts as "has it".
// exts are the audio extensions a folder book is listed by.
func newBookMissingAudio(b *Book, exts []string) error {
	if root := libroot.Dir(); root != "" && pathutil.IsWithin(b.FilePath, root) {
		return nil
	}
	if !newFileHasNoBook(b.FilePath) {
		return nil
	}
	files := b.SegmentFiles
	if len(files) == 0 {
		files = b.directoryFiles
	}
	if len(files) == 0 {
		if fi, err := os.Stat(b.FilePath); err != nil {
			return nil
		} else if fi.IsDir() {
			files = listAudioFilesInDir(b.FilePath, exts)
		} else {
			files = []string{b.FilePath}
		}
	}
	for _, f := range files {
		// Any other error is for the reads that follow to report.
		gap := checkNoGap(f)
		if !errors.Is(gap, fileops.ErrAudioGap) {
			continue
		}
		if rows, err := getStore().BookFilesAtPath(f); err != nil || len(rows) > 0 {
			return nil
		}
		return gap
	}
	return nil
}

// skipFolder reports whether folder belongs to an unfinished torrent and, when
// it does, counts it as deferred. The caller `continue`s past it INSIDE its
// folder loop and records the folder as done for resume purposes, since the
// next run looks at it again anyway.
//
// This is by content path, never by a torrent's save_path: a save_path is
// shared with every finished torrent saved beside it.
func (d *scanDeferrals) skipFolder(folder string) bool {
	set := d.unfinished()
	if set == nil || !set.covers(folder) {
		return false
	}
	d.notePartial(folder, true)
	return true
}

// DeferralTally is what one scan run left for a later scan, for the scan
// operation's result: the log lines say the same, but a count a person can read
// without the log is how "my torrent never showed up" gets answered. Every item
// is picked up by the first scan that finds it settled; none is an error.
type DeferralTally struct {
	// PartialFiles and PartialFolders were skipped because they belong to a
	// torrent still below 100% (or, with UsedLastKnownList, that was when Deluge
	// last answered).
	PartialFiles   int `json:"partial_files"`
	PartialFolders int `json:"partial_folders"`
	// RecentFiles were held back for being written in the last
	// degradedQuietWindow while Deluge could not be asked.
	RecentFiles int `json:"recent_files"`
	// UnreadableNew are new files whose tags and audio could not be read, so no
	// book was created.
	UnreadableNew int `json:"unreadable_new"`
	// MissingAudioNew are new books not created because part of a file's audio
	// is missing (newBookMissingAudio).
	MissingAudioNew int `json:"missing_audio_new,omitempty"`
	// UsedLastKnownList: Deluge did not answer this run and the skip set is the
	// last answer, not a fresh one.
	UsedLastKnownList bool `json:"used_last_known_list,omitempty"`
}

// Empty reports whether the run deferred nothing and used no stand-in answer.
func (t DeferralTally) Empty() bool { return t == DeferralTally{} }

func (d *scanDeferrals) tally() DeferralTally {
	return DeferralTally{
		PartialFiles:      int(d.partialFiles.Load()),
		PartialFolders:    int(d.partialFolders.Load()),
		RecentFiles:       int(d.recentFiles.Load()),
		UnreadableNew:     int(d.unreadable.Load()),
		MissingAudioNew:   int(d.missingAudio.Load()),
		UsedLastKnownList: d.usedLastKnown,
	}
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
	if n := d.missingAudio.Load(); n > 0 {
		d.mu.Lock()
		sample := strings.Join(d.missingSamples, "; ")
		d.mu.Unlock()
		log.Warn("Deferred %d new book(s) with part of their audio missing, so no book was created for them; a later scan picks them up once the download is complete, and one that never completes needs a new copy (sample: %s)",
			n, sample)
	}
}
