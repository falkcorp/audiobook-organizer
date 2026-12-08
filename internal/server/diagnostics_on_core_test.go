// file: internal/server/diagnostics_on_core_test.go
// version: 1.0.1
// guid: 1f7a3c58-9d24-4b6e-a0c3-58e2d9b71f06
// last-edited: 2026-12-07

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/tasks"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// exportClient is the module's task client as the export routes use it under
// the tasks flip: Start records what it was asked, Get answers from runs.
type exportClient struct {
	tasks.Client
	starts []exportStart
	runs   map[tasks.RunID]tasks.RunView
}

type exportStart struct {
	kind tasks.Kind
	req  tasks.StartRequest
	who  string
}

func (c *exportClient) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	who := ""
	if p, ok := coreauth.PrincipalFrom(ctx); ok && p.User != nil {
		who = string(p.User.ID)
	}
	c.starts = append(c.starts, exportStart{kind: kind, req: req, who: who})
	return tasks.RunRef{ID: tasks.RunID("run-export-" + string(rune('a'+len(c.starts)-1)))}, nil
}

func (c *exportClient) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	v, ok := c.runs[id]
	if !ok {
		return tasks.RunView{}, tasks.ErrRunNotFound
	}
	return v, nil
}

// flipExportWorld is newSiteWorld's store and identity under the tasks flip,
// with c as the module's task client.
func flipExportWorld(t *testing.T, c *exportClient) (*siteWorld, *Server) {
	t.Helper()
	w := newSiteWorld(t, true, true, "settings.manage")
	fwd := func(context.Context, string, json.RawMessage, opsregistry.EnqueueOptions) (string, error) {
		t.Fatal("the export start went through the generic bridge")
		return "", nil
	}
	srv := newTestServerWith(t, w.store, WithIdentity(w.id), WithTasksOnCore(fwd),
		WithTaskClient(func() tasks.Client { return c }))
	return w, srv
}

// TestDiagnosticsExportOnCore_StartRefusesWithoutAnAccount: with core's auth
// disabled no account is stamped, so the start is refused 409 with the reason
// and nothing is started on core.
func TestDiagnosticsExportOnCore_StartRefusesWithoutAnAccount(t *testing.T) {
	c := &exportClient{}
	_, srv := flipExportWorld(t, c)
	off, offC := adoptPrincipal(coreauth.MethodAuthDisabled, nil, "test:settings.manage")
	rec := identityServe(srv.router, jsonPost("/api/v1/diagnostics/export", `{"category":"general"}`), off, offC)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "core authentication is disabled")
	assert.Empty(t, c.starts, "a refused start reached core")
}

// TestDiagnosticsExportOnCore_StartsCoresKindForTheCaller: a signed-in start
// is core.diagnostics.export in Live mode with the params core's own start
// route builds: the caller as actor and its permission snapshot. Each start is
// its own run, whoever asks.
func TestDiagnosticsExportOnCore_StartsCoresKindForTheCaller(t *testing.T) {
	c := &exportClient{}
	w, srv := flipExportWorld(t, c)
	p, pc := adoptPrincipal(coreauth.MethodSession, w.bruce, "test:settings.manage")
	for i := range 2 {
		rec := identityServe(srv.router, jsonPost("/api/v1/diagnostics/export", `{"category":"general"}`), p, pc)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"operation_id":"run-export-`+string(rune('a'+i))+`"`)
	}
	require.Len(t, c.starts, 2)
	st := c.starts[0]
	assert.Equal(t, diagnostics.ExportKind, st.kind)
	assert.Equal(t, tasks.ModeRequestLive, st.req.Mode)
	assert.Equal(t, tasks.TriggerManual, st.req.Trigger)
	assert.Equal(t, w.bruce.ID, st.who, "the run is not stamped with the caller")
	var params diagnostics.ExportParams
	require.NoError(t, json.Unmarshal(st.req.Params, &params))
	assert.Equal(t, w.bruce.ID, params.ActorID)
	assert.NotEmpty(t, params.Perms, "the start carries no permission snapshot, so the run would be refused")
}

// TestDiagnosticsExportOnCore_DownloadReadsTheCoreRun: the download answers
// from the core run: 202 while it runs, 500 with the reason once it failed,
// 404 for an unknown id, another kind's run and an id that is not a plain name,
// and the zip once it succeeded, through HEAD's download check and the sidecar
// the interim backend wrote. A sidecar naming someone else is a 500.
func TestDiagnosticsExportOnCore_DownloadReadsTheCoreRun(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	c := &exportClient{runs: map[tasks.RunID]tasks.RunView{}}
	w, srv := flipExportWorld(t, c)
	w.id.Users = coreAccounts{coreauth.UserID(w.bruce.ID): {ID: coreauth.UserID(w.bruce.ID), Username: w.bruce.Username, Status: coreauth.StatusActive}}
	actor := tasks.Actor{UserID: w.bruce.ID, AuthMethod: "session"}
	c.runs["run-running"] = tasks.RunView{ID: "run-running", Kind: diagnostics.ExportKind, State: tasks.StateRunning, Actor: actor}
	c.runs["run-failed"] = tasks.RunView{ID: "run-failed", Kind: diagnostics.ExportKind, State: tasks.StateFailed, Reason: "boom", Actor: actor}
	c.runs["run-other"] = tasks.RunView{ID: "run-other", Kind: "books.library.scan", State: tasks.StateSucceeded, Actor: actor}
	c.runs["run-done"] = tasks.RunView{ID: "run-done", Kind: diagnostics.ExportKind, State: tasks.StateSucceeded, Actor: actor}
	c.runs["run-forged"] = tasks.RunView{ID: "run-forged", Kind: diagnostics.ExportKind, State: tasks.StateSucceeded, Actor: actor}

	for _, id := range []string{"run-done", "run-forged"} {
		zip := filepath.Join(os.TempDir(), diagnostics.BundleFile(id))
		require.NoError(t, os.WriteFile(zip, []byte("PK-body-"+id), 0o600))
		who := w.bruce.ID
		if id == "run-forged" {
			who = "u-joker"
		}
		require.NoError(t, writeExportSidecar(os.TempDir(), diagnostics.BundleFile(id), who, []string{}))
	}

	p, pc := adoptPrincipal(coreauth.MethodSession, w.bruce, "test:settings.manage")
	get := func(id string) *httptest.ResponseRecorder {
		return identityServe(srv.router, httptest.NewRequest(http.MethodGet, "/api/v1/diagnostics/export/"+id+"/download", nil), p, pc)
	}

	rec := get("run-running")
	assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"running"`)

	rec = get("run-failed")
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())

	for _, id := range []string{"run-missing", "run-other", "run..zip"} {
		assert.Equal(t, http.StatusNotFound, get(id).Code, id)
	}

	rec = get("run-done")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "PK-body-run-done", rec.Body.String())

	assert.Equal(t, http.StatusInternalServerError, get("run-forged").Code, "a sidecar naming another actor was served")
}

// TestExportSidecar_ConfinedToTheBundleDir pins the confinement of the sidecar
// read and write: a bundle name that is not one local file name is refused
// before any filesystem access, and a symlink out of the directory is not
// followed (os.Root).
func TestExportSidecar_ConfinedToTheBundleDir(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "x.json"), []byte(`{"actor_user_id":"u-out"}`), 0o600))

	for _, bad := range []string{"", "..", "../x.zip", "a/b.zip", "/etc/x.zip", filepath.Join(outside, "x.zip")} {
		_, err := readExportSidecar(dir, bad)
		require.ErrorIs(t, err, errExportBundleName, "read %q", bad)
		require.ErrorIs(t, writeExportSidecar(dir, bad, "u", nil), errExportBundleName, "write %q", bad)
	}

	require.NoError(t, os.Symlink(filepath.Join(outside, "x.json"), filepath.Join(dir, "x.json")))
	_, err := readExportSidecar(dir, "x.zip")
	require.Error(t, err, "a symlink out of the bundle directory was followed")

	require.NoError(t, writeExportSidecar(dir, "run-1.zip", "u-1", []string{"a"}))
	sc, err := readExportSidecar(dir, "run-1.zip")
	require.NoError(t, err)
	assert.Equal(t, exportSidecar{ActorUserID: "u-1", NarrowedTo: []string{"a"}}, sc)
}
