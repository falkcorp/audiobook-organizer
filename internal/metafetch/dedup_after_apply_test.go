// file: internal/metafetch/dedup_after_apply_test.go
// guid: 2f6b9a3d-1e48-4c75-9d02-8a3c5e7b1f64

package metafetch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

// applyDedupProbe wires an engine whose CheckBook reports the book ID and
// stops, plus a recording task client, onto svc.
func applyDedupProbe(t *testing.T, svc *Service) (<-chan string, *taskstarttest.Client) {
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
	client := &taskstarttest.Client{}
	svc.SetStarter(taskstart.New(client.Provider()))
	return checked, client
}

func TestRenameOnly_DedupViaScheduler_EnqueuesOpAndStartsNoGoroutine(t *testing.T) {
	fx, svc := newRenameFixture(t)
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = true })
	checked, client := applyDedupProbe(t, svc)

	stale := fx.stored
	require.NoError(t, svc.RunApplyPipelineRenameOnly(context.Background(), "b1", &stale, Unattended))

	require.Equal(t, []string{`books.dedup.check-book live {"subjects":[{"type":"book","id":"b1"}]}`}, client.Lines())
	select {
	case id := <-checked:
		t.Fatalf("CheckBook ran for %s in a goroutine; the op must replace it", id)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestRenameOnly_DedupFlagOff_QueuesTheCheckAndStartsNothing(t *testing.T) {
	fx, svc := newRenameFixture(t)
	config.SetForTest(func(c *config.Config) { c.Dedup.OnImportViaScheduler = false })
	checked, client := applyDedupProbe(t, svc)

	stale := fx.stored
	require.NoError(t, svc.RunApplyPipelineRenameOnly(context.Background(), "b1", &stale, Unattended))
	select {
	case id := <-checked:
		t.Fatalf("the rename checked %s itself; it must only queue the check", id)
	case <-time.After(100 * time.Millisecond):
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.dedupEngine.RunQueuedChecks(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case id := <-checked:
		require.Equal(t, "b1", id)
	case <-time.After(5 * time.Second):
		t.Fatal("CheckBook never ran on the flag-off path")
	}
	require.Empty(t, client.Lines())
}
