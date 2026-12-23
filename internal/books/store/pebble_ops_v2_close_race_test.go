// file: internal/books/store/pebble_ops_v2_close_race_test.go
// guid: b7d2f0c4-58a1-4e93-9c6d-1f4a7b2e8d05

package store

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The registry's background writers (progress flush, log flush, error rows) can
// still be running when the store closes. Every one of their writes must either
// land or be refused by the close gate (errStoreClosing): none may reach the
// closing engine, where a write can panic "pebble/record: closed LogWriter"
// from inside the commit pipeline. Requiring the gate's own error, not merely
// pebble.ErrClosed, is what makes this fail if a write gets through: a panic
// recoverPebbleClosed catches carries the bare sentinel. Run with -race.
func TestOpsV2Writes_CloseUnderConcurrentWrites(t *testing.T) {
	for range 5 {
		p, err := NewPebbleStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewPebbleStore: %v", err)
		}
		p.WaitForWarmup()
		now := time.Now().UTC()
		// The row must exist, or UpdateOpProgressV2 stops at its read and
		// never reaches the write.
		if err := p.InsertOperationV2(OperationV2Row{ID: "op-1", DefID: "d", Status: "running", QueuedAt: now}); err != nil {
			t.Fatalf("InsertOperationV2: %v", err)
		}

		writers := map[string]func(i int) error{
			"UpdateOpProgressV2": func(i int) error { return p.UpdateOpProgressV2("op-1", i, 100, "working") },
			// These two write without reading first.
			"AppendOpLogsV2": func(int) error {
				return p.AppendOpLogsV2([]OpLogV2Row{{OperationID: "op-1", CreatedAt: now, Message: "line"}})
			},
			"InsertOpErrorV2": func(int) error {
				return p.InsertOpErrorV2(OpErrorV2Row{OperationID: "op-1", OccurredAt: now})
			},
		}

		var written atomic.Int64
		var wg sync.WaitGroup
		for name, write := range writers {
			for range 4 {
				wg.Go(func() {
					for i := 0; ; i++ {
						err := write(i)
						if err == nil {
							written.Add(1)
							continue
						}
						if !errors.Is(err, errStoreClosing) {
							t.Errorf("%s: %v; want nil or errStoreClosing", name, err)
						}
						return
					}
				})
			}
		}
		// Close only once writes are flowing.
		deadline := time.Now().Add(30 * time.Second)
		for written.Load() < 100 {
			if time.Now().After(deadline) {
				t.Fatalf("only %d writes landed before the close", written.Load())
			}
			time.Sleep(time.Millisecond)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		wg.Wait()
	}
}
