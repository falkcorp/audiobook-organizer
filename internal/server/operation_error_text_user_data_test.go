// file: internal/server/operation_error_text_user_data_test.go
// guid: 6c1d9e48-3a75-4b02-8f6e-d4a0b7c25e13

// An operation's error text and progress message are free text its row serves
// to every library.view caller, and an error such as "merge failed: user_id=<id>
// not found" names an account. The diagnostics export withholds such text from
// a caller without users.manage, and serves it whole to one who holds it.

package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const (
	opErrNamesUser   = "op-plain-failed-names-user"
	opErrClean       = "op-plain-failed-clean"
	errNamingUser    = "merge failed: user_id=01INVENTEDERRUSER000000A could not be moved"
	progressNamesUsr = "moving state for user 01INVENTEDERRUSER000000A"
	errOrdinary      = "scan of Year One failed: disk full"
	progressOrdinary = "scanning Knightfall"
	errUserMarker    = "01INVENTEDERRUSER000000A"
)

func seedErrorTextOps(t *testing.T, f *repairsOpAccessFixture) {
	t.Helper()
	store := f.srv.storeForWiring()
	now := time.Now().UTC()
	insert := func(id, errText, progress string) {
		t.Helper()
		msg := errText
		require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
			ID: id, DefID: "library.scan", Plugin: "test", Status: "failed", Params: `{}`,
			ErrorMessage: &msg, ProgressMessage: progress,
			QueuedAt: now.Add(time.Second), CompletedAt: &now,
		}))
	}
	insert(opErrNamesUser, errNamingUser, progressNamesUsr)
	insert(opErrClean, errOrdinary, progressOrdinary)
}

// Not parallel: it swaps the process-wide config.
func TestOperationErrorText_DiagnosticsExportWithholdsIt(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	_ = opsManagerToken(t, f)
	seedErrorTextOps(t, f)
	store := f.srv.storeForWiring()
	mgr, err := store.GetUserByUsername("opsmgr")
	require.NoError(t, err)
	admin, err := store.GetUserByUsername("admin")
	require.NoError(t, err)

	opsJSON, _ := exportFiles(t, f, mgr.ID)
	require.NotContains(t, opsJSON, errUserMarker, "the export names no account in an error or progress message")
	require.Contains(t, opsJSON, activity.WithheldUserText)
	require.Contains(t, opsJSON, "disk full")
	require.Contains(t, opsJSON, "scanning Knightfall")

	opsJSON, _ = exportFiles(t, f, admin.ID)
	require.Contains(t, opsJSON, errUserMarker, "the admin's export carries the error whole")
	require.Contains(t, opsJSON, "moving state for user")
}
