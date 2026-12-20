// file: internal/metabatch/fetch_ops_index_test.go
// guid: 5b7e0a34-9c26-4d18-a0f7-3e9b2c41d685

package metabatch_test

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"sort"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// fetchIndexStore answers both listings and nothing else.
type fetchIndexStore struct {
	database.MockStore
	ops    []database.Operation
	opsErr error
	v2Rows []database.OperationV2Row
	v2Err  error

	v2ByID  map[string]*database.OperationV2Row
	v1ByID  map[string]*database.Operation
	v2Calls int
	v1Calls int
}

func (s *fetchIndexStore) GetRecentOperations(limit int) ([]database.Operation, error) {
	s.v1Calls++
	return s.ops, s.opsErr
}

func (s *fetchIndexStore) ListOperationsV2Since(since time.Time, limit int) ([]database.OperationV2Row, error) {
	s.v2Calls++
	return s.v2Rows, s.v2Err
}

func (s *fetchIndexStore) GetOperationV2(id string) (*database.OperationV2Row, error) {
	if s.v2ByID == nil {
		return nil, nil
	}
	return s.v2ByID[id], nil
}

// ---------------------------------------------------------------------------
// RemainingBooksToFetch — the resume guard
// ---------------------------------------------------------------------------

// The regression this exists for: ResumePolicy=ResumeRestart re-enters Run with
// the ORIGINAL book list, so a filter that does not actually remove fetched
// books turns every restart into a full re-fetch.
func TestRemainingBooksToFetch_SkipsBooksThatAlreadyHaveResults(t *testing.T) {
	existing := []database.OperationResult{
		{BookID: "b1"}, {BookID: "b2"},
	}
	got := metabatch.RemainingBooksToFetch(existing, []string{"b1", "b2", "b3", "b4"})

	want := []string{"b3", "b4"}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v (order preserved), got %v", want, got)
		}
	}
}

func TestRemainingBooksToFetch_AllDoneYieldsEmpty(t *testing.T) {
	existing := []database.OperationResult{{BookID: "b1"}, {BookID: "b2"}}
	if got := metabatch.RemainingBooksToFetch(existing, []string{"b1", "b2"}); len(got) != 0 {
		t.Fatalf("expected nothing left to fetch, got %v", got)
	}
}

// A fresh run has no result rows and must fetch the whole list — the filter
// must not silently drop work on the common path.
func TestRemainingBooksToFetch_NoResultsFetchesEverything(t *testing.T) {
	want := []string{"b1", "b2", "b3"}
	got := metabatch.RemainingBooksToFetch(nil, want)
	if len(got) != len(want) {
		t.Fatalf("a fresh run must fetch all %d books, got %v", len(want), got)
	}
}

// A result row for a book that was never requested must not shrink the list.
func TestRemainingBooksToFetch_IgnoresUnrelatedResults(t *testing.T) {
	existing := []database.OperationResult{{BookID: "other"}}
	got := metabatch.RemainingBooksToFetch(existing, []string{"b1", "b2"})
	if len(got) != 2 {
		t.Fatalf("unrelated result must not skip requested books, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// CandidateFetchOps — core and books history
// ---------------------------------------------------------------------------

const fetchKind tasks.Kind = "books.metadata.candidate-fetch"

// Deliberately return unrelated kinds too, so the reader must both scope its
// query and check the kind before accepting a result.
type fetchRunClient struct {
	views   []tasks.RunView
	err     error
	queries []tasks.RunQuery
}

func (c *fetchRunClient) Runs(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	c.queries = append(c.queries, q)
	return func(yield func(tasks.RunView, error) bool) {
		page := c.views
		if q.After != "" {
			i := slices.IndexFunc(page, func(v tasks.RunView) bool { return v.ID == q.After })
			if i < 0 {
				yield(tasks.RunView{}, fmt.Errorf("unknown cursor %s", q.After))
				return
			}
			page = page[i+1:]
		}
		for _, v := range page[:min(len(page), q.Limit, 1000)] {
			if !yield(v, nil) {
				return
			}
		}
		if c.err != nil {
			yield(tasks.RunView{}, c.err)
		}
	}
}

func TestCandidateFetchOps_MergesByIDAndKeepsCoreTimes(t *testing.T) {
	now := time.Now()
	created := now.Add(-time.Hour)
	client := &fetchRunClient{views: []tasks.RunView{
		{ID: "retired", Kind: "books.retired.bulk-metadata-fetch", State: tasks.StateSucceeded},
		{ID: "other", Kind: "books.metadata.stale-refetch", State: tasks.StateRunning},
		{ID: "live", Kind: fetchKind, State: tasks.StateRunning, Created: now},
		{ID: "both", Kind: fetchKind, State: tasks.StateSucceeded, Created: created, Finished: now},
	}}
	store := &fetchIndexStore{v2Rows: []database.OperationV2Row{
		{ID: "both", DefID: metabatch.CandidateFetchDefID, Status: "queued", QueuedAt: now},
		{ID: "legacy", DefID: metabatch.CandidateFetchDefID, Status: "failed", QueuedAt: now.Add(-time.Minute)},
	}}
	got := metabatch.CandidateFetchOps(t.Context(), store, client, 0)
	require.Len(t, client.queries, 1)
	require.Equal(t, []tasks.Kind{fetchKind, "books.retired.metadata-candidate-fetch"}, client.queries[0].Kinds)
	require.Equal(t, []metabatch.CandidateFetchOp{
		{ID: "live", Status: "running", CreatedAt: now},
		{ID: "legacy", Status: "failed", CreatedAt: now.Add(-time.Minute)},
		{ID: "both", Status: "completed", CreatedAt: created, CompletedAt: &now},
	}, got)
}

func TestCandidateFetchOps_CoreStates(t *testing.T) {
	for state, status := range map[tasks.RunState]string{
		tasks.StateQueued: "queued", tasks.StateWaitingDeps: "queued",
		tasks.StateRunning: "running", tasks.StateStopping: "running",
		tasks.StateInterrupted: "running", tasks.StateInterruptedQuiesced: "running",
		tasks.StateAwaitingDecision: "running", tasks.StateSucceeded: "completed",
		tasks.StateFailed: "failed", tasks.StateTimedOut: "failed",
		tasks.StateCanceled: "canceled", tasks.StateInterruptedDropped: "failed",
	} {
		client := &fetchRunClient{views: []tasks.RunView{{ID: "run", Kind: fetchKind, State: state}}}
		got := metabatch.CandidateFetchOps(t.Context(), &fetchIndexStore{}, client, 1)
		require.Len(t, got, 1)
		require.Equal(t, status, got[0].Status, state)
		require.Equal(t, !state.Terminal(), metabatch.IsActiveFetchStatus(got[0].Status), state)
	}
}

func TestCandidateFetchOps_QueuedBeyondCorePageSurvivesLimit(t *testing.T) {
	now := time.Now()
	client := &fetchRunClient{}
	for i := range 1000 {
		client.views = append(client.views, tasks.RunView{
			ID: tasks.RunID(fmt.Sprintf("done-%d", i)), Kind: fetchKind, State: tasks.StateSucceeded,
			Created: now.Add(-time.Duration(i) * time.Second),
		})
	}
	client.views = append(client.views, tasks.RunView{ID: "waiting", Kind: fetchKind, State: tasks.StateWaitingDeps, Created: now.Add(-time.Hour)})
	store := &fetchIndexStore{v2Rows: []database.OperationV2Row{
		{ID: "queued", DefID: metabatch.CandidateFetchDefID, Status: "queued", QueuedAt: now.Add(-2 * time.Hour)},
	}}
	got := metabatch.CandidateFetchOps(t.Context(), store, client, 3)
	require.Len(t, client.queries, 2)
	require.Equal(t, tasks.RunID("done-999"), client.queries[1].After)
	require.Len(t, got, 3)
	require.Equal(t, "done-0", got[0].ID)
	require.Equal(t, "waiting", got[1].ID)
	require.Equal(t, "queued", got[2].ID)
	require.Equal(t, got[1:], metabatch.CandidateFetchOps(t.Context(), store, client, 1))
}

func TestCandidateFetchOps_NoPartialListingOnError(t *testing.T) {
	client := &fetchRunClient{views: []tasks.RunView{{ID: "core", Kind: fetchKind, State: tasks.StateRunning}}, err: fmt.Errorf("core down")}
	store := &fetchIndexStore{v2Rows: []database.OperationV2Row{{ID: "legacy", DefID: metabatch.CandidateFetchDefID}}}
	require.Empty(t, metabatch.CandidateFetchOps(t.Context(), store, client, 10))
	client.err = nil
	store.v2Err = fmt.Errorf("v2 down")
	require.Empty(t, metabatch.CandidateFetchOps(t.Context(), store, client, 10))
}

func TestCandidateFetchOps_ListsV2NewestFirstAndFiltersOtherDefs(t *testing.T) {
	now := time.Now()
	store := &fetchIndexStore{
		v2Rows: []database.OperationV2Row{
			{ID: "new", DefID: metabatch.CandidateFetchDefID, Status: "running", QueuedAt: now},
			{ID: "old", DefID: metabatch.CandidateFetchDefID, Status: "completed", QueuedAt: now.Add(-time.Hour)},
			{ID: "other-def", DefID: "library.scan", Status: "running", QueuedAt: now},
		},
	}

	got := metabatch.CandidateFetchOps(t.Context(), store, nil, 100)
	if len(got) != 2 {
		t.Fatalf("expected exactly the 2 candidate fetches, got %d: %+v", len(got), got)
	}
	if got[0].ID != "new" || got[1].ID != "old" {
		t.Fatalf("expected newest-first [new old], got [%s %s]", got[0].ID, got[1].ID)
	}
}

func TestCandidateFetchOps_DoesNotDoubleCountAnID(t *testing.T) {
	now := time.Now()
	store := &fetchIndexStore{
		v2Rows: []database.OperationV2Row{
			{ID: "dup", DefID: metabatch.CandidateFetchDefID, Status: "completed", QueuedAt: now},
			{ID: "dup", DefID: metabatch.CandidateFetchDefID, Status: "running", QueuedAt: now},
		},
	}
	got := metabatch.CandidateFetchOps(t.Context(), store, nil, 100)
	if len(got) != 1 {
		t.Fatalf("a repeated id must appear once, got %d", len(got))
	}
}

// A listing error degrades to an empty list rather than a panic or a partial
// answer presented as complete.
func TestCandidateFetchOps_ListingErrorYieldsNothing(t *testing.T) {
	store := &fetchIndexStore{v2Err: fmt.Errorf("v2 down")}
	if got := metabatch.CandidateFetchOps(t.Context(), store, nil, 100); len(got) != 0 {
		t.Fatalf("a failed listing must yield nothing, got %+v", got)
	}
}

// The v2 listing must actually be consulted — a version that queried nothing
// would pass several tests above by accident.
//
// This asserted BOTH keyspaces until 2026-09-07. The v1 pass is gone, and with
// it v1Calls: nothing has minted a v1 row since the minter was retired, so that
// listing could only ever return pre-2026-08-23 history.
func TestCandidateFetchOps_QueriesTheV2Keyspace(t *testing.T) {
	store := &fetchIndexStore{}
	metabatch.CandidateFetchOps(t.Context(), store, nil, 100)
	if store.v2Calls != 1 {
		t.Errorf("expected 1 v2 listing call, got %d", store.v2Calls)
	}
	if store.v1Calls != 0 {
		t.Errorf("the v1 keyspace must no longer be consulted, got %d call(s)", store.v1Calls)
	}
}

// CandidateFetchBookIDs and its tests were removed on 2026-09-19: the batch-
// fetch guard now reads ActiveCandidateFetchBookIDs (active_fetch_test.go).

// ---------------------------------------------------------------------------
// IsActiveFetchStatus — two status vocabularies
// ---------------------------------------------------------------------------

// v1 queues at "pending", v2 at "queued". A guard that knew only one spelling
// would let a second fetch re-request every book the first had queued.
func TestIsActiveFetchStatus_SpansBothVocabularies(t *testing.T) {
	for _, s := range []string{"pending", "queued", "running"} {
		if !metabatch.IsActiveFetchStatus(s) {
			t.Errorf("%q must count as active", s)
		}
	}
	for _, s := range []string{"completed", "failed", "canceled", "interrupted", ""} {
		if metabatch.IsActiveFetchStatus(s) {
			t.Errorf("%q must not count as active", s)
		}
	}
}

// ---------------------------------------------------------------------------
// ResolveCandidateFetch — an id from either era must resolve
// ---------------------------------------------------------------------------

func (s *fetchIndexStore) GetOperationByID(id string) (*database.Operation, error) {
	if s.v1ByID == nil {
		return nil, nil
	}
	return s.v1ByID[id], nil
}

// The #2747 shape: a run keyed in v2 must not 404 at an endpoint that used to
// look ids up in v1 only.
func TestResolveCandidateFetch_FindsV2KeyedRun(t *testing.T) {
	now := time.Now()
	store := &fetchIndexStore{
		v2ByID: map[string]*database.OperationV2Row{
			"v2op": {
				ID: "v2op", DefID: metabatch.CandidateFetchDefID, Status: "running",
				ProgressCurrent: 3, ProgressTotal: 10, ProgressMessage: "fetched 3/10",
				QueuedAt: now,
			},
		},
	}
	op := metabatch.ResolveCandidateFetch(store, "v2op")
	if op == nil {
		t.Fatal("a v2-keyed run must resolve, not 404")
	}
	if op.Progress != 3 || op.Total != 10 || op.Message != "fetched 3/10" {
		t.Errorf("progress must carry across the shape mapping, got %d/%d %q",
			op.Progress, op.Total, op.Message)
	}
	if op.Status != "running" {
		t.Errorf("expected status running, got %q", op.Status)
	}
}

// History keyed in v1 must keep resolving too.
func TestResolveCandidateFetch_StillFindsLegacyRun(t *testing.T) {
	store := &fetchIndexStore{
		v1ByID: map[string]*database.Operation{
			"v1op": {ID: "v1op", Type: "metadata_candidate_fetch", Status: "completed", Progress: 5, Total: 5},
		},
	}
	op := metabatch.ResolveCandidateFetch(store, "v1op")
	if op == nil || op.ID != "v1op" || op.Progress != 5 {
		t.Fatalf("a v1-keyed run must still resolve, got %+v", op)
	}
}

// The v1 fallback is type-gated like the v2 branch: a legacy row of another
// type must not be served under the candidate-fetch contract, so the caller
// answers 404 for it.
func TestResolveCandidateFetch_V1RowOfAnotherTypeResolvesToNil(t *testing.T) {
	store := &fetchIndexStore{
		v1ByID: map[string]*database.Operation{
			"scan1": {ID: "scan1", Type: "library_scan", Status: "completed"},
		},
	}
	if op := metabatch.ResolveCandidateFetch(store, "scan1"); op != nil {
		t.Fatalf("a v1 row of another type must resolve to nil so the caller 404s, got %+v", op)
	}
}

func TestResolveCandidateFetch_UnknownIDResolvesToNil(t *testing.T) {
	store := &fetchIndexStore{}
	if op := metabatch.ResolveCandidateFetch(store, "nope"); op != nil {
		t.Fatalf("an unknown id must resolve to nil so the caller 404s, got %+v", op)
	}
}

// ---------------------------------------------------------------------------
// The limit must bound the ANSWER, not the store scan
// ---------------------------------------------------------------------------

// listCapStore models ListOperationsV2Since faithfully on the point that
// matters: it sorts StartedAt DESC NULLS LAST and truncates to `limit` BEFORE
// the caller can filter by DefID. A queued op has StartedAt == nil, so it sorts
// last and is the first row dropped.
type listCapStore struct {
	database.MockStore
	rows       []database.OperationV2Row
	gotV2Limit int
}

func (s *listCapStore) GetRecentOperations(int) ([]database.Operation, error) { return nil, nil }

func (s *listCapStore) ListOperationsV2Since(_ time.Time, limit int) ([]database.OperationV2Row, error) {
	s.gotV2Limit = limit
	all := append([]database.OperationV2Row(nil), s.rows...)
	sort.SliceStable(all, func(i, j int) bool {
		si, sj := all[i].StartedAt, all[j].StartedAt
		if si == nil && sj == nil {
			return all[i].QueuedAt.After(all[j].QueuedAt)
		}
		if si == nil {
			return false
		}
		if sj == nil {
			return true
		}
		return si.After(*sj)
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// THE BUG: passing the caller's small limit straight through meant that once
// enough unrelated ops had STARTED, a just-queued candidate fetch fell off the
// bottom of the store's sort and the per-book dedup guard stopped seeing it —
// so a second request re-requested every book the first had queued. That is the
// precise failure the guard exists to prevent.
func TestCandidateFetchOps_QueuedRunSurvivesACrowdedOpsTable(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Minute)

	var rows []database.OperationV2Row
	// More than 5000 unrelated ops that have already STARTED, so they sort above anything queued.
	for i := range 5100 {
		rows = append(rows, database.OperationV2Row{
			ID: fmt.Sprintf("other-%d", i), DefID: "library.scan",
			Status: "running", QueuedAt: now, StartedAt: &started,
		})
	}
	// One candidate fetch that is QUEUED — StartedAt nil, so it sorts dead last.
	rows = append(rows, database.OperationV2Row{
		ID: "queued-fetch", DefID: metabatch.CandidateFetchDefID,
		Status: "queued", QueuedAt: now,
	})

	store := &listCapStore{rows: rows}
	got := metabatch.CandidateFetchOps(t.Context(), store, nil, 200)

	if len(got) != 1 || got[0].ID != "queued-fetch" {
		t.Fatalf("a queued fetch must survive a crowded ops table; got %+v (store was asked for limit=%d)",
			got, store.gotV2Limit)
	}
	if !metabatch.IsActiveFetchStatus(got[0].Status) {
		t.Errorf("the queued fetch must read as active, got %q", got[0].Status)
	}
}

// The caller's limit still bounds what comes back — it just applies to candidate
// fetches rather than to the raw scan.
func TestCandidateFetchOps_LimitBoundsTheResult(t *testing.T) {
	now := time.Now()
	var rows []database.OperationV2Row
	for i := range 10 {
		rows = append(rows, database.OperationV2Row{
			ID: fmt.Sprintf("f-%d", i), DefID: metabatch.CandidateFetchDefID,
			Status: "completed", QueuedAt: now.Add(-time.Duration(i) * time.Minute),
		})
	}
	got := metabatch.CandidateFetchOps(t.Context(), &listCapStore{rows: rows}, nil, 3)
	if len(got) != 3 {
		t.Fatalf("limit must bound the returned fetches, got %d", len(got))
	}
	if got[0].ID != "f-0" {
		t.Errorf("the limit must keep the NEWEST, got %s first", got[0].ID)
	}
}

// A non-fetch op id must not resolve as a fetch. GET /operations/:id/results is
// a generic route, so without a DefID guard a library.scan id would come back
// 200 with an empty result set and a fabricated type.
func TestResolveCandidateFetch_RejectsANonFetchV2Op(t *testing.T) {
	store := &fetchIndexStore{
		v2ByID: map[string]*database.OperationV2Row{
			"scan-op": {ID: "scan-op", DefID: "library.scan", Status: "running"},
		},
	}
	if op := metabatch.ResolveCandidateFetch(store, "scan-op"); op != nil {
		t.Fatalf("a library.scan id must not resolve as a candidate fetch, got %+v", op)
	}
}
