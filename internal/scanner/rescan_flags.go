// file: internal/scanner/rescan_flags.go
// guid: c85d1f3a-60b7-4a2e-b9f4-2e7d08a61c53

package scanner

import (
	"context"
	"runtime"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// rescanFlagStore lists the books flagged for a rescan and takes a flag back.
// It is asserted, not part of scanServiceStore, like fileScanCacheStamper.
type rescanFlagStore interface {
	GetFlaggedBooks(ctx context.Context) ([]database.FlaggedBook, error)
	ClearRescanFlagIfUntouched(b database.FlaggedBook) (bool, error)
}

// rescanFlags follows the flagged books through one library walk.
//
// The flag of a book of several files used to stay for good: the walk decides
// per file, found every file unchanged and queued nothing, and only processing
// a book clears its flag. Its folder then joined every scan (25,459 folders on
// prod, 2026-12-24). A book whose files were all walked and found unchanged has
// nothing left to read, so its flag is cleared here. A book with a file that is
// changed, missing or outside the walk keeps it.
type rescanFlags struct {
	store     rescanFlagStore
	books     []database.FlaggedBook
	unchanged map[string]bool // file of a flagged book -> walked, unchanged
}

// loadRescanFlags returns the flagged books and the folders to walk for them.
// The flags are nil for a store that cannot clear one.
func (ss *ScanService) loadRescanFlags(ctx context.Context) (*rescanFlags, []string, error) {
	st, ok := database.AsCapability[rescanFlagStore](ss.db)
	if !ok {
		dirs, err := ss.db.GetDirtyBookFoldersContext(ctx)
		return nil, dirs, err
	}
	books, err := st.GetFlaggedBooks(ctx)
	if err != nil {
		return nil, nil, err
	}
	f := &rescanFlags{store: st, books: books, unchanged: map[string]bool{}}
	for i := range books {
		for _, path := range books[i].Files {
			f.unchanged[path] = false
		}
	}
	return f, database.FlaggedBookFolders(books), nil
}

func (f *rescanFlags) foundUnchanged(path string) {
	if f == nil {
		return
	}
	if _, ok := f.unchanged[path]; ok {
		f.unchanged[path] = true
	}
}

func (f *rescanFlags) settled(b *database.FlaggedBook) bool {
	for _, path := range b.Files {
		if !f.unchanged[path] {
			return false
		}
	}
	return len(b.Files) > 0
}

// clearSettled clears the flags of the settled books. Each worker writes a
// different book. A flag that could not be cleared costs one more walk of its
// folder, so it is logged and the scan goes on.
func (f *rescanFlags) clearSettled(ctx context.Context, log logger.Logger) error {
	if f == nil {
		return nil
	}
	var cleared, failed atomic.Int64
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(runtime.NumCPU())
	for i := range f.books {
		if work.Err() != nil {
			break
		}
		if !f.settled(&f.books[i]) {
			continue
		}
		group.Go(func() error {
			if err := work.Err(); err != nil {
				return err
			}
			ok, err := f.store.ClearRescanFlagIfUntouched(f.books[i])
			switch {
			case err != nil:
				if failed.Add(1) == 1 {
					log.Warn("Rescan flag of book %s not cleared: %v", f.books[i].ID, err)
				}
			case ok:
				if n := cleared.Add(1); n%1000 == 0 {
					log.UpdateProgress(0, 0, "Clearing the rescan marks of unchanged books")
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	if len(f.books) > 0 {
		log.Info("Rescan flags: %d flagged books, %d cleared because every file is unchanged, %d not cleared by an error",
			len(f.books), cleared.Load(), failed.Load())
	}
	return ctx.Err()
}
