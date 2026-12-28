// file: internal/metabatch/fetch_ops_index_test.go
// guid: 5b7e0a34-9c26-4d18-a0f7-3e9b2c41d685

package metabatch_test

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// fetchIndexStore answers a legacy row by id and nothing else.
type fetchIndexStore struct {
	database.MockStore
	v1ByID map[string]*database.Operation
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

func TestCandidateFetchOps_ListsBothKindsNewestFirst(t *testing.T) {
	now := time.Now()
	created := now.Add(-time.Hour)
	client := &fetchRunClient{views: []tasks.RunView{
		{ID: "retired", Kind: "books.retired.bulk-metadata-fetch", State: tasks.StateSucceeded},
		{ID: "other", Kind: "books.metadata.stale-refetch", State: tasks.StateRunning},
		{ID: "live", Kind: fetchKind, State: tasks.StateRunning, Created: now},
		{ID: "both", Kind: fetchKind, State: tasks.StateSucceeded, Created: created, Finished: now},
	}}
	got := metabatch.CandidateFetchOps(t.Context(), client, 0)
	require.Len(t, client.queries, 1)
	require.Equal(t, []tasks.Kind{fetchKind, "books.retired.metadata-candidate-fetch"}, client.queries[0].Kinds)
	require.Equal(t, []metabatch.CandidateFetchOp{
		{ID: "live", Status: "running", CreatedAt: now},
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
		got := metabatch.CandidateFetchOps(t.Context(), client, 1)
		require.Len(t, got, 1)
		require.Equal(t, status, got[0].Status, state)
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
	got := metabatch.CandidateFetchOps(t.Context(), client, 2)
	require.Len(t, client.queries, 2)
	require.Equal(t, tasks.RunID("done-999"), client.queries[1].After)
	require.Len(t, got, 2)
	require.Equal(t, "done-0", got[0].ID)
	require.Equal(t, "waiting", got[1].ID)
	require.Equal(t, got[1:], metabatch.CandidateFetchOps(t.Context(), client, 1))
}

func TestCandidateFetchOps_NoPartialListingOnError(t *testing.T) {
	client := &fetchRunClient{views: []tasks.RunView{{ID: "core", Kind: fetchKind, State: tasks.StateRunning}}, err: fmt.Errorf("core down")}
	require.Empty(t, metabatch.CandidateFetchOps(t.Context(), client, 10))
	require.Empty(t, metabatch.CandidateFetchOps(t.Context(), nil, 10), "no client")
}

// CandidateFetchBookIDs and its tests were removed on 2026-09-19: the batch-
// fetch guard now reads ActiveCandidateFetchBookIDs (active_fetch_test.go).

// ---------------------------------------------------------------------------
// ResolveCandidateFetch — the legacy rows
// ---------------------------------------------------------------------------

func (s *fetchIndexStore) GetOperationByID(id string) (*database.Operation, error) {
	if s.v1ByID == nil {
		return nil, nil
	}
	return s.v1ByID[id], nil
}

// History keyed in v1 must keep resolving.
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

// The lookup is type-gated: a legacy row of another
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
