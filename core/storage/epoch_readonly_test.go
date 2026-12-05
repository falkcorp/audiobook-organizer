// file: core/storage/epoch_readonly_test.go
// version: 0.1.0
// guid: 0b1d6c52-7a43-4e98-9f2c-5d8e3a71c640
// last-edited: 2026-11-28

package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/storage/codec"
)

// readEpochOf reads c/storage/epoch off an Opened that has not been
// prepared, the way the restore witness read of the store generation has to.
func readEpochOf(t *testing.T, op *Opened) (epochRecord, error) {
	t.Helper()
	raw, err := op.db.storageKS().Get(context.Background(), epochKey())
	if err != nil {
		return epochRecord{}, err
	}
	return codec.JSON[epochRecord](1).Decode(raw)
}

func openReadOnly(t *testing.T, e *env, owners ...OwnerSpec) *Opened {
	t.Helper()
	opts := e.opts
	opts.ReadOnly, opts.MustExist = true, true
	if len(owners) > 0 {
		opts.Owners = owners
	}
	op, err := Open(context.Background(), opts)
	if err != nil {
		t.Fatalf("read-only open: %v", err)
	}
	t.Cleanup(func() { _ = op.Close() })
	return op
}

// TestEpochReadableOnReadOnlyOpenBeforePrepare is the precondition of the
// generation accessor: the store generation (c/storage/epoch) can be read
// from a read-only Opened before Prepare, Offline or BeginCutoverBlockers,
// on a served store, on a store whose build has a migration step pending
// (the shape of a store not yet flipped by this build), and on a store a
// build without core storage wrote (no record: absent, not an error).
func TestEpochReadableOnReadOnlyOpenBeforePrepare(t *testing.T) {
	t.Run("served store", func(t *testing.T) {
		e := newEnv(t, offlineOwners()...)
		served(t, e)
		rec, err := readEpochOf(t, openReadOnly(t, e))
		if err != nil {
			t.Fatalf("epoch of a served store, read-only and unprepared: %v", err)
		}
		if rec.Epoch < 1 {
			t.Fatalf("epoch = %d, want a generation of at least 1", rec.Epoch)
		}
	})
	t.Run("store with a step pending", func(t *testing.T) {
		e := newEnv(t, offlineOwners()...)
		served(t, e)
		next := []OwnerSpec{{Owner: "wayne", Enabled: true, Spec: Spec{Keyspace: true, Migrations: []Migration{
			step(1, "cave", "cave", "1"), step(2, "belfry", "belfry", "2")}}}}
		op := openReadOnly(t, e, next...)
		if len(op.db.boot.plan) == 0 {
			t.Fatal("the fixture has no pending step: the cell would not prove the pre-flip shape")
		}
		rec, err := readEpochOf(t, op)
		if err != nil {
			t.Fatalf("epoch of a store with a pending step: %v", err)
		}
		if rec.Epoch < 1 {
			t.Fatalf("epoch = %d, want a generation of at least 1", rec.Epoch)
		}
	})
	t.Run("store a build without core storage wrote", func(t *testing.T) {
		e := newEnv(t, offlineOwners()...)
		e.seedRaw("joker:1", "ha")
		if _, err := readEpochOf(t, openReadOnly(t, e)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("epoch of a store with no core bookkeeping = %v, want ErrNotFound", err)
		}
	})
}
