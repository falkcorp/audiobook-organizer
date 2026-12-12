// file: internal/books/store/index_stage_test.go
// guid: 638675a5-cfa3-4061-a784-c1bd097ab05f

package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/falkcorp/mediacore/storage"
)

// markStager is a test IndexStager shaped like the one the F7-09 flip
// installs: for every book: write it stages a dirty mark in books' own range
// (idx:stagetest:<id>, standing in for index.MarkDirty's row) and, once per
// batch, a Touch of a declared derived index (core's c/storage/ keyspace,
// outside books' claims). It records every call.
type markStager struct {
	gen  storage.Derived
	fail error // returned after staging, when set

	mu    sync.Mutex
	calls [][]IndexWrite
}

const stageMarkPrefix = "idx:stagetest:"

func (s *markStager) StageIndex(ctx context.Context, b *storage.Batch, writes []IndexWrite) error {
	cp := make([]IndexWrite, len(writes))
	for i, w := range writes {
		cp[i] = IndexWrite{Kind: w.Kind, Key: bytes.Clone(w.Key), End: bytes.Clone(w.End)}
	}
	s.mu.Lock()
	s.calls = append(s.calls, cp)
	s.mu.Unlock()
	marked := false
	for _, w := range writes {
		id, ok := strings.CutPrefix(string(w.Key), "book:")
		if !ok || w.Kind == IndexWriteDeleteRange {
			continue
		}
		if err := b.Set([]byte(stageMarkPrefix+id), []byte{1}); err != nil {
			return err
		}
		marked = true
	}
	if marked {
		if err := s.gen.Touch(ctx, b); err != nil {
			return err
		}
	}
	return s.fail
}

func (s *markStager) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// stageEnv is a core-backend GatedDB over books' claims on a store that
// declares one derived index for books, and that index's generation handle.
func stageEnv(t *testing.T) (*GatedDB, storage.Derived) {
	t.Helper()
	ctx := context.Background()
	op, err := storage.Open(ctx, storage.OpenOptions{
		Path: filepath.Join(t.TempDir(), "arkham.pebble"), FS: storage.MemFS(), Build: "batcomputer-1",
		Owners: []storage.OwnerSpec{{Owner: BooksOwner, Enabled: true, Spec: storage.Spec{
			Claims:  BooksClaims(),
			Derived: []storage.DerivedIndex{{Name: "books", Version: "1"}},
		}}},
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
	d := newLegacyGatedDB(r, db.Close)
	d.setStorageAdmin(db.Admin())
	closeFn := d.ownedClose()
	t.Cleanup(func() { _ = closeFn(time.Second) })
	gen, err := db.Derived(BooksOwner, "books")
	if err != nil {
		t.Fatal(err)
	}
	return d, gen
}

func generation(t *testing.T, gen storage.Derived) storage.Generation {
	t.Helper()
	g, err := gen.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func present(t *testing.T, d *GatedDB, key string) bool {
	t.Helper()
	_, c, err := d.Get([]byte(key))
	switch {
	case errors.Is(err, pebble.ErrNotFound):
		return false
	case err != nil:
		t.Fatalf("Get %q: %v", key, err)
	}
	_ = c.Close()
	return true
}

// TestIndexStage_MarksCommitWithTheBatch: a stager's marks, in books' range
// and in core's generation key, commit in the same commit as the entity
// writes, and the stager sees every write once, in staging order.
func TestIndexStage_MarksCommitWithTheBatch(t *testing.T) {
	d, gen := stageEnv(t)
	s := &markStager{gen: gen}
	if err := d.SetIndexStager(s); err != nil {
		t.Fatal(err)
	}
	before := generation(t, gen)

	b := d.NewIndexedBatch()
	defer func() { _ = b.Close() }()
	for _, k := range []string{"book:joker", "book:riddler"} {
		if err := b.Set([]byte(k), []byte("rogue"), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Delete([]byte("book:penguin"), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteRange([]byte("book:z0"), []byte("book:z9"), nil); err != nil {
		t.Fatal(err)
	}
	// Building the batch stages nothing of the stager's and moves nothing.
	if s.callCount() != 0 {
		t.Fatalf("stager ran %d times before Commit", s.callCount())
	}
	if present(t, d, stageMarkPrefix+"joker") || generation(t, gen) != before {
		t.Fatal("a mark is visible before the batch committed")
	}
	if err := b.Commit(pebble.Sync); err != nil {
		t.Fatal(err)
	}

	if s.callCount() != 1 {
		t.Fatalf("stager ran %d times, want once per batch", s.callCount())
	}
	want := []IndexWrite{
		{Kind: IndexWriteSet, Key: []byte("book:joker")},
		{Kind: IndexWriteSet, Key: []byte("book:riddler")},
		{Kind: IndexWriteDelete, Key: []byte("book:penguin")},
		{Kind: IndexWriteDeleteRange, Key: []byte("book:z0"), End: []byte("book:z9")},
	}
	if got := s.calls[0]; !slices.EqualFunc(got, want, indexWriteEq) {
		t.Errorf("stager saw %+v, want %+v", got, want)
	}
	for _, k := range []string{"book:joker", "book:riddler", stageMarkPrefix + "joker", stageMarkPrefix + "riddler", stageMarkPrefix + "penguin"} {
		if !present(t, d, k) {
			t.Errorf("%s absent after Commit", k)
		}
	}
	if generation(t, gen) == before {
		t.Error("the derived generation did not move with the commit")
	}
}

// TestIndexStage_DiscardedBatchLeavesNoMarks: a batch closed without
// committing never reaches the stager, so neither its writes nor any mark
// exist.
func TestIndexStage_DiscardedBatchLeavesNoMarks(t *testing.T) {
	d, gen := stageEnv(t)
	s := &markStager{gen: gen}
	if err := d.SetIndexStager(s); err != nil {
		t.Fatal(err)
	}
	before := generation(t, gen)
	b := d.NewBatch()
	if err := b.Set([]byte("book:two-face"), []byte("coin"), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if s.callCount() != 0 {
		t.Errorf("stager ran %d times for a discarded batch", s.callCount())
	}
	if present(t, d, "book:two-face") || present(t, d, stageMarkPrefix+"two-face") {
		t.Error("a discarded batch's write or mark is visible")
	}
	if generation(t, gen) != before {
		t.Error("a discarded batch moved the derived generation")
	}
}

// TestIndexStage_StagerFailureCommitsNothing: a stager error fails Commit
// with nothing of the batch committed (the entity write included), and a
// retried Commit returns the same error without staging again.
func TestIndexStage_StagerFailureCommitsNothing(t *testing.T) {
	d, gen := stageEnv(t)
	boom := errors.New("bane broke the index")
	s := &markStager{gen: gen, fail: boom}
	if err := d.SetIndexStager(s); err != nil {
		t.Fatal(err)
	}
	before := generation(t, gen)
	b := d.NewBatch()
	defer func() { _ = b.Close() }()
	if err := b.Set([]byte("book:scarecrow"), []byte("fear"), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(nil); !errors.Is(err, boom) {
		t.Fatalf("Commit = %v, want the stager's error", err)
	}
	if err := b.Commit(nil); !errors.Is(err, boom) {
		t.Fatalf("second Commit = %v, want the same error", err)
	}
	if s.callCount() != 1 {
		t.Errorf("stager ran %d times, want 1", s.callCount())
	}
	if present(t, d, "book:scarecrow") || present(t, d, stageMarkPrefix+"scarecrow") {
		t.Error("a failed stage committed the entity write or its mark")
	}
	if generation(t, gen) != before {
		t.Error("a failed stage moved the derived generation")
	}
}

// TestIndexStage_DirectWrites: GatedDB.Set, Delete and DeleteRange on the
// core backend are one-write batches, and the stager stages into each, or
// fails it whole.
func TestIndexStage_DirectWrites(t *testing.T) {
	d, gen := stageEnv(t)
	s := &markStager{gen: gen}
	if err := d.SetIndexStager(s); err != nil {
		t.Fatal(err)
	}
	g0 := generation(t, gen)
	if err := d.Set([]byte("book:ivy"), []byte("vine"), nil); err != nil {
		t.Fatal(err)
	}
	if !present(t, d, stageMarkPrefix+"ivy") || generation(t, gen) == g0 {
		t.Error("GatedDB.Set did not commit its mark")
	}
	if err := d.Delete([]byte("book:ivy"), nil); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteRange([]byte("book:a"), []byte("book:b"), nil); err != nil {
		t.Fatal(err)
	}
	want := [][]IndexWrite{
		{{Kind: IndexWriteSet, Key: []byte("book:ivy")}},
		{{Kind: IndexWriteDelete, Key: []byte("book:ivy")}},
		{{Kind: IndexWriteDeleteRange, Key: []byte("book:a"), End: []byte("book:b")}},
	}
	if !slices.EqualFunc(s.calls, want, func(a, b []IndexWrite) bool { return slices.EqualFunc(a, b, indexWriteEq) }) {
		t.Errorf("stager calls = %+v, want %+v", s.calls, want)
	}

	s.fail = errors.New("mr. freeze")
	g1 := generation(t, gen)
	if err := d.Set([]byte("book:freeze"), []byte("ice"), nil); !errors.Is(err, s.fail) {
		t.Fatalf("Set = %v, want the stager's error", err)
	}
	if present(t, d, "book:freeze") || present(t, d, stageMarkPrefix+"freeze") || generation(t, gen) != g1 {
		t.Error("a failed stage committed part of a direct write")
	}
}

// TestIndexStage_AppliedRecordingBatch: writes replayed from a recording
// batch with Apply reach the stager like writes staged directly.
func TestIndexStage_AppliedRecordingBatch(t *testing.T) {
	d, gen := stageEnv(t)
	s := &markStager{gen: gen}
	if err := d.SetIndexStager(s); err != nil {
		t.Fatal(err)
	}
	rec := d.newRecordingBatch()
	if err := rec.Set([]byte("book:harley"), []byte("mallet"), nil); err != nil {
		t.Fatal(err)
	}
	b := d.NewBatch()
	defer func() { _ = b.Close() }()
	if err := b.Apply(rec, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(nil); err != nil {
		t.Fatal(err)
	}
	if !present(t, d, stageMarkPrefix+"harley") {
		t.Error("an applied write's mark is absent")
	}
}

// TestIndexStage_NoStagerIsUnchanged: with no stager (today's production
// state), and with one removed, or installed only after a batch was built, a
// batch commits exactly the writes its caller staged.
func TestIndexStage_NoStagerIsUnchanged(t *testing.T) {
	defer traceBatchWrites.Add(-1)
	traceBatchWrites.Add(1)
	d, gen := stageEnv(t)
	before := generation(t, gen)

	commit := func(key string) *GatedBatch {
		t.Helper()
		b := d.NewBatch()
		t.Cleanup(func() { _ = b.Close() })
		if err := b.Set([]byte(key), []byte("x"), nil); err != nil {
			t.Fatal(err)
		}
		return b
	}
	check := func(b *GatedBatch, key string) {
		t.Helper()
		if err := b.Commit(nil); err != nil {
			t.Fatal(err)
		}
		if b.Count() != 1 || len(*b.trace) != 1 || len(b.indexWrites) != 0 {
			t.Errorf("batch for %s staged %d writes (trace %d, index %d), want exactly its own one", key, b.Count(), len(*b.trace), len(b.indexWrites))
		}
		if present(t, d, stageMarkPrefix+strings.TrimPrefix(key, "book:")) {
			t.Errorf("a mark exists for %s", key)
		}
	}

	check(commit("book:alfred"), "book:alfred")

	// Built before the stager is installed: it keeps "none".
	early := commit("book:gordon")
	s := &markStager{gen: gen}
	if err := d.SetIndexStager(s); err != nil {
		t.Fatal(err)
	}
	check(early, "book:gordon")

	// Removed again: back to none.
	if err := d.SetIndexStager(nil); err != nil {
		t.Fatal(err)
	}
	check(commit("book:robin"), "book:robin")
	if err := d.Set([]byte("book:oracle"), []byte("x"), nil); err != nil {
		t.Fatal(err)
	}

	if s.callCount() != 0 {
		t.Errorf("stager ran %d times", s.callCount())
	}
	if generation(t, gen) != before {
		t.Error("the derived generation moved with no stager")
	}
}

// TestIndexStage_RawBackendRefused: the raw backend has no core batch to
// stage into.
func TestIndexStage_RawBackendRefused(t *testing.T) {
	raw, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := NewGatedDB(raw).SetIndexStager(&markStager{}); !errors.Is(err, errIndexStagerRawBackend) {
		t.Errorf("SetIndexStager on the raw backend = %v, want errIndexStagerRawBackend", err)
	}
}

func indexWriteEq(a, b IndexWrite) bool {
	return a.Kind == b.Kind && bytes.Equal(a.Key, b.Key) && bytes.Equal(a.End, b.End)
}
