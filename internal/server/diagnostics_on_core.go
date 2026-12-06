// file: internal/server/diagnostics_on_core.go
// version: 1.0.0
// guid: 6b0e4f3a-2c91-4d7e-8a15-f39c0d7b2e64
// last-edited: 2026-12-06

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	headdiag "github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// HEAD's diagnostics export routes over core's core.diagnostics.export runs
// (F5-18 step 4a). Under the tasks flip HEAD's diagnostics.export definition is
// deleted and HEAD writes no op rows, so:
//
//   - POST /diagnostics/export starts core.diagnostics.export with the params
//     core's own start route builds (the principal's user and its permission
//     snapshot, healthhttp.start), after HEAD's start precondition;
//   - GET /diagnostics/export/:id/download reads the core run and the sidecar
//     the interim backend wrote beside the zip (exportBundle), and serves it
//     through HEAD's download check unchanged.
//
// Core's own routes (healthhttp: POST /api/core/v1/diagnostics and
// GET /diagnostics/{run}) serve core-format bundles, with a manifest and a
// permission per section, which the interim backend's HEAD zip is not. They
// mount with F8-04, when the native exporter replaces the interim backend, and
// this file and HEAD's export routes go then.

// exportSidecar is what HEAD's op row and result carried that a core run does
// not: the atoms the bundle was narrowed to (headdiag.ExportResult.NarrowedTo),
// and the actor, checked against the run's stamped one.
type exportSidecar struct {
	ActorUserID string   `json:"actor_user_id"`
	NarrowedTo  []string `json:"narrowed_to"`
}

// exportSidecarPath is the sidecar of the zip at zipPath: "<run-id>.json".
func exportSidecarPath(zipPath string) string {
	return strings.TrimSuffix(zipPath, ".zip") + ".json"
}

func writeExportSidecar(zipPath, actor string, narrowed []string) error {
	b, err := json.Marshal(exportSidecar{ActorUserID: actor, NarrowedTo: narrowed})
	if err != nil {
		return fmt.Errorf("diagnostics export sidecar: %w", err)
	}
	if err := os.WriteFile(exportSidecarPath(zipPath), b, 0o600); err != nil {
		return fmt.Errorf("diagnostics export sidecar: %w", err)
	}
	return nil
}

func readExportSidecar(zipPath string) (exportSidecar, error) {
	var sc exportSidecar
	b, err := os.ReadFile(exportSidecarPath(zipPath))
	if err != nil {
		return sc, err
	}
	if err := json.Unmarshal(b, &sc); err != nil {
		return sc, fmt.Errorf("diagnostics export sidecar: %w", err)
	}
	return sc, nil
}

// exportBundleDir is where the interim backend leaves the zip: the directory
// diagnostics.Service.GenerateExport's os.CreateTemp("") writes to.
func exportBundleDir() string { return os.TempDir() }

// exportOnCore is handlers.ExportStarter and handlers.ExportRuns over core.
type exportOnCore struct{ s *Server }

// diagnosticsExportOnCore is the export's start and read under the tasks flip,
// nil off it (or without a task client), where HEAD's registry and rows serve.
func (s *Server) diagnosticsExportOnCore() *exportOnCore {
	if s.tasksOnCore == nil || s.taskClient == nil {
		return nil
	}
	return &exportOnCore{s: s}
}

var errNoExportTaskClient = errors.New("server: no task client is bound for the diagnostics export")

// EnqueueOp starts core.diagnostics.export for the request's principal. HEAD's
// params (category, description) have no counterpart in the core kind and are
// dropped: the interim backend writes HEAD's "general" bundle.
func (e *exportOnCore) EnqueueOp(ctx context.Context, defID string, _ any, opts ...opsregistry.EnqueueOption) (string, error) {
	if defID != handlers.DiagnosticsExportDefID {
		return "", fmt.Errorf("server: the diagnostics export starter cannot start %q", defID)
	}
	var o opsregistry.EnqueueOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := e.s.diagnosticsStartPrecondition()(ctx, o); err != nil {
		return "", err
	}
	p, ok := coreauth.PrincipalFrom(ctx)
	if !ok || p == nil || p.User == nil {
		return "", opsregistry.RefuseStart("a diagnostics export needs a signed-in account to be built for, and this " +
			"request carries none; sign in and start it again")
	}
	c := e.s.taskClient()
	if c == nil {
		return "", errNoExportTaskClient
	}
	raw, err := json.Marshal(diagnostics.ExportParams{ActorID: string(p.User.ID), Perms: diagnostics.PermsOf(p.Perms)})
	if err != nil {
		return "", fmt.Errorf("server: diagnostics export params: %w", err)
	}
	ref, err := c.Start(ctx, diagnostics.ExportKind, tasks.StartRequest{
		Mode: tasks.ModeRequestLive, Params: raw, Trigger: tasks.TriggerManual,
	})
	if err != nil {
		return "", err
	}
	return string(ref.ID), nil
}

// headExportStatus is a core run state as the HEAD status DownloadExport
// judges: "completed" serves, another settled status is a failure, anything
// else is still running.
func headExportStatus(st tasks.RunState) string {
	switch {
	case st == tasks.StateSucceeded:
		return "completed"
	case st == tasks.StateCanceled:
		return "canceled"
	case st.Terminal():
		return "failed"
	case st == tasks.StateQueued || st == tasks.StateWaitingDeps:
		return "queued"
	default:
		return "running"
	}
}

// plainRunID admits a run id that can name a file: letters, digits, '-' and
// '_' only, so the id in the URL never becomes a path.
func plainRunID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// ExportRun reads the core run id as the HEAD row DownloadExport judges. A run
// the caller may not view, an unknown id and a run of another kind are all
// (nil, nil): DownloadExport answers 404 for each.
func (e *exportOnCore) ExportRun(ctx context.Context, id string) (*database.OperationV2Row, error) {
	if !plainRunID(id) {
		return nil, nil
	}
	c := e.s.taskClient()
	if c == nil {
		return nil, errNoExportTaskClient
	}
	v, err := c.Get(ctx, tasks.RunID(id))
	switch {
	case errors.Is(err, tasks.ErrRunNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read diagnostics run %s: %w", id, err)
	case v.Kind != diagnostics.ExportKind:
		return nil, nil
	}
	row := &database.OperationV2Row{
		ID:              id,
		DefID:           handlers.DiagnosticsExportDefID,
		Status:          headExportStatus(v.State),
		ProgressMessage: v.Current,
	}
	if v.Actor.UserID != "" {
		actor := v.Actor.UserID
		row.ActorUserID = &actor
	}
	switch {
	case v.State == tasks.StateSucceeded:
		zipPath := filepath.Join(exportBundleDir(), diagnostics.BundleFile(id))
		sc, err := readExportSidecar(zipPath)
		if errors.Is(err, os.ErrNotExist) {
			// Pruned, or written on another host: the download says the
			// file is no longer available.
			sc = exportSidecar{ActorUserID: v.Actor.UserID, NarrowedTo: []string{}}
		} else if err != nil {
			return nil, err
		}
		if sc.ActorUserID != v.Actor.UserID {
			return nil, fmt.Errorf("diagnostics run %s: the sidecar names another actor than the run", id)
		}
		raw, err := json.Marshal(headdiag.ExportResult{ZipPath: zipPath, NarrowedTo: &sc.NarrowedTo})
		if err != nil {
			return nil, err
		}
		result := string(raw)
		row.ResultData = &result
	case v.State.Terminal():
		msg := v.Reason
		row.ErrorMessage = &msg
	}
	return row, nil
}
