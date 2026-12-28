// file: internal/repairs/writer_gate.go
// guid: 934d833a-3075-486f-b24c-93c432dd206d

package repairs

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/tasks"
)

// errNoHistory refuses a book write when no metadata-history recorder is
// wired: a committed write nothing records could never be undone.
var errNoHistory = errors.New("repairs: no metadata history recorder; the write was not made")

// writeGate is what every write of a Writer passes first: the run's fence, then
// the scan stand-down lease. The zero writeGate has neither and lets every write
// through. Safe for concurrent use.
type writeGate struct {
	fence atomic.Pointer[func() error]
	// leaseRenew renews the held stand-down lease and reports whether it is
	// still held; leaseValid reports, WITHOUT renewing, whether it is.
	leaseRenew atomic.Pointer[func() bool]
	leaseValid atomic.Pointer[func() bool]
	leaseLost  atomic.Bool
}

// setFunc stores fn, or clears p when fn is nil.
func setFunc[F func() bool | func() error](p *atomic.Pointer[F], fn F) {
	if fn == nil {
		p.Store(nil)
		return
	}
	p.Store(&fn)
}

// pass checks the run's fence, then renews the stand-down lease. A revoked fence
// refuses with an error wrapping what the check returned (tasks.ErrFenced) and
// never renews: a stopped run that keeps retrying must not keep the scan parked.
// Once a renewal fails the lease is gone for good, so every later write is refused
// without trying again; that error wraps ErrStandDownLost. Either way the write is
// not made.
func (g *writeGate) pass(what string) error {
	renew := g.leaseRenew.Load()
	if f := g.fence.Load(); f != nil {
		if err := (*f)(); err != nil {
			// The fence may refuse because the stand-down lease was lost; report
			// that loss too, so callers that stop on it still see it behind the
			// fence. Decided from the latched loss or the non-renewing check,
			// never by renewing.
			valid := g.leaseValid.Load()
			if renew != nil && (g.leaseLost.Load() || (valid != nil && !(*valid)())) {
				g.leaseLost.Store(true)
				return fmt.Errorf("%w: %s not written: %w", ErrStandDownLost, what, err)
			}
			return fmt.Errorf("%s not written: %w", what, err)
		}
	}
	if renew == nil {
		return nil
	}
	if g.leaseLost.Load() || !(*renew)() {
		g.leaseLost.Store(true)
		return fmt.Errorf("%w: %s not written", ErrStandDownLost, what)
	}
	return nil
}

// runFence is the write permit of a run whose context is ctx: it refuses with
// tasks.ErrFenced once the run was stopped (cancel, timeout, watchdog kill,
// shutdown), so a run that does not stop when asked cannot keep writing.
func runFence(ctx context.Context) func() error {
	return func() error {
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
	if err := w.gate.pass(what); err != nil {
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
