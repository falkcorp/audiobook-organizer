// file: internal/server/handlers/bridge_sites_test.go
// guid: 3e9a0b57-c2d4-4816-a5f7-d01b6c48e932

package handlers_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
)

// F4-08 B7: the three in-handler permission sites of this package (isAdminUser,
// ChangePassword's reset-another-user check, defPermissionsHeld) ask the
// bridge under core identity and HEAD's auth.Can otherwise. Each is driven
// through the exported handler that reaches it, in four worlds:
//
//   - no Identity, HEAD's permission set holds the atom: HEAD allows;
//   - no Identity, only a core principal holds it: still refused (a principal
//     in the context changes nothing on a LegacyAuthGin server);
//   - Identity, the principal holds the atom's scope: allowed;
//   - Identity, only HEAD's permission set holds it: refused (the bridge is the
//     only judge).

type bridgeWorld struct {
	name      string
	bound     bool
	headPerms []auth.Permission
	scopes    []rbac.Permission
	allowed   bool
}

func bridgeWorlds(atom auth.Permission) []bridgeWorld {
	scope := bridgeScope(string(atom))
	return []bridgeWorld{
		{"legacy: HEAD's permission set holds it", false, []auth.Permission{atom}, nil, true},
		{"legacy: a core principal holding the scope changes nothing", false, nil, []rbac.Permission{scope}, false},
		{"core identity: the principal holds the scope", true, nil, []rbac.Permission{scope}, true},
		{"core identity: HEAD's permission set is not read", true, []auth.Permission{atom}, nil, false},
	}
}

func TestBridgeSites_APIKeyList_ShowAllIsJudgedByTheWorld(t *testing.T) {
	for _, w := range bridgeWorlds(auth.PermUsersManage) {
		t.Run(w.name, func(t *testing.T) {
			caller := &database.User{ID: "u-bruce", Username: "bruce"}
			store := handlersmocks.NewMockAPIKeyHandlerStore(t)
			// Under identity the keys are core's (F4-08 B10z): the verdict
			// reaches core's AdminAPIKeys as its all flag, and books' store
			// is not read.
			keys := &fakeKeyAdmin{}
			switch {
			case w.bound:
			case w.allowed:
				store.EXPECT().ListAllAPIKeys().Return(nil, nil)
			default:
				store.EXPECT().ListAPIKeysForUser("u-bruce").Return(nil, nil)
			}
			c, rec := newAuthCtx("GET", "/auth/api-keys?all=true", nil)
			setAuthUser(c, caller)
			if len(w.headPerms) > 0 {
				c.Request = c.Request.WithContext(auth.WithPermissions(c.Request.Context(), w.headPerms))
			}
			var id = withKeys(bridgeIdentity(t, string(auth.PermUsersManage)), keys, fakeKeyScoper{})
			if !w.bound {
				id = nil
			}
			if w.bound || len(w.scopes) > 0 {
				bindCoreUser(c, id, coreauth.MethodSession, w.scopes...)
			}
			handlers.NewAPIKeyHandler(store).List(c)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			if w.bound {
				require.NotNil(t, keys.all, "core's key listing was not asked")
				require.Equal(t, w.allowed, *keys.all, "?all=true reached core as the wrong verdict")
			}
		})
	}
}
