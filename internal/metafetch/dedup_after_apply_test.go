// file: internal/metafetch/dedup_after_apply_test.go
// guid: 2f6b9a3d-1e48-4c75-9d02-8a3c5e7b1f64

package metafetch

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

type recordingEnqueuer struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingEnqueuer) EnqueueOp(_ context.Context, defID string, params any, _ ...registry.EnqueueOption) (string, error) {
	raw, _ := json.Marshal(params)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, defID+" "+string(raw))
	return "", nil
}

func (r *recordingEnqueuer) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// applyDedupProbe wires an engine whose CheckBook reports the book ID and
// stops, plus a recording enqueuer, onto svc.
func applyDedupProbe(t *testing.T, svc *Service) (<-chan string, *recordingEnqueuer) {
	t.Helper()
	checked := make(chan string, 4)
	engine, err := dedup.NewEngine(nil, &database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			checked <- id
			return nil, errors.New("probe: stop here")
		},
	}, nil, nil, nil, unified.DefaultScoreConfig())
	require.NoError(t, err)
	svc.SetDedupEngine(engine)
	enq := &recordingEnqueuer{}
	svc.SetOpEnqueuer(enq)
	return checked, enq
}

func TestRenameOnly_DedupViaScheduler_EnqueuesOpAndStartsNoGoroutine(t *testing.T) {
	fx, svc := newRenameFixture(t)
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = true })
	checked, enq := applyDedupProbe(t, svc)

	stale := fx.stored
	require.NoError(t, svc.RunApplyPipelineRenameOnly(context.Background(), "b1", &stale, Unattended))

	require.Equal(t, []string{`dedup.check-book {"book_id":"b1"}`}, enq.snapshot())
	select {
	case id := <-checked:
		t.Fatalf("CheckBook ran for %s in a goroutine; the op must replace it", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestRenameOnly_DedupFlagOff_ChecksAndEnqueuesNothing(t *testing.T) {
	fx, svc := newRenameFixture(t)
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = false })
	checked, enq := applyDedupProbe(t, svc)

	stale := fx.stored
	require.NoError(t, svc.RunApplyPipelineRenameOnly(context.Background(), "b1", &stale, Unattended))

	select {
	case id := <-checked:
		require.Equal(t, "b1", id)
	default:
		t.Fatal("RunApplyPipelineRenameOnly returned before CheckBook ran")
	}
	require.Empty(t, enq.snapshot())
}

// countingLocker is a path locker that counts the keys held and runs
// onAllReleased each time the count returns to zero.
type countingLocker struct {
	held          atomic.Int32
	onAllReleased func()
}

func (l *countingLocker) lock(string) func() {
	l.held.Add(1)
	return func() {
		if l.held.Add(-1) == 0 && l.onAllReleased != nil {
			l.onAllReleased()
		}
	}
}

// The re-check runs after the rename released its locks, and the call does not
// return while it runs or leave a goroutine behind. A failed check does not
// fail the rename.
func TestRenameOnly_DedupCheckRunsUnlockedAndEndsBeforeReturn(t *testing.T) {
	fx, svc := newRenameFixture(t)
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = false })
	locker := &countingLocker{}
	svc.SetPathLocker(locker.lock)

	entered, release := make(chan int32, 1), make(chan struct{})
	engine, err := dedup.NewEngine(nil, &database.MockStore{
		GetBookByIDFunc: func(string) (*database.Book, error) {
			entered <- locker.held.Load()
			<-release
			return nil, errors.New("probe: stop here")
		},
	}, nil, nil, nil, unified.DefaultScoreConfig())
	require.NoError(t, err)
	svc.SetDedupEngine(engine)

	stale := fx.stored
	done := make(chan error, 1)
	go func() {
		done <- svc.RunApplyPipelineRenameOnly(context.Background(), "b1", &stale, Unattended)
	}()

	select {
	case held := <-entered:
		require.Zero(t, held, "CheckBook ran with rename locks held")
	case <-time.After(5 * time.Second):
		t.Fatal("CheckBook never ran")
	}
	select {
	case err := <-done:
		close(release)
		t.Fatalf("RunApplyPipelineRenameOnly returned (%v) while CheckBook was still running", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("RunApplyPipelineRenameOnly did not return after CheckBook ended")
	}

	buf := make([]byte, 1<<20)
	require.NotContains(t, string(buf[:runtime.Stack(buf, true)]), "dedup.(*Engine).CheckBook")
}

// The re-check runs on the caller's context: one cancelled once the rename's
// locks are released stops the check before it reads the store, and the
// finished rename is still a success.
func TestRenameOnly_DedupCheckHonorsCallerContext(t *testing.T) {
	fx, svc := newRenameFixture(t)
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = false })
	checked, _ := applyDedupProbe(t, svc)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	locker := &countingLocker{onAllReleased: cancel}
	svc.SetPathLocker(locker.lock)

	stale := fx.stored
	require.NoError(t, svc.RunApplyPipelineRenameOnly(ctx, "b1", &stale, Unattended))
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the locker never ran: the test proves nothing")
	select {
	case id := <-checked:
		t.Fatalf("CheckBook read %s on a cancelled context", id)
	default:
	}
}
