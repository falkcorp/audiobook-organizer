// file: internal/server/handlers/operations_v2_organize_bridged_test.go
// version: 1.0.0
// guid: c3a96e1b-52d7-4f08-8b6a-9d41e7f20a35
// last-edited: 2026-12-04

package handlers_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
)

// A def that declares two permissions, as library.organize does (scan.trigger
// and library.organize), judged under core identity: the bridged branch of
// defPermissionsHeld asks the principal for each atom (HeldOrAuthOff), not
// HEAD's permission set. The def is a literal behind a mock registry; what the
// real library.organize def declares is pinned in internal/server
// (TestLibraryOrganizeDefRequiresLibraryOrganize).
func TestBridgeSites_TriggerOperationV2_TwoPermissionDefUnderCoreIdentity(t *testing.T) {
	def := opsregistry.OperationDef{
		ID:          "library.organize",
		Permissions: []auth.Permission{auth.PermScanTrigger, auth.PermLibraryOrganize},
	}
	scan := bridgeScope(string(auth.PermScanTrigger))
	organize := bridgeScope(string(auth.PermLibraryOrganize))

	run := func(t *testing.T, method coreauth.Method, scopes []rbac.Permission, wantOK bool) {
		t.Helper()
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def("library.organize").Return(def, true).Maybe()
		if wantOK {
			registry.EXPECT().EnqueueOp(mock.Anything, "library.organize", mock.Anything).Return("op1", nil)
		}
		// enforcePerms is false on purpose: under core identity it is not read.
		h := handlers.NewOperationsV2Handler(nil, registry, nil, false)
		c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", `{"def_id":"library.organize"}`, nil)
		bindCore(c, bridgeIdentity(t, string(auth.PermScanTrigger), string(auth.PermLibraryOrganize)), method, scopes...)
		h.TriggerOperationV2(c)
		if wantOK {
			require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
			return
		}
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "permission denied: library.organize")
	}

	t.Run("scan.trigger scope alone is refused", func(t *testing.T) {
		run(t, coreauth.MethodSession, []rbac.Permission{scan}, false)
	})
	t.Run("library.organize scope alone is refused: the scan floor stays", func(t *testing.T) {
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def("library.organize").Return(def, true)
		h := handlers.NewOperationsV2Handler(nil, registry, nil, false)
		c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", `{"def_id":"library.organize"}`, nil)
		bindCore(c, bridgeIdentity(t, string(auth.PermScanTrigger), string(auth.PermLibraryOrganize)), coreauth.MethodSession, organize)
		h.TriggerOperationV2(c)
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "permission denied: scan.trigger")
	})
	t.Run("both scopes run", func(t *testing.T) {
		run(t, coreauth.MethodSession, []rbac.Permission{scan, organize}, true)
	})
	t.Run("the auth-disabled principal is the open gate", func(t *testing.T) {
		run(t, coreauth.MethodAuthDisabled, nil, true)
	})
}
