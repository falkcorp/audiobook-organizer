// file: core/storage/witness_test.go
// version: 0.1.0
// guid: 3c8f1a64-9d27-4b50-a3e8-6f0b2d7c9e15
// last-edited: 2026-11-28

package storage

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
)

// witnessOwners is wayne, whose keyspace holds the key "cave" once
// servedWithCave ran, and robin, a keyspace that never holds a row.
func witnessOwners() []OwnerSpec {
	return []OwnerSpec{
		{Owner: "wayne", Enabled: true, Spec: Spec{Keyspace: true, Migrations: []Migration{step(1, "cave", "cave", "1")}}},
		{Owner: "robin", Enabled: true, Spec: wayneSpec()},
	}
}

// servedWithCave boots e once (a fresh install runs no migration step, so the
// row is written by hand) and closes it.
func servedWithCave(t *testing.T, e *env) {
	t.Helper()
	db, err := e.tryOpen()
	if err != nil {
		t.Fatalf("serve boot: %v", err)
	}
	ks, _ := db.Keyspace("wayne")
	if err := ks.Set(context.Background(), []byte("cave"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func wantStates(t *testing.T, what string, got []WitnessState, want ...WitnessState) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d results, want %d", what, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: result %d = %v, want %v", what, i, got[i], want[i])
		}
	}
}

// TestReadWitnesses_ReadOnlyBeforePrepare: a read-only open before Prepare
// answers presence of a key and of a keyspace, whether or not a migration
// step is pending, and an absent key reads absent, not unreadable (a declared
// store with nothing to find is an answer).
func TestReadWitnesses_ReadOnlyBeforePrepare(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, witnessOwners()...)
	servedWithCave(t, e)
	op := openReadOnly(t, e)
	got := op.ReadWitnesses(ctx,
		WitnessKeyOf("wayne", []byte("cave")),
		WitnessKeyOf("wayne", []byte("belfry")),
		WitnessKeyspaceOf("wayne"),
		WitnessKeyspaceOf("robin"),
	)
	wantStates(t, "declared store", got, WitnessSeen, WitnessAbsent, WitnessSeen, WitnessAbsent)

	if err := op.Close(); err != nil {
		t.Fatal(err)
	}

	// The same read on a store with a step pending (Offline refuses it).
	next := witnessOwners()
	next[0].Spec.Migrations = append(next[0].Spec.Migrations, step(2, "belfry", "belfry", "2"))
	pend := openReadOnly(t, e, next...)
	if len(pend.db.boot.plan) == 0 {
		t.Fatal("the fixture has no pending step: the cell would not prove the read ignores the plan")
	}
	got = pend.ReadWitnesses(ctx, WitnessKeyOf("wayne", []byte("cave")), WitnessKeyspaceOf("robin"))
	wantStates(t, "pending-step store", got, WitnessSeen, WitnessAbsent)
}

// TestReadWitnesses_OwnerTheStoreNeverRecorded: a store a build before the
// flip wrote has no row, no level and no keyspace of an owner the identity
// build declares (c/auth, c/rbac, c/backup). The read-only open still hands
// the declared owner a keyspace handle, and its keys and its keyspace read
// absent: a store with nothing of that owner to find is an answer, not an
// unreadable one (an unreadable one would mark every pre-flip archive as
// evidence of a serving boot, or of nothing it could read).
func TestReadWitnesses_OwnerTheStoreNeverRecorded(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, witnessOwners()[:1]...)
	servedWithCave(t, e)

	declared := append(witnessOwners()[:1:1], OwnerSpec{Owner: "batcave", Enabled: true, Spec: wayneSpec()})
	op := openReadOnly(t, e, declared...)
	defer op.Close()
	if _, ok := op.db.Keyspace("batcave"); !ok {
		t.Fatal("the read-only open has no keyspace handle for the declared owner the store never recorded")
	}
	wantStates(t, "never-recorded owner", op.ReadWitnesses(ctx,
		WitnessKeyOf("batcave", []byte("served_boot")), WitnessKeyspaceOf("batcave"), WitnessKeyOf("wayne", []byte("cave"))),
		WitnessAbsent, WitnessAbsent, WitnessSeen)
}

// TestReadWitnesses_Unreadable: every result that is not an answer reads
// unreadable, the zero value included.
func TestReadWitnesses_Unreadable(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, witnessOwners()...)
	servedWithCave(t, e)

	t.Run("undeclared owner", func(t *testing.T) {
		op := openReadOnly(t, e)
		defer op.Close()
		wantStates(t, "ghost", op.ReadWitnesses(ctx, WitnessKeyOf("ghost", []byte("cave")), WitnessKeyspaceOf("ghost")),
			WitnessUnreadable, WitnessUnreadable)
	})
	t.Run("zero value", func(t *testing.T) {
		var zero WitnessState
		if zero != WitnessUnreadable {
			t.Fatalf("the zero WitnessState is %v, want unreadable", zero)
		}
		op := openReadOnly(t, e)
		defer op.Close()
		wantStates(t, "zero key", op.ReadWitnesses(ctx, WitnessKey{}), WitnessUnreadable)
	})
	t.Run("writable open", func(t *testing.T) {
		op, err := Open(ctx, e.opts)
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		wantStates(t, "writable", op.ReadWitnesses(ctx, WitnessKeyOf("wayne", []byte("cave")), WitnessKeyspaceOf("wayne")),
			WitnessUnreadable, WitnessUnreadable)
	})
	t.Run("after Offline", func(t *testing.T) {
		op := openReadOnly(t, e)
		defer op.Close()
		if _, err := op.Offline(); err != nil {
			t.Fatalf("Offline: %v", err)
		}
		wantStates(t, "after Offline", op.ReadWitnesses(ctx, WitnessKeyOf("wayne", []byte("cave")), WitnessKeyspaceOf("wayne")),
			WitnessUnreadable, WitnessUnreadable)
	})
	t.Run("after BeginCutoverBlockers", func(t *testing.T) {
		op := openReadOnly(t, e)
		defer op.Close()
		// One pending hook step (wayne stands at level 1): the listing refuses a
		// build with none, and this cell is about the handle after it opens.
		pending := []CutoverStep{{Owner: "wayne", ID: "wayne.arkham-import", RaisesLevel: 2, HasPreflight: true}}
		if _, _, err := op.BeginCutoverBlockers(ctx, pending); err != nil {
			t.Fatalf("BeginCutoverBlockers: %v", err)
		}
		wantStates(t, "after BeginCutoverBlockers", op.ReadWitnesses(ctx, WitnessKeyOf("wayne", []byte("cave")), WitnessKeyspaceOf("wayne")),
			WitnessUnreadable, WitnessUnreadable)
	})
	t.Run("a read fault is unreadable, not absent", func(t *testing.T) {
		// The rows are in an sstable and the filesystem fails reads once the
		// store is open: the keys exist, so absent would be a wrong answer.
		on := &atomic.Bool{}
		mem := vfs.NewMem()
		fs := errorfs.Wrap(mem, errorfs.InjectorFunc(func(op errorfs.Op) error {
			if !on.Load() {
				return nil
			}
			switch op.Kind {
			case errorfs.OpFileRead, errorfs.OpFileReadAt, errorfs.OpOpen:
				if strings.HasSuffix(op.Path, ".sst") {
					return errorfs.ErrInjected
				}
			}
			return nil
		}))
		fe := newEnvFS(t, fs, witnessOwners()...)
		db, err := fe.tryOpen()
		if err != nil {
			t.Fatalf("serve boot: %v", err)
		}
		ks, _ := db.Keyspace("wayne")
		if err := ks.Set(ctx, []byte("cave"), []byte("1")); err != nil {
			t.Fatal(err)
		}
		if err := db.engine().DB().Flush(); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		// A 1-byte block cache keeps the read from being answered without the
		// filesystem.
		fe.opts.CacheBytes = 1
		op := openReadOnly(t, fe)
		defer op.Close()
		on.Store(true)
		defer on.Store(false)
		wantStates(t, "faulted read", op.ReadWitnesses(ctx, WitnessKeyOf("wayne", []byte("cave"))), WitnessUnreadable)
		on.Store(false)
		wantStates(t, "the same read without the fault", op.ReadWitnesses(ctx, WitnessKeyOf("wayne", []byte("cave"))), WitnessSeen)
	})
	t.Run("a read that fails is not absent", func(t *testing.T) {
		op := openReadOnly(t, e)
		if err := op.Close(); err != nil {
			t.Fatal(err)
		}
		wantStates(t, "closed store", op.ReadWitnesses(ctx, WitnessKeyOf("wayne", []byte("cave")), WitnessKeyspaceOf("wayne")),
			WitnessUnreadable, WitnessUnreadable)
	})
}

// TestGeneration: the store generation of a read-only, unprepared open, and
// the states that are not an answer.
func TestGeneration(t *testing.T) {
	ctx := context.Background()
	t.Run("served store", func(t *testing.T) {
		e := newEnv(t, witnessOwners()...)
		served(t, e)
		op := openReadOnly(t, e)
		defer op.Close()
		g, st := op.WitnessGeneration(ctx)
		if st != WitnessSeen || g < 1 {
			t.Fatalf("WitnessGeneration = %d, %v; want a generation of at least 1, seen", g, st)
		}
	})
	t.Run("store with a step pending", func(t *testing.T) {
		// The shape of a store this build has not flipped: Offline would refuse
		// it, and the generation is still readable through the accessor.
		e := newEnv(t, witnessOwners()...)
		served(t, e)
		next := []OwnerSpec{{Owner: "wayne", Enabled: true, Spec: Spec{Keyspace: true, Migrations: []Migration{
			step(1, "cave", "cave", "1"), step(2, "belfry", "belfry", "2")}}}}
		op := openReadOnly(t, e, next...)
		defer op.Close()
		if len(op.db.boot.plan) == 0 {
			t.Fatal("the fixture has no pending step: the cell would not prove the pre-flip shape")
		}
		g, st := op.WitnessGeneration(ctx)
		if st != WitnessSeen || g < 1 {
			t.Fatalf("WitnessGeneration with a step pending = %d, %v; want a generation of at least 1, seen", g, st)
		}
	})
	t.Run("no record", func(t *testing.T) {
		e := newEnv(t, witnessOwners()...)
		e.seedRaw("joker:1", "ha")
		op := openReadOnly(t, e)
		defer op.Close()
		if g, st := op.WitnessGeneration(ctx); st != WitnessAbsent || g != 0 {
			t.Fatalf("WitnessGeneration of a store with no record = %d, %v; want 0, absent", g, st)
		}
	})
	t.Run("not a read-only unprepared open", func(t *testing.T) {
		e := newEnv(t, witnessOwners()...)
		served(t, e)
		op, err := Open(ctx, e.opts)
		if err != nil {
			t.Fatal(err)
		}
		if g, st := op.WitnessGeneration(ctx); st != WitnessUnreadable || g != 0 {
			t.Fatalf("WitnessGeneration on a writable open = %d, %v; want 0, unreadable", g, st)
		}
		if err := op.Close(); err != nil {
			t.Fatal(err)
		}
		ro := openReadOnly(t, e)
		if _, err := ro.Offline(); err != nil {
			t.Fatal(err)
		}
		if g, st := ro.WitnessGeneration(ctx); st != WitnessUnreadable || g != 0 {
			t.Fatalf("WitnessGeneration after Offline = %d, %v; want 0, unreadable", g, st)
		}
	})
	t.Run("closed store", func(t *testing.T) {
		e := newEnv(t, witnessOwners()...)
		served(t, e)
		op := openReadOnly(t, e)
		_ = op.Close()
		if g, st := op.WitnessGeneration(ctx); st != WitnessUnreadable || g != 0 {
			t.Fatalf("WitnessGeneration of a closed store = %d, %v; want 0, unreadable", g, st)
		}
	})
}
