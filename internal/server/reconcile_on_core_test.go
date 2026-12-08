// file: internal/server/reconcile_on_core_test.go
// version: 1.0.0
// guid: 770a39d4-8970-40cc-84dc-5a80c43f713a
// last-edited: 2026-12-07

package server

import (
	"errors"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type v2ReconcileRows struct{ rows []database.OperationV2Row }

func (v v2ReconcileRows) ListOperationsV2Since(time.Time, int) ([]database.OperationV2Row, error) {
	return v.rows, nil
}

func (v v2ReconcileRows) GetOperationV2(string) (*database.OperationV2Row, error) {
	return nil, errors.New("not found")
}

const reconcilePreviewJSON = `{"broken_records":[],"untracked_files":[],"matches":[],"unmatched_books":[]}`

// Under the flip the latest scan is core's newest completed books.reconcile.scan
// run, ahead of an older pre-flip v2 row, and a newer core run still in flight
// is the latest attempt.
func TestReconcileScans_ReadsCoreRunsBesideV2Rows(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour)
	preview := reconcilePreviewJSON
	v2 := v2ReconcileRows{rows: []database.OperationV2Row{{
		ID: "v2-old", DefID: reconcileScanDefIDV2, Status: "completed", QueuedAt: old, CompletedAt: &old, ResultData: &preview,
	}}}
	rows := &fetchRows{recs: []tasks.RunRecord{
		{RunView: tasks.RunView{ID: "core-running", Kind: reconcileScanKind, State: tasks.StateRunning, Created: now.Add(-time.Minute), Started: now.Add(-time.Minute)}},
		{RunView: tasks.RunView{ID: "core-done", Kind: reconcileScanKind, State: tasks.StateSucceeded, Created: now.Add(-time.Hour), Started: now.Add(-time.Hour), Finished: now.Add(-50 * time.Minute)}, Result: []byte(reconcilePreviewJSON)},
	}}
	s := flipServerWithRows(rows)

	ops := s.reconcileScans(v2, 200)
	require.Len(t, ops, 3)
	require.Equal(t, []tasks.Kind{reconcileScanKind}, rows.q.Kinds)
	scan, prev, attempt := pickLatestReconcileScan(ops)
	require.Equal(t, "core-done", scan.ID)
	require.NotNil(t, prev)
	require.NotNil(t, scan.CompletedAt)
	require.Equal(t, "core-running", attempt.ID)
	require.Equal(t, "running", attempt.Status)
	require.Equal(t, reconcileScanLegacyType, attempt.Type)
}

// A failed core read leaves the v2 rows.
func TestReconcileScans_CoreReadErrorKeepsV2Rows(t *testing.T) {
	now := time.Now().UTC()
	v2 := v2ReconcileRows{rows: []database.OperationV2Row{{ID: "v2", DefID: reconcileScanDefIDV2, Status: "completed", QueuedAt: now}}}
	s := flipServerWithRows(&fetchRows{err: errors.New("store down")})
	ops := s.reconcileScans(v2, 200)
	require.Len(t, ops, 1)
	require.Equal(t, "v2", ops[0].ID)
}

// Off the flip only the v2 rows are read.
func TestReconcileScans_OffTheFlipReadsV2Only(t *testing.T) {
	now := time.Now().UTC()
	v2 := v2ReconcileRows{rows: []database.OperationV2Row{{ID: "v2", DefID: reconcileScanDefIDV2, Status: "queued", QueuedAt: now}}}
	ops := (&Server{}).reconcileScans(v2, 200)
	require.Len(t, ops, 1)
}
