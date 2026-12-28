// file: internal/repairs/writer_gate.go
// guid: 934d833a-3075-486f-b24c-93c432dd206d

package repairs

import (
	"context"
	"errors"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
)

// errNoHistory refuses a book write when no metadata-history recorder is
// wired: a committed write nothing records could never be undone.
var errNoHistory = errors.New("repairs: no metadata history recorder; the write was not made")

// runFence is the write permit of a run whose context is ctx: it refuses with
// tasks.ErrFenced once the run was stopped (cancel, timeout, watchdog kill,
// shutdown), so a run that does not stop when asked cannot keep writing. A
// permitted write ticks the run first, which renews the scan stand-down it
// holds: one row can write for longer than the lease. A lease that lapsed stops
// the run, so the write behind the lapse is refused; a stopped run never ticks.
func runFence(ctx context.Context, tick func()) func() error {
	return func() error {
		select {
		case <-ctx.Done():
		default:
			tick()
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%w: the run was stopped (%v)", tasks.ErrFenced, context.Cause(ctx))
		}
		return nil
	}
}

// modifyBook runs fn on the book row inside the store's ModifyBook, so a check fn
// makes and the write are one atomic step (fn may be retried), and records one
// history row per tracked field that changed. The previous value is captured inside
// the critical section, on every invocation, so a retried callback leaves the
// values of the attempt that committed.
func (w *Writer) modifyBook(bookID string, fn func(*database.Book) error) ([]string, error) {
	if err := w.checkBook(bookID); err != nil {
		return nil, err
	}
	what := "book " + bookID
	if err := w.beat(what); err != nil {
		return nil, err
	}
	if !w.history.recording() {
		return nil, fmt.Errorf("%w: %s not written", errNoHistory, what)
	}
	var before, after *database.Book
	written, err := w.store.ModifyBook(bookID, func(row *database.Book) error {
		snap, serr := database.SnapshotBook(row)
		if serr != nil {
			return serr
		}
		if ferr := fn(row); ferr != nil {
			return ferr
		}
		post, perr := database.SnapshotBook(row)
		if perr != nil {
			return perr
		}
		before, after = snap, post
		return nil
	})
	if err != nil {
		return nil, err
	}
	if written == nil {
		return nil, fmt.Errorf("book %s vanished before the write", bookID)
	}
	return w.history.recordDiff(bookID, w.history.newBatchID(), before, after, w.journaledBook(bookID)), nil
}
