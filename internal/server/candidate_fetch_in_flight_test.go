// file: internal/server/candidate_fetch_in_flight_test.go
// guid: 3c9e5a72-1d48-4b6f-8e20-a7f4c1d9b563

package server

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

type fetchRows struct {
	TaskRows
	q    tasks.RunQuery
	recs []tasks.RunRecord
	err  error
}

func (f *fetchRows) List(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunRecord, error] {
	f.q = q
	return func(yield func(tasks.RunRecord, error) bool) {
		if f.err != nil {
			yield(tasks.RunRecord{}, f.err)
			return
		}
		for _, r := range f.recs {
			if !yield(r, nil) {
				return
			}
		}
	}
}

func flipServerWithRows(rows TaskRows) *Server {
	return &Server{
		tasksOnCore: func(context.Context, string, json.RawMessage, opsregistry.EnqueueOptions) (string, error) {
			return "", nil
		},
		taskRows: func() TaskRows { return rows },
	}
}

// Under the flip the guard is every live core fetch run's params book_ids plus
// the books the runs running here claimed (an unfetched run's selection).
func TestActiveCandidateFetchBookIDs_ReadsCoreRunsAndClaims(t *testing.T) {
	rows := &fetchRows{recs: []tasks.RunRecord{
		{RunView: tasks.RunView{ID: "q1", State: tasks.StateQueued}, Params: []byte(`{"book_ids":["b1","b2"],"total_books":2}`)},
		{RunView: tasks.RunView{ID: "u1", State: tasks.StateRunning}, Params: []byte(`{"unfetched":true}`)},
		{RunView: tasks.RunView{ID: "bad", State: tasks.StateQueued}, Params: []byte(`not json`)},
	}}
	s := flipServerWithRows(rows)
	s.candidateFetchRuns.claim("u1", []string{"b3"})

	got, err := s.activeCandidateFetchBookIDs(context.Background())
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"b1": true, "b2": true, "b3": true}, got)
	require.Equal(t, []tasks.Kind{"books.metadata.candidate-fetch", "books.metadata.stale-refetch"}, rows.q.Kinds)
	require.ElementsMatch(t, []tasks.RunState{tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning}, rows.q.States)

	s.candidateFetchRuns.release("u1")
	got, err = s.activeCandidateFetchBookIDs(context.Background())
	require.NoError(t, err)
	require.False(t, got["b3"], "a finished run's claim is gone")
}

// A failed listing refuses: "could not look" is never "nothing is running".
func TestActiveCandidateFetchBookIDs_ListErrorRefuses(t *testing.T) {
	s := flipServerWithRows(&fetchRows{err: errors.New("store down")})
	_, err := s.activeCandidateFetchBookIDs(context.Background())
	require.ErrorContains(t, err, "store down")
}

type staleSelectionFixture struct {
	candidateFetchReads
	ids  []string
	busy map[string]bool
}

func (f staleSelectionFixture) SelectStale(context.Context) ([]string, map[string]bool, error) {
	return f.ids, f.busy, nil
}

func TestStaleCandidateSelection(t *testing.T) {
	stop := errors.New("checkpoint failed")
	var saved metadataCandidateFetchOpParams
	env := candidateFetchEnv{Store: staleSelectionFixture{ids: []string{"busy", "free"}, busy: map[string]bool{"busy": true}}, t7Env: t7Env{Checkpoint: func(v any) error {
		saved = v.(metadataCandidateFetchOpParams)
		return stop
	}}}
	p := metadataCandidateFetchOpParams{Stale: true}
	require.ErrorIs(t, candidateFetchCore(t.Context(), p, env), stop)
	require.Equal(t, []string{"free"}, saved.BookIDs)
	require.True(t, saved.Force)
	require.False(t, saved.Stale)
	require.Equal(t, 1, saved.TotalBooks)
	resumed := candidateFetchOverlay(p, metadataCandidateFetchOpParams{TotalBooks: 1})
	require.False(t, resumed.Stale)
	require.True(t, resumed.Force)
	require.NoError(t, candidateFetchCore(t.Context(), resumed, env))
	p.Interactive = true
	require.ErrorContains(t, candidateFetchCore(t.Context(), p, env), "interactive")
}

// Every stale book already held by another fetch: the run checkpoints the
// empty selection and ends without asking for an op id or a provider.
func TestStaleCandidateSelection_AllBusyEndsCleanly(t *testing.T) {
	var saved metadataCandidateFetchOpParams
	var last string
	env := candidateFetchEnv{Store: staleSelectionFixture{ids: []string{"busy"}, busy: map[string]bool{"busy": true}}, t7Env: t7Env{
		Checkpoint: func(v any) error { saved = v.(metadataCandidateFetchOpParams); return nil },
		Progress:   func(_, _ int, msg string) { last = msg },
	}}
	require.NoError(t, candidateFetchCore(t.Context(), metadataCandidateFetchOpParams{Stale: true}, env))
	require.Empty(t, saved.BookIDs)
	require.False(t, saved.Stale, "the checkpoint must persist stale=false so a resume never re-selects")
	require.Contains(t, last, "no stale books")
}

func TestStaleRefetchSerializesWithCandidateFetch(t *testing.T) {
	defs := t7ServerDefs(t, t7TestDeps(t))
	regular := tasks.CommonOf(t7ByKind(t, defs, candidateFetchKind))
	stale := tasks.CommonOf(t7ByKind(t, defs, staleRefetchKind))
	require.NotEmpty(t, stale.ConcurrencyKey)
	require.Equal(t, regular.ConcurrencyKey, stale.ConcurrencyKey)
	require.Equal(t, regular.Resume, stale.Resume)
	require.Equal(t, regular.Timeout, stale.Timeout)
}
