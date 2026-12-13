// file: internal/books/store/index_stage.go
// guid: 5ad074c1-2319-4c4a-a5e1-c3b848c8b869

package store

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/mediacore/storage"
)

// THE INDEX STAGE HOOK (F7-09 ruling R18, scope C item 5).
//
// Core's derived indexes learn about an entity change inside the entity's
// own write batch: index.Index.MarkDirty(b, id) records the id in the
// index's durable dirty set and storage.Derived.Touch(ctx, b) moves the
// index's generation, both staged into the *storage.Batch that carries the
// entity write, so the mark commits if and only if the write does. HEAD
// indexes asynchronously instead, from a post-commit observer
// (book_change_observer.go) with NoSync idx:sidx:dirty: marks as its fallback.
//
// IndexStager is the seam between the two. A stager installed on a
// core-backend GatedDB (SetIndexStager) is shown every write each of its
// batches staged, once, just before that batch commits, and stages its own
// marks into the same core batch. Nothing installs one yet: until the F7-09
// flip does, every batch commits exactly what its caller staged, as before.
//
// Shape of a call:
//   - GatedBatch (NewBatch, NewIndexedBatch, and Apply of a recording batch
//     into one): the writes are collected as they are staged, and the stager
//     runs inside Commit, under the commit's gate lease, before the core
//     batch commits. A batch that is closed without committing never reaches
//     the stager, so nothing it would have staged exists.
//   - GatedDB.Set, Delete and DeleteRange: each is a one-write core batch
//     (legacyBackend.write), and the stager runs inside it with that one write.
//   - A batch that staged nothing does not call the stager.
//
// A stager error fails the Commit (or the GatedDB write) and nothing of the
// batch commits; the batch stays failed, and a later Commit returns the same
// error rather than staging the marks a second time. The core batch's own
// errors (storage.ErrConflict from MarkDirty's precondition among them) come
// back from Commit unchanged under legacyErr, so the caller's retry
// (storage.RetryOnConflict around the whole write) is the flip's to add.
//
// The raw backend (an engine a store opened itself: the AI scan store and the
// OpenLibrary cache) has no core batch to stage into, so SetIndexStager
// refuses it.

// IndexWriteKind is the kind of one staged write.
type IndexWriteKind uint8

const (
	// IndexWriteSet is a Set of Key.
	IndexWriteSet IndexWriteKind = iota + 1
	// IndexWriteDelete is a Delete of Key.
	IndexWriteDelete
	// IndexWriteDeleteRange is a DeleteRange of [Key, End).
	IndexWriteDeleteRange
)

// IndexWrite is one write a batch staged, as an IndexStager sees it: books'
// own key (a legacy-range key such as "book:<id>"), not core's absolute one.
// Values are not carried: a stager marks ids, it does not read documents.
type IndexWrite struct {
	Kind IndexWriteKind
	Key  []byte
	End  []byte // IndexWriteDeleteRange only
}

// IndexStager stages a batch's derived-index marks into the batch itself.
//
// StageIndex is called once per committing batch with every write the batch
// staged, in staging order, and stages whatever marks those writes need into
// b (index.MarkDirty, storage.Derived.Touch). It must not commit or close b,
// and must not keep writes or their bytes after it returns. It may be called
// from any goroutine, concurrently for different batches.
type IndexStager interface {
	StageIndex(ctx context.Context, b *storage.Batch, writes []IndexWrite) error
}

// errIndexStagerRawBackend refuses a stager on the raw backend.
var errIndexStagerRawBackend = errors.New("pebble store: an index stager needs the core backend (it stages into core batches)")

// indexHook holds a GatedDB's installed stager. atomic.Pointer cannot hold an
// interface, hence the box.
type indexHook struct {
	p atomic.Pointer[indexStagerBox]
}

type indexStagerBox struct{ s IndexStager }

func (h *indexHook) load() IndexStager {
	if b := h.p.Load(); b != nil {
		return b.s
	}
	return nil
}

// SetIndexStager installs s as the database's index stager; nil removes it.
// One stager per database: a later call replaces an earlier one. A batch
// keeps the stager that was installed when it was built, so a batch built
// before the call commits without the new one. The raw backend refuses it.
func (d *GatedDB) SetIndexStager(s IndexStager) error {
	if d.lr == nil {
		return errIndexStagerRawBackend
	}
	if s == nil {
		d.index.p.Store(nil)
		return nil
	}
	d.index.p.Store(&indexStagerBox{s: s})
	return nil
}

// stageOne wraps a one-write core batch's staging function (GatedDB.Set,
// Delete, DeleteRange) so the installed stager, if any, stages that write's
// marks into the same batch after it.
//
// legacyBackend.write rebuilds the one-write batch on every attempt, so a
// conflict of the stager's marks is retried there (storage.RetryOnConflict)
// with fresh marks.
func (d *GatedDB) stageOne(w IndexWrite, fn func(b *storage.Batch) error) func(b *storage.Batch) error {
	s := d.index.load()
	if s == nil {
		return fn
	}
	return func(b *storage.Batch) error {
		if err := fn(b); err != nil {
			return err
		}
		return s.StageIndex(context.Background(), b, []IndexWrite{w})
	}
}

// noteIndexWrite collects one write a core batch accepted, when the batch has
// a stager. The bytes are copied: callers may reuse their buffers.
func (b *GatedBatch) noteIndexWrite(kind uint8, key, end []byte) {
	if b.stager == nil {
		return
	}
	appendOp(&b.indexOps, kind, key, end)
	w := IndexWrite{Key: append([]byte(nil), key...)}
	switch kind {
	case batchOpSet:
		w.Kind = IndexWriteSet
	case batchOpDelete:
		w.Kind = IndexWriteDelete
	case batchOpDeleteRange:
		w.Kind = IndexWriteDeleteRange
		w.End = append([]byte(nil), end...)
	}
	b.indexWrites = append(b.indexWrites, w)
}

// stageIndex runs the batch's stager over its collected writes, once. The
// caller holds the commit's gate lease. A failure is kept: the batch stays
// failed and a later Commit returns it without staging again.
func (b *GatedBatch) stageIndex() error {
	if b.indexErr != nil {
		return b.indexErr
	}
	if b.stager == nil || b.indexStaged || len(b.indexWrites) == 0 {
		return nil
	}
	b.indexStaged = true
	if err := b.stager.StageIndex(context.Background(), b.lb, b.indexWrites); err != nil {
		b.indexErr = err
		return err
	}
	return nil
}

// StageCoreBatch commits, under the store's gate, one core batch that fn
// stages: index marks for entities no write of their own touched (books'
// rename fan-out marks the books of a renamed author or series). fn runs on a
// fresh batch each attempt and the commit is retried on storage.ErrConflict
// (legacyBackend.write), which a mark's precondition raises when the
// reconciler clears the same id meanwhile. The installed stager is not run:
// fn stages exactly what it means to. The raw backend refuses it.
func (d *GatedDB) StageCoreBatch(fn func(b *storage.Batch) error) error {
	if d.lr == nil {
		return errIndexStagerRawBackend
	}
	if err := d.gate.acquire(); err != nil {
		return err
	}
	defer d.gate.release()
	return d.lr.write(pebble.Sync, fn)
}
