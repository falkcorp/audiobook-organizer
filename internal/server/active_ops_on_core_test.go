// file: internal/server/active_ops_on_core_test.go
// version: 1.0.0
// guid: c6da9d0b-3547-4ed9-997c-12d2b1b6a7ef
// last-edited: 2026-12-07

package server

import (
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// Core's live runs answer as v2 rows under the HEAD def ID they were asked by,
// the full sweep counting as library.scan.
func TestCoreActiveOps_AnswersCoreRunsUnderTheDefID(t *testing.T) {
	rows := &fetchRows{recs: []tasks.RunRecord{
		{RunView: tasks.RunView{ID: "scan", Kind: "books.library.scan", State: tasks.StateRunning, Actor: tasks.Actor{UserID: "u1"}}},
		{RunView: tasks.RunView{ID: "full", Kind: "books.library.scan-full", State: tasks.StateQueued}},
		{RunView: tasks.RunView{ID: "compact", Kind: "books.maintenance.compact-activity-log", State: tasks.StateWaitingDeps}},
	}}
	a := newCoreActiveOps(func() TaskRows { return rows }, "library.scan", "maintenance.compact-activity-log")
	got, err := a.ListActiveOperationsV2()
	require.NoError(t, err)
	require.ElementsMatch(t, []tasks.Kind{"books.library.scan", "books.library.scan-full", "books.maintenance.compact-activity-log"}, rows.q.Kinds)
	require.Len(t, got, 3)
	require.Equal(t, "library.scan", got[0].DefID)
	require.Equal(t, "running", got[0].Status)
	require.Equal(t, "u1", *got[0].ActorUserID)
	require.Equal(t, "library.scan", got[1].DefID)
	require.Equal(t, "queued", got[1].Status)
	require.Equal(t, "maintenance.compact-activity-log", got[2].DefID)

	_, err = newCoreActiveOps(func() TaskRows { return &fetchRows{err: errors.New("store down")} }, "library.scan").ListActiveOperationsV2()
	require.ErrorContains(t, err, "store down")
}

// Under the flip the server's lister is core's; off it, the store's.
func TestActiveOpsLister_IsCoresUnderTheFlip(t *testing.T) {
	_, ok := flipServerWithRows(&fetchRows{}).activeOpsLister("library.scan").(coreActiveOps)
	require.True(t, ok)
}
