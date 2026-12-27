// file: internal/merge/stale_redirect.go
// guid: 18cd64b8-00ea-4c4d-af3b-4f1a0d87cc29

package merge

import (
	"errors"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// SyncRedirect says whether a book's ABS item forwards to another book.
type SyncRedirect struct {
	// Exists: the item forwards instead of being an item of its own.
	Exists bool
	// Dangling: it forwards to nothing. The chain is broken
	// (database.ErrSyncRedirectChainBroken) or ends at a book that no longer
	// exists. A survivor in the trash is not gone: it can be restored.
	Dangling bool
}

// ReadSyncRedirect reads the redirect of book id's sync item. A store with no
// sync layer has none.
func ReadSyncRedirect(store interface {
	GetBookByID(id string) (*database.Book, error)
}, id string) (SyncRedirect, error) {
	ids := database.AsSyncIdentityStore(store)
	if ids == nil {
		return SyncRedirect{}, nil
	}
	syncID, has, err := ids.GetSyncIDForBook(id)
	if err != nil {
		return SyncRedirect{}, fmt.Errorf("read sync id of %s: %w", id, err)
	}
	if !has {
		return SyncRedirect{}, nil
	}
	item, err := ids.ResolveSyncItem(syncID)
	if errors.Is(err, database.ErrSyncRedirectChainBroken) {
		return SyncRedirect{Exists: true, Dangling: true}, nil
	}
	if err != nil {
		return SyncRedirect{}, fmt.Errorf("resolve sync item of %s: %w", id, err)
	}
	if item == nil || item.SyncID == syncID {
		return SyncRedirect{}, nil
	}
	survivor, err := store.GetBookByID(item.CurrentBookID)
	if err != nil {
		return SyncRedirect{}, fmt.Errorf("read %s, the survivor %s redirects to: %w", item.CurrentBookID, id, err)
	}
	return SyncRedirect{Exists: true, Dangling: survivor == nil}, nil
}

// ListedBookStore is what MakeListed reads.
type ListedBookStore interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// MakeListed runs write, which turns book id into the row asListed makes of it,
// and removes the merge redirect on the book's ABS item when that row is one ABS
// lists as an item of its own with audio to play. It is the decision
// RestoreFromTrashLocked takes for a restored row, for a row that becomes
// listable later: a restore that brings a book back "imported" keeps the
// redirect, and without this nothing looks at it again once the book is
// "organized" (issue #5727).
//
// A dangling redirect goes whatever the row is. A row a merge retired
// (database.Book.IsRetired) otherwise keeps its redirect: it still is that other
// book.
//
// The redirect is removed before write, for the reason RestoreFromTrashLocked
// gives, and put back when write fails or reports that it wrote nothing. asListed
// runs on a copy of the row and must be a pure function of it.
//
// It takes LockMergeRMW when there is a redirect, so the caller must not hold it,
// nor a version-group lock. Holding the book (internal/booklock) is fine.
func MakeListed(store ListedBookStore, id string, asListed func(*database.Book), write func() (applied bool, err error)) error {
	redirect, err := ReadSyncRedirect(store, id)
	if err != nil {
		return err
	}
	if !redirect.Exists {
		_, err := write()
		return err
	}

	LockMergeRMW()
	defer UnlockMergeRMW()
	stale, err := redirectIsStale(store, id, asListed)
	if err != nil {
		return err
	}
	survivor := ""
	if stale {
		if survivor, err = clearRestoredRedirect(store, id); err != nil {
			return err
		}
	} else {
		mlog.Info("book=%s keeps its merge redirect: ABS will not list it as an item of its own, or it is still marked merged",
			logger.SanitizeLogValue(id))
	}
	applied, err := write()
	if err != nil || !applied {
		restoreRedirect(store, id, survivor)
		return err
	}
	if stale {
		dropRestoredPendingRepairs(store, id)
	}
	return nil
}

// redirectIsStale is MakeListed's decision, read under the merge lock.
func redirectIsStale(store ListedBookStore, id string, asListed func(*database.Book)) (bool, error) {
	redirect, err := ReadSyncRedirect(store, id)
	if err != nil || !redirect.Exists || redirect.Dangling {
		return redirect.Dangling, err
	}
	book, err := store.GetBookByID(id)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", id, err)
	}
	if book == nil {
		return false, nil
	}
	files, err := store.GetBookFiles(id)
	if err != nil {
		return false, fmt.Errorf("read files of %s: %w", id, err)
	}
	listed := *book
	asListed(&listed)
	return !listed.IsRetired() && database.RestoredRowIsABSListable(&listed, files, TrashRestoreEnv()), nil
}
