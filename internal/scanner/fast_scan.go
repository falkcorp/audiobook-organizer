// file: internal/scanner/fast_scan.go
// guid: f3505e22-ec3a-4d67-9147-833918a65a6d

package scanner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/sync/errgroup"
)

type FastScanResult struct {
	TotalOnDisk    int `json:"total_on_disk"`
	KnownUnchanged int `json:"known_unchanged"`
	New            int `json:"new"`
	Changed        int `json:"changed"`
	Dirty          int `json:"dirty"`
	Leftover       int `json:"leftover"`
	Missing        int `json:"missing"`
	PendingFolders int `json:"pending_folders"`
	// LeftAloneFolders were not queued: an earlier scan left LeftAloneFiles of
	// their files alone, and nothing it decided on has changed (left_alone.go).
	LeftAloneFolders int      `json:"left_alone_folders"`
	LeftAloneFiles   int      `json:"left_alone_files"`
	RootUnreadable   []string `json:"root_unreadable,omitempty"`
	IDs              []string `json:"-"`
}

func fastReason(cache map[string]database.ScanCacheEntry, path string, size, mtime int64, full bool) string {
	entry, ok := cache[path]
	switch {
	case full:
		return "changed"
	case !ok:
		return "new"
	case entry.NeedsRescan:
		return "dirty"
	case entry.Size != size || entry.Mtime != mtime:
		return "changed"
	default:
		return ""
	}
}

// Walk each top-level subtree with one worker. No store mutations until the
// entire root succeeds. A missing mount must never look like mass removal.
func walkFastRoot(ctx context.Context, root string, supported []string, cache map[string]database.ScanCacheEntry, full, directOnly bool, skip func(string) bool, skipFile func(string, fs.DirEntry) bool, log logger.Logger) (map[string]database.ScanPendingFile, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	exts := map[string]bool{}
	for _, ext := range supported {
		exts[strings.ToLower(ext)] = true
	}
	app := appdirs.Current()
	files := map[string]database.ScanPendingFile{}
	var mu sync.Mutex
	var count, left atomic.Int64
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(min(8, runtime.NumCPU()))
	visit := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := work.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if isExcludedPath(path) || pathutil.ShouldSkipDir(root, path, app) || skip(path) {
				return filepath.SkipDir
			}
			// Between folders the walk holds nothing: wait here while the backup
			// (or the operator pause) holds the run.
			return tasks.AwaitUnpaused(work)
		}
		if !d.Type().IsRegular() || !exts[strings.ToLower(filepath.Ext(path))] || isExcludedPath(path) || skipFile(path, d) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f := database.ScanPendingFile{Path: path, Size: info.Size(), Mtime: info.ModTime().Unix()}
		f.Reason = fastReason(cache, path, f.Size, f.Mtime, full)
		mu.Lock()
		files[path] = f
		mu.Unlock()
		if f.Reason != "" {
			left.Add(1)
		}
		if n := count.Add(1); n%1000 == 0 {
			log.UpdateProgress(0, 0, fmt.Sprintf("Walked %d files (%d new or changed)", n, left.Load()))
		}
		return nil
	}
	for _, entry := range entries {
		if work.Err() != nil {
			break
		}
		if directOnly && entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		group.Go(func() error {
			if entry.IsDir() {
				return filepath.WalkDir(path, visit)
			}
			return visit(path, entry, nil)
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return files, ctx.Err()
}

func (ss *ScanService) PerformFastScan(ctx context.Context, req *ScanRequest, log logger.Logger) (FastScanResult, error) {
	var out FastScanResult
	queue, ok := ss.db.(database.ScanPendingStore)
	if !ok {
		return out, errors.New("pending scan store unavailable")
	}
	full := req.ForceUpdate != nil && *req.ForceUpdate
	roots, err := ss.determineFoldersToScan(req.FolderPath, full, req.IncludeRootDir != nil && *req.IncludeRootDir, log)
	if err != nil {
		return out, err
	}
	origin := rootOrigin(roots, req.FolderPath, false)
	// A scan of one named folder stays in it (see withScanSetup). The flagged
	// books are read before the cache: ForceBookRescan flags a book's files and
	// then the book, so the files of a book seen here are flagged in the cache.
	var flags *rescanFlags
	var dirty []string
	if !full && !origin.explicit {
		if flags, dirty, err = ss.loadRescanFlags(ctx); err != nil {
			return out, err
		}
	}
	cache, err := ss.db.GetScanCacheMapContext(ctx)
	if err != nil {
		return out, err
	}
	if !full && !origin.explicit {
		defer ss.reportSkippedDirty(origin, log)
		if len(dirty) > 0 {
			roots = ss.mergeDirtyFolders(roots, dirty, origin, log)
		}
	}
	ctx, deferrals, own := withScanDeferrals(ctx)
	if own {
		defer deferrals.reportSummary(log)
	}
	deferrals.ensureFetched(ctx, log, func() []string { return unfinishedGuardRoots(log) })
	var notes *leftAloneNotes
	if !full && !origin.explicit {
		notes = loadLeftAlone(ctx, ss.db, ss.config(), log)
	}
	held := loadHeldFolders(ctx, ss.db, log)
	defer func() { held.storeDownloading(ctx, log) }()
	roots = orderFoldersForResume(roots)
	checkpoint := folderDoneCheckpointer(req.Checkpoint, roots)
	ss.missingFiles.forget(cache)
	// Collapse overlapping dirty and import roots to avoid duplicate work.
	covered := map[string]bool{}
	for i, root := range roots {
		if err := startupCanceled(ctx, log, "fast walk"); err != nil {
			return out, err
		}
		root = filepath.Clean(root)
		if covered[root] {
			continue
		}
		nested := false
		for parent := filepath.Dir(root); parent != root; parent = filepath.Dir(parent) {
			if covered[parent] {
				nested = true
				break
			}
			if filepath.Dir(parent) == parent {
				break
			}
		}
		if nested {
			continue
		}
		// A folder walked for its own files alone covers none below it.
		direct := origin.walksDirectOnly(root)
		if !direct {
			covered[root] = true
		}
		if resumeSkips(req, root) || held.skipped(root, deferrals.skipFolder(root)) {
			continue
		}
		if ss.missingRoot(root, origin, log) {
			if origin.source(root) == "dirty" {
				continue
			}
			out.RootUnreadable = append(out.RootUnreadable, root)
			continue
		}
		// Files taken off their book stay out of the queue, and are not missing
		// either. The walk calls this from one goroutine per subtree.
		var takenOff sync.Map
		files, err := walkFastRoot(ctx, root, ss.config().SupportedExtensions, cache, full, direct,
			func(folder string) bool { return held.skipped(folder, deferrals.skipFolder(folder)) },
			func(path string, d fs.DirEntry) bool {
				if !takenOffItsBook(ss.db, path, d, log) {
					return false
				}
				takenOff.Store(path, true)
				return true
			}, log)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		var missing []string
		prefix := root + string(filepath.Separator)
		if root == string(filepath.Separator) {
			prefix = root
		}
		for path := range cache {
			if !strings.HasPrefix(path, prefix) || direct && filepath.Dir(path) != root {
				continue
			}
			if _, off := takenOff.Load(path); off {
				continue
			}
			if _, ok := files[path]; !ok && !isExcludedPath(path) && !deferrals.skipFolder(filepath.Dir(path)) {
				missing = append(missing, path)
			}
		}
		if err != nil || len(files) == 0 && len(missing) > 0 {
			// A dirty book directory can disappear between stat and walk.
			// Never infer missing files from an empty or failed walk.
			if origin.source(root) == "dirty" {
				if err == nil {
					origin.skipped.Add(1)
					continue
				}
				// A vanished child alone does not mean the folder is gone.
				if errors.Is(err, fs.ErrNotExist) && ss.missingRoot(root, origin, log) {
					continue
				}
			}
			log.Error("Cannot verify scan root %s (walk error: %v, audio files: %d)", root, err, len(files))
			out.RootUnreadable = append(out.RootUnreadable, root)
			continue
		}
		out.Missing += len(missing)
		ss.missingFiles.note(root, missing, files, log)
		out.TotalOnDisk += len(files)
		groups, whole := map[string][]database.ScanPendingFile{}, map[string][]database.ScanPendingFile{}
		for _, file := range files {
			folder := filepath.Dir(file.Path)
			whole[folder] = append(whole[folder], file)
			if file.Reason != "" {
				groups[folder] = append(groups[folder], file)
			}
		}
		listings := make(map[string]string, len(groups))
		for folder := range groups {
			if listings[folder], err = folderListing(whole[folder]); err != nil {
				return out, err
			}
		}
		settled := notes.settled(ctx, groups, listings)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out.LeftAloneFolders += len(settled)
		notes.dropGone(ctx, ss.db, root, direct, whole, log)
		held.dropSettled(ctx, root, direct, groups, log)
		for _, file := range files {
			if file.Reason != "" && settled[filepath.Dir(file.Path)] {
				out.LeftAloneFiles++
				continue
			}
			switch file.Reason {
			case "":
				out.KnownUnchanged++
				flags.foundUnchanged(file.Path)
				continue
			case "new":
				out.New++
			case "changed":
				out.Changed++
			case "dirty":
				out.Dirty++
			}
			out.Leftover++
		}
		for folder, group := range groups {
			if settled[folder] {
				continue
			}
			if err := queue.UpsertScanPending(ctx, database.ScanPending{FullSweep: full, Folder: folder, Root: root, Files: group, Listing: listings[folder]}); err != nil {
				if errors.Is(err, database.ErrScanPendingBusy) {
					continue
				}
				return out, err
			}
			out.IDs = append(out.IDs, database.ScanPendingID(folder))
		}
		if checkpoint != nil {
			checkpoint(i)
		}
	}
	if err := flags.clearSettled(ctx, log); err != nil {
		return out, err
	}
	slices.Sort(out.IDs)
	out.PendingFolders = len(out.IDs)
	if out.LeftAloneFolders > 0 {
		log.Info("scan walk summary: %d folder(s) not queued: an earlier scan left %d of their files alone on purpose, and neither they nor the books that decided it have changed",
			out.LeftAloneFolders, out.LeftAloneFiles)
	}
	log.UpdateProgress(out.TotalOnDisk, out.TotalOnDisk, fmt.Sprintf("Found %d new or changed files of %d, left %d folders alone as before; processing queued", out.Leftover, out.TotalOnDisk, out.LeftAloneFolders))
	return out, nil
}
