// file: internal/dedup/check_queue.go
// guid: 6b8ceee0-fb5f-408e-af08-69a1b8a9520a

package dedup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var checkQueueLog = logger.New("dedup.check-queue")

// The queue of per-book duplicate checks owed after an import, a create or a
// rename. QueueCheck only records that a book is owed a check, so the caller
// never waits for CheckBook (which may call the embedding API). The server runs
// RunQueuedChecks as one of its joined background goroutines; it works the
// queue with a few workers and returns only when the checks it started have.
//
// Each owed check is also a row, dedup_check_pending:<book id>, deleted once
// the check has run to its end. A check a stop cut off, and one that never
// started, keep their row, and the next RunQueuedChecks takes them up again.
//
// It is not the books.dedup.check-book kind: a run of that kind writes the
// embeddings resource for its whole length, so core would make library imports
// and scan batches wait for it.

const (
	checkPendingPrefix = "dedup_check_pending:"

	// checkQueueWorkers bounds the checks running at once. Most of a check is
	// store reads and at most one embedding call.
	checkQueueWorkers = 4

	// maxCheckStarts is how many times a book's check may be started without
	// ending. A clean stop does not count (the start is taken back), so reaching
	// it means the process died during this check each time, and one book must
	// not keep the server from staying up.
	maxCheckStarts = 3

	// annReadyWait bounds how long the queue waits after a boot for the vector
	// store to load. A check against a half-loaded store misses similar books
	// for good, because its row is deleted.
	annReadyWait = 10 * time.Minute
)

// checkPending is the value of a pending row.
type checkPending struct {
	QueuedAt time.Time `json:"queued_at"`
	// Starts counts the starts of the check that have not ended.
	Starts int `json:"starts,omitempty"`
}

// checkQueue is the in-memory half of the queue. The zero value is ready.
//
// mu also covers the row writes, so a row and its in-memory state change
// together: a book queued while its check is ending keeps its row. The writes
// are NoSync, so holding mu across them does not hold a caller for a disk sync.
type checkQueue struct {
	mu    sync.Mutex
	order []string
	// state has every book that is waiting or running.
	state map[string]*checkState
	wake  chan struct{}
	round checkRound
}

// checkRound counts the checks that ended since the queue was last empty, for
// the log: a good check says nothing itself.
type checkRound struct {
	since        time.Time
	done, failed int
}

// checkRoundLogEvery is how many ended checks a long round logs a line after.
const checkRoundLogEvery = 1000

// endedLocked counts one ended check and logs the round's totals when the queue
// is empty, or its progress. The caller holds mu and has settled the book.
func (q *checkQueue) endedLocked(failed bool) {
	r := &q.round
	r.done++
	if failed {
		r.failed++
	}
	took := time.Since(r.since).Round(time.Millisecond)
	switch {
	case len(q.state) == 0:
		checkQueueLog.Info("checked %d books in %s, %d failed, none waiting", r.done, took, r.failed)
		*r = checkRound{}
	case r.done%checkRoundLogEvery == 0:
		checkQueueLog.Info("checked %d books in %s so far, %d failed, %d waiting", r.done, took, r.failed, len(q.order))
	}
}

type checkState struct {
	row     checkPending
	running bool
	// again: queued while running. The check may have read the book before the
	// change that queued it, so it runs once more.
	again bool
}

func (q *checkQueue) wakeChan() chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.wake == nil {
		q.wake = make(chan struct{}, 1)
	}
	return q.wake
}

// pushLocked puts id at the end of the queue. The caller holds mu.
func (q *checkQueue) pushLocked(id string, st *checkState) {
	if q.state == nil {
		q.state = map[string]*checkState{}
	}
	q.state[id] = st
	q.order = append(q.order, id)
	if q.wake != nil {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
}

// pendingDB is the database the pending rows live in, nil for an engine with no
// open embedding store.
func (de *Engine) pendingDB() *database.GatedDB {
	if de.embedStore == nil {
		return nil
	}
	return de.embedStore.PebbleDB()
}

// putPending writes id's row. NoSync: a clean stop flushes the log, and a hard
// crash can lose only the last moments' rows.
func (de *Engine) putPending(id string, row checkPending) {
	db := de.pendingDB()
	if db == nil {
		return
	}
	data, err := json.Marshal(row)
	if err == nil {
		err = db.Set([]byte(checkPendingPrefix+id), data, pebble.NoSync)
	}
	if err != nil {
		checkQueueLog.Warn("the owed check of book %s was not saved, a restart would lose it: %v", id, err)
	}
}

func (de *Engine) deletePending(id string) {
	db := de.pendingDB()
	if db == nil {
		return
	}
	if err := db.Delete([]byte(checkPendingPrefix+id), pebble.NoSync); err != nil {
		checkQueueLog.Warn("the row of the finished check of book %s was not removed, it runs again after a restart: %v", id, err)
	}
}

// QueueCheck records that bookID is owed a duplicate check and returns at once.
// A book already waiting is not queued twice; one whose check is running is
// checked once more after it. A nil engine (dedup off) and an empty ID do
// nothing.
func (de *Engine) QueueCheck(bookID string) {
	if de == nil || bookID == "" {
		return
	}
	q := &de.checks
	q.mu.Lock()
	defer q.mu.Unlock()
	if st := q.state[bookID]; st != nil {
		if st.running {
			st.again = true
		}
		return
	}
	row := checkPending{QueuedAt: time.Now()}
	de.putPending(bookID, row)
	q.pushLocked(bookID, &checkState{row: row})
}

// RunQueuedChecks works the queue until ctx ends, starting with the checks an
// earlier process left owed. It returns once every check it started has
// returned, so a caller that waits for it may close the store after. Run it
// once per engine.
func (de *Engine) RunQueuedChecks(ctx context.Context) {
	if de == nil {
		return
	}
	wake := de.checks.wakeChan()
	if n, err := de.loadPendingChecks(); err != nil {
		checkQueueLog.Warn("reading the checks left from before the restart stopped after %d: %v", n, err)
	} else if n > 0 {
		checkQueueLog.Info("taking up %d checks left from before the restart", n)
	}
	if !de.waitForANN(ctx, annReadyWait) {
		return
	}
	ctx = WithBookLocker(ctx, booklock.Hold)

	var wg sync.WaitGroup
	defer wg.Wait()
	sem := make(chan struct{}, min(checkQueueWorkers, runtime.NumCPU()))
	for {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		id, ok := de.nextCheck(ctx, wake)
		if !ok {
			return
		}
		wg.Go(func() {
			defer func() { <-sem }()
			de.runQueuedCheck(ctx, id)
		})
	}
}

// loadPendingChecks queues every pending row that is not queued already.
func (de *Engine) loadPendingChecks() (int, error) {
	db := de.pendingDB()
	if db == nil {
		return 0, nil
	}
	iter, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte(checkPendingPrefix),
		UpperBound: []byte(strings.TrimSuffix(checkPendingPrefix, ":") + ";"),
	})
	if err != nil {
		return 0, err
	}
	q := &de.checks
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for iter.First(); iter.Valid(); iter.Next() {
		id := strings.TrimPrefix(string(iter.Key()), checkPendingPrefix)
		if id == "" || q.state[id] != nil {
			continue
		}
		var row checkPending
		if err := json.Unmarshal(iter.Value(), &row); err != nil {
			row = checkPending{QueuedAt: time.Now()} // the key alone says what is owed
		}
		q.pushLocked(id, &checkState{row: row})
		n++
	}
	return n, errors.Join(iter.Error(), iter.Close())
}

// waitForANN waits until the vector store is loaded, at most limit. It reports
// false when ctx ended.
func (de *Engine) waitForANN(ctx context.Context, limit time.Duration) bool {
	if de.chromemStore == nil || dedupChromemLazy() {
		return ctx.Err() == nil
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for !de.ANNReady() {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			checkQueueLog.Warn("the vector store is still loading after %s; checking without waiting longer", limit)
			return true
		case <-tick.C:
		}
	}
	return ctx.Err() == nil
}

// nextCheck takes the oldest waiting book, waiting for one if there is none. It
// reports false when ctx ended.
func (de *Engine) nextCheck(ctx context.Context, wake <-chan struct{}) (string, bool) {
	q := &de.checks
	for {
		if ctx.Err() != nil {
			return "", false
		}
		q.mu.Lock()
		if len(q.order) > 0 {
			id := q.order[0]
			q.order[0] = ""
			q.order = q.order[1:]
			q.state[id].running = true
			q.mu.Unlock()
			return id, true
		}
		q.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return "", false
		}
	}
}

// runQueuedCheck runs id's check and settles its row.
func (de *Engine) runQueuedCheck(ctx context.Context, id string) {
	q := &de.checks
	q.mu.Lock()
	st := q.state[id]
	if q.round.since.IsZero() {
		q.round.since = time.Now()
	}
	st.row.Starts++
	starts := st.row.Starts
	de.putPending(id, st.row)
	q.mu.Unlock()

	failed := false
	if starts > maxCheckStarts {
		failed = true
		checkQueueLog.Error("giving up on book %s: its check was started %d times and the server died during it each time", id, starts-1)
	} else if err := de.checkBookRecovered(ctx, id); err != nil && ctx.Err() == nil {
		failed = true
		checkQueueLog.Warn("the check of book %s failed: %v", id, err)
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case ctx.Err() != nil:
		// The stop may have cut any layer short (CheckBook logs a layer's error
		// and goes on), so the check is still owed, and this start is taken back.
		st.row.Starts = max(starts-1, 0)
		de.putPending(id, st.row)
		delete(q.state, id)
		q.pushLocked(id, &checkState{row: st.row})
	case st.again:
		row := checkPending{QueuedAt: time.Now()}
		de.putPending(id, row)
		delete(q.state, id)
		q.pushLocked(id, &checkState{row: row})
		q.endedLocked(failed)
	default:
		de.deletePending(id)
		delete(q.state, id)
		q.endedLocked(failed)
	}
}

// checkBookRecovered is CheckBook with a panic turned into an error. A panic
// here would end the process, and the row would bring it back at every boot.
func (de *Engine) checkBookRecovered(ctx context.Context, id string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("check panicked: %v\n%s", r, debug.Stack())
		}
	}()
	_, err = de.CheckBook(ctx, id)
	return err
}
