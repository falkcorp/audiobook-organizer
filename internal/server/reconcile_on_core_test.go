// file: internal/server/reconcile_on_core_test.go
// guid: 770a39d4-8970-40cc-84dc-5a80c43f713a

package server

import (
	"errors"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

const reconcilePreviewJSON = `{"broken_records":[],"untracked_files":[],"matches":[],"unmatched_books":[]}`

// The latest scan is core's newest completed books.reconcile.scan run, and a
// newer run still in flight is the latest attempt.
func TestReconcileScans_ReadsCoreRuns(t *testing.T) {
	now := time.Now().UTC()
	rows := &fetchRows{recs: []tasks.RunRecord{
		{RunView: tasks.RunView{ID: "core-running", Kind: reconcileScanKind, State: tasks.StateRunning, Created: now.Add(-time.Minute), Started: now.Add(-time.Minute)}},
		{RunView: tasks.RunView{ID: "core-done", Kind: reconcileScanKind, State: tasks.StateSucceeded, Created: now.Add(-time.Hour), Started: now.Add(-time.Hour), Finished: now.Add(-50 * time.Minute)}, Result: []byte(reconcilePreviewJSON)},
	}}
	s := flipServerWithRows(rows)

	ops := s.reconcileScans(200)
	require.Len(t, ops, 2)
	require.Equal(t, []tasks.Kind{reconcileScanKind}, rows.q.Kinds)
	scan, prev, attempt := pickLatestReconcileScan(ops)
	require.Equal(t, "core-done", scan.ID)
	require.NotNil(t, prev)
	require.NotNil(t, scan.CompletedAt)
	require.Equal(t, "core-running", attempt.ID)
	require.Equal(t, "running", attempt.Status)
	require.Equal(t, reconcileScanLegacyType, attempt.Type)
}

// A failed core read, and a server with no job runner, answer no scans.
func TestReconcileScans_NoReadableRunsAnswersNone(t *testing.T) {
	require.Empty(t, flipServerWithRows(&fetchRows{err: errors.New("store down")}).reconcileScans(200))
	require.Empty(t, (&Server{}).reconcileScans(200))
}
