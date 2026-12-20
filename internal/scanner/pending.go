// file: internal/scanner/pending.go
// guid: 84b069ea-9f37-48dc-8c02-1f3a392b2e16

package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// pendingStable runs after claiming, before reading tags. A changed snapshot
// needs a new discovery pass. Deferring it must not consume a retry.
func pendingStable(ctx context.Context, row database.ScanPending, now time.Time) (bool, error) {
	cutoff, _ := rescanGateNow(now)
	for _, file := range row.Files {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		info, err := os.Stat(file.Path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		mtime := info.ModTime()
		if !info.Mode().IsRegular() || info.Size() != file.Size || mtime.Unix() != file.Mtime || mtime.Unix() > cutoff || (!row.LastSeen.IsZero() && mtime.After(row.LastSeen)) {
			return false, nil
		}
	}
	return len(row.Files) > 0, nil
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
	if len(batch.Rows) == 0 {
		return nil
	}
	return ss.withScanSetup(ctx, "", req, log, &batch)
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
	// Three fixed workers left a 36,000-folder backlog at ~50 folders a minute
	// on a host with far more cores; size it like every other scan pool.
	workers := config.AppConfig.ConcurrentScans
	if workers < 1 {
		workers = 4
	}
	for range min(workers, len(b.Rows)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				row := b.Rows[i]
				done := false
				stable, err := pendingStable(ctx, row, time.Now())
				if stable && err == nil {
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
