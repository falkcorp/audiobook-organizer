// file: internal/server/operation_revert_on_core_test.go
// guid: cb654386-0ceb-4ac6-a22e-99f4070734a9

package server

import (
	"context"
	"encoding/json"
	"iter"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
)

// revertFakeClient answers Get from a script of views, one per call (the last
// repeats), and records the start and any cancel.
type revertFakeClient struct {
	tasks.Client
	views    []tasks.RunView
	gets     int
	started  []tasks.StartRequest
	canceled []tasks.RunID
	others   map[tasks.RunID]tasks.RunView
}

func (c *revertFakeClient) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	if kind != operationRevertKind {
		panic("unexpected kind " + string(kind))
	}
	c.started = append(c.started, req)
	return tasks.RunRef{ID: "rev-1"}, nil
}

func (c *revertFakeClient) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	if v, ok := c.others[id]; ok {
		return v, nil
	}
	v := c.views[min(c.gets, len(c.views)-1)]
	c.gets++
	return v, nil
}

func (c *revertFakeClient) Cancel(_ context.Context, id tasks.RunID) error {
	c.canceled = append(c.canceled, id)
	return nil
}

type revertFakeRows struct {
	TaskRows
	recs []tasks.RunRecord
}

func (r revertFakeRows) List(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunRecord, error] {
	return func(yield func(tasks.RunRecord, error) bool) {
		for _, rec := range r.recs {
			if !rec.Finished.IsZero() && rec.Finished.Before(q.EndedSince) {
				continue
			}
			if !yield(rec, nil) {
				return
			}
		}
	}
}

func (r revertFakeRows) Run(_ context.Context, id tasks.RunID) (tasks.RunRecord, error) {
	return runOf(r.recs, id)
}

func newRevertRunner(c *revertFakeClient, recs ...tasks.RunRecord) coreRevertRunner {
	return coreRevertRunner{client: func() tasks.Client { return c }, rows: func() TaskRows { return revertFakeRows{recs: recs} }}
}

func fastRevertPolling(t *testing.T, wait time.Duration) {
	t.Helper()
	oldWait, oldPoll := revertRunWait, revertRunPoll
	revertRunWait, revertRunPoll = wait, time.Millisecond
	t.Cleanup(func() { revertRunWait, revertRunPoll = oldWait, oldPoll })
}

// A live start carrying the operation ID; a succeeded run answers its stored
// report.
func TestCoreRevertRunner_SucceededRunAnswersItsReport(t *testing.T) {
	fastRevertPolling(t, time.Second)
	res, err := json.Marshal(operationRevertResult{Result: &audiobooks.RevertResult{OperationID: "op-1", Total: 2, Restored: 2}})
	require.NoError(t, err)
	c := &revertFakeClient{views: []tasks.RunView{
		{ID: "rev-1", State: tasks.StateQueued},
		{ID: "rev-1", State: tasks.StateRunning},
		{ID: "rev-1", State: tasks.StateSucceeded},
	}}
	got, err := newRevertRunner(c, tasks.RunRecord{ID: "rev-1", Result: res}).RevertOperation(context.Background(), "op-1")
	require.NoError(t, err)
	require.Len(t, c.started, 1)
	assert.Equal(t, tasks.ModeRequestLive, c.started[0].Mode)
	assert.JSONEq(t, `{"operation_id":"op-1"}`, string(c.started[0].Params))
	assert.False(t, got.Failed)
	require.NotNil(t, got.Result)
	assert.Equal(t, 2, got.Result.Restored)
}

// Deferred behind a writer of the same tables: canceled, and the answer names
// the writer; nothing ran.
func TestCoreRevertRunner_DeferredOnTheWriteSetIsCanceledAndNamesTheWriter(t *testing.T) {
	fastRevertPolling(t, time.Second)
	c := &revertFakeClient{
		views:  []tasks.RunView{{ID: "rev-1", State: tasks.StateQueued, Deferred: "writeset", BlockedBy: "w-9"}},
		others: map[tasks.RunID]tasks.RunView{"w-9": {ID: "w-9", Kind: "books.dedup.series-prune"}},
	}
	got, err := newRevertRunner(c).RevertOperation(context.Background(), "op-1")
	require.NoError(t, err)
	assert.Equal(t, []tasks.RunID{"rev-1"}, c.canceled)
	assert.Contains(t, got.Blocked, "books.dedup.series-prune")
}

// A run still going at the bound is answered pending, never canceled.
func TestCoreRevertRunner_OutlastingTheWaitIsPending(t *testing.T) {
	fastRevertPolling(t, 20*time.Millisecond)
	c := &revertFakeClient{views: []tasks.RunView{{ID: "rev-1", State: tasks.StateRunning}}}
	got, err := newRevertRunner(c).RevertOperation(context.Background(), "op-1")
	require.NoError(t, err)
	assert.True(t, got.Pending)
	assert.Equal(t, "rev-1", got.RunID)
	assert.Empty(t, c.canceled)
}

// A failed run's refusal and partial report come back from its stored result.
func TestCoreRevertRunner_FailedRunCarriesItsRefusal(t *testing.T) {
	fastRevertPolling(t, time.Second)
	res, err := json.Marshal(operationRevertResult{Refusal: operations.RevertRefusalNotRestorable, Message: "record only"})
	require.NoError(t, err)
	c := &revertFakeClient{views: []tasks.RunView{{ID: "rev-1", State: tasks.StateFailed}}}
	got, err := newRevertRunner(c, tasks.RunRecord{ID: "rev-1", Result: res, Error: "x"}).RevertOperation(context.Background(), "op-1")
	require.NoError(t, err)
	assert.True(t, got.Failed)
	assert.Equal(t, operations.RevertRefusalNotRestorable, got.Refusal)
	assert.Equal(t, "record only", got.Message)
}

// The definition declares every books resource as a write, so core's
// executor keeps every writer and the revert apart, and is valid.
func TestOperationRevertNative_WritesEveryBooksResource(t *testing.T) {
	d := (&Server{}).operationRevertNative()
	assert.Equal(t, operationRevertKind, d.Kind())
	assert.Empty(t, tasks.Problems(d))
	c := tasks.CommonOf(d)
	var want []string
	for _, r := range bookres.All() {
		want = append(want, string(r))
	}
	var got []string
	for _, r := range c.Effects.WriteSet() {
		got = append(got, r.Kind)
	}
	assert.ElementsMatch(t, want, got)
	assert.False(t, c.Effects.IsReadOnly())
}

// The generic start route must not start a revert: only the revert route runs
// the read and undo checks a definition cannot state.
func TestOperationRevertNative_IsStartedOnlyByItsRoute(t *testing.T) {
	c := tasks.CommonOf((&Server{}).operationRevertNative())
	assert.Equal(t, operationRevertOwnerRoute, c.Perms.OwnerRouteOnly)
}
