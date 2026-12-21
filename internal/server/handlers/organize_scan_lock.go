// file: internal/server/handlers/organize_scan_lock.go
// guid: 2b7e4c91-5d08-4f3a-b6e2-9a14c7d3f058

package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	"github.com/gin-gonic/gin"
)

// Single-book organize and a running library scan coordinate per BOOK
// (internal/scanlock), exactly like the metadata applies: the organize takes
// the book's scan lock, waiting at most organizeBookLockWait for the scanner
// to finish reading that book; any other book never waits. If the scanner
// holds the book past the bound, the organize is handed to the durable
// library.organize-when-scanned op (kind "organize") and the request answers
// 202 -- never 409, never a scan warning.

var organizeLockLog = logger.New("organize.scanlock")

// organizeBookLockWait bounds a request's wait for a book the scanner holds.
// A var so tests can shorten it.
var organizeBookLockWait = 60 * time.Second

// queuedOrganizeBeat is how often a queued organize waiting for its book
// reports progress, well inside the op's progress watchdog.
var queuedOrganizeBeat = 30 * time.Second

// organizeQueuedMessage is what the UI shows for a 202: information.
const organizeQueuedMessage = "The library scan is reading this book right now; the organize is queued and will run as soon as it moves on."

// OrganizeQueuer hands a single-book organize to the queued op.
type OrganizeQueuer interface {
	EnqueueOrganizeWhenScanned(ctx context.Context, bookID string) (opID string, err error)
}

// SetOrganizeQueuer wires the handoff. Nil makes a request that cannot get
// its book in time keep waiting on the request's own context instead.
func (h *OrganizeHandler) SetOrganizeQueuer(q OrganizeQueuer) { h.queuer = q }

// organizeLockTries bounds re-resolution when the library copy the organize
// acts on changes while it waits for the lock.
const organizeLockTries = 3

// organizeUnsettledRetries bounds how many times the QUEUED organize retries
// a lock set that would not settle before it fails; organizeUnsettledDelay is
// the pause between tries. Vars so tests can shorten them.
var (
	organizeUnsettledRetries = 10
	organizeUnsettledDelay   = 2 * time.Second
)

// errOrganizeSetUnsettled: the library copy the organize would act on kept
// changing while it took the lock (organizeLockTries re-resolutions), so it
// holds nothing and did nothing. Busy, not failed: try again later.
var errOrganizeSetUnsettled = errors.New("the book's library copy kept changing while the organize tried to lock it; nothing was organized")

// errOrganizeBookUnreadable wraps a store error reading the book to build or
// check its lock set.
var errOrganizeBookUnreadable = errors.New("failed to fetch book")

// organizeSubject is what the lock step resolved under its hold: the row the
// organize acts on, and, when the book's only library copy was merged away,
// the refusal the core must answer. Both are decided in one resolution, under
// the lock, so the core neither resolves a different row nor loses the refusal.
type organizeSubject struct {
	// book is the row the organize acts on and the hold covers: the library
	// copy, or the book itself when it has none (or only a merged one).
	book *database.Book
	// retired is non-nil when the book's only library copy is retired. The
	// organize then refuses; book is still the requested book, so the lock set
	// is just that book.
	retired *organizer.LibraryCopyRetiredError
}

// organizeLockSet is the rows an organize of id must hold: id, and the library
// copy it resolves to (organizeBookCore acts on that copy's files), sorted. A
// scanner reaching the copy normally locks {copy, id} through their version
// group, but not when the group is over the scanner's cap -- so the organize
// holds both itself. subject.book is the row the organize acts on (the copy, or
// the book itself). A book that does not exist is {id} with a nil subject: the
// core answers not-found and touches nothing. A read error is returned.
func (h *OrganizeHandler) organizeLockSet(id string) (ids []string, subject *organizeSubject, err error) {
	ids = []string{id}
	if h.store == nil {
		return ids, nil, nil
	}
	requested, err := h.store.GetBookByID(id)
	if err != nil {
		return nil, nil, fmt.Errorf("%w %s: %v", errOrganizeBookUnreadable, id, err)
	}
	if requested == nil {
		return ids, nil, nil
	}
	// A retired-only copy leaves book as the book itself: the lock set is just
	// the book, and the refusal travels with the subject. It is the answer
	// computed under the hold, so the core refuses on it instead of asking
	// again. It is not a lock-set failure.
	book, rerr := organizer.ResolveOrganizeSubject(h.resolveLibraryCopy, requested)
	subject = &organizeSubject{book: book}
	if retiredErr, ok := errors.AsType[*organizer.LibraryCopyRetiredError](rerr); ok {
		subject.retired = retiredErr
	}
	if book != nil && book.ID != id {
		ids = append(ids, book.ID)
	}
	slices.Sort(ids)
	return ids, subject, nil
}

// lockOrganizeSet takes organizeLockSet(id) with lock (a bounded or unbounded
// scan-lock LockSet for a request, booklock.Hold for the queued op) and
// re-resolves UNDER the lock. When the copy changed while it
// waited (created, repointed, removed) it releases and retries, at most
// organizeLockTries times; if the set still has not settled it releases
// everything and returns errOrganizeSetUnsettled -- it never hands back a
// hold that does not cover the row the organize would act on.
//
// subject is what was resolved under the lock; organizeBookCore acts on its
// book (and answers its retired refusal) and never swaps in a row resolved
// later, so it writes exactly the copy it holds. It is nil only when the book
// does not exist (or there is no store).
func (h *OrganizeHandler) lockOrganizeSet(id string, lock func([]string) (release func(), err error)) (func(), *organizeSubject, error) {
	for range organizeLockTries {
		want, _, err := h.organizeLockSet(id)
		if err != nil {
			return nil, nil, err
		}
		release, err := lock(want)
		if err != nil {
			return nil, nil, err
		}
		again, subject, err := h.organizeLockSet(id)
		if err != nil {
			release()
			return nil, nil, err
		}
		if slices.Equal(again, want) {
			return release, subject, nil
		}
		release()
	}
	return nil, nil, errOrganizeSetUnsettled
}

// lockBookForOrganize takes book id's scan lock for a request, waiting at
// most organizeBookLockWait. Past the bound -- or when the library copy would
// not settle -- it queues the organize and writes 202 (ok=false), or, with no
// queuer wired, keeps waiting on the request's context. A book that cannot be
// read answers 500. ok=false with nothing written means the client went away.
//
// subject is lockOrganizeSet's: the row to organize, resolved under the lock.
func (h *OrganizeHandler) lockBookForOrganize(c *gin.Context, id string) (release func(), subject *organizeSubject, ok bool) {
	reqCtx := c.Request.Context()
	wctx, cancel := context.WithTimeout(reqCtx, organizeBookLockWait)
	release, subject, err := h.lockOrganizeSet(id, scanLockSet(wctx))
	cancel()
	if err == nil {
		return release, subject, true
	}
	if errors.Is(err, errOrganizeBookUnreadable) {
		httputil.InternalError(c, "failed to fetch book", err)
		return nil, nil, false
	}
	if reqCtx.Err() != nil {
		return nil, nil, false
	}
	if h.queuer == nil {
		release, subject, err = h.lockOrganizeSet(id, scanLockSet(reqCtx))
		switch {
		case err == nil:
			return release, subject, true
		case errors.Is(err, errOrganizeBookUnreadable):
			httputil.InternalError(c, "failed to fetch book", err)
		case errors.Is(err, errOrganizeSetUnsettled):
			httputil.RespondWithConflict(c, err.Error())
		}
		return nil, nil, false
	}
	h.queueOrganize(c, id)
	return nil, nil, false
}

// scanLockSet is a request's lock step: the books' scan locks alone,
// waiting until ctx ends. A request runs outside any task run, where
// booklock.Hold would take exactly this.
func scanLockSet(ctx context.Context) func([]string) (func(), error) {
	return func(ids []string) (func(), error) {
		hold, err := scanlock.Books.LockSet(ctx, ids)
		if err != nil {
			return nil, err
		}
		return hold.Release, nil
	}
}

// queueOrganize queues book id's organize until the scan moves on and answers
// 202, or 500 when it cannot be queued. The caller has already established
// that a queuer is wired.
func (h *OrganizeHandler) queueOrganize(c *gin.Context, id string) {
	opID, qerr := h.queuer.EnqueueOrganizeWhenScanned(c.Request.Context(), id)
	if qerr != nil {
		httputil.InternalError(c, "queue the organize until the scan moves on", qerr)
		return
	}
	organizeLockLog.Info("organize of book %s queued behind the library scan as operation %s",
		logger.SanitizeLogValue(id), opID)
	httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
		"queued": true, "operation_id": opID, "message": organizeQueuedMessage, "book_id": id,
	})
}

// organizeStillUnsettled is the answer when the core's re-check kept finding a
// library copy the hold did not cover, organizeLockTries times running: the
// same one the lock step gives a set that will not settle. Queued when a
// queuer is wired (the queued op retries on its own schedule), else a 409.
// Nothing was organized.
func (h *OrganizeHandler) organizeStillUnsettled(c *gin.Context, id string) {
	if h.queuer == nil {
		httputil.RespondWithConflict(c, errOrganizeSetUnsettled.Error())
		return
	}
	h.queueOrganize(c, id)
}

// RunQueuedOrganize is the queued organize: wait for the book as long as the
// op lives, beating so the progress watchdog sees a live wait, then organize
// exactly as the request would have. A refusal or failure the request would
// have answered with a 4xx/5xx fails the op with the same message. A lock set
// that will not settle, and a library copy the core finds after the lock set
// settled (the hold does not cover it), are retried the same way: after
// organizeUnsettledDelay, at most organizeUnsettledRetries times in all, then
// the op fails (nothing organized).
func (h *OrganizeHandler) RunQueuedOrganize(ctx context.Context, id string, beat func(msg string)) error {
	unsettled := 0
	for {
		wctx, cancel := context.WithTimeout(ctx, queuedOrganizeBeat)
		// The book's lock (internal/booklock): inside the native
		// library.organize-when-scanned run its core ref too, so a per-item
		// job holding the book excludes this organize and the kind can
		// declare PerItem(books).
		release, subject, err := h.lockOrganizeSet(id, func(ids []string) (func(), error) { return booklock.Hold(wctx, ids...) })
		cancel()
		if err == nil {
			r := &recordingOrganizeResponder{}
			coreUnsettled := func() bool {
				defer release()
				return h.organizeBookCore(ctx, r, id, subject)
			}()
			if !coreUnsettled {
				return r.failure()
			}
			// The hold is released; the next lock step resolves the copy the
			// core found and holds it too.
			err = errOrganizeSetUnsettled
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errOrganizeBookUnreadable) {
			return err
		}
		if errors.Is(err, errOrganizeSetUnsettled) {
			unsettled++
			if unsettled >= organizeUnsettledRetries {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(organizeUnsettledDelay):
			}
		}
		if beat != nil {
			beat("waiting for the library scan to finish reading book " + id)
		}
	}
}

// organizeResponder receives organizeBookCore's outcome.
type organizeResponder interface {
	ok(body any)
	json(status int, body any)
	notFound(kind, id string)
	internal(msg string, err error)
}

// ginOrganizeResponder writes the outcome as the HTTP response.
type ginOrganizeResponder struct{ c *gin.Context }

func (g ginOrganizeResponder) ok(body any)               { httputil.RespondWithOK(g.c, body) }
func (g ginOrganizeResponder) json(status int, body any) { g.c.JSON(status, body) }
func (g ginOrganizeResponder) notFound(kind, id string)  { httputil.RespondWithNotFound(g.c, kind, id) }
func (g ginOrganizeResponder) internal(msg string, err error) {
	httputil.InternalError(g.c, msg, err)
}

// recordingOrganizeResponder keeps the outcome for the queued op.
type recordingOrganizeResponder struct {
	mu     sync.Mutex
	status int
	msg    string
}

func (r *recordingOrganizeResponder) set(status int, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == 0 {
		r.status, r.msg = status, msg
	}
}
func (r *recordingOrganizeResponder) ok(any) { r.set(http.StatusOK, "") }
func (r *recordingOrganizeResponder) json(status int, body any) {
	msg := fmt.Sprint(body)
	if h, isH := body.(gin.H); isH {
		if e, has := h["error"]; has {
			msg = fmt.Sprint(e)
		}
		// The op's failure keeps only a string, so the copy the refusal is about
		// travels in it: the 409 body carries copy_book_id, and the queued
		// organize's message must name the same row.
		if id, ok := h["copy_book_id"].(string); ok && id != "" {
			msg += " (library copy: book " + id + ")"
		}
	}
	r.set(status, msg)
}
func (r *recordingOrganizeResponder) notFound(kind, id string) {
	r.set(http.StatusNotFound, kind+" "+id+" not found")
}
func (r *recordingOrganizeResponder) internal(msg string, err error) {
	r.set(http.StatusInternalServerError, fmt.Sprintf("%s: %v", msg, err))
}

func (r *recordingOrganizeResponder) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status >= 400 {
		return fmt.Errorf("organize failed (%d): %s", r.status, r.msg)
	}
	return nil
}

// bookOrNil is the subject's row, or nil when there is no subject.
func (s *organizeSubject) bookOrNil() *database.Book {
	if s == nil {
		return nil
	}
	return s.book
}
