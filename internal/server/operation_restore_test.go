// file: internal/server/operation_restore_test.go
// guid: 688ce51a-52fb-4b06-a5d4-3fcbe730e7cc

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type offerPoints struct {
	runPoints
	point  backup.Point
	staged int
}

func (p *offerPoints) List(context.Context) ([]backup.Point, error) {
	return []backup.Point{p.point}, nil
}
func (p *offerPoints) Pin(_ context.Context, name string, d time.Duration) error {
	if name != p.point.Name || d != 7*24*time.Hour {
		return errors.New("wrong pin")
	}
	p.point.Status = "pinned"
	return nil
}
func (p *offerPoints) PreviewRestoreFromPoint(_ context.Context, name string) (backup.PointPreview, error) {
	if name != p.point.Name {
		return backup.PointPreview{}, storage.ErrCheckpointGone
	}
	return backup.PointPreview{Point: p.point, CurrentSeq: 12}, nil
}
func (p *offerPoints) StageRestoreFromPoint(ctx context.Context, name string, _ backup.RestoreOptions) (backup.PendingRestore, error) {
	if proof := backup.RestoreProofFrom(ctx); !proof.Admin || !proof.Owner || name != p.point.Name {
		return backup.PendingRestore{}, backup.ErrRestoreNotAuthorized
	}
	p.staged++
	return backup.PendingRestore{}, nil
}

func TestRestoreOfferThreshold(t *testing.T) {
	for _, tc := range []struct {
		attempted, failed, written int
		err                        error
		want                       bool
	}{
		{9, 9, 0, nil, false}, {50, 10, 0, nil, true}, {51, 10, 1, nil, false}, {100, 20, 0, nil, true}, {100, 19, 0, nil, false}, {1, 0, 1, errors.New("stop"), true}, {1, 0, 0, errors.New("stop"), false},
	} {
		o := taskkit.Outcome{Attempted: tc.attempted, Failed: tc.failed, Written: tc.written, Err: tc.err}
		require.Equal(t, tc.want, o.Reason(taskkit.Thresholds{}) != "", "%+v", o)
	}
	p := &offerPoints{point: backup.Point{Name: "before", RunID: "run", Reason: "write", TakenAt: time.Now()}}
	h := taskkit.BeginPoint(context.Background(), p, "run", "write")
	offer := h.Finish(func() taskkit.Thresholds { return taskkit.Thresholds{Min: 2, Ratio: .5} }, taskkit.Outcome{Attempted: 4, Failed: 2})
	require.NotNil(t, offer)
	require.Equal(t, "pinned", p.point.Status)
	h.End(false)
	require.Empty(t, p.released)
}

type offerStore struct {
	database.Store
	changes map[string][]*database.OperationChange
}

func (s offerStore) GetOperationChanges(id string) ([]*database.OperationChange, error) {
	return s.changes[id], nil
}

func TestRestoreOperation(t *testing.T) {
	now := time.Now().UTC()
	p := &offerPoints{point: backup.Point{Name: "before", RunID: "run", Status: "pinned", TakenAt: now, JournalSeq: 10}}
	raw, err := json.Marshal(pointResult{Point: "before", Offer: &taskkit.Offer{Point: "before", TakenAt: now, Reason: "failed"}})
	require.NoError(t, err)
	run := tasks.RunView{ID: "run", Kind: "books.write", State: tasks.StateFailed}
	rev := tasks.RunView{ID: "rev-1", Kind: operationRevertKind, State: tasks.StateFailed}
	client := &revertFakeClient{views: []tasks.RunView{rev}, others: map[tasks.RunID]tasks.RunView{"run": run}}
	rows := revertFakeRows{recs: []tasks.RunRecord{{RunView: run, Result: raw}, {RunView: tasks.RunView{ID: "later", Started: now.Add(time.Minute)}}, {RunView: tasks.RunView{ID: "early", Started: now.Add(time.Minute)}}, {RunView: rev, Result: json.RawMessage(`{"result":{"failed":1}}`)}}}
	store := offerStore{changes: map[string][]*database.OperationChange{"run": {{ID: "file", ChangeType: "tag_write"}}, "later": {{CreatedSeq: 11}}, "early": {{CreatedSeq: 9}}}}
	restarts := 0
	s := &Server{store: store, restorePoints: p, restoreRestart: func(string) { restarts++ }, taskClient: func() tasks.Client { return client }, taskRows: func() TaskRows { return rows }, tasksOnCore: func(context.Context, string, json.RawMessage, registry.EnqueueOptions) (string, error) {
		panic("unexpected start")
	}}
	router := gin.New()
	router.GET("/:id/restore-preview", s.restorePreview)
	router.POST("/:id/restore", s.restoreOperation)
	call := func(method, path, body string, code int) string {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/run/"+path, strings.NewReader(body)))
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}
	body := call("GET", "restore-preview", "", 200)
	require.Contains(t, body, `"has_file_changes":true`)
	require.Contains(t, body, "later")
	require.NotContains(t, body, "early")
	call("POST", "restore", `{"confirm":"wrong"}`, 400)
	require.Empty(t, client.started)
	const confirm = `{"confirm":"run"}`
	require.Contains(t, call("POST", "restore", confirm, 409), "file")
	require.Len(t, client.started, 1)
	require.Zero(t, p.staged)
	require.Zero(t, restarts)
	p.point.Name = ""
	require.NotContains(t, string((coreOpRuns{points: p}).liveResult(context.Background(), raw)), "restore_offer")
	call("GET", "restore-preview", "", 410)
	call("POST", "restore", confirm, 410)
	p.point.Name = "before"
	store.changes["run"][0].RevertedAt = &now
	call("POST", "restore", confirm, 202)
	call("POST", "restore", confirm, 409)
	require.Equal(t, 1, p.staged)
	require.Equal(t, 1, restarts)
}
