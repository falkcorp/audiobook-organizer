// file: internal/server/handlers/operations/revert_runner_test.go
// version: 1.0.0
// guid: 54e258c7-9bea-4f20-94af-2314095555bd
// last-edited: 2026-12-07

package operations_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	operationsmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// Under the tasks flip a revert runs as a core run (books.operations.revert).
// These pin how the run's end maps onto the route's answers: the same ones the
// in-process revert gives, plus 409 while a writer of the same tables runs and
// 202 when the run outlasts the wait. The in-process revert is never called.

type fakeRevertRunner struct {
	run   operations.RevertRun
	err   error
	calls []string
}

func (f *fakeRevertRunner) RevertOperation(_ context.Context, id string) (operations.RevertRun, error) {
	f.calls = append(f.calls, id)
	return f.run, f.err
}

func runnerRevertHandler(t *testing.T, runner operations.RevertRunner) *operations.Handler {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := operationsmocks.NewMockOperationsStore(t)
	store.EXPECT().GetOperationV2("op-1").Return(nil, nil)
	store.EXPECT().GetOperationChanges("op-1").Return([]*database.OperationChange{{ID: "c1", OperationID: "op-1", ChangeType: "metadata_update"}}, nil)
	return operations.New(store, nil, nil, nil, nil, nil, nil,
		func(changes []*database.OperationChange) (*undo.UndoConflictReport, error) { return nil, nil },
		func(string, audiobooks.RevertActor) (*audiobooks.RevertResult, error) {
			t.Fatal("the in-process revert ran beside the runner")
			return nil, nil
		},
	).WithRevertRunner(runner).
		WithRepairsOpAccess(opaccess.NewRepairs(noFixers{}, opRowsByID{}, func(*gin.Context, auth.Permission) bool { return true }))
}

// An operation with no journal rows has nothing to write back: it is answered
// in the request, as HEAD answered it, and no run is started.
func TestRevertAsRun_NoChangesIsAnsweredWithoutARun(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := operationsmocks.NewMockOperationsStore(t)
	allowRevertReads(store)
	runner := &fakeRevertRunner{}
	h := operations.New(store, nil, nil, nil, nil, nil, nil,
		func([]*database.OperationChange) (*undo.UndoConflictReport, error) { return nil, nil },
		func(id string, _ audiobooks.RevertActor) (*audiobooks.RevertResult, error) {
			return &audiobooks.RevertResult{OperationID: id}, nil
		},
	).WithRevertRunner(runner)
	w := postRevert(h)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Empty(t, runner.calls)
}

func TestRevertAsRun_SuccessAnswersTheReport(t *testing.T) {
	runner := &fakeRevertRunner{run: operations.RevertRun{RunID: "run-1",
		Result: &audiobooks.RevertResult{OperationID: "op-1", Total: 2, Restored: 2}}}
	w := postRevert(runnerRevertHandler(t, runner))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, []string{"op-1"}, runner.calls)
	assert.Contains(t, w.Body.String(), `"restored":2`)
}

func TestRevertAsRun_BlockedIs409NamingTheWriter(t *testing.T) {
	runner := &fakeRevertRunner{run: operations.RevertRun{RunID: "run-1", Blocked: "books.dedup.series-prune (run r9)"}}
	w := postRevert(runnerRevertHandler(t, runner))
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "books.dedup.series-prune")
}

func TestRevertAsRun_PendingIs202WithTheRun(t *testing.T) {
	runner := &fakeRevertRunner{run: operations.RevertRun{RunID: "run-7", Pending: true}}
	w := postRevert(runnerRevertHandler(t, runner))
	assert.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "run-7")
}

func TestRevertAsRun_RefusalIs409WithItsMessage(t *testing.T) {
	runner := &fakeRevertRunner{run: operations.RevertRun{RunID: "run-1", Failed: true,
		Refusal: operations.RevertRefusalNotRestorable, Message: "cannot be undone automatically: 3 author_delete rows"}}
	w := postRevert(runnerRevertHandler(t, runner))
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "3 author_delete rows")
}

func TestRevertAsRun_PartialFailureIs500WithCounts(t *testing.T) {
	runner := &fakeRevertRunner{run: operations.RevertRun{RunID: "run-1", Failed: true, Message: "restore failed",
		Result: &audiobooks.RevertResult{OperationID: "op-1", Total: 3, Restored: 1, Failed: 2}}}
	w := postRevert(runnerRevertHandler(t, runner))
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "REVERT_PARTIAL_FAILURE")
}

func TestRevertAsRun_FailureWithNoResultIs500(t *testing.T) {
	runner := &fakeRevertRunner{run: operations.RevertRun{RunID: "run-1", Failed: true, Message: "the revert run ended failed"}}
	w := postRevert(runnerRevertHandler(t, runner))
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}

func TestRevertAsRun_AStartTheCallerMayNotMakeIs403(t *testing.T) {
	runner := &fakeRevertRunner{err: tasks.ErrNotPermitted}
	w := postRevert(runnerRevertHandler(t, runner))
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
}
