// file: internal/server/edit_write_back.go
// guid: 3b90399b-0478-4261-8d83-5add46908df4

package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// editFileOpType is the file-I/O pool op type of an edit's file write. It is
// its own type so a replay after a restart writes tags only: apply_metadata
// also renames and may create a library copy.
const editFileOpType = "edit_write_back"

// The two waits of the request that saved an edit. Vars so tests can shorten
// them.
var (
	// editBookLockWait bounds the wait for a book the library scan is reading.
	editBookLockWait = 5 * time.Second
	// editWriteBackWait bounds the wait for the files. A single file is
	// normally done well inside it, so a failure reaches the person who made
	// the edit; a book of a hundred files goes on in the background.
	editWriteBackWait = 10 * time.Second
)

// editWriteBackRecoverer is the slice of *metafetch.Service the replay of an
// interrupted edit write-back needs.
type editWriteBackRecoverer interface {
	WriteBackEditedBook(ctx context.Context, id string, intent metafetch.FetchIntent) (int, error)
}

// recoverEditWriteBack replays an edit's file write that a restart cut short.
// Bulk, like the other replays: no .bak-* sibling per file (D69).
func recoverEditWriteBack(svc editWriteBackRecoverer, bookID string, intent metafetch.FetchIntent) {
	if _, err := svc.WriteBackEditedBook(tagger.WithoutBackup(context.Background()), bookID, intent); err != nil {
		logger.WarnCtx(context.Background(), "recovery edit write-back failed", "bookID", bookID, "err", err)
	}
}

// writeEditToFiles is the audiobookshandler.EditWriteBack of PUT
// /audiobooks/:id. The edit is saved and its row marked as not yet written, so
// whatever is not written here is still picked up by the nightly write-back.
//
// The write is submitted while the book's scan lock is held, like an apply's
// file work: the pool then marks the book pending, and the scan cannot read the
// old tags before the new ones are written. A book the scan holds longer than
// editBookLockWait is handed to the durable metadata.apply-when-scanned op.
func (s *Server) writeEditToFiles(ctx context.Context, bookID string) error {
	mfs, pool := s.metadataFetchService, s.fileIOPool
	if mfs == nil || pool == nil {
		return errors.New("the metadata service is not running")
	}
	ctx = context.WithoutCancel(ctx)
	lockCtx, cancel := context.WithTimeout(ctx, editBookLockWait)
	book, unlock, err := s.lockApplyBook(lockCtx, bookID)
	timedOut := lockCtx.Err() != nil
	cancel()
	switch {
	case err != nil && timedOut:
		noRename := false
		opID, qerr := s.EnqueueApplyWhenScanned(ctx, metadatahandler.QueuedApply{
			Kind: metadatahandler.QueuedWriteBack, BookID: bookID, Rename: &noRename})
		if qerr != nil {
			return fmt.Errorf("the library scan is reading this book, and the write could not be queued behind it: %w", qerr)
		}
		logger.InfoCtx(ctx, "edit write-back queued behind the library scan", "book_id", logger.SanitizeLogValue(bookID), "operation_id", opID)
		return audiobookshandler.ErrWriteBackPending
	case err != nil:
		return err
	case book == nil:
		return errors.New("the book was removed before its files were written")
	}

	done := make(chan error, 1)
	accepted := pool.SubmitTyped(bookID, editFileOpType, metafetch.Interactive, func() {
		_, werr := mfs.WriteBackEditedBook(ctx, bookID, metafetch.Interactive)
		if werr != nil {
			logger.WarnCtx(ctx, "edit write-back failed", "book_id", logger.SanitizeLogValue(bookID), "err", logger.SanitizeLogValue(werr.Error()))
		}
		done <- werr
	})
	unlock()
	if !accepted {
		return errors.New("the server is stopping; the files will be written after it restarts")
	}
	timer := time.NewTimer(editWriteBackWait)
	defer timer.Stop()
	select {
	case werr := <-done:
		return werr
	case <-timer.C:
		return audiobookshandler.ErrWriteBackPending
	}
}

// queueBatchEditWriteBack is the audiobookshandler.BatchWriteBack of the batch
// edit endpoints: one books.metadata.batch-save job for the edited books, which shows
// its progress and failures like the "save to files" button's. Books under a
// protected path are left out, as a single edit leaves them: the job would make
// a library copy of each. "" with no error means there was nothing to queue.
func (s *Server) queueBatchEditWriteBack(ctx context.Context, bookIDs []string) (string, error) {
	st := s.storeForWiring()
	if st == nil {
		return "", errors.New("no store")
	}
	ids := make([]string, 0, len(bookIDs))
	for _, id := range mergeUniqueBookIDs(nil, bookIDs) {
		b, err := st.GetBookByID(id)
		if err != nil {
			return "", fmt.Errorf("read book %s: %w", id, err)
		}
		if b == nil || b.IsRetired() || b.FilePath == "" || s.isProtectedPath(b.FilePath) {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return "", nil
	}
	return s.starter().Start(ctx, taskstart.Request{Kind: "books.metadata.batch-save", Params: batchSaveOpParams{BookIDs: ids}})
}
