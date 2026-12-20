// file: internal/server/candidate_run_rows_test.go
// guid: 7bfaeb7c-a70e-4199-9e17-193af693da77

package server

import (
	"context"
	"encoding/json"
	"iter"
	"log/slog"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

type fetchRowHost struct {
	tasks.RunHost
	ctx  context.Context
	rows *[]tasks.Row
}

func (h fetchRowHost) Context() context.Context   { return h.ctx }
func (h fetchRowHost) RunID() tasks.RunID         { return "fetch" }
func (h fetchRowHost) PutRow(row tasks.Row) error { *h.rows = append(*h.rows, row); return nil }

// fetchRowClient serves rows as every run's rows, or, when runs is set, each
// run's own.
type fetchRowClient struct {
	tasks.Client
	tasks.RunRecords
	rows []tasks.Row
	runs map[tasks.RunID][]tasks.Row
}

func (c fetchRowClient) Rows(_ context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	rows := c.rows
	if c.runs != nil {
		rows = c.runs[id]
	}
	return func(yield func(tasks.Row, error) bool) {
		for _, row := range rows {
			if !yield(row, nil) {
				return
			}
		}
	}
}

type rowFetch struct {
	*booksT7Writer
	candidateFetchReads
	legacy  *database.PebbleStore
	fetched []string
}

func (f *rowFetch) GetOperationResults(id string) ([]database.OperationResult, error) {
	return f.legacy.GetOperationResults(id)
}
func (f *rowFetch) NewFolderMemo() *metabatch.FolderMemo              { return nil }
func (f *rowFetch) ClaimBook(context.Context, string) (func(), error) { return func() {}, nil }
func (f *rowFetch) FetchCandidate(_ context.Context, _ *rate.Limiter, _, id string, _, _ bool, _ *metabatch.FolderMemo, _ bool) CandidateResult {
	f.fetched = append(f.fetched, id)
	return CandidateResult{Status: "matched"}
}

func TestCandidateRunRowsRestart(t *testing.T) {
	old := config.AppConfig.MetadataCandidateFetchWorkers
	config.AppConfig.MetadataCandidateFetchWorkers = 1
	defer func() { config.AppConfig.MetadataCandidateFetchWorkers = old }()
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	defer store.Close()
	p := metadataCandidateFetchOpParams{BookIDs: []string{"a", "b", "c", "d"}}
	var rows []tasks.Row
	attempt := func(stop int) []string {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rc := tasks.NewRC(fetchRowHost{ctx: ctx, rows: &rows})
		f := &rowFetch{booksT7Writer: &booksT7Writer{rc: rc}, legacy: store}
		ctx = runrecords.WithRun(ctx, rc, fetchRowClient{rows: rows})
		err := candidateFetchCore(ctx, p, candidateFetchEnv{
			Store: f, Writer: f, LogOutcome: func(CandidateResult) {
				if len(f.fetched) == stop {
					cancel()
				}
			},
			t7Env: t7Env{OpID: "fetch", Checkpoint: func(any) error { return nil }, Log: func(slog.Level, string, ...slog.Attr) {}},
		})
		if stop > 0 {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.NoError(t, err)
		}
		return f.fetched
	}
	require.Equal(t, []string{"a", "b"}, attempt(2))
	require.Len(t, rows, 2)
	// Simulate a restart with stale params before the next checkpoint.
	require.Equal(t, []string{"c", "d"}, attempt(0))
	require.Len(t, rows, 4)
	for i, row := range rows {
		require.Equal(t, p.BookIDs[i], row.ID)
		require.Equal(t, "matched", row.Class)
		require.Equal(t, row.ID, row.Subjects[0].ID)
	}
	legacy, err := store.GetOperationResults("fetch")
	require.NoError(t, err)
	require.Empty(t, legacy)
	combined, err := runrecords.New(fetchRowClient{rows: rows}).Results(t.Context(), "fetch")
	require.NoError(t, err)
	require.Len(t, combined, 4)
}

func TestBulkFetchChainRows(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	defer store.Close()
	var rows []tasks.Row
	rc := tasks.NewRC(fetchRowHost{ctx: t.Context(), rows: &rows})
	// The chain's first run wrote "prior" before the markers existed; the
	// side-records step (level 5) made it a core row of that run.
	prior, err := json.Marshal(database.OperationResult{OperationID: "chain", BookID: "prior"})
	require.NoError(t, err)
	chain := []tasks.Row{{ID: "prior", Data: prior}}
	ctx := runrecords.WithRun(t.Context(), rc, fetchRowClient{runs: map[tasks.RunID][]tasks.Row{"chain": chain}})
	require.NoError(t, saveBulkFetch(ctx, store, &database.OperationResult{OperationID: "chain", BookID: "current", Status: "matched"}))
	require.Len(t, rows, 1)
	require.Contains(t, string(rows[0].Data), `"operation_id":"fetch"`)
	// A successor sees the chain markers without needing the prior run's rows.
	done, err := bulkFetchDone(ctx, store, "chain")
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"prior": true, "current": true}, done)
	// A restart repairs the gap if the marker was never committed.
	require.NoError(t, store.DeleteReviewDecision("bulk-chain/chain", "current"))
	done, err = bulkFetchDone(runrecords.WithRun(t.Context(), rc, fetchRowClient{runs: map[tasks.RunID][]tasks.Row{"chain": chain, "fetch": rows}}), store, "chain")
	require.NoError(t, err)
	require.True(t, done["current"])
	marks, err := store.ReviewDecisions("bulk-chain/chain")
	require.NoError(t, err)
	require.Contains(t, marks, "current")
}
