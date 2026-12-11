// file: internal/server/diagnostics_export_isolation_test.go
// version: 1.0.2
// guid: 5d2c8e41-7a93-4f06-b1d8-0e6a9c3f7b52
// last-edited: 2026-12-06

// What one account's diagnostics bundle may share with another's: the
// credential scope recorded on the operations it lists.

package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Not parallel: it swaps the process-wide config.
//
// The export's operations.json lists each visible operation whole, and each
// carries ActorPermissions: the permission set the account that started it held.
// That is a credential scope, so a reader without users.manage gets it blanked;
// users.manage reads it.
func TestDiagnosticsExport_OperationsJSONBlanksActorPermissionsWithoutUsersManage(t *testing.T) {
	const (
		scanOp = "op-batcave-scan-actor-scope"
		scope  = "batcave.cowl.unlock"
	)
	f := newRepairsOpAccessFixture(t)
	_ = opsManagerToken(t, f)
	store := f.srv.storeForWiring()
	now := time.Now().UTC()
	mgr, err := store.GetUserByUsername("opsmgr")
	require.NoError(t, err)
	admin, err := store.GetUserByUsername("admin")
	require.NoError(t, err)
	require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
		ID: scanOp, DefID: "library.scan", Plugin: "library", Status: "completed",
		Params: `{}`, ActorUserID: &admin.ID, ActorPermissions: []string{scope, "library.view"},
		QueuedAt: now, CompletedAt: &now,
	}))

	opsJSON, _ := exportFiles(t, f, mgr.ID)
	require.Contains(t, opsJSON, scanOp, "the operation is in the manager's export")
	require.NotContains(t, opsJSON, scope, "but not the permission set of the account that started it")

	opsJSON, _ = exportFiles(t, f, admin.ID)
	require.Contains(t, opsJSON, scope, "users.manage reads it")
}
