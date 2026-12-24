// file: internal/operations/registry/shutdown_flush_join_test.go
// guid: 2f9a6c41-7b05-4d8e-a3f2-9e1c5b7d4086

package registry_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// slowFlushStore holds the reporter's progress write until released.
type slowFlushStore struct {
	*fakeStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	written atomic.Bool
}

func (s *slowFlushStore) UpdateOpProgressV2(id string, current, total int, message string) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	err := s.fakeStore.UpdateOpProgressV2(id, current, total, message)
	s.written.Store(true)
	return err
}

// A finished run leaves the running set before its flush loop has written the
// final progress, so Shutdown's drain does not see it. Shutdown must still not
// return while that write is in flight: the caller closes the store next. The
// write here outlasts the 2s Shutdown allows its other goroutines.
func TestShutdown_WaitsForReporterTerminalFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowFlushStore{
			fakeStore: newFakeStore(),
			entered:   make(chan struct{}),
			release:   make(chan struct{}),
		}
		release := sync.OnceFunc(func() { close(store.release) })
		t.Cleanup(release)

		r := registry.New(store, slog.Default(), 1, nil)
		def := makeValidDef("test.slow-terminal-flush")
		def.Run = func(_ context.Context, _ json.RawMessage, reporter registry.Reporter) error {
			return reporter.UpdateProgress(1, 1, "done")
		}
		if err := r.RegisterOp(def); err != nil {
			t.Fatalf("RegisterOp: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })
		if _, err := r.EnqueueOp(ctx, def.ID, nil); err != nil {
			t.Fatalf("EnqueueOp: %v", err)
		}
		select {
		case <-store.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the terminal flush never started")
		}

		done := make(chan error, 1)
		go func() {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer shutdownCancel()
			done <- r.Shutdown(shutdownCtx)
		}()
		select {
		case <-done:
			t.Fatal("Shutdown returned with the reporter's terminal flush still in flight")
		case <-time.After(4 * time.Second):
		}
		release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Shutdown did not return after the flush was released")
		}
		if !store.written.Load() {
			t.Fatal("Shutdown returned before the terminal progress write")
		}
	})
}
