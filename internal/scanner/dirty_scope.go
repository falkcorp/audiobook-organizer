// file: internal/scanner/dirty_scope.go
// guid: 5d0e7b1c-2a43-4c8f-9b6e-7f13a8c2d490

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"golang.org/x/sync/errgroup"
)

// dirtyScopeSampleSize bounds how many dropped folders the scan log names.
const dirtyScopeSampleSize = 5

// scopeVerdict is why a dirty folder is in or out of scope. The three drop
// reasons are separate verdicts because they have different remedies: no root
// matching is "add an import path", resolving outside a root is a symlink the
// operator may not know about, and an unresolvable path is a broken mount.
type scopeVerdict int

const (
	// scopeIn: the folder is a root or under one, as spelled and resolved.
	scopeIn scopeVerdict = iota
	// scopeNoRootMatch: no root contains the folder as it is spelled (this
	// also covers an empty or relative folder).
	scopeNoRootMatch
	// scopeOutsideRoot: the folder is under a root as spelled, but its
	// symbolic links resolve it to a place outside that root.
	scopeOutsideRoot
	// scopeUnresolvable: the folder is under a root as spelled but could not
	// be resolved (a link cycle, an unreadable ancestor); it fails closed.
	scopeUnresolvable
)

// dropTally counts dropped dirty folders by reason and keeps a bounded sample.
type dropTally struct {
	noRootMatch  int
	outsideRoot  int
	unresolvable int
	sample       []string
}

func (t *dropTally) total() int { return t.noRootMatch + t.outsideRoot + t.unresolvable }

func (t *dropTally) add(dir string, v scopeVerdict) {
	switch v {
	case scopeNoRootMatch:
		t.noRootMatch++
	case scopeOutsideRoot:
		t.outsideRoot++
	case scopeUnresolvable:
		t.unresolvable++
	default:
		return
	}
	if len(t.sample) < dirtyScopeSampleSize {
		t.sample = append(t.sample, dir)
	}
}

// scopeRoot is one folder the scanner is allowed to walk for a dirty book:
// the spelling it was configured under and where it resolves on disk.
type scopeRoot struct {
	spelled  string
	resolved string
}

// dirtyFolderScope is the set of places a dirty-book folder may be added to a
// scan from: an enabled import path, the library root, the iTunes media root.
//
// A dirty folder is the parent directory of any book flagged needs_rescan, so
// its location is whatever the book row says, not anything the operator
// configured. Organize marks BOTH the source and the library copy
// needs_rescan, and a book row's path can sit anywhere a torrent client saved
// it. Before this scope existed, every such folder was appended to the scan,
// and the scheduled library.scan walked 8,702 folders with two import paths
// enabled, reaching a download client's unfinished-torrent folders.
type dirtyFolderScope struct {
	roots []scopeRoot
}

// newDirtyFolderScope builds the scope from the configured root spellings.
// Empty and relative entries are ignored (a relative root is a working-
// directory accident, not a place). A root that cannot be resolved on disk
// admits nothing, and a root that resolves to the top of the filesystem is
// ignored, since it would admit every absolute path.
//
// warn reports a root that was dropped; nil discards the report. The scan passes
// its logger's Warn; a per-request caller passes nil so a bad root is reported
// once per scan rather than once per click.
func newDirtyFolderScope(roots []string, warn func(format string, args ...any)) *dirtyFolderScope {
	if warn == nil {
		warn = func(string, ...any) {}
	}
	s := &dirtyFolderScope{}
	seen := make(map[string]struct{}, len(roots))
	for _, r := range roots {
		if r == "" || !filepath.IsAbs(r) {
			continue
		}
		spelled := filepath.Clean(r)
		if _, dup := seen[spelled]; dup {
			continue
		}
		seen[spelled] = struct{}{}
		resolved, err := pathutil.ResolveExistingPrefix(spelled)
		if err != nil {
			warn("Dirty-folder scope: root %s cannot be resolved and admits no dirty folders: %s",
				logger.SanitizeLogValue(spelled), logger.SanitizeLogValue(err.Error()))
			continue
		}
		if filepath.Dir(resolved) == resolved {
			warn("Dirty-folder scope: root %s resolves to the filesystem root and is ignored: it would admit every folder",
				logger.SanitizeLogValue(spelled))
			continue
		}
		s.roots = append(s.roots, scopeRoot{spelled: spelled, resolved: resolved})
	}
	return s
}

// classify says whether dir is a root or lies under one, both as spelled and
// with its symbolic links resolved, and if not, why not. Both legs must hold for
// the SAME root: a link under a root that points outside it is out of scope, and
// so is a path that is only under a root once a link is followed. A dir that
// cannot be resolved (a link cycle, an unreadable ancestor) fails closed.
//
// This is the same two-leg test fileops.checkAllowed applies to request-
// supplied paths, narrowed to the roots a scan is actually fed from: fileops'
// own allow-list also holds the folder-browser's default prefixes (/home,
// /mnt, ...), which would admit nearly every download folder.
func (s *dirtyFolderScope) classify(dir string) scopeVerdict {
	if dir == "" || !filepath.IsAbs(dir) {
		return scopeNoRootMatch
	}
	clean := filepath.Clean(dir)
	var candidates []scopeRoot
	for _, r := range s.roots {
		if pathutil.IsWithin(clean, r.spelled) {
			candidates = append(candidates, r)
		}
	}
	if len(candidates) == 0 {
		return scopeNoRootMatch
	}
	resolved, err := pathutil.ResolveExistingPrefix(clean)
	if err != nil {
		return scopeUnresolvable
	}
	for _, r := range candidates {
		if pathutil.IsWithin(resolved, r.resolved) {
			return scopeIn
		}
	}
	return scopeOutsideRoot
}

// holdsRoot reports whether dir is a root or has one below it.
func (s *dirtyFolderScope) holdsRoot(dir string) bool {
	for _, r := range s.roots {
		if pathutil.IsWithin(r.spelled, dir) || pathutil.IsWithin(r.resolved, dir) {
			return true
		}
	}
	return false
}

// contains reports whether dir is in scope (classify == scopeIn).
func (s *dirtyFolderScope) contains(dir string) bool { return s.classify(dir) == scopeIn }

// partition splits dirty into the folders in scope, keeping the input order,
// and tallies the rest by reason. Resolving a folder is a handful of lstat
// calls, so this stays a plain loop: it is not DB, network or CPU work, and a
// worker pool would only add ordering and locking for no wall-clock gain.
func (s *dirtyFolderScope) partition(dirty []string) (kept []string, dropped dropTally) {
	for _, d := range dirty {
		if v := s.classify(d); v == scopeIn {
			kept = append(kept, d)
		} else {
			dropped.add(d, v)
		}
	}
	return kept, dropped
}

// scopeRootsFor lists the places a dirty folder may come from: every enabled
// import path, the library root and the iTunes media root. The scan and the
// force-rescan handler both build their scope from it, so they cannot disagree
// about which folders a scan would walk.
func scopeRootsFor(importPaths []roots.ImportRoot, cfg *config.Config) []string {
	var out []string
	for _, ip := range importPaths {
		if ip.Enabled {
			out = append(out, ip.Path)
		}
	}
	return append(out, libroot.Dir(), cfg.ITunes.MediaRoot)
}

// dirtyScopeRoots lists the configured places a dirty folder may come from for
// a scan. A failure to read the import paths leaves them out (so fewer folders
// are admitted, never more) and is logged. It also warns when
// itunes.media_root is set to something that is not an absolute local path: the
// scope ignores such a root without a word otherwise, and every iTunes-side
// dirty folder is then dropped.
func (ss *ScanService) dirtyScopeRoots(log logger.Logger) []string {
	importPaths, err := roots.Installed().List(context.Background())
	if err != nil {
		log.Warn("Dirty-folder scope: cannot read import paths, admitting only the library and iTunes roots: %v", err)
	}
	cfg := ss.config()
	if mr := cfg.ITunes.MediaRoot; mr != "" && !filepath.IsAbs(mr) {
		log.Warn("Dirty-folder scope: itunes.media_root %s is not an absolute local path (a URL, a relative path or another OS's spelling), so it is ignored and no iTunes folder can join a scan through its dirty books",
			logger.SanitizeLogValue(mr))
	}
	return scopeRootsFor(importPaths, cfg)
}

// DirtyFolderInScope reports whether a scan would walk dir if a book in it were
// flagged needs_rescan: whether it is under an enabled import path, the library
// root or the iTunes root. The force-rescan endpoint asks it before flagging a
// book, because a flag on a book outside the scope is silently never acted on.
//
// A failure to read the import paths is returned, not folded into "out of
// scope": at request time that would tell the user their book is outside every
// root when the truth is that the answer is unknown.
func (ss *ScanService) DirtyFolderInScope(dir string) (bool, error) {
	importPaths, err := roots.Installed().List(context.Background())
	if err != nil {
		return false, fmt.Errorf("read import paths: %w", err)
	}
	return newDirtyFolderScope(scopeRootsFor(importPaths, ss.config()), nil).contains(dir), nil
}

// config is the settings snapshot this service reads: the injected source, or
// config.Snapshot (a value copy taken under the config read lock).
//
// Not config.Get: internal/arch's TestConfigCOWReadersWaitForTestWriters
// refuses a production Get() while the scanner package still has direct test
// writers of config.AppConfig, and Snapshot reads the same mirror those
// writers assign. It must not be &config.AppConfig either, which is the
// unsynchronised legacy global.
func (ss *ScanService) config() *config.Config {
	if ss.cfg != nil {
		return ss.cfg()
	}
	snap := config.Snapshot()
	return &snap
}

// mergeDirtyFolders appends to foldersToScan every dirty folder that is in
// scope and not already listed, and logs how many were dropped, by reason, with
// a sample. It returns the extended list. A folder that holds a configured root
// is marked in origin.directOnly, so one book lying loose in a root does not
// walk the whole of it.
func (ss *ScanService) mergeDirtyFolders(foldersToScan, dirtyFolders []string, origin scanRootOrigin, log logger.Logger) []string {
	scope := newDirtyFolderScope(ss.dirtyScopeRoots(log), log.Warn)
	kept, dropped := scope.partition(dirtyFolders)

	if n := dropped.total(); n > 0 {
		clean := make([]string, len(dropped.sample))
		for i, d := range dropped.sample {
			clean[i] = logger.SanitizeLogValue(d)
		}
		log.Info("Dirty-folder scope: dropped %d of %d dirty folders (%d under no enabled import path, library root or iTunes root as spelled; %d resolving outside the root they are under; %d that could not be resolved); sample: %s",
			n, len(dirtyFolders), dropped.noRootMatch, dropped.outsideRoot, dropped.unresolvable, strings.Join(clean, "; "))
	}

	folderSet := make(map[string]bool, len(foldersToScan))
	for _, f := range foldersToScan {
		folderSet[filepath.Clean(f)] = true
	}
	// Only probe newly added book folders. Preserve configured and explicit
	// roots for normal outage reporting. Keep the dirty flag so a temporarily
	// disconnected library is eligible again when it returns.
	candidates := kept[:0]
	for _, df := range kept {
		key := filepath.Clean(df)
		if !folderSet[key] {
			folderSet[key] = true
			candidates = append(candidates, df)
		}
	}
	missing := make([]bool, len(candidates))
	var probes errgroup.Group
	probes.SetLimit(min(8, runtime.NumCPU()))
	for i, dir := range candidates {
		probes.Go(func() error {
			fi, err := os.Stat(dir)
			missing[i] = os.IsNotExist(err) || err == nil && !fi.IsDir()
			return nil
		})
	}
	_ = probes.Wait()
	added := 0
	for i, dir := range candidates {
		if missing[i] {
			origin.skipped.Add(1)
			continue
		}
		if scope.holdsRoot(dir) {
			origin.directOnly[filepath.Clean(dir)] = struct{}{}
		}
		foldersToScan = append(foldersToScan, dir)
		added++
	}
	log.Info("Found %d folders with dirty books: %d in scope, %d added to this scan", len(dirtyFolders), len(kept), added)
	return foldersToScan
}
