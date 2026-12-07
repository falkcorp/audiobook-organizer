// file: internal/server/diagnostics_core_runs_test.go
// version: 1.0.0
// guid: ae45006c-c15f-465c-abe3-7507adcba1d6
// last-edited: 2026-12-07

package server

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// The bundle lists core's runs with no params, result, error or progress text;
// the actor only for a requester who sees users; a Repairs fixer run only for
// one who may read every fixer's runs. Off the flip there is no lister.
func TestDiagnosticsCoreRuns_NarrowsForTheRequester(t *testing.T) {
	rows := &fetchRows{recs: []tasks.RunRecord{
		{RunView: tasks.RunView{ID: "scan", Kind: "books.library.scan", State: tasks.StateSucceeded, Current: "alice's book", Actor: tasks.Actor{UserID: "u1"}},
			Params: []byte(`{"p":1}`), Result: []byte(`{"r":1}`), Error: "names alice"},
		{RunView: tasks.RunView{ID: "fix", Kind: "books.repairs.needs.users", State: tasks.StateRunning}},
	}}
	s := flipServerWithRows(rows)

	got, err := s.diagnosticsCoreRuns(false, false)()
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "books.library.scan", got[0].DefID)
	require.Equal(t, "completed", got[0].Status)
	require.Empty(t, got[0].Params)
	require.Nil(t, got[0].ResultData)
	require.Nil(t, got[0].ErrorMessage)
	require.Empty(t, got[0].ProgressMessage)
	require.Nil(t, got[0].ActorUserID)

	got, err = s.diagnosticsCoreRuns(true, true)()
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "u1", *got[0].ActorUserID)

	require.Nil(t, (&Server{}).diagnosticsCoreRuns(true, true))
}
