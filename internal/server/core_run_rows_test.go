// file: internal/server/core_run_rows_test.go
// guid: d22c3e2f-7032-46bf-aa40-27635b375cbc

package server

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
)

// viewClient is a tasks.Client whose Get answers from views (ErrRunNotFound
// for any other id, ErrNotPermitted for the ids in denied) and whose Runs lists
// views in order.
type viewClient struct {
	tasks.Client
	tasks.RunRecords
	views  []tasks.RunView
	denied map[tasks.RunID]bool
	q      tasks.RunQuery
	rows   map[tasks.RunID][]tasks.Row // RunRecords.Rows
}

// Rows streams run id's result rows.
func (c *viewClient) Rows(_ context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(yield func(tasks.Row, error) bool) {
		for _, row := range c.rows[id] {
			if !yield(row, nil) {
				return
			}
		}
	}
}

func (c *viewClient) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	if c.denied[id] {
		return tasks.RunView{}, tasks.ErrNotPermitted
	}
	for _, v := range c.views {
		if v.ID == id {
			return v, nil
		}
	}
	return tasks.RunView{}, tasks.ErrRunNotFound
}

func (c *viewClient) Runs(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	c.q = q
	return func(yield func(tasks.RunView, error) bool) {
		for _, v := range c.views {
			if !yield(v, nil) {
				return
			}
		}
	}
}

func flipServerWithClient(c tasks.Client, rows TaskRows) *Server {
	return &Server{
		taskClient: func() tasks.Client { return c },
		taskRows:   func() TaskRows { return rows },
	}
}

// A core run of the asked def reads as its v2 row, result and error included;
// a run of another kind, an unknown one and one the caller may not view read
// as absent; off the flip every id is absent.
func TestCoreRunRow_ReadsTheRunAsAV2Row(t *testing.T) {
	now := time.Now().UTC()
	imp := tasks.RunView{ID: "imp", Kind: "books.itunes.clone-into-library", State: tasks.StateSucceeded, Done: 3, Total: 4, Current: "book 3",
		Created: now.Add(-time.Minute), Started: now.Add(-time.Minute), Finished: now, Actor: tasks.Actor{UserID: "u1"}}
	other := tasks.RunView{ID: "other", Kind: "books.library.scan", State: tasks.StateRunning}
	c := &viewClient{views: []tasks.RunView{imp, other}, denied: map[tasks.RunID]bool{"hidden": true}}
	rows := &fetchRows{recs: []tasks.RunRecord{{RunView: imp, Params: []byte(`{"a":1}`), Result: []byte(`{"ok":true}`), Error: "partial"}}}
	s := flipServerWithClient(c, rows)
	ctx := context.Background()

	row, err := s.coreRunRow(ctx, "imp", "itunes.clone-into-library")
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, "itunes.clone-into-library", row.DefID)
	require.Equal(t, "completed", row.Status)
	require.Equal(t, 3, row.ProgressCurrent)
	require.Equal(t, 4, row.ProgressTotal)
	require.Equal(t, "book 3", row.ProgressMessage)
	require.Equal(t, `{"a":1}`, row.Params)
	require.Equal(t, `{"ok":true}`, *row.ResultData)
	require.Equal(t, "partial", *row.ErrorMessage)
	require.Equal(t, "u1", *row.ActorUserID)
	require.NotNil(t, row.CompletedAt)

	for _, id := range []string{"other", "missing", "hidden", "../x"} {
		row, err := s.coreRunRow(ctx, id, "itunes.clone-into-library")
		require.NoError(t, err, id)
		require.Nil(t, row, id)
	}
	row, err = (&Server{}).coreRunRow(ctx, "imp", "itunes.clone-into-library")
	require.NoError(t, err)
	require.Nil(t, row)
}

// A run is read by its id: one with a thousand newer runs of its kind, more
// than one page of a listing, still has its params and result.
func TestCoreRunReads_FindARunBehindAPageOfNewerOnes(t *testing.T) {
	now := time.Now().UTC()
	runs := &memRuns{}
	for i := range 1001 {
		runs.recs = append(runs.recs, tasks.RunRecord{RunView: tasks.RunView{ID: tasks.RunID("new-" + strconv.Itoa(i)), Kind: "books.library.scan", Created: now}})
	}
	old := tasks.RunView{ID: "old", Kind: "books.library.scan", State: tasks.StateSucceeded, Created: now.Add(-time.Hour)}
	runs.recs = append(runs.recs, tasks.RunRecord{RunView: old, Params: []byte(`{"a":1}`), Result: []byte(`{"ok":true}`)})
	s := flipServerWithClient(&viewClient{views: []tasks.RunView{old}}, runs)

	row, err := s.coreRunRow(t.Context(), "old", "library.scan")
	require.NoError(t, err)
	require.Equal(t, `{"a":1}`, row.Params)
	require.NotNil(t, row.ResultData)

	lane := coreRepairsLane{client: s.taskClient, rows: s.taskRows}
	params, err := lane.Params(t.Context(), "old")
	require.NoError(t, err)
	require.JSONEq(t, `{"a":1}`, string(params))
	result, err := coreOpRuns{lane: lane}.record(t.Context(), old)
	require.NoError(t, err)
	require.JSONEq(t, `{"ok":true}`, string(result))
}

// foreignRows refuses every run, as Deps.TaskRows does for a kind books did not register.
type foreignRows struct{ TaskRows }

func (foreignRows) Run(_ context.Context, id tasks.RunID) (tasks.RunRecord, error) {
	return tasks.RunRecord{}, errors.New("not a kind of this module: run " + string(id))
}

// A derived index build is named like a books kind but registered by the kernel:
// it reads as a run without a result, not as a failed read.
func TestCoreOpRunsResult_DerivedBuildHasNone(t *testing.T) {
	build := tasks.RunView{ID: "build", Kind: "books.derived.memdb.build", State: tasks.StateSucceeded}
	s := flipServerWithClient(&viewClient{views: []tasks.RunView{build}}, foreignRows{})
	raw, defID, err := coreOpRuns{lane: coreRepairsLane{client: s.taskClient, rows: s.taskRows}}.Result(t.Context(), "build")
	require.NoError(t, err)
	require.Nil(t, raw)
	require.Empty(t, defID)
}

// The recent panels read the caller's newest core runs, typed by kind.
func TestCoreRecentRuns_AreTheCallersNewestRuns(t *testing.T) {
	now := time.Now().UTC()
	c := &viewClient{views: []tasks.RunView{
		{ID: "r2", Kind: "books.library.scan", State: tasks.StateRunning, Created: now},
		{ID: "r1", Kind: "books.dedup.run-all", State: tasks.StateFailed, Created: now.Add(-time.Hour)},
	}}
	got := flipServerWithClient(c, &fetchRows{}).coreRecentRuns(context.Background(), 5)
	require.Equal(t, 5, c.q.Limit)
	require.Len(t, got, 2)
	require.Equal(t, "books.library.scan", got[0].Type)
	require.Equal(t, "running", got[0].Status)
	require.Equal(t, "failed", got[1].Status)
	require.Nil(t, (&Server{}).coreRecentRunsHook())
}

// A core ID names its result rows even when there is no books operation row.
// A checkpoint-only run has no readable rows and must not displace a match.
func TestCandidateFetchCoreResults(t *testing.T) {
	resetMetadataResultsCache(t)
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	now := time.Now().UTC()
	client := &viewClient{views: []tasks.RunView{
		{ID: "empty", Kind: candidateFetchKind, State: tasks.StateSucceeded, Created: now, Finished: now},
		{ID: "fetch", Kind: candidateFetchKind, State: tasks.StateSucceeded, Created: now.Add(-time.Hour), Finished: now},
		{ID: "retired", Kind: "books.retired.bulk-metadata-fetch", State: tasks.StateSucceeded},
	}, denied: map[tasks.RunID]bool{"hidden": true}}
	s := flipServerWithClient(client, nil)
	s.store = store
	data, err := json.Marshal(database.OperationResult{
		OperationID: "fetch", BookID: "book", Status: "matched", ResultJSON: `{"book_id":"book","status":"matched"}`,
	})
	require.NoError(t, err)
	client.rows = map[tasks.RunID][]tasks.Row{"fetch": {{ID: "book", Class: "matched", Data: data}}}
	require.Equal(t, map[string]bool{"book": true}, metabatch.LatestMatchedBookIDs(t.Context(), s.Ops(), s.coreTaskClient()))
	s.warmMetadataResultsCache()
	latest, counts, err := latestMetadataResultsByBookCached(nil, nil)
	require.NoError(t, err)
	require.Equal(t, "fetch", latest["book"].OperationID)
	require.Equal(t, map[string]int{"matched": 1}, counts)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	s.handleGetLatestMetadataFetch(c)
	require.Equal(t, http.StatusOK, w.Code)
	var picker struct {
		Data struct {
			Operations []struct {
				ID          string
				Status      string
				CompletedAt time.Time `json:"completed_at"`
				Matched     int       `json:"matched_count"`
			}
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &picker))
	require.Len(t, picker.Data.Operations, 1)
	op := picker.Data.Operations[0]
	require.Equal(t, "fetch", op.ID)
	require.Equal(t, "completed", op.Status)
	require.Equal(t, now, op.CompletedAt)
	require.Equal(t, 1, op.Matched)

	for _, id := range []string{"fetch", "empty", "retired", "hidden"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: id}}
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/operations/"+id+"/results", nil)
		s.handleGetOperationResults(c)
		if id == "retired" || id == "hidden" {
			require.Equal(t, http.StatusNotFound, w.Code, id)
			continue
		}
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var page struct {
			Data struct {
				Operation database.Operation
				Results   []CandidateResult
			}
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Equal(t, id, page.Data.Operation.ID)
		require.Equal(t, "metadata_candidate_fetch", page.Data.Operation.Type)
		if id == "empty" {
			require.Empty(t, page.Data.Results)
		} else {
			require.Len(t, page.Data.Results, 1)
			require.Equal(t, "matched", page.Data.Results[0].Status)
		}
	}
}
