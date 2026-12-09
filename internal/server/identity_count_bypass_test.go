// file: internal/server/identity_count_bypass_test.go
// version: 0.1.0
// guid: 6d2f8b41-9a37-4c05-b8e2-1f74c0a95d36
// last-edited: 2026-11-28

package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"


	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// Every cell here runs over a books store holding no user row, which is what
// M3 leaves on every migrated install: HEAD's count-gated first-run branches
// would all open on it. Under core identity none may (F4-08 fix-forward; the
// sites #5061 shipped with the count bypass reachable).

// TestCountBypass_UnmarkedContextHoldsNothing: permHolds and the ops v3 Holds
// on a server under core identity, asked about a context the identity's Bind
// did not mark, hold nothing; HEAD's chain on the same empty store holds
// everything (its first-run bypass), which is the branch they must not reach.
func TestCountBypass_UnmarkedContextHoldsNothing(t *testing.T) {
	w := newSiteWorld(t, false, true, string(auth.PermLibraryView))
	anon := ginOf(context.Background())
	require.True(t, w.head.permHolds()(anon, auth.PermLibraryView), "precondition: HEAD's first-run bypass holds on an empty store")
	assert.False(t, w.core.permHolds()(anon, auth.PermLibraryView), "permHolds took HEAD's first-run bypass under core identity")
	assert.False(t, w.core.opsV3Authz().Holds(ginOf(context.Background()), auth.PermLibraryView),
		"the ops v3 Holds took HEAD's first-run bypass under core identity")
}

// TestCountBypass_ConfigFirstRunIsClosed: under core identity there is no
// first-run config window, whatever books' (drained) user count says; HEAD's
// window is open on the same store.
func TestCountBypass_ConfigFirstRunIsClosed(t *testing.T) {
	w := newSiteWorld(t, false, true)
	require.False(t, config.Snapshot().SetupComplete, "precondition: setup is not complete")
	require.True(t, w.head.configFirstRun(), "precondition: HEAD's window is open on an empty store")
	assert.False(t, w.core.configFirstRun(), "the first-run config window opened under core identity")
}

// TestCountBypass_SessionStillStandsAsksCore: the stream recheck under core
// identity is core's Refresh; with no principal it does not stand, whatever
// books' (empty) user count says, where HEAD's no-accounts allowance would.
func TestCountBypass_SessionStillStandsAsksCore(t *testing.T) {
	w := newSiteWorld(t, false, true)
	require.True(t, w.head.sessionStillStands()(ginOf(context.Background())), "precondition: HEAD stands on an empty store")
	assert.False(t, w.core.sessionStillStands()(ginOf(w.ctxOf(true, nil, nil, nil))), "a stream with no principal stood under core identity")
}

// TestSeedRolesAndTokens_WritesNoRetiredRowUnderCoreIdentity: under core
// identity the server's start-up writers leave books' user, role and API-key
// rows alone: the role and system-user seeds, the never-expiring key stamp and
// the startup read-only key are core's after M3 and M6, and on a migrated store
// each write would land in a retired claim and be refused on every start.
// HEAD's server over the same rows runs every one of them, which proves the
// fixture gives each writer something to do.
func TestSeedRolesAndTokens_WritesNoRetiredRowUnderCoreIdentity(t *testing.T) {
	type rows struct {
		users, roles, keys int
		stamped            bool
	}
	run := func(t *testing.T, underIdentity bool) rows {
		t.Helper()
		config.ResetStateDirForTest()
		t.Cleanup(config.ResetStateDirForTest)
		t.Setenv(config.SecureStateDirEnv, t.TempDir())
		store, err := database.NewPebbleStoreInMemory(t.TempDir() + "/seed-writers.pebble")
		require.NoError(t, err)
		t.Cleanup(func() { store.Close() })
		// A role of its own that holds users.manage, so HEAD's read-only key
		// writer finds an admin whether or not the role seed ran.
		warden, err := store.CreateRole(&database.Role{Name: "warden", Permissions: []string{string(auth.PermUsersManage)}})
		require.NoError(t, err)
		gordon, err := store.CreateUser("gordon", "gordon@example.test", "bcrypt", "x", []string{warden.ID}, "active")
		require.NoError(t, err)
		key, err := store.CreateAPIKey(&database.APIKey{UserID: gordon.ID, Name: "bat-signal", TokenHash: "invented-hash-0001",
			Scopes: []string{string(auth.PermLibraryView)}, Status: "active", CreatedAt: time.Now().UTC()})
		require.NoError(t, err)
		require.Nil(t, key.ExpiresAt, "precondition: a key with no expiry for the stamp to find")

		var opts []ServerOption
		if underIdentity {
			opts = append(opts, WithIdentity(adoptIdentity(t, []string{string(auth.PermLibraryView)}, nil, nil,
				&database.User{ID: gordon.ID, Username: "gordon", Status: "active"})))
		}
		s := newTestServerWith(t, store, opts...)
		s.life.startConfig.writeStartupReadOnlyKey = true
		s.seedRolesAndTokens()

		var out rows
		out.users, err = store.CountUsers()
		require.NoError(t, err)
		roles, err := store.ListRoles()
		require.NoError(t, err)
		out.roles = len(roles)
		keys, err := store.ListAllAPIKeys()
		require.NoError(t, err)
		out.keys = len(keys)
		for _, k := range keys {
			if k.ID == key.ID {
				out.stamped = k.ExpiresAt != nil
			}
		}
		return out
	}

	head := run(t, false)
	require.Equal(t, 2, head.users, "precondition: HEAD seeds its system user beside gordon")
	require.Greater(t, head.roles, 1, "precondition: HEAD seeds its roles beside the fixture's")
	require.Equal(t, 2, head.keys, "precondition: HEAD mints the startup read-only key")
	require.True(t, head.stamped, "precondition: HEAD stamps the key with no expiry")

	core := run(t, true)
	assert.Equal(t, 1, core.users, "a start-up writer added a books user row under core identity")
	assert.Equal(t, 1, core.roles, "a start-up writer added a books role row under core identity")
	assert.Equal(t, 1, core.keys, "a start-up writer added a books API key under core identity")
	assert.False(t, core.stamped, "a start-up writer rewrote a books API key under core identity")
}

// TestCountBypass_RequireAuthRefusesAnAnonymousCaller: the server's auth
// middleware under core identity is the bridge's Authenticate, which refuses a
// request core did not authenticate; HEAD's RequireAuth on the same empty
// store lets it through (its first-run bypass). The route-level 401 on a
// booted server does not show this on its own, because every protected route
// also has a permission gate that refuses an anonymous caller.
func TestCountBypass_RequireAuthRefusesAnAnonymousCaller(t *testing.T) {
	w := newSiteWorld(t, false, true)
	serve := func(s *Server, bound bool) (aborted bool, status int) {
		c := ginOf(w.ctxOf(bound, nil, nil, nil))
		s.requireAuth()(c)
		return c.IsAborted(), c.Writer.Status()
	}
	aborted, _ := serve(w.head, false)
	require.False(t, aborted, "precondition: HEAD's RequireAuth lets an anonymous caller through on an empty store")
	aborted, status := serve(w.core, true)
	assert.True(t, aborted, "an anonymous caller passed the auth middleware under core identity")
	assert.Equal(t, http.StatusUnauthorized, status)
}
