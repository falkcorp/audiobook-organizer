// file: internal/scanner/pending.go
// guid: 84b069ea-9f37-48dc-8c02-1f3a392b2e16

package scanner

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"golang.org/x/sync/errgroup"
)

// pendingSettle is how long a folder whose files changed since discovery is
// parked before the next look: long enough for a copy or download to finish,
// short enough that a library import is not visibly delayed.
const pendingSettle = 10 * time.Minute

// pendingFutureSlack is how far past now a file's mtime may be before it is
// treated as a bad clock (a tagger or copy that stamped the year 3870) rather
// than as "changed after discovery". Such a file can never look older than
// the folder's LastSeen, so comparing it would park the folder forever.
const pendingFutureSlack = 24 * time.Hour

// PendingDeferral is the cause a batch gives Finish for a folder that is not
// ready to read: DrainPending parks it until Until (DeferScanPending) without
// charging an attempt. Files, when non-nil, is the folder's snapshot as it is
// on disk now, replacing the stale one.
type PendingDeferral struct {
	Until time.Time
	Files []database.ScanPendingFile
}

func (d *PendingDeferral) Error() string {
	return "pending folder not ready until " + d.Until.UTC().Format(time.RFC3339)
}

// pendingReady runs after claiming, before reading tags: the folder's files
// must be exactly the snapshot discovery took (same size and mtime, none
// written after discovery), so a file still being copied is never read half
// done. A folder that differs is parked with a fresh snapshot (a non-nil
// deferral), so it settles and comes back instead of failing this check
// forever.
//
// It does NOT apply the rescan-age gate (MinRescanAgeHours). That gate is
// only for files the library already has a scan-cache entry for, and the
// pipeline applies it there (classifySkipFile); a new file is read at once
// (config.go). Applying it to every pending file here parked every folder our
// own tag write-backs had touched for 6 days, at the head of the queue
// (2026-12-21).
func pendingReady(ctx context.Context, row database.ScanPending, now time.Time) (bool, *PendingDeferral, error) {
	changed := false
	var current []database.ScanPendingFile
	for _, file := range row.Files {
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		info, err := os.Stat(file.Path)
		if errors.Is(err, os.ErrNotExist) {
			changed = true
			continue
		}
		if err != nil {
			return false, nil, err
		}
		mtime := info.ModTime()
		cur := file
		cur.Size, cur.Mtime = info.Size(), mtime.Unix()
		if !info.Mode().IsRegular() {
			changed = true
			continue
		}
		current = append(current, cur)
		future := mtime.After(now.Add(pendingFutureSlack))
		if info.Size() != file.Size || mtime.Unix() != file.Mtime || (!future && !row.LastSeen.IsZero() && mtime.After(row.LastSeen)) {
			changed = true
		}
	}
	if changed || len(row.Files) == 0 {
		if current == nil {
			current = []database.ScanPendingFile{}
		}
		return false, &PendingDeferral{Until: now.Add(pendingSettle), Files: current}, nil
	}
	return true, nil, nil
}

type pendingDirectOnly struct{}

// PendingBatch contains claimed folders. Finish is serialized so the caller
// can persist a single ordered progress snapshot after each disposition.
type PendingBatch struct {
	Rows   []database.ScanPending
	Finish func(row database.ScanPending, done bool, cause error) error
}

func (ss *ScanService) ProcessPending(ctx context.Context, req *ScanRequest, log logger.Logger, batch PendingBatch) error {
	if batch.Finish == nil {
		return errors.New("missing pending disposition handler")
	}
	// Avoid loading caches for folders that are still settling.
	ready := batch.Rows[:0:0]
	for _, row := range batch.Rows {
		ok, deferral, err := pendingReady(ctx, row, time.Now())
		switch {
		case err == nil && deferral == nil && ok:
			ready = append(ready, row)
			continue
		case err == nil && deferral != nil:
			err = deferral
		}
		if ferr := batch.Finish(row, false, err); ferr != nil {
			return ferr
		}
	}
	if len(ready) == 0 {
		return nil
	}
	batch.Rows = ready
	return ss.withScanSetup(ctx, "", req, log, &batch)
}

// pendingFolderWorkers is how many queued folders a batch scans at once: a
// quarter of concurrent_scans, at least one. Each folder's scan, probes and
// organize pass run under it, so this is the queue's real CPU width; an
// interactive scan still gets the full concurrent_scans.
func pendingFolderWorkers() int {
	return max(1, pendingWorkers()/4)
}

func pendingWorkers() int {
	if n := config.AppConfig.ConcurrentScans; n > 0 {
		return n
	}
	return 4
}

// Discovery lists changed files only. Include unchanged siblings too, matching
// the direct-child walk each claimed folder will receive.
func (ss *ScanService) pendingScanCache(ctx context.Context, folders []string, log logger.Logger) (map[string]database.ScanCacheEntry, error) {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(pendingWorkers())
	cache := make(map[string]database.ScanCacheEntry)
	var mu sync.Mutex
	for _, folder := range folders {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, err := os.ReadDir(folder)
			if err != nil {
				// Let the actual walk report the folder failure and retry it.
				log.Warn("Cannot preload scan cache for %s: %v", folder, err)
				return nil
			}
			paths := make([]string, 0, len(entries))
			for _, e := range entries {
				if e.Type().IsRegular() {
					paths = append(paths, filepath.Join(folder, e.Name()))
				}
			}
			subset, err := ss.db.GetScanCacheEntries(ctx, paths)
			if err != nil {
				return err
			}
			mu.Lock()
			maps.Copy(cache, subset)
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return cache, nil
}

func (b PendingBatch) process(ctx context.Context, scan func(context.Context, int) (bool, error)) error {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, pendingDirectOnly{}, true))
	defer cancel()
	// Claims are unique by folder. Direct children only keeps a parent's walk
	// out of a child's claim. The scanlock still serializes existing book updates
	// against concurrent applies and ownership matches across moved files.
	jobs := make(chan int, len(b.Rows))
	for i := range b.Rows {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var result error
	// Folders are the unit of parallelism: claims are unique by folder and most
	// folders hold one book, so the per-folder pool below them is mostly idle.
	// Three fixed workers left a 36,000-folder backlog at ~50 folders a minute;
	// the full concurrent_scans width that replaced them (48 on prod) drained
	// it with ~30 cores busy and every page waiting behind it. The queue is
	// background work, so it takes a quarter of the scan width.
	workers := pendingFolderWorkers()
	for range min(workers, len(b.Rows)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				row := b.Rows[i]
				done := false
				ready, deferral, err := pendingReady(ctx, row, time.Now())
				switch {
				case err != nil:
				case deferral != nil:
					err = deferral
				case ready:
					done, err = scan(ctx, i)
				}
				mu.Lock()
				if err := b.Finish(row, done, err); err != nil {
					result = errors.Join(result, err)
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(result, ctx.Err())
}

// PendingFolderGuess supplies a synthetic extension so a dot in a folder
// name survives the filename parser. It reads no tags.
func PendingFolderGuess(folder, root string) (string, string) {
	book := Book{FilePath: folder + ".mp3"}
	extractInfoFromPath(&book)
	if book.Title == "" {
		book.Title = filepath.Base(folder)
	}
	parent := filepath.Dir(folder)
	if parent != root && filepath.Dir(parent) == root {
		return book.Title, filepath.Base(parent)
	}
	return book.Title, ""
}
