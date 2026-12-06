// file: internal/server/name_identifiers_backfill_registered_test.go
// version: 1.0.1
// guid: f2815b19-7e06-4add-9306-a77d8fe73951
// last-edited: 2026-12-06

package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maintenance.name-identifiers-backfill is in the maintenance plugin's op list,
// and so in the registry a booted server holds once that list is registered
// (bootRegisteredOpIDs registers the plugins' static op lists itself, so this
// proves the list, not production's PostInit; every maintenance op shares that
// list). A def dropped from it is how an op ends up absent from the deployed
// binary while its unit tests stay green. It is a previewed writer of the books
// resource, and two runs never overlap.
func TestNameIdentifiersBackfillOp_IsRegisteredInTheBinaryRegistry(t *testing.T) {
	const id = "maintenance.name-identifiers-backfill"
	srv, ids, _ := bootRegisteredOpIDs(t)
	require.True(t, ids[id], "the op must be registered")

	def, ok := srv.opRegistry.Def(id)
	require.True(t, ok)
	assert.False(t, def.Preview.IsZero(), "a writer declares its preview")
	assert.True(t, canWrite(def))
	assert.Equal(t, id, def.ConcurrencyKey, "two backfills never run at once")
	assert.NotNil(t, def.Run)
}
