// file: internal/books/store/index_stage_retry_test.go
// guid: 0d6a3f92-7c15-4e48-b2a9-5e1c8f7b3d64

package store

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/mediacore/storage"
)

// conflictStager marks each book write in a Serialized keyspace the way
// index.MarkDirty does (Expect on the committed value, then Set), and on its
// first call expects a value the key does not hold, so that commit fails with
// storage.ErrConflict, as a concurrent mark or the reconciler's clear makes a
// real one fail.
type conflictStager struct {
	ks    storage.Keyspace
	calls atomic.Int32
}

func (s *conflictStager) StageIndex(ctx context.Context, b *storage.Batch, writes []IndexWrite) error {
	n := s.calls.Add(1)
	b.Bind(s.ks)
	for _, w := range writes {
		key := append([]byte("dirty:"), w.Key...)
		want := []byte(nil)
		if n == 1 {
			want = []byte("a mark the reconciler already cleared")
		}
		if err := b.Expect(s.ks, key, want); err != nil {
			return err
		}
		if err := b.In(s.ks).Set(key, []byte{1}); err != nil {
			return err
		}
	}
	return nil
}

func conflictEnv(t *testing.T) (*GatedDB, *conflictStager) {
	t.Helper()
	ctx := context.Background()
	op, err := storage.Open(ctx, storage.OpenOptions{
		Path: filepath.Join(t.TempDir(), "arkham.pebble"), FS: storage.MemFS(), Build: "batcomputer-1",
		Owners: []storage.OwnerSpec{
			{Owner: BooksOwner, Enabled: true, Spec: storage.Spec{Claims: BooksClaims()}},
			{Owner: "core/marks", Enabled: true, Spec: storage.Spec{Keyspace: true, Serialized: []string{""}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := op.Prepare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	r, ok := db.Legacy(BooksOwner)
	if !ok {
		t.Fatal("no books LegacyRange")
	}
	ks, ok := db.Keyspace("core/marks")
	if !ok {
		t.Fatal("no marks keyspace")
	}
	d := newLegacyGatedDB(r, db.Close)
	d.setStorageAdmin(db.Admin())
	closeFn := d.ownedClose()
	t.Cleanup(func() { _ = closeFn(time.Second) })
	s := &conflictStager{ks: ks}
	if err := d.SetIndexStager(s); err != nil {
		t.Fatal(err)
	}
	return d, s
}

// TestIndexStage_ConflictIsReplayed: a batch whose index marks conflict at
// Commit is replayed, with the values it staged and fresh marks, into a new
// batch that commits; the caller sees one successful Commit. A direct write
// (GatedDB.Set) is retried the same way.
func TestIndexStage_ConflictIsReplayed(t *testing.T) {
	d, s := conflictEnv(t)
	b := d.NewBatch()
	if err := b.Set([]byte("book:01JOKER"), []byte(`{"title":"The Killing Joke"}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Delete([]byte("book:01RIDDLER"), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatalf("Commit after a mark conflict = %v, want the replay to commit", err)
	}
	_ = b.Close()
	if got := s.calls.Load(); got != 2 {
		t.Errorf("the stager ran %d times, want 2 (the conflicting commit and its replay)", got)
	}
	v, c, err := d.Get([]byte("book:01JOKER"))
	if err != nil {
		t.Fatalf("the replayed write is missing: %v", err)
	}
	if string(v) != `{"title":"The Killing Joke"}` {
		t.Errorf("replayed value = %q", v)
	}
	_ = c.Close()

	s.calls.Store(0)
	if err := d.Set([]byte("book:01BANE"), []byte(`{}`), pebble.Sync); err != nil {
		t.Fatalf("a direct write after a mark conflict = %v, want it retried", err)
	}
	if got := s.calls.Load(); got != 2 {
		t.Errorf("the direct write's stager ran %d times, want 2", got)
	}
}
