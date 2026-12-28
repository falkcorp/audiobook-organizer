// file: internal/server/maintenance_job_op_test.go
// guid: d6fc8245-22c3-4636-a194-c57f613cf3af

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"testing"

	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"

	"github.com/stretchr/testify/mock"
)

// PR-2 replaced the single "maintenance.job" OperationDef with one def per job.
// These tests assert the two properties that swap depends on: every job gets a
// def, and every def carries that job's OWN policy rather than a shared default.
//
// Why a zero-value &Server{} is enough: registration never dereferences the
// Server. It is captured by the Run closure, which these tests do not invoke.
// (Same rationale as w3decodeReg in op_params_decode_test.go.)
func maintReg(t *testing.T) *headops.Registry {
	t.Helper()
	m := dbmocks.NewMockStore(t)
	m.EXPECT().UpsertOpDefinitionV2(mock.Anything).Return(nil).Maybe()
	return headops.New()
}

// --- Permissions -----------------------------------------------------------
//
// Until #2536, OperationDef.Permissions was persisted and read by nothing, so
// the value registered here did not matter. It matters now: TriggerOperationV2
// enforces it. These tests cover the two halves of the rule.
