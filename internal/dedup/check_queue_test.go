// file: internal/dedup/check_queue_test.go
// guid: 5fc49524-633d-4e70-b579-e32a24874d4e

package dedup

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

func openQueueStore(t *testing.T, dir string) (*database.EmbeddingStore, func()) {
	t.Helper()
	raw, err := pebble.Open(dir, &pebble.Options{})
	require.NoError(t, err)
	return database.NewEmbeddingStore(database.NewGatedDB(raw)), func() { require.NoError(t, raw.Close()) }
}

// queueEngine is an engine over es whose check of a book is read(id): the check
// ends at that first read.
func queueEngine(t *testing.T, es *database.EmbeddingStore, read func(id string)) *Engine {
	t.Helper()
	de, err := NewEngine(es, &database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			read(id)
			return nil, errors.New("probe: stop here")
		},
	}, nil, nil, nil, unified.DefaultScoreConfig())
	require.NoError(t, err)
	return de
}

func owedRows(t *testing.T, es *database.EmbeddingStore) []string {
	t.Helper()
	iter, err := es.PebbleDB().NewIter(&pebble.IterOptions{LowerBound: []byte(checkPendingPrefix), UpperBound: []byte("dedup_check_pending;")})
	require.NoError(t, err)
	defer iter.Close()
	ids := []string{}
	for iter.First(); iter.Valid(); iter.Next() {
		ids = append(ids, strings.TrimPrefix(string(iter.Key()), checkPendingPrefix))
	}
	return ids
}

func startQueue(t *testing.T, de *Engine) (stop func(), done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := make(chan struct{})
	go func() { de.RunQueuedChecks(ctx); close(d) }()
	t.Cleanup(cancel)
	return cancel, d
}

func recv[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func eventuallyNoRows(t *testing.T, es *database.EmbeddingStore) {
	t.Helper()
	require.Eventually(t, func() bool { return len(owedRows(t, es)) == 0 }, 10*time.Second, 5*time.Millisecond)
}

// A stop in the middle of a check waits for it, and both that check and the
// ones that never started run after the restart.
func TestCheckQueue_AStopWaitsAndTheOwedChecksRunAfterTheRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	es, closeDB := openQueueStore(t, dir)
	started, release := make(chan string, 16), make(chan struct{})
	de := queueEngine(t, es, func(id string) { started <- id; <-release })

	want := []string{"b1", "b2", "b3", "b4", "b5", "b6"} // more than the workers
	for _, id := range want {
		de.QueueCheck(id) // returns although no check can end
	}
	require.Equal(t, want, owedRows(t, es))
	stop, done := startQueue(t, de)
	recv(t, started, "a check to start")

	stop()
	select {
	case <-done:
		t.Fatal("RunQueuedChecks returned while a check was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	recv(t, done, "RunQueuedChecks to return")
	require.Equal(t, want, owedRows(t, es))
	closeDB()

	es, closeDB = openQueueStore(t, dir)
	defer closeDB()
	var mu sync.Mutex
	var got []string
	de = queueEngine(t, es, func(id string) { mu.Lock(); got = append(got, id); mu.Unlock() })
	stop, done = startQueue(t, de)
	eventuallyNoRows(t, es)
	stop()
	recv(t, done, "RunQueuedChecks to return")
	slices.Sort(got)
	require.Equal(t, want, got)
}

func TestCheckQueue_QueuedWhileWaitingRunsOnceQueuedWhileRunningRunsAgain(t *testing.T) {
	es, closeDB := openQueueStore(t, filepath.Join(t.TempDir(), "db"))
	defer closeDB()
	started, release := make(chan string, 16), make(chan struct{})
	de := queueEngine(t, es, func(id string) { started <- id; <-release })
	de.QueueCheck("b1")
	de.QueueCheck("b1")
	stop, done := startQueue(t, de)
	recv(t, started, "the check")
	de.QueueCheck("b1") // the running check may have read the book before this change
	release <- struct{}{}
	recv(t, started, "the second check")
	require.Equal(t, []string{"b1"}, owedRows(t, es))
	close(release)
	eventuallyNoRows(t, es)
	stop()
	recv(t, done, "RunQueuedChecks to return")
	require.Empty(t, started)
}

func TestCheckQueue_ChecksAreBounded(t *testing.T) {
	es, closeDB := openQueueStore(t, filepath.Join(t.TempDir(), "db"))
	defer closeDB()
	var mu sync.Mutex
	running, most := 0, 0
	de := queueEngine(t, es, func(string) {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
	})
	for i := range 100 {
		de.QueueCheck(string(rune('A'+i/26)) + string(rune('a'+i%26)))
	}
	stop, done := startQueue(t, de)
	eventuallyNoRows(t, es)
	stop()
	recv(t, done, "RunQueuedChecks to return")
	require.LessOrEqual(t, most, checkQueueWorkers)
}

// A check that panics does not end the process or come back; one the process
// died in maxCheckStarts times is given up. Stops do not count towards that.
func TestCheckQueue_ABadBookDoesNotComeBackForever(t *testing.T) {
	es, closeDB := openQueueStore(t, filepath.Join(t.TempDir(), "db"))
	defer closeDB()
	var mu sync.Mutex
	var got []string
	de := queueEngine(t, es, func(id string) {
		mu.Lock()
		got = append(got, id)
		mu.Unlock()
		if id == "panics" {
			panic("bad book")
		}
	})
	de.putPending("last-try", checkPending{Starts: maxCheckStarts - 1})
	de.putPending("too-many", checkPending{Starts: maxCheckStarts})
	de.QueueCheck("panics")
	stop, done := startQueue(t, de)
	eventuallyNoRows(t, es)
	stop()
	recv(t, done, "RunQueuedChecks to return")
	slices.Sort(got)
	require.Equal(t, []string{"last-try", "panics"}, got)

	started, release := make(chan string, 1), make(chan struct{})
	de = queueEngine(t, es, func(id string) { started <- id; <-release })
	de.QueueCheck("b1")
	stop, done = startQueue(t, de)
	recv(t, started, "the check")
	stop()
	close(release)
	recv(t, done, "RunQueuedChecks to return")
	require.Zero(t, de.checks.state["b1"].row.Starts)
}

// A round of checks says how many ran once the queue is empty, so the log shows
// that the queue works when every check goes well.
func TestCheckQueue_LogsARoundWhenTheQueueIsEmpty(t *testing.T) {
	logs := captureLogs(t)
	es, closeDB := openQueueStore(t, filepath.Join(t.TempDir(), "db"))
	defer closeDB()
	de := queueEngine(t, es, func(string) {})
	for _, id := range []string{"b1", "b2", "b3"} {
		de.QueueCheck(id)
	}
	stop, done := startQueue(t, de)
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "none waiting") }, 10*time.Second, 5*time.Millisecond)
	require.Contains(t, logs.String(), "checked 3 books in ")
	require.Contains(t, logs.String(), "3 failed, none waiting")
	require.Empty(t, owedRows(t, es))

	de.QueueCheck("b4")
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "checked 1 books in ") }, 10*time.Second, 5*time.Millisecond)
	stop()
	recv(t, done, "RunQueuedChecks to return")
}

func TestCheckQueue_NoEngineOrNoBookDoesNothing(t *testing.T) {
	var none *Engine
	none.QueueCheck("b1")
	none.RunQueuedChecks(t.Context())
	de := queueEngine(t, nil, func(string) {})
	de.QueueCheck("")
	require.Empty(t, de.checks.order)
}

// BenchmarkQueueCheck is what an import pays for its duplicate check.
func BenchmarkQueueCheck(b *testing.B) {
	raw, err := pebble.Open(b.TempDir(), &pebble.Options{})
	require.NoError(b, err)
	defer raw.Close()
	de, err := NewEngine(database.NewEmbeddingStore(database.NewGatedDB(raw)), &database.MockStore{}, nil, nil, nil, unified.DefaultScoreConfig())
	require.NoError(b, err)
	i := 0
	for b.Loop() {
		i++
		de.QueueCheck(time.Unix(int64(i), 0).UTC().Format(time.RFC3339))
	}
}
