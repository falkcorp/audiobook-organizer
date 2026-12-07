// file: internal/server/diagnostics_on_core.go
// version: 1.1.0
// guid: 6b0e4f3a-2c91-4d7e-8a15-f39c0d7b2e64
// last-edited: 2026-12-07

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
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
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

// exportSidecarName is the sidecar of the bundle file named bundle:
// "<run-id>.json" beside "<run-id>.zip".
func exportSidecarName(bundle string) string {
	return strings.TrimSuffix(bundle, ".zip") + ".json"
}

// errExportBundleName refuses a bundle name that is not one plain file in the
// bundle directory.
var errExportBundleName = errors.New("diagnostics export: the bundle name is not a plain file name")

// openExportRoot opens dir as an os.Root for the bundle named bundle. HEAD's
// export read a path it had generated itself (os.CreateTemp, stored in its op
// row); under the flip the name comes from a run id, which reaches the
// download route from the request URL. So the name must be a single local
// path element, and every sidecar access goes through an os.Root on the
// bundle directory, which cannot be escaped by "..", an absolute name or a
// symlink, whatever the caller checked before.
func openExportRoot(dir, bundle string) (*os.Root, error) {
	if bundle == "" || filepath.Base(bundle) != bundle || !filepath.IsLocal(bundle) {
		return nil, errExportBundleName
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("diagnostics export: open %s: %w", dir, err)
	}
	return root, nil
}

func writeExportSidecar(dir, bundle, actor string, narrowed []string) error {
	b, err := json.Marshal(exportSidecar{ActorUserID: actor, NarrowedTo: narrowed})
	if err != nil {
		return fmt.Errorf("diagnostics export sidecar: %w", err)
	}
	root, err := openExportRoot(dir, bundle)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.WriteFile(exportSidecarName(bundle), b, 0o600); err != nil {
		return fmt.Errorf("diagnostics export sidecar: %w", err)
	}
	return nil
}

func readExportSidecar(dir, bundle string) (exportSidecar, error) {
	var sc exportSidecar
	root, err := openExportRoot(dir, bundle)
	if err != nil {
		return sc, err
	}
	defer root.Close()
	b, err := root.ReadFile(exportSidecarName(bundle))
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

// ExportRun reads the core run id as the HEAD row DownloadExport judges. A run
// the caller may not view, an unknown id and a run of another kind are all
// (nil, nil): DownloadExport answers 404 for each.
func (e *exportOnCore) ExportRun(ctx context.Context, id string) (*database.OperationV2Row, error) {
	if !corerun.PlainID(id) {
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
		Status:          corerun.Status(v.State),
		ProgressMessage: v.Current,
	}
	if v.Actor.UserID != "" {
		actor := v.Actor.UserID
		row.ActorUserID = &actor
	}
	switch {
	case v.State == tasks.StateSucceeded:
		// The file is named from core's run record, not the request's id
		// (they are equal once Get has found the run, but only the record is
		// the server's own value), and read through readExportSidecar's root.
		dir, bundle := exportBundleDir(), diagnostics.BundleFile(string(v.ID))
		zipPath := filepath.Join(dir, bundle)
		sc, err := readExportSidecar(dir, bundle)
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
