// file: core/tasks/native.go
// guid: b82512e6-4c65-4b2a-b347-85d82bd5b3c7

package tasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/codec"
	"github.com/falkcorp/mediacore/storage/keys"
)

// valueVersion is the codec.JSON version of every c/tasks/ value (5T.6.1).
const valueVersion = 1

// maintenanceAttempts bounds RetryOnConflict for the batches Prune and
// ReplaceRows commit themselves.
const maintenanceAttempts = 16

// pruneChunkRuns and replaceChunkRows bound one maintenance batch.
const (
	pruneChunkRuns   = 64
	replaceChunkRows = 256
)

// NativeStores is core's implementation over the c/tasks/ keyspace (5T.6.1).
// Every store is safe for concurrent use: none holds mutable state, every
// write is staged into the caller's batch (Prune and ReplaceRows excepted)
// and every precondition is the store's commit-time check on a guard key.
//
// Beyond the interfaces, Stores.Runs also offers NewBatch (an indexed batch
// over ks) and Importer (NativeImporter over the same ks);
// taskstest.StoresSuite finds them by type assertion. Every method that reads
// before it writes refuses a batch that is not indexed (ErrBatchNotIndexed).
func NativeStores(ks storage.Keyspace) Stores {
	st := taskstore.New(ks)
	return Stores{
		Runs:      &nativeRuns{st: st},
		Clocks:    nativeClocks{st: st},
		Pause:     nativePause{st: st},
		StandDown: nativeStandDown{st: st},
	}
}

// encodeValue is codec.JSON[T](valueVersion).Encode.
func encodeValue[T any](v T) ([]byte, error) { return codec.JSON[T](valueVersion).Encode(v) }

// decodeValue is codec.JSON[T](valueVersion).Decode.
func decodeValue[T any](b []byte) (T, error) { return codec.JSON[T](valueVersion).Decode(b) }

// putValue encodes v and stages it at key.
func putValue[T any](st *taskstore.Store, b *storage.Batch, key []byte, v T) error {
	raw, err := encodeValue(v)
	if err != nil {
		return err
	}
	return st.Set(b, key, raw)
}

// readForUpdate is taskstore's ReadForUpdate with its refusal of a batch
// that is not indexed reported as ErrBatchNotIndexed.
func readForUpdate(ctx context.Context, st *taskstore.Store, b *storage.Batch, key []byte) ([]byte, bool, error) {
	v, found, err := st.ReadForUpdate(ctx, b, key)
	if errors.Is(err, taskstore.ErrNotIndexed) {
		return nil, false, fmt.Errorf("%w: %w", ErrBatchNotIndexed, err)
	}
	return v, found, err
}

// decodeRun decodes the run row stored under the key of run id. A row that
// does not decode, or that names another run's ID, is ErrRunMalformed: the key
// is what the run guard, the queue and every index agree on, so a record under
// it that says it is a different run, or no kind at all (a forged or damaged
// archive), is not served by any reader, and so cannot be acted on through the
// key it was planted under.
func decodeRun(id string, v []byte) (RunRecord, error) {
	r, err := decodeValue[RunRecord](v)
	if err != nil {
		return RunRecord{}, fmt.Errorf("%w: undecodable run record: %w", ErrRunMalformed, err)
	}
	if err := checkRunIdentity(id, r.ID, r.Kind); err != nil {
		return RunRecord{}, err
	}
	return r, nil
}

// checkRunIdentity refuses a decoded run row that is not the run its key names.
func checkRunIdentity(id string, got RunID, kind Kind) error {
	if string(got) != id {
		return fmt.Errorf("%w: the row under run %s names run %q", ErrRunMalformed, id, got)
	}
	if kind == "" {
		// No definition, resume rule or approval can be looked up for it, and the
		// store's validation refuses to write one: it is not a run of anything.
		return fmt.Errorf("%w: the row under run %s names no kind", ErrRunMalformed, id)
	}
	return nil
}

// knownState reports the RunState vocabulary NativeStores stores.
func knownState(s RunState) bool {
	switch s {
	case StateQueued, StateWaitingDeps, StateRunning, StateStopping, StateInterrupted,
		StateInterruptedQuiesced, StateAwaitingDecision, StateSucceeded, StateFailed,
		StateTimedOut, StateCanceled, StateInterruptedDropped:
		return true
	default:
		return false
	}
}

// unfinishedStates are the non-terminal states, in the order Unfinished
// yields them.
func unfinishedStates() []RunState {
	return []RunState{StateQueued, StateWaitingDeps, StateRunning, StateStopping, StateInterrupted,
		StateInterruptedQuiesced, StateAwaitingDecision}
}

// validRecord is what every stored run row must satisfy. A terminal run
// carries its finish time ("zero until terminal", 5T.3.13): the done index
// and Prune's cutoff are keyed on it, and a zero time sorts before every
// cutoff, so such a run would be pruned at once whatever the retention.
// Transition, Insert and the Importer all stage through here.
func validRecord(r RunRecord) error {
	switch {
	case r.ID == "":
		return fmt.Errorf("%w: run record without an ID", ErrRunMalformed)
	case r.Kind == "":
		return fmt.Errorf("%w: run %s without a kind", ErrRunMalformed, r.ID)
	case !knownState(r.State):
		return fmt.Errorf("%w: run %s in unknown state %q", ErrRunMalformed, r.ID, r.State)
	case r.State.Terminal() && r.Finished.IsZero():
		return fmt.Errorf("%w: run %s is %s without a finish time", ErrRunMalformed, r.ID, r.State)
	}
	return nil
}

// runIndex is the derived-key view of a run: a queue entry while queued
// (enqueued at Created, so a re-queued run keeps its place), a done-index
// entry while terminal (at Finished).
func runIndex(r RunRecord) taskstore.RunIndex {
	return taskstore.RunIndex{
		ID:       string(r.ID),
		Kind:     string(r.Kind),
		State:    string(r.State),
		Queued:   r.State == StateQueued,
		Priority: uint8(r.Priority),
		Enqueued: r.Created,
		Terminal: r.State.Terminal(),
		Finished: r.Finished,
	}
}

// putRun stages r as the run row and moves its derived keys from prev (nil
// for a new run). Held is computed at read time and never stored (5T.3.11);
// so are the deferral fields (Deferred, BlockedBy, DeferredSince), which the
// executor's dispatch pass owns in memory, and EndHeld, which its held ends do.
func putRun(st *taskstore.Store, b *storage.Batch, r RunRecord, prev *taskstore.RunIndex) error {
	if err := validRecord(r); err != nil {
		return err
	}
	r.Held = false
	r.Deferred, r.BlockedBy, r.DeferredSince = "", "", time.Time{}
	r.EndHeld = ""
	r.Params, r.Result = jsonOrNil(r.Params), jsonOrNil(r.Result)
	raw, err := encodeValue(r)
	if err != nil {
		return err
	}
	return st.PutRun(b, raw, prev, runIndex(r))
}

// insertRun stages a new run under the guard precondition that its row is
// absent: ErrRunConflict at staging when b already sees it, storage's
// ErrConflict at commit when another batch wrote it first.
func insertRun(ctx context.Context, st *taskstore.Store, b *storage.Batch, r RunRecord) error {
	if err := validRecord(r); err != nil {
		return err
	}
	if _, found, err := readForUpdate(ctx, st, b, taskstore.RunKey(string(r.ID))); err != nil {
		return err
	} else if found {
		return fmt.Errorf("%w: run %s already exists", ErrRunConflict, r.ID)
	}
	return putRun(st, b, r, nil)
}

// jsonOrNil maps an empty json.RawMessage, which encoding/json refuses to
// marshal, to nil (stored as null).
func jsonOrNil(m json.RawMessage) json.RawMessage {
	if len(m) == 0 {
		return nil
	}
	return m
}

// intentEntry is the stored form of one Preview intent.
type intentEntry struct {
	Write   Write
	Changes []Change
}

// checkpointValue wraps checkpoint bytes, so the value is a JSON object.
type checkpointValue struct{ Data []byte }

// markValue is an applied-row mark; the key carries everything.
type markValue struct{}

// stampValue is a Requires stamp.
type stampValue struct{ At time.Time }

func stagePage[T any](st *taskstore.Store, b *storage.Batch, id RunID, p taskstore.Page, cursor keys.Seg, v T) error {
	return putValue(st, b, taskstore.PageKey(string(id), p, cursor), v)
}

func stageItem(st *taskstore.Store, b *storage.Batch, id RunID, key string, o ItemOutcome) error {
	if key == "" {
		return fmt.Errorf("tasks: item outcome of run %s without a key", id)
	}
	return stagePage(st, b, id, taskstore.PageItems, keys.Str(key), o)
}

func stageCheckpoint(st *taskstore.Store, b *storage.Batch, id RunID, name string, v []byte) error {
	if name == "" {
		return fmt.Errorf("tasks: checkpoint of run %s without a name", id)
	}
	return putValue(st, b, taskstore.CheckpointKey(string(id), name), checkpointValue{Data: v})
}

func stageChunk(st *taskstore.Store, b *storage.Batch, id RunID, c Chunk) error {
	if c.N < 0 {
		return fmt.Errorf("tasks: chunk %d of run %s: a chunk number is never negative", c.N, id)
	}
	return putValue(st, b, taskstore.ChunkKey(string(id), uint64(c.N)), c)
}

// stageRow stages row of run rec and files it under each of its subjects
// (the rows-by-subject index), after dropping the entries a committed row
// of the same ID was filed under.
func stageRow(ctx context.Context, st *taskstore.Store, b *storage.Batch, rec RunRecord, row Row) error {
	id := rec.ID
	if row.ID == "" {
		return fmt.Errorf("tasks: row of run %s without an ID", id)
	}
	if len(row.Data) > MaxRowDataBytes {
		return fmt.Errorf("tasks: row %q of run %s has %d bytes of data, limit %d", row.ID, id, len(row.Data), MaxRowDataBytes)
	}
	if err := putValue(st, b, taskstore.RowKey(string(id), row.ID), row); err != nil {
		return err
	}
	if err := st.DropRowSubjects(ctx, b, taskstore.SubjRowPrefix(string(id), row.ID)); err != nil {
		return err
	}
	return st.FileRowSubjects(b, string(id), row.ID, rec.Created, rowSubjects(row))
}

// rowSubjects are row's subjects as taskstore keys them, each once. A ref
// without a module or a kind names no entity and is not filed.
func rowSubjects(row Row) []taskstore.Subject {
	out := make([]taskstore.Subject, 0, len(row.Subjects))
	for _, ref := range row.Subjects {
		s := taskstore.Subject{Module: ref.Module, Kind: ref.Kind, ID: ref.ID}
		if s.Module == "" || s.Kind == "" || s.ID == "" || slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func stageMark(st *taskstore.Store, b *storage.Batch, id RunID, rowID string) error {
	if rowID == "" {
		return fmt.Errorf("tasks: mark of run %s without a row ID", id)
	}
	return putValue(st, b, taskstore.MarkKey(string(id), rowID), markValue{})
}

func stageStandDown(st *taskstore.Store, b *storage.Batch, key Key, s *StandDown) error {
	if key == "" {
		return errors.New("tasks: stand-down marker without a key")
	}
	k := taskstore.StandDownKey(string(key))
	if s == nil {
		return st.Delete(b, k)
	}
	v := *s
	v.Key = key
	return putValue(st, b, k, v)
}

func stageStamp(st *taskstore.Store, b *storage.Batch, subject entity.Ref, k Kind, at time.Time) error {
	if k == "" || subject.Module == "" || subject.Kind == "" {
		return fmt.Errorf("tasks: stamp of %q for %v: the kind and the subject's module and kind must be set", k, subject)
	}
	s := taskstore.Subject{Module: subject.Module, Kind: subject.Kind, ID: subject.ID}
	if err := putValue(st, b, taskstore.ReqKey(s, string(k)), stampValue{At: at}); err != nil {
		return err
	}
	return putValue(st, b, taskstore.ReqRevKey(string(k), s), stampValue{At: at})
}

// stageDebounce merges d into the bucket stored under its kind and name,
// read through b under the bucket's guard precondition, so a concurrent
// merge fails the commit and the caller's retry merges again from a fresh
// read (5T.7): subjects are unioned in arrival order, First keeps the
// earliest arrival, Last the latest, and Params come from the side with the
// later Last (the stored side on a tie) unless that side has none. Order of
// staging does not decide: RenameKind merges from's bucket into to's, and the
// later bucket's parameters win either way.
// A d whose First is zero is a flush: it deletes the bucket. A flush that names
// FlushIfRev deletes only a bucket whose stored revision is that, read through b
// under the same guard that makes the commit fail if the bucket changes after
// the read: a bucket merged into since the caller read it is left alone and the
// flush gets ErrDebounceChanged, so a hold is never deleted by a decision made
// before it changed. The revision, not Last, is compared because two arrivals
// can carry the same Last. A bucket already gone is a no-op either way. Every
// merge increments the revision.
func stageDebounce(ctx context.Context, st *taskstore.Store, b *storage.Batch, d DebounceBucket) error {
	if d.Kind == "" {
		return errors.New("tasks: debounce bucket without a kind")
	}
	key := taskstore.DebounceKey(string(d.Kind), d.Bucket)
	v, found, err := readForUpdate(ctx, st, b, key)
	if err != nil {
		return err
	}
	if d.First.IsZero() {
		if !found {
			return nil
		}
		if d.FlushIfRev != 0 {
			cur, err := decodeValue[DebounceBucket](v)
			if err != nil {
				return fmt.Errorf("tasks: debounce bucket %s/%s: %w", d.Kind, d.Bucket, err)
			}
			if effectiveRev(cur.Rev) != d.FlushIfRev {
				return fmt.Errorf("%w: %s/%s", ErrDebounceChanged, d.Kind, d.Bucket)
			}
		}
		return st.Delete(b, key)
	}
	merged := DebounceBucket{Kind: d.Kind, Bucket: d.Bucket, First: d.First, Last: d.Last, Params: jsonOrNil(d.Params), Rev: 1}
	if found {
		cur, err := decodeValue[DebounceBucket](v)
		if err != nil {
			return fmt.Errorf("tasks: debounce bucket %s/%s: %w", d.Kind, d.Bucket, err)
		}
		merged.Subjects = cur.Subjects
		merged.Rev = effectiveRev(cur.Rev) + 1
		if !cur.First.IsZero() && cur.First.Before(merged.First) {
			merged.First = cur.First
		}
		if cur.Last.After(merged.Last) {
			merged.Last = cur.Last
		}
		if len(cur.Params) > 0 && (len(merged.Params) == 0 || !d.Last.After(cur.Last)) {
			merged.Params = cur.Params
		}
	}
	for _, s := range d.Subjects {
		if !slices.Contains(merged.Subjects, s) {
			merged.Subjects = append(merged.Subjects, s)
		}
	}
	return putValue(st, b, key, merged)
}

// nativeRuns is NativeStores' RunStore (and its KindCounter and TimelineLister).
type nativeRuns struct {
	st *taskstore.Store
}

var (
	_ KindCounter    = (*nativeRuns)(nil)
	_ TimelineLister = (*nativeRuns)(nil)
)

// NewBatch is an indexed batch over the c/tasks/ keyspace, for a build that
// holds no other handle (WriteRuns' open, a test). It is indexed so that a
// second write of one run in the build reads the first.
func (r *nativeRuns) NewBatch() *storage.Batch { return r.st.NewBatch() }

// Importer is NativeImporter over the same keyspace.
func (r *nativeRuns) Importer() Importer { return &nativeImporter{st: r.st} }

// NewID implements RunStore.NewID: a ULID.
func (r *nativeRuns) NewID(context.Context) (RunID, error) {
	id, err := taskstore.NewULID(time.Now(), rand.Reader)
	return RunID(id), err
}

// Insert implements RunStore.Insert.
func (r *nativeRuns) Insert(ctx context.Context, b *storage.Batch, rec RunRecord) error {
	return insertRun(ctx, r.st, b, rec)
}

// Get implements RunStore.Get.
func (r *nativeRuns) Get(ctx context.Context, id RunID) (RunRecord, error) {
	v, found, err := r.st.Get(ctx, taskstore.RunKey(string(id)))
	if err != nil {
		return RunRecord{}, err
	}
	if !found {
		return RunRecord{}, fmt.Errorf("%w: %s", ErrRunNotFound, id)
	}
	return decodeRun(string(id), v)
}

// readRun reads a run through b under its guard precondition.
func (r *nativeRuns) readRun(ctx context.Context, b *storage.Batch, id RunID) (RunRecord, error) {
	v, found, err := readForUpdate(ctx, r.st, b, taskstore.RunKey(string(id)))
	if err != nil {
		return RunRecord{}, err
	}
	if !found {
		return RunRecord{}, fmt.Errorf("%w: %s", ErrRunNotFound, id)
	}
	return decodeRun(string(id), v)
}

// openRun reads a run under its guard precondition and, for the
// closed-ledger family (progress, checkpoints, chunks, rows, marks),
// refuses a run that is terminal: HEAD's closed-ledger rule
// (pebble_store_ops_v3.go:1655-1666; rowmarks.go:54-56), applied to the read
// the write derives from. A write staged over a non-terminal read that
// another actor then made terminal fails at commit (the guard precondition)
// and is refused here on the retry's fresh read.
func (r *nativeRuns) openRun(ctx context.Context, b *storage.Batch, id RunID, closedLedger bool) (RunRecord, error) {
	rec, err := r.readRun(ctx, b, id)
	if err != nil {
		return RunRecord{}, err
	}
	if closedLedger && rec.State.Terminal() {
		return RunRecord{}, fmt.Errorf("%w: run %s is %s; its ledger is closed", ErrRunConflict, id, rec.State)
	}
	return rec, nil
}

// Transition implements RunStore.Transition: next replaces the row when the
// row b reads still has want's state, attempt and fence epoch, else
// ErrRunConflict. next.ID and next.Kind default to the run's; a different
// ID or kind is refused (a kind changes only through Importer.RenameKind).
func (r *nativeRuns) Transition(ctx context.Context, b *storage.Batch, id RunID, want Expect, next RunRecord) error {
	cur, err := r.readRun(ctx, b, id)
	if err != nil {
		return err
	}
	if cur.State != want.State || cur.Attempt != want.Attempt || cur.FenceEpoch != want.FenceEpoch {
		return fmt.Errorf("%w: run %s is %s attempt %d fence %d, want %s attempt %d fence %d",
			ErrRunConflict, id, cur.State, cur.Attempt, cur.FenceEpoch, want.State, want.Attempt, want.FenceEpoch)
	}
	if next.ID == "" {
		next.ID = id
	}
	if next.Kind == "" {
		next.Kind = cur.Kind
	}
	if next.ID != id || next.Kind != cur.Kind {
		return fmt.Errorf("tasks: Transition of run %s (%s) to a record of run %s (%s)", id, cur.Kind, next.ID, next.Kind)
	}
	prev := runIndex(cur)
	return putRun(r.st, b, next, &prev)
}

// Progress implements RunStore.Progress.
func (r *nativeRuns) Progress(ctx context.Context, b *storage.Batch, id RunID, done, total int, current string) error {
	cur, err := r.openRun(ctx, b, id, true)
	if err != nil {
		return err
	}
	prev := runIndex(cur)
	cur.Done, cur.Total, cur.Current = done, total, current
	return putRun(r.st, b, cur, &prev)
}

// records yields the run rows the ids name, skipping IDs whose row is gone
// (an index entry read before a concurrent delete). An undecodable row is
// yielded as an error and the walk goes on if the consumer continues (5T.5:
// open, hidden from listings).
func (r *nativeRuns) records(ctx context.Context, ids iter.Seq2[string, error]) iter.Seq2[RunRecord, error] {
	return func(yield func(RunRecord, error) bool) {
		for id, err := range ids {
			if err != nil {
				yield(RunRecord{}, err)
				return
			}
			v, found, err := r.st.Get(ctx, taskstore.RunKey(id))
			if err != nil {
				yield(RunRecord{}, err)
				return
			}
			if !found {
				continue
			}
			rec, err := decodeRun(id, v)
			if err != nil {
				if !yield(RunRecord{}, fmt.Errorf("run %s: %w", id, err)) {
					return
				}
				continue
			}
			if !yield(rec, nil) {
				return
			}
		}
	}
}

// Queued implements RunStore.Queued: queue order, priority first
// (PrioritySystem first), then enqueue time.
func (r *nativeRuns) Queued(ctx context.Context) iter.Seq2[RunRecord, error] {
	return r.records(ctx, r.st.IDs(ctx, taskstore.QueuePrefix()))
}

// Unfinished implements RunStore.Unfinished: every non-terminal run, state
// by state.
func (r *nativeRuns) Unfinished(ctx context.Context) iter.Seq2[RunRecord, error] {
	return func(yield func(RunRecord, error) bool) {
		for _, s := range unfinishedStates() {
			for rec, err := range r.records(ctx, r.st.IDs(ctx, taskstore.StateIndexPrefix(string(s)))) {
				if !yield(rec, err) {
					return
				}
			}
		}
	}
}

// listLimit is RunFilter.Limit's clamp: 0 = 100, above 1000 = 1000.
func listLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	default:
		return n
	}
}

// runHead is what List and TimelineRuns filter and sort a run row on. Decoding only this
// leaves a run's Params and Result, which hold most of a row's bytes, unread
// for every row that is not on the page.
type runHead struct {
	ID       RunID
	Kind     Kind
	State    RunState
	Parent   RunID
	Created  time.Time
	Finished time.Time
}

func headOf(r RunRecord) runHead {
	return runHead{ID: r.ID, Kind: r.Kind, State: r.State, Parent: r.Parent, Created: r.Created, Finished: r.Finished}
}

// decodeHead is decodeRun for a runHead, under the same refusals of a row that
// is not the run its key names.
func decodeHead(id string, v []byte) (runHead, error) {
	h, err := decodeValue[runHead](v)
	if err != nil {
		return runHead{}, fmt.Errorf("%w: undecodable run record: %w", ErrRunMalformed, err)
	}
	if err := checkRunIdentity(id, h.ID, h.Kind); err != nil {
		return runHead{}, err
	}
	return h, nil
}

// compareListed orders heads as List does: Created descending, then RunID
// descending.
func compareListed(a, b runHead) int {
	if c := b.Created.Compare(a.Created); c != 0 {
		return c
	}
	return strings.Compare(string(b.ID), string(a.ID))
}

// List implements RunStore.List. The candidates come from the state index
// when States is set, else from the kind index when Kinds is set, else from
// every run row. Only the fields the filters and the order need are decoded
// for them; the page's own rows are then read in full, one at a time as they
// are yielded. Retention (Prune) bounds the history it reads.
//
// A page row that is gone, no longer matches or does not decode by the time it
// is read is not part of the page, and the page is filled from the rows after
// it, so a short page always means the end of the list.
func (r *nativeRuns) List(ctx context.Context, q RunQuery) iter.Seq2[RunRecord, error] {
	return func(yield func(RunRecord, error) bool) {
		var cursor *runHead
		if q.After != "" {
			c, err := r.Get(ctx, q.After)
			if err != nil {
				yield(RunRecord{}, fmt.Errorf("tasks: list cursor: %w", err))
				return
			}
			h := headOf(c)
			cursor = &h
		}
		// The rows that do not decode are reported by the first selection only.
		report := func(err error) bool { return yield(RunRecord{}, err) }
		for left := listLimit(q.Limit); left > 0; {
			want := left
			page, ok := r.selectPage(ctx, q, cursor, want, report)
			if !ok {
				return
			}
			for _, h := range page {
				rec, err := r.Get(ctx, h.ID)
				switch {
				case errors.Is(err, ErrRunNotFound):
					continue
				case errors.Is(err, ErrRunMalformed):
					if !yield(RunRecord{}, fmt.Errorf("run %s: %w", h.ID, err)) {
						return
					}
					continue
				case err != nil:
					yield(RunRecord{}, err)
					return
				case !listMatches(q, headOf(rec)):
					continue
				}
				if !yield(rec, nil) {
					return
				}
				left--
			}
			if len(page) < want {
				return // the end of the list
			}
			cursor = &page[len(page)-1]
			report = func(error) bool { return true }
		}
	}
}

// selectPage returns the first n heads of the list after cursor (nil = from
// the start), in list order. It holds at most 2n heads at a time, however long
// the history is. An error of the walk is given to report, which says whether
// to go on; ok is false when it said no.
func (r *nativeRuns) selectPage(ctx context.Context, q RunQuery, cursor *runHead, n int, report func(error) bool) (page []runHead, ok bool) {
	trim := func() {
		slices.SortFunc(page, compareListed)
		page = page[:min(n, len(page))]
	}
	for h, err := range r.candidates(ctx, q) {
		if err != nil {
			if !report(err) {
				return nil, false
			}
			continue
		}
		if !listMatches(q, h) || (cursor != nil && compareListed(*cursor, h) >= 0) {
			continue
		}
		if page = append(page, h); len(page) >= 2*n {
			trim()
		}
	}
	trim()
	return page, true
}

// candidates is List's source of rows (see List).
func (r *nativeRuns) candidates(ctx context.Context, q RunQuery) iter.Seq2[runHead, error] {
	var prefixes [][]byte
	switch {
	case !q.EndedSince.IsZero():
		// The unfinished runs, then the ones the done index holds since then. In
		// this order a run finishing meanwhile is met twice and never missed.
		for _, s := range unfinishedStates() {
			prefixes = append(prefixes, taskstore.StateIndexPrefix(string(s)))
		}
	case len(q.States) > 0:
		for _, s := range q.States {
			prefixes = append(prefixes, taskstore.StateIndexPrefix(string(s)))
		}
	case len(q.Kinds) > 0:
		for _, k := range q.Kinds {
			prefixes = append(prefixes, taskstore.KindIndexPrefix(string(k)))
		}
	default:
		return func(yield func(runHead, error) bool) {
			for kv, err := range r.st.View(ctx, taskstore.RunPrefix()) {
				if err != nil {
					yield(runHead{}, err)
					return
				}
				id, err := taskstore.ParseRunKey(kv.Key)
				if err != nil {
					err = fmt.Errorf("%w: %w", ErrRunMalformed, err)
				}
				var h runHead
				if err == nil {
					h, err = decodeHead(id, kv.Value)
				}
				if !yield(h, err) {
					return
				}
			}
		}
	}
	return func(yield func(runHead, error) bool) {
		seen := map[string]bool{}
		sources := make([]iter.Seq2[string, error], 0, len(prefixes)+1)
		for _, p := range prefixes {
			sources = append(sources, r.st.IDs(ctx, p))
		}
		if !q.EndedSince.IsZero() {
			sources = append(sources, r.doneSince(ctx, q.EndedSince))
		}
		for _, ids := range sources {
			for id, err := range ids {
				if err != nil {
					if !yield(runHead{}, err) {
						return
					}
					continue
				}
				if seen[id] {
					continue
				}
				seen[id] = true
				v, found, err := r.st.Get(ctx, taskstore.RunKey(id))
				if err != nil {
					yield(runHead{}, err)
					return
				}
				if !found {
					continue // an index entry read before a concurrent delete
				}
				h, err := decodeHead(id, v)
				if err != nil {
					err = fmt.Errorf("run %s: %w", id, err)
				}
				if !yield(h, err) {
					return
				}
			}
		}
	}
}

// doneSince yields the ids of the runs finished at or after from.
func (r *nativeRuns) doneSince(ctx context.Context, from time.Time) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		for d, err := range r.st.DoneNewest(ctx, from, time.Time{}) {
			if err != nil {
				err = indexError(err)
			}
			if !yield(d.ID, err) {
				return
			}
		}
	}
}

// listMatches applies every RunQuery filter but the cursor.
func listMatches(q RunQuery, h runHead) bool {
	if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, h.Kind) {
		return false
	}
	if len(q.States) > 0 && !slices.Contains(q.States, h.State) {
		return false
	}
	if q.Parent != "" && h.Parent != q.Parent {
		return false
	}
	if !q.EndedSince.IsZero() && !h.Finished.IsZero() && h.Finished.Before(q.EndedSince) {
		return false
	}
	return q.Since.IsZero() || !h.Created.Before(q.Since)
}

// TimelineRuns implements TimelineLister. The unfinished runs come from the state
// index, then the finished ones from the done index, newest finish first. The
// second walk stops at the window's start, or as soon as the page is full of runs
// created after the entry it has reached: every entry left finished, and so was
// created, no later than that one.
//
// The unfinished runs are read first so that a run finishing meanwhile is met
// twice, and never missed.
func (r *nativeRuns) TimelineRuns(ctx context.Context, q TimelineQuery, accept func(Kind) bool) iter.Seq2[RunRecord, error] {
	return func(yield func(RunRecord, error) bool) {
		limit := listLimit(q.Limit)
		page := make([]runHead, 0, limit+1) // sorted by compareListed
		seen := map[string]bool{}
		// add reads the row of id into page. false ends the walk.
		add := func(id string) bool {
			if seen[id] {
				return true
			}
			v, found, err := r.st.Get(ctx, taskstore.RunKey(id))
			if err != nil {
				yield(RunRecord{}, err)
				return false
			}
			if !found {
				return true // an index entry read before a concurrent delete
			}
			h, err := decodeHead(id, v)
			if err != nil {
				seen[id] = true
				return yield(RunRecord{}, fmt.Errorf("run %s: %w", id, err))
			}
			if !timelineMatches(q, h) || !accept(h.Kind) {
				return true
			}
			seen[id] = true
			at, _ := slices.BinarySearchFunc(page, h, compareListed)
			page = slices.Insert(page, at, h)
			page = page[:min(limit, len(page))]
			return true
		}
		wants := func(s RunState) bool { return len(q.States) == 0 || slices.Contains(q.States, s) }

		for _, s := range unfinishedStates() {
			if !wants(s) {
				continue
			}
			for id, err := range r.st.IDs(ctx, taskstore.StateIndexPrefix(string(s))) {
				if err != nil {
					if !yield(RunRecord{}, indexError(err)) {
						return
					}
					continue
				}
				if !add(id) {
					return
				}
			}
		}
		if len(q.States) == 0 || slices.ContainsFunc(q.States, RunState.Terminal) {
			for d, err := range r.st.DoneNewest(ctx, q.From, q.To) {
				if err != nil {
					if !yield(RunRecord{}, indexError(err)) {
						return
					}
					continue
				}
				if len(page) == limit && page[limit-1].Created.After(d.Finished) {
					break
				}
				if !add(d.ID) {
					return
				}
			}
		}

		for _, h := range page {
			rec, err := r.Get(ctx, h.ID)
			switch {
			case errors.Is(err, ErrRunNotFound):
				continue
			case errors.Is(err, ErrRunMalformed):
				err = fmt.Errorf("run %s: %w", h.ID, err)
			case err != nil:
				yield(RunRecord{}, err)
				return
			case !timelineMatches(q, headOf(rec)):
				continue
			}
			if !yield(rec, err) {
				return
			}
		}
	}
}

// indexError marks an index key that does not split as a malformed run, which a
// listing hides; any other error is a storage failure and stays as it is.
func indexError(err error) error {
	if errors.Is(err, taskstore.ErrMalformedKey) {
		return fmt.Errorf("%w: %w", ErrRunMalformed, err)
	}
	return err
}

// timelineMatches applies every TimelineQuery filter.
func timelineMatches(q TimelineQuery, h runHead) bool {
	if !listMatches(RunQuery{Kinds: q.Kinds, States: q.States}, h) {
		return false
	}
	if h.Finished.IsZero() {
		return true
	}
	return (q.From.IsZero() || !h.Finished.Before(q.From)) && (q.To.IsZero() || h.Finished.Before(q.To))
}

// Counts implements RunStore.Counts from the state index.
func (r *nativeRuns) Counts(ctx context.Context) (map[RunState]int64, error) {
	raw, err := r.st.StateCounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[RunState]int64, len(raw))
	for s, n := range raw {
		out[RunState(s)] = n
	}
	return out, nil
}

// CountsByKind implements KindCounter from the kind and state indexes.
func (r *nativeRuns) CountsByKind(ctx context.Context) (map[Kind]map[RunState]int64, error) {
	raw, err := r.st.KindStateCounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[Kind]map[RunState]int64, len(raw))
	for k, byState := range raw {
		m := make(map[RunState]int64, len(byState))
		for s, n := range byState {
			m[RunState(s)] = n
		}
		out[Kind(k)] = m
	}
	return out, nil
}

// AppendEvent implements RunStore.AppendEvent.
func (r *nativeRuns) AppendEvent(ctx context.Context, b *storage.Batch, id RunID, seq uint64, e RunEvent) error {
	if _, err := r.openRun(ctx, b, id, false); err != nil {
		return err
	}
	return stagePage(r.st, b, id, taskstore.PageEvents, taskstore.SeqSeg(seq), e)
}

// AppendIntent implements RunStore.AppendIntent.
func (r *nativeRuns) AppendIntent(ctx context.Context, b *storage.Batch, id RunID, seq uint64, w Write, c []Change) error {
	if _, err := r.openRun(ctx, b, id, false); err != nil {
		return err
	}
	return stagePage(r.st, b, id, taskstore.PageIntents, taskstore.SeqSeg(seq), intentEntry{Write: w, Changes: c})
}

// PutItem implements RunStore.PutItem.
func (r *nativeRuns) PutItem(ctx context.Context, b *storage.Batch, id RunID, key string, o ItemOutcome) error {
	if _, err := r.openRun(ctx, b, id, false); err != nil {
		return err
	}
	return stageItem(r.st, b, id, key, o)
}

// AppendLog implements RunStore.AppendLog.
func (r *nativeRuns) AppendLog(ctx context.Context, b *storage.Batch, id RunID, seq uint64, l LogLine) error {
	if _, err := r.openRun(ctx, b, id, false); err != nil {
		return err
	}
	return stagePage(r.st, b, id, taskstore.PageLog, taskstore.SeqSeg(seq), l)
}

// pageLimit is PageQuery.Limit's clamp: 0 = 100, above 1000 = 1000.
func pageLimit(n int) int { return listLimit(n) }

// pageOf maps a PageKind to its key segment.
func pageOf(k PageKind) (taskstore.Page, bool) {
	switch k {
	case PageEvents:
		return taskstore.PageEvents, true
	case PageIntents:
		return taskstore.PageIntents, true
	case PageItems:
		return taskstore.PageItems, true
	case PageLog:
		return taskstore.PageLog, true
	default:
		return "", false
	}
}

// Pages implements RunStore.Pages: one page of a run in seq order (item
// outcomes in key order), after the keyset cursor q.After, at most
// q.Limit entries (after the Outcome filter, for items).
func (r *nativeRuns) Pages(ctx context.Context, id RunID, q PageQuery) iter.Seq2[PageEntry, error] {
	return func(yield func(PageEntry, error) bool) {
		p, ok := pageOf(q.Page)
		if !ok {
			yield(PageEntry{}, fmt.Errorf("tasks: Pages of run %s: unknown page %d", id, q.Page))
			return
		}
		var after []byte
		if q.After != "" {
			if p == taskstore.PageItems {
				after = taskstore.PageKey(string(id), p, keys.Str(q.After))
			} else {
				seq, err := strconv.ParseUint(q.After, 10, 64)
				if err != nil {
					yield(PageEntry{}, fmt.Errorf("tasks: Pages of run %s: cursor %q: %w", id, q.After, err))
					return
				}
				after = taskstore.PageKey(string(id), p, taskstore.SeqSeg(seq))
			}
		}
		n, limit := 0, pageLimit(q.Limit)
		for kv, err := range r.st.Scan(ctx, taskstore.PagePrefix(string(id), p), after, 0) {
			if err != nil {
				yield(PageEntry{}, err)
				return
			}
			e, err := decodePage(q.Page, kv)
			if err != nil {
				yield(PageEntry{}, fmt.Errorf("%w: page of run %s: %w", ErrRunMalformed, id, err))
				return
			}
			if q.Page == PageItems && q.Outcome != "" && !strings.HasPrefix(e.Item.Outcome, q.Outcome) {
				continue
			}
			if !yield(e, nil) {
				return
			}
			if n++; n == limit {
				return
			}
		}
	}
}

// decodePage decodes one stored page entry.
func decodePage(k PageKind, kv storage.KV) (PageEntry, error) {
	_, _, cursor, err := taskstore.ParsePageKey(kv.Key)
	if err != nil {
		return PageEntry{}, err
	}
	e := PageEntry{Page: k}
	if k == PageItems {
		e.Key = string(cursor)
		e.Item, err = decodeValue[ItemOutcome](kv.Value)
		return e, err
	}
	if e.Seq, err = taskstore.ParseSeqSeg(cursor); err != nil {
		return PageEntry{}, err
	}
	e.Key = strconv.FormatUint(e.Seq, 10)
	switch k {
	case PageEvents:
		e.Event, err = decodeValue[RunEvent](kv.Value)
	case PageIntents:
		var in intentEntry
		in, err = decodeValue[intentEntry](kv.Value)
		e.Write, e.Changes = in.Write, in.Changes
	default:
		e.Log, err = decodeValue[LogLine](kv.Value)
	}
	return e, err
}

// SaveCheckpoint implements RunStore.SaveCheckpoint.
func (r *nativeRuns) SaveCheckpoint(ctx context.Context, b *storage.Batch, id RunID, name string, v []byte) error {
	if _, err := r.openRun(ctx, b, id, true); err != nil {
		return err
	}
	return stageCheckpoint(r.st, b, id, name, v)
}

// Checkpoint implements RunStore.Checkpoint.
func (r *nativeRuns) Checkpoint(ctx context.Context, id RunID, name string) ([]byte, bool, error) {
	v, found, err := r.st.Get(ctx, taskstore.CheckpointKey(string(id), name))
	if err != nil || !found {
		return nil, false, err
	}
	c, err := decodeValue[checkpointValue](v)
	if err != nil {
		return nil, false, fmt.Errorf("tasks: checkpoint %q of run %s: %w", name, id, err)
	}
	return c.Data, true, nil
}

// SaveChunk implements RunStore.SaveChunk.
func (r *nativeRuns) SaveChunk(ctx context.Context, b *storage.Batch, id RunID, c Chunk) error {
	if _, err := r.openRun(ctx, b, id, true); err != nil {
		return err
	}
	return stageChunk(r.st, b, id, c)
}

// scanValues decodes every value under prefix, in key order.
func scanValues[T any](ctx context.Context, st *taskstore.Store, prefix []byte) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		for kv, err := range st.Scan(ctx, prefix, nil, 0) {
			if err != nil {
				yield(zero, err)
				return
			}
			v, err := decodeValue[T](kv.Value)
			if err != nil {
				yield(zero, err)
				return
			}
			if !yield(v, nil) {
				return
			}
		}
	}
}

// Chunks implements RunStore.Chunks, in chunk-number order.
func (r *nativeRuns) Chunks(ctx context.Context, id RunID) iter.Seq2[Chunk, error] {
	return scanValues[Chunk](ctx, r.st, taskstore.ChunkPrefix(string(id)))
}

// ReplaceRows implements RunStore.ReplaceRows (see RunStore): one batch
// clears the rows under prefix, then the n rows are written in batches of
// replaceChunkRows; each batch carries the run's guard precondition, is
// refused once the run is terminal and commits under RetryOnConflict.
func (r *nativeRuns) ReplaceRows(ctx context.Context, id RunID, prefix string, n int, at func(i int) (Row, error)) error {
	if prefix == "" {
		return fmt.Errorf("tasks: ReplaceRows of run %s with an empty prefix: refused (it would delete every writer's rows)", id)
	}
	if n < 0 || (n > 0 && at == nil) {
		return fmt.Errorf("tasks: ReplaceRows of run %s: %d rows and no source", id, n)
	}
	commit := func(stage func(b *storage.Batch, rec RunRecord) error) error {
		return storage.RetryOnConflict(ctx, maintenanceAttempts, func(ctx context.Context) (err error) {
			b := r.st.NewBatch()
			defer func() { err = errors.Join(err, b.Close()) }()
			rec, err := r.openRun(ctx, b, id, true)
			if err != nil {
				return err
			}
			if err := stage(b, rec); err != nil {
				return err
			}
			return b.Commit(ctx, storage.Sync)
		})
	}
	if err := commit(func(b *storage.Batch, _ RunRecord) error {
		if err := r.st.DropRowSubjects(ctx, b, taskstore.SubjRowIDPrefix(string(id), prefix)); err != nil {
			return err
		}
		return r.st.DeletePrefix(b, taskstore.RowIDPrefix(string(id), prefix))
	}); err != nil {
		return err
	}
	for start := 0; start < n; start += replaceChunkRows {
		end := min(start+replaceChunkRows, n)
		rows := make([]Row, 0, end-start)
		for i := start; i < end; i++ {
			row, err := at(i)
			if err != nil {
				return fmt.Errorf("tasks: ReplaceRows of run %s: row %d: %w", id, i, err)
			}
			if !strings.HasPrefix(row.ID, prefix) {
				return fmt.Errorf("tasks: ReplaceRows of run %s: row %q does not begin with %q", id, row.ID, prefix)
			}
			rows = append(rows, row)
		}
		if err := commit(func(b *storage.Batch, rec RunRecord) error {
			for _, row := range rows {
				if err := stageRow(ctx, r.st, b, rec, row); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// PutRow implements RowPutter with the same guard as ReplaceRows.
func (r *nativeRuns) PutRow(ctx context.Context, b *storage.Batch, id RunID, row Row) error {
	rec, err := r.openRun(ctx, b, id, true)
	if err != nil {
		return err
	}
	return stageRow(ctx, r.st, b, rec, row)
}

// Row reads one row directly by its key.
func (r *nativeRuns) Row(ctx context.Context, id RunID, rowID string) (Row, bool, error) {
	raw, found, err := r.st.Get(ctx, taskstore.RowKey(string(id), rowID))
	if err != nil || !found {
		return Row{}, false, err
	}
	row, err := decodeValue[Row](raw)
	if err != nil {
		return Row{}, false, fmt.Errorf("tasks: row %q of run %s: %w", rowID, id, err)
	}
	return row, true, nil
}

// Rows implements RunStore.Rows, in row-ID order.
func (r *nativeRuns) Rows(ctx context.Context, id RunID) iter.Seq2[Row, error] {
	return scanValues[Row](ctx, r.st, taskstore.RowPrefix(string(id)))
}

// MarkRow implements RunStore.MarkRow.
func (r *nativeRuns) MarkRow(ctx context.Context, b *storage.Batch, id RunID, rowID string) error {
	if _, err := r.openRun(ctx, b, id, true); err != nil {
		return err
	}
	return stageMark(r.st, b, id, rowID)
}

// Marks implements RunStore.Marks, in row-ID order.
func (r *nativeRuns) Marks(ctx context.Context, id RunID) iter.Seq2[string, error] {
	return r.st.IDs(ctx, taskstore.MarkPrefix(string(id)))
}

// Debounce implements RunStore.Debounce: d is merged into the stored bucket
// under the bucket's guard precondition (stageDebounce); a d whose First is
// zero deletes the bucket (the flush).
func (r *nativeRuns) Debounce(ctx context.Context, b *storage.Batch, d DebounceBucket) error {
	return stageDebounce(ctx, r.st, b, d)
}

// DebounceBuckets implements RunStore.DebounceBuckets, kind by kind. A bucket
// stored before revisions existed reads with Rev 1.
func (r *nativeRuns) DebounceBuckets(ctx context.Context) iter.Seq2[DebounceBucket, error] {
	return func(yield func(DebounceBucket, error) bool) {
		for b, err := range scanValues[DebounceBucket](ctx, r.st, taskstore.DebouncePrefix("")) {
			b.Rev = effectiveRev(b.Rev)
			if !yield(b, err) {
				return
			}
		}
	}
}

// effectiveRev is a bucket's revision, 1 for one stored without it.
func effectiveRev(rev uint64) uint64 { return max(rev, 1) }

// Strike implements RunStore.Strike: each strike takes a fresh number from
// a durable sequence, so two strikes never share a key.
func (r *nativeRuns) Strike(ctx context.Context, b *storage.Batch, id RunID, s Strike) error {
	if _, err := r.openRun(ctx, b, id, false); err != nil {
		return err
	}
	n, err := r.st.NextStrike(ctx, b)
	if err != nil {
		return err
	}
	return putValue(r.st, b, taskstore.StrikeKey(string(id), n), s)
}

// Strikes implements RunStore.Strikes, in the order they were staged (each
// takes the next number of the strike sequence).
func (r *nativeRuns) Strikes(ctx context.Context, id RunID) iter.Seq2[Strike, error] {
	return scanValues[Strike](ctx, r.st, taskstore.StrikePrefix(string(id)))
}

// Delete implements RunStore.Delete.
func (r *nativeRuns) Delete(ctx context.Context, b *storage.Batch, id RunID) error {
	rec, err := r.readRun(ctx, b, id)
	if err != nil {
		return err
	}
	if !rec.State.Terminal() {
		return fmt.Errorf("%w: run %s is %s", ErrRunActive, id, rec.State)
	}
	return r.st.DeleteRun(ctx, b, runIndex(rec))
}

// Stamp implements RunStore.Stamp.
func (r *nativeRuns) Stamp(_ context.Context, b *storage.Batch, subject entity.Ref, k Kind, at time.Time) error {
	return stageStamp(r.st, b, subject, k, at)
}

// Stamped implements RunStore.Stamped.
func (r *nativeRuns) Stamped(ctx context.Context, subject entity.Ref, k Kind) (time.Time, bool, error) {
	s := taskstore.Subject{Module: subject.Module, Kind: subject.Kind, ID: subject.ID}
	v, found, err := r.st.Get(ctx, taskstore.ReqKey(s, string(k)))
	if err != nil || !found {
		return time.Time{}, false, err
	}
	at, err := decodeValue[stampValue](v)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("tasks: stamp of %s for %v: %w", k, subject, err)
	}
	return at.At, true, nil
}

// Prune implements RunStore.Prune: it walks the done index from the oldest
// entry before before, pruneChunkRuns entries per batch, and deletes up to
// limit runs. Each batch is committed under RetryOnConflict and rebuilt from
// fresh reads on a conflict. The walk moves past every entry it does not
// delete a run for, so no entry it cannot act on stalls a later call: an
// entry whose run is gone, or whose run's own done key is another (requeued,
// or finished at another time), is deleted as an orphan; an undecodable run
// row is left for an operator (5T.5) and walked past (DATA8-8).
func (r *nativeRuns) Prune(ctx context.Context, before time.Time, limit int) (int, error) {
	if limit < 1 {
		return 0, fmt.Errorf("tasks: Prune limit %d: must be at least 1", limit)
	}
	deleted := 0
	var after []byte
	for deleted < limit {
		page, err := r.st.DoneBefore(ctx, before, after, pruneChunkRuns)
		if err != nil {
			return deleted, err
		}
		if len(page) == 0 {
			break
		}
		n, err := r.pruneChunk(ctx, page, before, limit-deleted)
		deleted += n
		if err != nil {
			return deleted, err
		}
		after = page[len(page)-1].Key
	}
	return deleted, nil
}

// pruneChunk acts, in one batch, on the done-index entries of page: up to max
// runs that a fresh read finds terminal, finished before before and indexed
// at exactly that entry are deleted, and orphan entries are removed (see
// Prune). It returns how many runs it deleted.
func (r *nativeRuns) pruneChunk(ctx context.Context, page []taskstore.DoneEntry, before time.Time, max int) (int, error) {
	n := 0
	err := storage.RetryOnConflict(ctx, maintenanceAttempts, func(ctx context.Context) (err error) {
		n = 0
		b := r.st.NewBatch()
		defer func() { err = errors.Join(err, b.Close()) }()
		for _, e := range page {
			v, found, err := readForUpdate(ctx, r.st, b, taskstore.RunKey(e.ID))
			if err != nil {
				return err
			}
			if !found {
				if err := r.st.Delete(b, e.Key); err != nil { // an entry without its run
					return err
				}
				continue
			}
			rec, err := decodeRun(e.ID, v)
			if err != nil {
				continue // undecodable rows are left for an operator, never guessed at
			}
			x := runIndex(rec)
			if !x.Terminal || !bytes.Equal(taskstore.DoneIndexKey(x.Finished, x.ID), e.Key) {
				if err := r.st.Delete(b, e.Key); err != nil { // a stale entry: the row is indexed elsewhere
					return err
				}
				continue
			}
			if n == max || !rec.Finished.Before(before) {
				continue
			}
			if err := r.st.DeleteRun(ctx, b, x); err != nil {
				return err
			}
			n++
		}
		return b.Commit(ctx, storage.Sync)
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// nativeClocks is NativeStores' ClockStore over sched/<kind>.
type nativeClocks struct{ st *taskstore.Store }

// Get implements ClockStore.Get.
func (c nativeClocks) Get(ctx context.Context, k Kind) (Clock, bool, error) {
	v, found, err := c.st.Get(ctx, taskstore.SchedKey(string(k)))
	if err != nil || !found {
		return Clock{}, false, err
	}
	clk, err := decodeValue[Clock](v)
	if err != nil {
		return Clock{}, false, fmt.Errorf("tasks: clock of %s: %w", k, err)
	}
	return clk, true, nil
}

// sameClock compares clocks by instant, not by location or monotonic
// reading.
func sameClock(a, b Clock) bool {
	return a.LastDue.Equal(b.LastDue) && a.LastFire.Equal(b.LastFire) && a.LastRun.Equal(b.LastRun) &&
		a.Missed == b.Missed && a.GateClosedAt.Equal(b.GateClosedAt) && a.ScheduleHash == b.ScheduleHash
}

// Advance implements ClockStore.Advance.
func (c nativeClocks) Advance(ctx context.Context, b *storage.Batch, k Kind, prev Clock, had bool, next Clock) error {
	if k == "" {
		return errors.New("tasks: clock advance without a kind")
	}
	key := taskstore.SchedKey(string(k))
	v, found, err := readForUpdate(ctx, c.st, b, key)
	if err != nil {
		return err
	}
	if found != had {
		return fmt.Errorf("%w: %s (stored %v, expected %v)", ErrClockConflict, k, found, had)
	}
	if found {
		cur, err := decodeValue[Clock](v)
		if err != nil {
			return fmt.Errorf("tasks: clock of %s: %w", k, err)
		}
		if !sameClock(cur, prev) {
			return fmt.Errorf("%w: %s", ErrClockConflict, k)
		}
	}
	return putValue(c.st, b, key, next)
}

// nativePause is NativeStores' PauseStore over the pause key.
type nativePause struct{ st *taskstore.Store }

// Get implements PauseStore.Get.
func (p nativePause) Get(ctx context.Context) (Pause, bool, error) {
	v, found, err := p.st.Get(ctx, taskstore.PauseKey())
	if err != nil || !found {
		return Pause{}, false, err
	}
	m, err := decodeValue[Pause](v)
	if err != nil {
		return Pause{}, false, fmt.Errorf("tasks: pause marker: %w", err)
	}
	return m, true, nil
}

// Set implements PauseStore.Set.
func (p nativePause) Set(_ context.Context, b *storage.Batch, m *Pause) error {
	if m == nil {
		return p.st.Delete(b, taskstore.PauseKey())
	}
	return putValue(p.st, b, taskstore.PauseKey(), *m)
}

// nativeStandDown is NativeStores' StandDownStore over standdown/<key>.
type nativeStandDown struct{ st *taskstore.Store }

// List implements StandDownStore.List, in key order.
func (s nativeStandDown) List(ctx context.Context) iter.Seq2[StandDown, error] {
	return scanValues[StandDown](ctx, s.st, taskstore.StandDownPrefix())
}

// Set implements StandDownStore.Set; the marker is stored under key, which
// wins over s.Key.
func (s nativeStandDown) Set(_ context.Context, b *storage.Batch, key Key, m *StandDown) error {
	return stageStandDown(s.st, b, key, m)
}

// ScanCheckpoints streams stored values for one run and name prefix.
func (r *nativeRuns) ScanCheckpoints(ctx context.Context, id RunID, prefix string) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		key := taskstore.CheckpointKey(string(id), prefix)
		// Exclude the final tuple terminator to match partial names.
		for v, err := range scanValues[checkpointValue](ctx, r.st, key[:len(key)-len(keys.Join(keys.Str("")))]) {
			if !yield(v.Data, err) {
				return
			}
		}
	}
}
