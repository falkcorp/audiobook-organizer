// file: internal/maintenance/jobs/prune_book_snapshots_test.go
// version: 1.4.0
// guid: 8bb33b18-e9eb-4210-87e4-f87bb86bf4ae
// last-edited: 2026-11-17

package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"testing"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// planWithTotal is what the store's planner answers for a book with n snapshots
// and nothing pinned: everything older than the newest keep is deletable.
func planWithTotal(n int) func(string, int) (database.BookSnapshotPrunePlan, error) {
	return func(_ string, keep int) (database.BookSnapshotPrunePlan, error) {
		return database.BookSnapshotPrunePlan{Total: n, Delete: max(0, n-keep)}, nil
	}
}

// resultCapture is a result setter that keeps the last stored value as JSON, as
// the operations row would serve it.
type resultCapture struct {
	mu  sync.Mutex
	raw []byte
}

func (r *resultCapture) set(v any) error {
	b, err := json.Marshal(v)
	r.mu.Lock()
	r.raw = b
	r.mu.Unlock()
	return err
}

func (r *resultCapture) decode(t *testing.T) map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.raw, "the job stored no result")
	var m map[string]any
	require.NoError(t, json.Unmarshal(r.raw, &m))
	return m
}

// Mirrors the unexported defaultKeepCount so the test states the expected value
// explicitly rather than reading it from the code under test.
const defaultKeepCountForTest = 10

func TestPruneBookSnapshotsJob_Registered(t *testing.T) {
	assertJobRegistered(t, "prune-book-snapshots")
}

// CanResume() and Policy().ResumePolicy must agree: since the v1 op minter was
// retired, Policy() is the only thing that resumes anything, so a job claiming
// CanResume() with ResumeDrop would simply never resume and nothing would report
// it. This job checkpoints nothing, so CanResume() says "no" and the policy re-runs
// it from zero after a restart (ResumeRequeue; ResumeDrop until 2026-12-07): a
// re-run is idempotent, since a book already at keep_count prunes zero.
func TestPruneBookSnapshotsJob_PolicyAgreesWithCanResume(t *testing.T) {
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	p := j.Policy()
	assert.False(t, j.CanResume(), "the job does not checkpoint")
	assert.Equal(t, opsregistry.ResumeRequeue, p.ResumePolicy,
		"a job that keeps no checkpoint re-runs from zero after a restart")
	assert.Positive(t, p.Timeout, "a non-positive timeout means the registry default")
	assert.NotEmpty(t, p.Capabilities, "the job reads and writes the library")
}

// recordingStore captures prune calls race-safely: Run fans out over NumCPU
// workers, so the hooks are invoked from many goroutines at once.
type pruneRecorder struct {
	mu     sync.Mutex
	pruned map[string]int // book id -> keepCount it was asked to keep
}

func (r *pruneRecorder) record(id string, keep int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pruned == nil {
		r.pruned = map[string]int{}
	}
	r.pruned[id] = keep
}

func (r *pruneRecorder) snapshot() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int{}
	maps.Copy(out, r.pruned)
	return out
}

// keep_count must ride the LIVE params channel (WithRawParams), which
// maintenance_job_op.go populates from the v2 operation row.
//
// The first version of this test stubbed GetOperationParamsFunc instead. It
// passed, and the feature was still completely inert: GetOperationParams reads
// opstate:<opID>:params, which only operations.SaveParams writes, and the
// maintenance dispatcher has not called SaveParams since the v1 op minter was
// retired (#2784). The stub was a hook production never populates -- the test
// asserted against a channel that did not exist.
func TestPruneBookSnapshotsJob_HonoursKeepCountFromLiveParams(t *testing.T) {
	rec := &pruneRecorder{}
	store := &database.MockStore{
		ListBookIDsFunc:           func() ([]string, error) { return []string{"b1"}, nil },
		PlanBookSnapshotPruneFunc: planWithTotal(100),
		// Deliberately NOT stubbed: if the job ever regresses to reading
		// GetOperationParams, it gets the zero value and falls back to the
		// default, which this assertion catches.
		PruneBookVersionsFunc: func(id string, keep int) (int, error) {
			rec.record(id, keep)
			return 97, nil
		},
	}

	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	ctx := maintenance.WithRawParams(context.Background(), json.RawMessage(`{"keep_count":3}`))
	require.NoError(t, j.Run(ctx, store, &noopReporter{}, false))

	assert.Equal(t, map[string]int{"b1": 3}, rec.snapshot(),
		"keep_count from the live params channel must reach PruneBookSnapshots")
}

// A zero or negative keep_count must NOT mean "keep nothing" -- that would turn
// a retention tweak into a full history wipe. This repo has already taken a
// production outage from a 0 config value being treated as load-bearing.
func TestPruneBookSnapshotsJob_ZeroKeepCountFallsBackToDefault(t *testing.T) {
	for _, body := range []string{`{"keep_count":0}`, `{"keep_count":-5}`, `{}`, `not json`} {
		rec := &pruneRecorder{}
		store := &database.MockStore{
			ListBookIDsFunc:           func() ([]string, error) { return []string{"b1"}, nil },
			PlanBookSnapshotPruneFunc: planWithTotal(100),
			PruneBookVersionsFunc: func(id string, keep int) (int, error) {
				rec.record(id, keep)
				return 90, nil
			},
		}
		j, err := maintenance.Get("prune-book-snapshots")
		require.NoError(t, err)
		ctx := maintenance.WithRawParams(context.Background(), json.RawMessage(body))
		require.NoError(t, j.Run(ctx, store, &noopReporter{}, false))
		assert.Equal(t, map[string]int{"b1": defaultKeepCountForTest}, rec.snapshot(),
			"params %q must fall back to the default, never to 0", body)
	}
}

func TestPruneBookSnapshotsJob_DefaultsWhenNoParams(t *testing.T) {
	rec := &pruneRecorder{}
	store := &database.MockStore{
		ListBookIDsFunc:           func() ([]string, error) { return []string{"b1"}, nil },
		PlanBookSnapshotPruneFunc: planWithTotal(100),
		PruneBookVersionsFunc: func(id string, keep int) (int, error) {
			rec.record(id, keep)
			return 90, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	require.NoError(t, j.Run(context.Background(), store, &noopReporter{}, false))
	assert.Equal(t, map[string]int{"b1": 10}, rec.snapshot(), "default keep_count is 10")
}

func TestPruneBookSnapshotsJob_DryRunDeletesNothing(t *testing.T) {
	rec := &pruneRecorder{}
	store := &database.MockStore{
		ListBookIDsFunc:           func() ([]string, error) { return []string{"b1", "b2"}, nil },
		PlanBookSnapshotPruneFunc: planWithTotal(50),
		PruneBookVersionsFunc: func(id string, keep int) (int, error) {
			rec.record(id, keep)
			return 40, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	var capture resultCapture
	ctx := maintenance.WithResultSetter(context.Background(), capture.set)
	require.NoError(t, j.Run(ctx, store, &noopReporter{}, true))
	assert.Empty(t, rec.snapshot(), "dry_run must not call PruneBookSnapshots at all")
	got := capture.decode(t)
	assert.EqualValues(t, 2, got["books_pruned"])
	assert.EqualValues(t, 80, got["snapshots_deleted"], "50 snapshots, keep 10, 2 books")
}

func TestPruneBookSnapshotsJob_SkipsBooksAtOrBelowKeepCount(t *testing.T) {
	rec := &pruneRecorder{}
	counts := map[string]int{"under": 9, "exact": 10, "over": 11}
	store := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return []string{"under", "exact", "over"}, nil },
		PlanBookSnapshotPruneFunc: func(id string, keep int) (database.BookSnapshotPrunePlan, error) {
			return planWithTotal(counts[id])(id, keep)
		},
		PruneBookVersionsFunc: func(id string, keep int) (int, error) {
			rec.record(id, keep)
			return 1, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	require.NoError(t, j.Run(context.Background(), store, &noopReporter{}, false))

	got := rec.snapshot()
	assert.Contains(t, got, "over", "a book with more snapshots than keep_count must be pruned")
	assert.NotContains(t, got, "exact", "a book exactly at keep_count has nothing to delete")
	assert.NotContains(t, got, "under", "a book below keep_count has nothing to delete")
}

// A prune failure must surface. A library-wide job that swallows every error and
// returns nil reports success while deleting nothing.
func TestPruneBookSnapshotsJob_ReportsFailures(t *testing.T) {
	store := &database.MockStore{
		ListBookIDsFunc:           func() ([]string, error) { return []string{"b1"}, nil },
		PlanBookSnapshotPruneFunc: planWithTotal(100),
		PruneBookVersionsFunc: func(id string, keep int) (int, error) {
			return 0, errors.New("pebble: write failed")
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	err = j.Run(context.Background(), store, &noopReporter{}, false)
	require.Error(t, err, "a run whose deletes all failed must not report success")
	assert.Contains(t, err.Error(), "1 failures")
}

// The fan-out must cover every book, not just the first worker's share.
func TestPruneBookSnapshotsJob_VisitsEveryBook(t *testing.T) {
	const n = 500
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("b%d", i)
	}
	rec := &pruneRecorder{}
	store := &database.MockStore{
		ListBookIDsFunc:           func() ([]string, error) { return ids, nil },
		PlanBookSnapshotPruneFunc: planWithTotal(20),
		PruneBookVersionsFunc: func(id string, keep int) (int, error) {
			rec.record(id, keep)
			return 10, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	require.NoError(t, j.Run(context.Background(), store, &noopReporter{}, false))
	assert.Len(t, rec.snapshot(), n, "every book must be visited exactly once")
}

// A dry run reports what the prune would keep because a merge journal row points
// at it, and reads the journal once for the "already lost" audit, not per book.
func TestPruneBookSnapshotsJob_DryRunReportsPinsAndLostMergeSnapshots(t *testing.T) {
	ids := []string{"b1", "b2", "b3"}
	var auditCalls atomic.Int32
	store := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return ids, nil },
		PlanBookSnapshotPruneFunc: func(id string, keep int) (database.BookSnapshotPrunePlan, error) {
			if id == "b2" {
				return database.BookSnapshotPrunePlan{Total: 12, Delete: 0, PinnedByJournal: 2}, nil
			}
			return database.BookSnapshotPrunePlan{Total: 15, Delete: 4, PinnedByJournal: 1}, nil
		},
		AuditMergeJournalSnapshotsFunc: func(idCap int) (database.MergeJournalSnapshotAudit, error) {
			auditCalls.Add(1)
			assert.Equal(t, 200, idCap, "the id list is capped")
			return database.MergeJournalSnapshotAudit{
				LiveEntries: 7, MissingSnapshotEntries: 3,
				MissingJournalIDs: []string{"dedup:automerge:0000000000000001", "dedup:automerge:0000000000000002"},
				Truncated:         1,
				StaleProvisional:  2, StaleProvisionalIDs: []string{"dedup:automerge:0000000000000009"}, StaleProvisionalTruncated: 1,
			}, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	var capture resultCapture
	require.NoError(t, j.Run(maintenance.WithResultSetter(context.Background(), capture.set), store, &noopReporter{}, true))

	got := capture.decode(t)
	assert.EqualValues(t, 4, got["pinned_by_journal"], "1 + 2 + 1")
	assert.EqualValues(t, 8, got["snapshots_deleted"], "pinned snapshots are not counted as deletable")
	assert.EqualValues(t, 2, got["books_pruned"], "b2 has nothing deletable")
	assert.EqualValues(t, 7, got["live_merge_journals"])
	assert.EqualValues(t, 3, got["merge_journals_missing_snapshots"])
	assert.EqualValues(t, 1, got["merge_journals_missing_truncated"])
	assert.Equal(t, []any{"dedup:automerge:0000000000000001", "dedup:automerge:0000000000000002"}, got["merge_journals_missing_ids"])
	assert.EqualValues(t, 2, got["stale_provisional_merge_journals"])
	assert.EqualValues(t, 1, got["stale_provisional_merge_journals_truncated"])
	assert.Equal(t, []any{"dedup:automerge:0000000000000009"}, got["stale_provisional_merge_journal_ids"])
	assert.EqualValues(t, 1, auditCalls.Load(), "one pass over the journal for the whole run")
}

// An audit that cannot read the journal must fail the dry run, not report that
// no merge has lost its snapshots.
func TestPruneBookSnapshotsJob_DryRunFailsWhenTheAuditCannotRun(t *testing.T) {
	store := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return []string{"b1"}, nil },
		AuditMergeJournalSnapshotsFunc: func(int) (database.MergeJournalSnapshotAudit, error) {
			return database.MergeJournalSnapshotAudit{}, errors.New("journal unreadable")
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	var capture resultCapture
	err = j.Run(maintenance.WithResultSetter(context.Background(), capture.set), store, &noopReporter{}, true)
	require.ErrorContains(t, err, "journal unreadable")
}

// A real run does not audit (the audit is the dry run's report) and still
// deletes only what the planner says is deletable.
func TestPruneBookSnapshotsJob_RealRunSkipsTheAuditAndSkipsFullyPinnedBooks(t *testing.T) {
	rec := &pruneRecorder{}
	store := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return []string{"pinned", "free"}, nil },
		PlanBookSnapshotPruneFunc: func(id string, keep int) (database.BookSnapshotPrunePlan, error) {
			if id == "pinned" {
				return database.BookSnapshotPrunePlan{Total: 12, Delete: 0, PinnedByJournal: 2}, nil
			}
			return database.BookSnapshotPrunePlan{Total: 12, Delete: 2}, nil
		},
		AuditMergeJournalSnapshotsFunc: func(int) (database.MergeJournalSnapshotAudit, error) {
			t.Error("a real run must not run the audit")
			return database.MergeJournalSnapshotAudit{}, nil
		},
		PruneBookVersionsFunc: func(id string, keep int) (int, error) {
			rec.record(id, keep)
			return 2, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	require.NoError(t, j.Run(context.Background(), store, &noopReporter{}, false))
	assert.Equal(t, map[string]int{"free": 10}, rec.snapshot(), "a book whose only deletable snapshots are pinned is not pruned")
}

// A dry run whose result cannot be stored fails: the result is its only product.
func TestPruneBookSnapshotsJob_DryRunFailsWithoutAResultSetter(t *testing.T) {
	store := &database.MockStore{ListBookIDsFunc: func() ([]string, error) { return nil, nil }}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	require.ErrorIs(t, j.Run(context.Background(), store, &noopReporter{}, true), maintenance.ErrNoResultSetter)
}

// A store with no snapshot planner fails the run before it lists or deletes
// anything. The planner is a capability outside database.Store, so this is the
// one way a job can find itself without it (an opaque decorator): it must fail
// loudly, not prune without the journal pin or report a dry run it cannot back.
func TestPruneBookSnapshotsJob_StoreWithoutPlannerFailsBeforeAnyWork(t *testing.T) {
	var listed, pruned atomic.Int64
	inner := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { listed.Add(1); return []string{"b1"}, nil },
		PruneBookVersionsFunc: func(string, int) (int, error) {
			pruned.Add(1)
			return 1, nil
		},
	}
	// Embedding the Store interface (not *MockStore) forwards only Store's
	// methods, so the planner capability is hidden, as behind an opaque decorator.
	opaque := struct{ maintenance.JobStore }{inner}

	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	for _, dryRun := range []bool{true, false} {
		err = j.Run(context.Background(), opaque, &noopReporter{}, dryRun)
		require.Error(t, err, "dry_run=%t", dryRun)
		assert.Contains(t, err.Error(), "SnapshotPrunePlanner")
	}
	assert.Zero(t, listed.Load(), "nothing is listed before the capability check")
	assert.Zero(t, pruned.Load(), "nothing is pruned without a planner")
}

// A merge journal row that cannot be read blocks the whole run, in both modes,
// before any book is listed, planned or pruned, and the error names the row.
func TestPruneBookSnapshotsJob_UnreadableJournalRowFailsBothModesBeforeAnyWork(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dry_run=%t", dryRun), func(t *testing.T) {
			var listed, planned, pruned, audited atomic.Int64
			store := &database.MockStore{
				CheckSnapshotPinsFunc: func() error {
					return &database.MergeJournalRowUnreadableError{Key: "dedup:automerge:00000000000000aa", Err: errors.New("invalid character")}
				},
				ListBookIDsFunc: func() ([]string, error) { listed.Add(1); return []string{"b1", "b2"}, nil },
				PlanBookSnapshotPruneFunc: func(string, int) (database.BookSnapshotPrunePlan, error) {
					planned.Add(1)
					return database.BookSnapshotPrunePlan{Total: 20, Delete: 10}, nil
				},
				AuditMergeJournalSnapshotsFunc: func(int) (database.MergeJournalSnapshotAudit, error) {
					audited.Add(1)
					return database.MergeJournalSnapshotAudit{}, nil
				},
				PruneBookVersionsFunc: func(string, int) (int, error) { pruned.Add(1); return 10, nil },
			}
			j, err := maintenance.Get("prune-book-snapshots")
			require.NoError(t, err)
			var capture resultCapture
			err = j.Run(maintenance.WithResultSetter(context.Background(), capture.set), store, &noopReporter{}, dryRun)
			require.Error(t, err)
			var unreadable *database.MergeJournalRowUnreadableError
			require.ErrorAs(t, err, &unreadable)
			require.ErrorContains(t, err, "dedup:automerge:00000000000000aa")
			assert.Zero(t, listed.Load()+planned.Load()+pruned.Load()+audited.Load(), "nothing ran")
		})
	}
}

// A dry run stores its audit before the per-book pass. If a book then fails the
// run errors, and the stored result is the final one with complete=true and the
// failure count, not the audit-only placeholder (complete=false).
func TestPruneBookSnapshotsJob_DryRunWithAFailedBookKeepsTheAuditAndMarksTheResultComplete(t *testing.T) {
	store := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return []string{"ok", "bad"}, nil },
		PlanBookSnapshotPruneFunc: func(id string, keep int) (database.BookSnapshotPrunePlan, error) {
			if id == "bad" {
				return database.BookSnapshotPrunePlan{}, errors.New("plan failed")
			}
			return database.BookSnapshotPrunePlan{Total: 15, Delete: 5}, nil
		},
		AuditMergeJournalSnapshotsFunc: func(int) (database.MergeJournalSnapshotAudit, error) {
			return database.MergeJournalSnapshotAudit{LiveEntries: 4, MissingSnapshotEntries: 1, StaleProvisional: 2}, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	var capture resultCapture
	err = j.Run(maintenance.WithResultSetter(context.Background(), capture.set), store, &noopReporter{}, true)
	require.ErrorContains(t, err, "1 failures")
	require.ErrorContains(t, err, "4 live entries", "the audit's numbers are in the error text too: the native shell drops a failing run's result")

	got := capture.decode(t)
	assert.Equal(t, true, got["complete"])
	assert.EqualValues(t, 1, got["failed"])
	assert.EqualValues(t, 4, got["live_merge_journals"])
	assert.EqualValues(t, 1, got["merge_journals_missing_snapshots"])
}

// The audit is stored BEFORE the per-book pass, with complete=false, so a run
// that dies part way still leaves it behind.
func TestPruneBookSnapshotsJob_DryRunStoresTheAuditBeforeThePerBookPass(t *testing.T) {
	var capture resultCapture
	var atFirstPlan map[string]any
	var once sync.Once
	store := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return []string{"b1"}, nil },
		PlanBookSnapshotPruneFunc: func(string, int) (database.BookSnapshotPrunePlan, error) {
			once.Do(func() { atFirstPlan = capture.decode(t) })
			return database.BookSnapshotPrunePlan{Total: 12, Delete: 2}, nil
		},
		AuditMergeJournalSnapshotsFunc: func(int) (database.MergeJournalSnapshotAudit, error) {
			return database.MergeJournalSnapshotAudit{LiveEntries: 9}, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	require.NoError(t, j.Run(maintenance.WithResultSetter(context.Background(), capture.set), store, &noopReporter{}, true))

	require.NotNil(t, atFirstPlan, "a result was already stored when the first book was planned")
	assert.Equal(t, false, atFirstPlan["complete"])
	assert.EqualValues(t, 9, atFirstPlan["live_merge_journals"])
	assert.Equal(t, true, capture.decode(t)["complete"], "the finished run replaces it")
}

// A cancel that arrives while the last book is being planned makes the workers skip
// the books still queued and return nil, so errgroup's Wait reports success. The
// run must still return the cancellation and must not store complete:true with
// the partial counts: the audit placeholder, complete:false, is what is left.
func TestPruneBookSnapshotsJob_CancelDuringThePassNeverStoresACompleteResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var capture resultCapture
	store := &database.MockStore{
		ListBookIDsFunc: func() ([]string, error) { return []string{"only"}, nil },
		PlanBookSnapshotPruneFunc: func(string, int) (database.BookSnapshotPrunePlan, error) {
			cancel() // the cancel lands after the last book was handed to a worker
			return database.BookSnapshotPrunePlan{Total: 12, Delete: 2}, nil
		},
		AuditMergeJournalSnapshotsFunc: func(int) (database.MergeJournalSnapshotAudit, error) {
			return database.MergeJournalSnapshotAudit{LiveEntries: 3}, nil
		},
	}
	j, err := maintenance.Get("prune-book-snapshots")
	require.NoError(t, err)
	err = j.Run(maintenance.WithResultSetter(ctx, capture.set), store, &noopReporter{}, true)
	require.ErrorIs(t, err, context.Canceled)

	got := capture.decode(t)
	assert.Equal(t, false, got["complete"], "the partial counts are not stored as the whole library's")
	assert.EqualValues(t, 3, got["live_merge_journals"], "the audit survives")
}
