// file: internal/server/purge_preview_cancel_core_test.go
// version: 1.0.0
// guid: 5d2b8e94-7c16-4a3f-b0e9-1f6c4a8d2e75
// last-edited: 2026-12-07

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

type purgeRunsClient struct {
	tasks.Client
	runs     map[tasks.RunID]tasks.RunView
	canceled []tasks.RunID
}

func (c *purgeRunsClient) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	v, ok := c.runs[id]
	if !ok {
		return tasks.RunView{}, tasks.ErrRunNotFound
	}
	return v, nil
}

func (c *purgeRunsClient) Cancel(_ context.Context, id tasks.RunID) error {
	c.canceled = append(c.canceled, id)
	return nil
}

// Under the tasks flip the preview is a core run: only a Preview run of
// books.library.purge-soft-deleted that the signed-in user started is
// cancelled; a real purge, another kind and an unknown run are 404, someone
// else's 403, and a finished one 204 with no cancel.
func TestCancelPurgePreviewOnCore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := config.AppConfig.EnableAuth
	config.AppConfig.EnableAuth = true
	t.Cleanup(func() { config.AppConfig.EnableAuth = prev })

	purge := t7KindFor(purgeSoftDeletedOpID)
	owner := tasks.Actor{UserID: "u-owner", AuthMethod: "session"}
	c := &purgeRunsClient{runs: map[tasks.RunID]tasks.RunView{
		"prev":  {ID: "prev", Kind: purge, Mode: tasks.ModePreview, State: tasks.StateRunning, Actor: owner},
		"done":  {ID: "done", Kind: purge, Mode: tasks.ModePreview, State: tasks.StateSucceeded, Actor: owner},
		"real":  {ID: "real", Kind: purge, Mode: tasks.ModeLive, State: tasks.StateQueued, Actor: owner},
		"other": {ID: "other", Kind: "books.maintenance.purge-deleted", Mode: tasks.ModePreview, State: tasks.StateQueued, Actor: owner},
		"sys":   {ID: "sys", Kind: purge, Mode: tasks.ModePreview, State: tasks.StateQueued, Actor: tasks.Actor{AuthMethod: "system", System: "books"}},
	}}
	s := flipServerWithRows(nil)
	s.taskClient = func() tasks.Client { return c }

	do := func(user, id string) int {
		w := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(w)
		ctx.Request = httptest.NewRequest(http.MethodDelete, "/x", nil)
		ctx.Params = gin.Params{{Key: "id", Value: id}}
		if user != "" {
			ctx.Set("auth_user", &database.User{ID: user})
		}
		s.cancelPurgePreview(ctx)
		ctx.Writer.WriteHeaderNow()
		return w.Code
	}

	require.Equal(t, http.StatusForbidden, do("u-other", "prev"))
	require.Equal(t, http.StatusForbidden, do("u-owner", "sys"), "a run no user started is not provably this user's")
	for _, id := range []string{"real", "other", "missing"} {
		require.Equal(t, http.StatusNotFound, do("u-owner", id), id)
	}
	require.Empty(t, c.canceled)
	require.Equal(t, http.StatusNoContent, do("u-owner", "done"))
	require.Empty(t, c.canceled, "a finished preview needs no cancel")
	require.Equal(t, http.StatusNoContent, do("u-owner", "prev"))
	require.Equal(t, []tasks.RunID{"prev"}, c.canceled)
}
