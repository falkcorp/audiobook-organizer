// file: internal/scanner/dirty_scope.go
// version: 1.0.0
// guid: 5d0e7b1c-2a43-4c8f-9b6e-7f13a8c2d490
// last-edited: 2026-12-02

package scanner

import (
	"path/filepath"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// dirtyScopeSampleSize bounds how many dropped folders the scan log names.
const dirtyScopeSampleSize = 5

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
func newDirtyFolderScope(roots []string, log logger.Logger) *dirtyFolderScope {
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
			log.Warn("Dirty-folder scope: root %s cannot be resolved and admits no dirty folders: %s",
				logger.SanitizeLogValue(spelled), logger.SanitizeLogValue(err.Error()))
			continue
		}
		if filepath.Dir(resolved) == resolved {
			log.Warn("Dirty-folder scope: root %s resolves to the filesystem root and is ignored: it would admit every folder",
				logger.SanitizeLogValue(spelled))
			continue
		}
		s.roots = append(s.roots, scopeRoot{spelled: spelled, resolved: resolved})
	}
	return s
}

// contains reports whether dir is a root or lies under one, both as spelled
// and with its symbolic links resolved. Both legs must hold for the SAME root:
// a link under a root that points outside it is out of scope, and so is a
// path that is only under a root once a link is followed. A dir that cannot be
// resolved (a link cycle, an unreadable ancestor) fails closed.
//
// This is the same two-leg test fileops.checkAllowed applies to request-
// supplied paths, narrowed to the roots a scan is actually fed from: fileops'
// own allow-list also holds the folder-browser's default prefixes (/home,
// /mnt, ...), which would admit nearly every download folder.
func (s *dirtyFolderScope) contains(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	clean := filepath.Clean(dir)
	var candidates []scopeRoot
	for _, r := range s.roots {
		if pathutil.IsWithin(clean, r.spelled) {
			candidates = append(candidates, r)
		}
	}
	if len(candidates) == 0 {
		return false
	}
	resolved, err := pathutil.ResolveExistingPrefix(clean)
	if err != nil {
		return false
	}
	for _, r := range candidates {
		if pathutil.IsWithin(resolved, r.resolved) {
			return true
		}
	}
	return false
}

// partition splits dirty into the folders in scope and those outside it,
// keeping the input order. Resolving a folder is a handful of lstat calls, so
// this stays a plain loop: it is not DB, network or CPU work, and a worker
// pool would only add ordering and locking for no wall-clock gain.
func (s *dirtyFolderScope) partition(dirty []string) (kept, dropped []string) {
	for _, d := range dirty {
		if s.contains(d) {
			kept = append(kept, d)
		} else {
			dropped = append(dropped, d)
		}
	}
	return kept, dropped
}

// dirtyScopeRoots lists the configured places a dirty folder may come from.
// A failure to read the import paths leaves them out (so fewer folders are
// admitted, never more) and is logged.
func (ss *ScanService) dirtyScopeRoots(log logger.Logger) []string {
	var roots []string
	importPaths, err := ss.db.GetAllImportPaths()
	if err != nil {
		log.Warn("Dirty-folder scope: cannot read import paths, admitting only the library and iTunes roots: %v", err)
	}
	for _, ip := range importPaths {
		if ip.Enabled {
			roots = append(roots, ip.Path)
		}
	}
	cfg := ss.config()
	roots = append(roots, cfg.RootDir, cfg.ITunes.MediaRoot)
	return roots
}

// config is the settings snapshot this service reads: the injected source, or
// the live one.
func (ss *ScanService) config() *config.Config {
	if ss.cfg != nil {
		return ss.cfg()
	}
	return &config.AppConfig
}

// mergeDirtyFolders appends to foldersToScan every dirty folder that is in
// scope and not already listed, and logs how many were dropped with a sample.
// It returns the extended list.
func (ss *ScanService) mergeDirtyFolders(foldersToScan, dirtyFolders []string, log logger.Logger) []string {
	scope := newDirtyFolderScope(ss.dirtyScopeRoots(log), log)
	kept, dropped := scope.partition(dirtyFolders)

	if len(dropped) > 0 {
		sample := dropped
		if len(sample) > dirtyScopeSampleSize {
			sample = sample[:dirtyScopeSampleSize]
		}
		clean := make([]string, len(sample))
		for i, d := range sample {
			clean[i] = logger.SanitizeLogValue(d)
		}
		log.Info("Dirty-folder scope: dropped %d of %d dirty folders outside every enabled import path, the library root and the iTunes root (sample: %s)",
			len(dropped), len(dirtyFolders), strings.Join(clean, "; "))
	}

	folderSet := make(map[string]bool, len(foldersToScan))
	for _, f := range foldersToScan {
		folderSet[f] = true
	}
	added := 0
	for _, df := range kept {
		if !folderSet[df] {
			folderSet[df] = true
			foldersToScan = append(foldersToScan, df)
			added++
		}
	}
	log.Info("Found %d folders with dirty books: %d in scope, %d added to this scan", len(dirtyFolders), len(kept), added)
	return foldersToScan
}
