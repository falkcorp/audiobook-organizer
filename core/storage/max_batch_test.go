// file: core/storage/max_batch_test.go
// version: 0.1.0
// guid: 5f1b8d04-a2c7-4e93-b650-8d7e3a9c2f16
// last-edited: 2026-11-28

package storage

import (
	"context"
	"errors"
	"testing"
)

// MaxBatchBytes reports the limit Commit enforces (F5-18 D-d): the configured
// option when set, the 256 MiB default when not, on the DB and on a Keyspace,
// and a batch one byte over it is refused with ErrBatchTooLarge while the
// accessor and Commit agree.
func TestMaxBatchBytes_IsTheLimitCommitEnforces(t *testing.T) {
	e := newEnv(t, atomicOwners()...)
	if got := e.open().MaxBatchBytes(); got != defaultMaxBatchBytes {
		t.Fatalf("default MaxBatchBytes = %d, want %d", got, defaultMaxBatchBytes)
	}

	e = newEnv(t, atomicOwners()...)
	e.opts.MaxBatchBytes = 4 << 10
	db := e.open()
	ks, ok := db.Keyspace("wayne")
	if !ok {
		t.Fatal("no keyspace for wayne")
	}
	if db.MaxBatchBytes() != 4<<10 || ks.MaxBatchBytes() != 4<<10 {
		t.Fatalf("DB %d, Keyspace %d, want %d", db.MaxBatchBytes(), ks.MaxBatchBytes(), 4<<10)
	}
	if (Keyspace{}).MaxBatchBytes() != 0 {
		t.Fatal("the zero Keyspace reports a limit")
	}
	b := ks.NewBatch()
	if err := b.Set([]byte("wayne:cave"), make([]byte, 8<<10)); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(context.Background(), Sync); !errors.Is(err, ErrBatchTooLarge) {
		t.Fatalf("a batch of %d bytes over the %d limit committed or failed otherwise: %v", b.Len(), db.MaxBatchBytes(), err)
	}
}
