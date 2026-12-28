// file: internal/server/handlers/operations/core_runs_test.go
// guid: 3c9e7a14-6b20-4f58-a1d3-8e5f2b7c0d96

package operations_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	operationsmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/usermerge"
)

// fakeCoreRuns answers for the core run ids it holds; a refused id is one the
// caller may not view.
type fakeCoreRuns struct {
	results map[string]json.RawMessage
	refused map[string]bool
	defs    map[string]string // run id -> HEAD def id; "" when absent
	rows    database.OpRowReader
}

func (f fakeCoreRuns) Rows(ctx context.Context, id string, rowIDs []string) ([][]byte, error) {
	if err := f.Visible(ctx, id); err != nil {
		return nil, err
	}
	return f.rows.GetOpRows(id, rowIDs)
}

func (f fakeCoreRuns) Visible(_ context.Context, id string) error {
	if f.refused[id] {
		return tasks.ErrNotPermitted
	}
	if _, ok := f.results[id]; !ok {
		return tasks.ErrRunNotFound
	}
	return nil
}

func (f fakeCoreRuns) Result(ctx context.Context, id string) (json.RawMessage, string, error) {
	if err := f.Visible(ctx, id); err != nil {
		return nil, "", err
	}
	return f.results[id], f.defs[id], nil
}

var _ operations.CoreRuns = fakeCoreRuns{}

// Under the flip a run id names no v2 row: the result comes from core, as the
// caller may view it.
func TestGetOperationResult_ReadsACoreRun(t *testing.T) {
	h, store := newTestHandler(t)
	h.WithCoreRuns(fakeCoreRuns{
		results: map[string]json.RawMessage{"run-1": json.RawMessage(`{"merged":3}`), "run-2": nil},
		refused: map[string]bool{"run-3": true},
	})
	for _, id := range []string{"run-1", "run-2", "run-3", "run-none"} {
		store.EXPECT().GetOperationV2(id).Return(nil, nil)
	}

	w := getResult(t, h, "run-1")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, map[string]any{"merged": float64(3)}, resultData(t, w))

	w = getResult(t, h, "run-2")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Nil(t, resultData(t, w))

	require.Equal(t, http.StatusForbidden, getResult(t, h, "run-3").Code)
	require.Equal(t, http.StatusNotFound, getResult(t, h, "run-none").Code)
}

// The revert of a core run the caller may not view is refused before the
// journal is read.
func TestRevertOperation_RefusesACoreRunTheCallerMayNotView(t *testing.T) {
	store := operationsmocks.NewMockOperationsStore(t)
	store.EXPECT().GetOperationV2("op-1").Return(nil, nil)
	h := operations.New(store, nil, nil, nil,
		func(string, audiobooks.RevertActor) (*audiobooks.RevertResult, error) {
			t.Fatal("reverted a run the caller may not view")
			return nil, nil
		}).WithCoreRuns(fakeCoreRuns{refused: map[string]bool{"op-1": true}})
	w := postRevert(h)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
}

// A core run's result is served under its HEAD definition's rules: a result
// that names users (opaccess.ResultUserDataDefs) only with users.manage.
func TestGetOperationResult_CoreRunUnderItsDefinitionsRules(t *testing.T) {
	for name, tc := range map[string]struct {
		perms []string
		want  int
	}{
		"viewer": {[]string{auth.PermLibraryView}, http.StatusForbidden},
		"admin":  {[]string{auth.PermLibraryView, auth.PermUsersManage}, http.StatusOK},
	} {
		holds := func(_ *gin.Context, p auth.Permission) bool { return slices.Contains(tc.perms, p) }
		store := operationsmocks.NewMockOperationsStore(t)
		store.EXPECT().GetOperationV2("merge-run").Return(nil, nil)
		h := operations.New(store, nil, nil, nil, nil).
			WithRepairsOpAccess(opaccess.NewRepairs(noFixers{}, opRowsByID{}, holds)).
			WithCoreRuns(fakeCoreRuns{
				results: map[string]json.RawMessage{"merge-run": json.RawMessage(`{"absorbed_user_id":"u2"}`)},
				defs:    map[string]string{"merge-run": usermerge.OpDefID},
			})
		w := getResult(t, h, "merge-run")
		if tc.want == http.StatusOK {
			require.Equal(t, http.StatusOK, w.Code, "%s: %s", name, w.Body.String())
			require.Contains(t, w.Body.String(), "u2", name)
			continue
		}
		// RespondPermissionDenied, as for a v2 row (RequireResult): 401 in this
		// bare test context, which carries no authenticated caller.
		require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, w.Code, "%s: %s", name, w.Body.String())
		require.NotContains(t, w.Body.String(), "u2", name)
	}
}
