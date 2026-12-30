// file: internal/server/operation_restore_test.go
// guid: 688ce51a-52fb-4b06-a5d4-3fcbe730e7cc

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"

	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type offerPoints struct {
	runPoints
	point    backup.Point
	staged   int
	stageErr error
}

func (p *offerPoints) ReadPoint(_ context.Context, name string, owner storage.Owner, use func(storage.LegacyRange) error) error {
	if name != p.point.Name || owner != "books" {
		return storage.ErrCheckpointGone
	}
	return use(storage.LegacyRange{})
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
	if p.stageErr != nil {
		return backup.PendingRestore{}, p.stageErr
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
	paths   *[]database.ChangedPath
}

func (s offerStore) PathsChangedSince(context.Context, storage.LegacyRange) ([]database.ChangedPath, error) {
	return *s.paths, nil
}

func (s offerStore) ScanOperationChanges(fn func(*database.OperationChange) error) error {
	for _, rows := range s.changes {
		for _, row := range rows {
			if err := fn(row); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s offerStore) GetOperationChanges(id string) ([]*database.OperationChange, error) {
	return s.changes[id], nil
}

// restoreClient is a task client whose started run is the restore itself.
type restoreClient struct {
	revertFakeClient
	run func(operationRevertParams) tasks.RunView
}

func (c *restoreClient) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	ref, err := c.revertFakeClient.Start(ctx, kind, req)
	var p operationRevertParams
	if err == nil {
		err = json.Unmarshal(req.Params, &p)
	}
	c.views, c.gets = []tasks.RunView{c.run(p)}, 0
	return ref, err
}

func TestRestoreOperation(t *testing.T) {
	fastRevertPolling(t, time.Second)
	now := time.Now().UTC()
	after, before := now.Add(time.Second).UnixNano(), now.Add(-time.Second).UnixNano()
	p := &offerPoints{point: backup.Point{Name: "before", RunID: "run", Status: "pinned", TakenAt: now, JournalSeq: 10}}
	raw, err := json.Marshal(pointResult{Point: "before", Offer: &taskkit.Offer{Point: "before", TakenAt: now, Reason: "failed"}})
	require.NoError(t, err)
	run := tasks.RunView{ID: "run", Kind: "books.write", State: tasks.StateFailed}
	view := func(id string, finished time.Time) tasks.RunView {
		return tasks.RunView{ID: tasks.RunID(id), Started: now.Add(-time.Minute), Finished: finished}
	}
	rev := tasks.RunRecord{RunView: tasks.RunView{ID: "rev-1", Kind: operationRevertKind, State: tasks.StateFailed}}
	rows := &revertFakeRows{recs: []tasks.RunRecord{
		{RunView: run, Result: raw}, rev,
		{RunView: view("later", now.Add(time.Minute))},
		{RunView: view("early", now.Add(time.Minute))},
		{RunView: view("ended", now.Add(-time.Second))},
		{RunView: view("no-journal", time.Time{}), Result: json.RawMessage(`{"restore_point":"x"}`)},
	}}
	lib := t.TempDir()
	was, is := filepath.Join(lib, "old", "1.mp3"), filepath.Join(lib, "new", "1.mp3")
	require.NoError(t, os.MkdirAll(filepath.Dir(is), 0o755))
	require.NoError(t, os.WriteFile(is, []byte("one"), 0o644))
	paths := []database.ChangedPath{{BookID: "bruce", FileID: "f", Old: was, New: is}, {BookID: "bruce", FileID: "g", Old: filepath.Join(lib, "lost.mp3")}}
	store := offerStore{paths: &paths, changes: map[string][]*database.OperationChange{
		"later": {{CreatedSeq: before}, {CreatedSeq: after}}, "early": {{CreatedSeq: before}}, "ended": {{CreatedSeq: after}},
		// A row that is no file change, and one that cannot be reverted, do not
		// stop a restore: the database they describe is replaced.
		"run": {{CreatedSeq: after, ChangeType: "metadata_update"}, {CreatedSeq: after, ChangeType: "tag_write", BookID: "bruce", FieldName: "nonsense"}},
	}}
	restarts := 0
	client := &restoreClient{revertFakeClient: revertFakeClient{others: map[tasks.RunID]tasks.RunView{"run": run}}}
	for _, r := range rows.recs[2:] {
		client.others[r.ID] = r.RunView
	}
	s := &Server{store: store, restorePoints: p, restoreRestart: func(string) { restarts++ }, taskClient: func() tasks.Client { return client }, taskRows: func() TaskRows { return rows }}
	var last *restoreFilesResult
	client.run = func(params operationRevertParams) tasks.RunView {
		require.Equal(t, operationRevertParams{OperationID: "run", RestorePoint: "before"}, params)
		last, err = s.restoreToPoint(context.Background(), params.RestorePoint)
		v := rev.RunView
		if err == nil {
			v.State = tasks.StateSucceeded
		} else {
			rows.recs[1].Error = err.Error()
		}
		return v
	}
	var who *coreauth.Principal
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if who != nil {
			c.Request = c.Request.WithContext(coreauth.WithPrincipal(c.Request.Context(), who))
		}
	})
	router.GET("/:id/restore-preview", s.restorePreview)
	router.POST("/:id/restore", s.restoreOperation)
	call := func(method, path, body string, code int) string {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/run/"+path, strings.NewReader(body)))
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}
	body := call("GET", "restore-preview", "", 200)
	var preview struct {
		Other   []laterRun `json:"other_runs"`
		Move    int        `json:"files_to_move"`
		Missing []string   `json:"missing_paths"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &preview))
	require.Len(t, preview.Other, 2, body)
	require.EqualValues(t, "later", preview.Other[0].ID)
	require.EqualValues(t, "no-journal", preview.Other[1].ID)
	require.Equal(t, 1, preview.Move)
	require.Equal(t, []string{filepath.Join(lib, "lost.mp3")}, preview.Missing)

	const confirm = `{"confirm":"run"}`
	call("POST", "restore", `{"confirm":"wrong"}`, 400)
	p.point.Name = ""
	require.NotContains(t, string((coreOpRuns{points: func() backup.RestorePoints { return p }}).liveResult(context.Background(), raw)), "restore_offer")
	call("GET", "restore-preview", "", 410)
	call("POST", "restore", confirm, 410)
	p.point.Name = "before"
	// The proof is minted only for an interactive core:admin: no principal, an
	// API-key admin and a session non-admin are refused before anything runs.
	call("POST", "restore", confirm, 401)
	who, _ = adoptPrincipal(coreauth.MethodAPIKey, &database.User{ID: "u-bruce", Username: "bruce"}, rbac.CoreAdmin)
	call("POST", "restore", confirm, 403)
	who, _ = adoptPrincipal(coreauth.MethodSession, &database.User{ID: "u-bruce", Username: "bruce"})
	call("POST", "restore", confirm, 403)
	// A point another run took is not this run's to restore.
	who, _ = adoptPrincipal(coreauth.MethodSession, &database.User{ID: "u-bruce", Username: "bruce"}, rbac.CoreAdmin)
	p.point.RunID = "someone-else"
	call("POST", "restore", confirm, 410)
	p.point.RunID = "run"
	require.Empty(t, client.started)
	// A run nobody confirmed has no proof to restore with.
	_, err = s.restoreToPoint(context.Background(), "before")
	require.ErrorContains(t, err, "confirmation")

	// The database cannot be staged: the files are where they were.
	p.stageErr = backup.ErrBackupInProgress
	require.Contains(t, call("POST", "restore", confirm, 409), "could not be restored")
	require.FileExists(t, is)
	require.NoFileExists(t, was)
	require.Zero(t, restarts)
	p.stageErr = nil

	// Another job is writing: nothing runs, and it is named.
	runIt := client.run
	client.run = func(operationRevertParams) tasks.RunView {
		return tasks.RunView{ID: "rev-1", State: tasks.StateQueued, Deferred: "writeset", BlockedBy: "later"}
	}
	require.Contains(t, call("POST", "restore", confirm, 409), "(run later)")
	require.Zero(t, p.staged)
	client.run = runIt

	call("POST", "restore", confirm, 202)
	require.FileExists(t, was)
	require.Equal(t, 1, last.Moved)
	require.Equal(t, 1, last.Missing)
	require.Equal(t, 1, last.TagsFailed)
	call("POST", "restore", confirm, 409)
	require.Equal(t, 1, p.staged)
	require.Equal(t, 1, restarts)
}

// The web reads a run's offer from GET /operations/:id/result, whose handler is
// built before the module binds the restore point service.
func TestOperationResult_ShowsOfferOfServiceBoundLater(t *testing.T) {
	now := time.Now().UTC()
	raw, err := json.Marshal(pointResult{Point: "before", Offer: &taskkit.Offer{Point: "before", TakenAt: now, Reason: "failed"}})
	require.NoError(t, err)
	run := tasks.RunView{ID: "run", Kind: "books.write", State: tasks.StateFailed}
	rows := &revertFakeRows{recs: []tasks.RunRecord{{RunView: run, Result: raw}}}
	client := &revertFakeClient{others: map[tasks.RunID]tasks.RunView{"run": run}}
	s := &Server{store: offerStore{}, taskClient: func() tasks.Client { return client }, taskRows: func() TaskRows { return rows }}
	h := operations.New(nil, nil, nil, nil).WithCoreRuns(s.operationsCoreRuns())
	router := gin.New()
	router.GET("/operations/:id/result", h.GetOperationResult)
	get := func() string {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/operations/run/result", nil))
		require.Equal(t, 200, w.Code, w.Body.String())
		return w.Body.String()
	}
	require.NotContains(t, get(), "restore_offer", "no service, no offer")
	s.SetRestorePoints(&offerPoints{point: backup.Point{Name: "before", RunID: "run", Status: "pinned", TakenAt: now}})
	require.Contains(t, get(), "restore_offer")
}

// A restore that outlasts the request is answered at once and still restarts.
func TestRestoreOperation_OutlastsTheRequest(t *testing.T) {
	fastRevertPolling(t, 20*time.Millisecond)
	now := time.Now().UTC()
	p := &offerPoints{point: backup.Point{Name: "before", RunID: "run", Status: "pinned", TakenAt: now}}
	raw, err := json.Marshal(pointResult{Point: "before", Offer: &taskkit.Offer{Point: "before", TakenAt: now}})
	require.NoError(t, err)
	run := tasks.RunView{ID: "run", Kind: "books.write", State: tasks.StateFailed}
	running := tasks.RunView{ID: "rev-1", Kind: operationRevertKind, State: tasks.StateRunning}
	ended := running
	ended.State = tasks.StateSucceeded
	client := &revertFakeClient{others: map[tasks.RunID]tasks.RunView{"run": run}}
	for range 60 {
		client.views = append(client.views, running)
	}
	client.views = append(client.views, ended)
	restarted := make(chan string, 1)
	s := &Server{store: offerStore{}, restorePoints: p, restoreRestart: func(why string) { restarted <- why },
		taskClient: func() tasks.Client { return client },
		taskRows: func() TaskRows {
			return revertFakeRows{recs: []tasks.RunRecord{{RunView: run, Result: raw}, {RunView: ended}}}
		}}
	s.restorePending.Store(false)
	who, _ := adoptPrincipal(coreauth.MethodSession, &database.User{ID: "u-bruce", Username: "bruce"}, rbac.CoreAdmin)
	router := gin.New()
	router.POST("/:id/restore", func(c *gin.Context) {
		c.Request = c.Request.WithContext(coreauth.WithPrincipal(c.Request.Context(), who))
		s.restoreOperation(c)
	})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("POST", "/run/restore", strings.NewReader(`{"confirm":"run"}`)))
	require.Equal(t, 202, w.Code)
	require.Contains(t, w.Body.String(), `"pending":true`)
	require.NotNil(t, s.restoreGrant.Load(), "the run still has its proof")
	s.restorePending.Store(true) // what the run does when it stages
	require.Contains(t, <-restarted, "run")
}

// A scan-process batch restores the point its chain of parents took, and no
// other run's.
func TestRestorePointInChain(t *testing.T) {
	client := &revertFakeClient{others: map[tasks.RunID]tasks.RunView{
		"batch-1":  {ID: "batch-1", Kind: scanProcessKind, Parent: "discover"},
		"discover": {ID: "discover", Kind: scanProcessKind},
	}}
	s := &Server{taskClient: func() tasks.Client { return client }}
	ctx := context.Background()
	batch2 := tasks.RunView{ID: "batch-2", Kind: scanProcessKind, Parent: "batch-1"}
	require.True(t, s.pointInChain(ctx, batch2, "discover"))
	require.True(t, s.pointInChain(ctx, batch2, "batch-2"))
	require.False(t, s.pointInChain(ctx, batch2, "unrelated"))
	require.False(t, s.pointInChain(ctx, batch2, ""))
	write := tasks.RunView{ID: "w", Kind: "books.write", Parent: "discover"}
	require.False(t, s.pointInChain(ctx, write, "discover"), "only scan-process batches inherit a point")
}
