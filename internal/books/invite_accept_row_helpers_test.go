// file: internal/books/invite_accept_row_helpers_test.go
// guid: b17e4d09-3a62-4c85-9f10-d8e2a5c76b31

package books

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
)

// Helpers of the accepted-invite row cells (F4-08 B10x2). Every name starts with
// ac so a sibling step's helpers in this package cannot collide with them.

const (
	acKate = "kate.kane@example.test" // an account that holds this address unverified
	acLuke = "luke.fox@example.test"
	acWill = "will.magnus@example.test"
)

// gpFreshBoot is one boot of a fresh install with sign-in required, Cloudflare
// faked by cf and the guest-policy settings in place: the operator names owner
// and env adds to the environment. Past the R3 floor a fresh install is the only
// store a boot test can start from, so the people come from core's own routes:
// the bootstrap administrator invites bruce.wayne (an admin, the session every
// cell acts as) with a plain invite, so his address is held unverified.
func gpFreshBoot(t *testing.T, cf *gpCF, owner string, env ...string) *gpEnv {
	t.Helper()
	cfWrap := gpCFWrap(t, cf)
	fx := newIdentityFixture(t)
	tap := &gpTap{}
	r := runComposedIn(t, fx.stateDir, func(cfg *config.Config) {
		cfg.DatabasePath = fx.dbPath
		libroot.SetForTest(t, fx.dbDir)
		cfg.EnableAuth = true
	}, nil, func(o *app.Options) {
		o.StorageFS = storage.FS{}
		o.StateDir = fx.stateDir
		// The Cloudflare settings and the owner's address are operator settings of
		// core's layered config, whose environment layer is the App's Env (not the
		// test process's).
		o.Env = append([]string{
			storagePathEnv + "=" + fx.dbPath,
			"ABO_BOOKS_CFGUESTS_ACCOUNT_ID=" + gpCFAccount,
			"ABO_BOOKS_CFGUESTS_GUESTS_POLICY_ID=" + gpCFPolicy,
			"ABO_BOOKS_CFGUESTS_POLICY_API_TOKEN=" + gpCFToken,
			"ABO_BOOKS_IDENTITY_OWNER_EMAIL=" + owner,
			// The fixture's people come through core's routes from one client
			// address, far past a bucket's burst.
			"ABO_CORE_HTTP_RATE_LIMIT_ENABLED=false",
		}, env...)
		require.NoError(t, os.WriteFile(database.EncryptionKeyPath(fx.stateDir), fx.key, 0o600))
	}, nil, cfWrap, func(m module.Module) module.Module { return gpTapModule{Module: m, tap: tap} })
	require.Eventually(t, func() bool {
		ready, err := shapedReady(r.composed)
		require.NoError(t, err)
		return ready
	}, 2*time.Minute, 50*time.Millisecond, "/health never reported ready")
	_, boot := bootstrapIn(t, r, fx.stateDir)
	ids := map[string]string{gpAdminName: createCoreUser(t, r, boot, gpAdminName, gpAdminMail, "admin", gpPass)}
	return &gpEnv{runningApp: r, cf: cf, tap: tap, ids: ids, admin: idLogin(t, r.app.Handler(), gpAdminName, gpPass)}
}

// mailedGuest is a guest who accepted an invitation an admin mailed: the address
// is bound verified and the accept-time sync reports status. It returns the
// guest's id, also kept in e.ids.
func (e *gpEnv) mailedGuest(t *testing.T, username, email, status string) string {
	t.Helper()
	id, tok := e.invite(t, e.admin, username, email)
	e.markDelivered(t, id)
	e.accept(t, tok)
	e.waitOutcome(t, id, status)
	e.ids[username] = gpUser(t, e, username)
	return e.ids[username]
}

// plainGuest is a guest who accepted an invitation that was not mailed: the
// address is stored unverified and the sync skips it.
func (e *gpEnv) plainGuest(t *testing.T, username, email string) string {
	t.Helper()
	id, tok := e.invite(t, e.admin, username, email)
	e.accept(t, tok)
	if email != "" {
		e.waitOutcome(t, id, database.InviteGuestPolicySkipped)
	}
	e.ids[username] = gpUser(t, e, username)
	return e.ids[username]
}

// acBoot is the accepted-invite cells' boot: bruce.wayne is the owner, and
// kate.kane holds acKate unverified (so a mailed invitation for that address
// displaces it).
func acBoot(t *testing.T) *gpEnv {
	t.Helper()
	e := gpFreshBoot(t, newGPCF(), gpAdminMail)
	e.plainGuest(t, "kate.kane", acKate)
	return e
}

// acRow is books' accepted-invite row for an invite id, nil when there is none, read
// as the bytes the store holds.
func acRow(t *testing.T, e *gpEnv, inviteID string) *database.InviteAccept {
	t.Helper()
	ps := database.AsPebbleStore(e.store)
	require.NotNil(t, ps, "no Pebble store behind the app")
	raw, err := ps.GetRaw("acceptedinvite:" + inviteID)
	require.NoError(t, err)
	if raw == nil {
		return nil
	}
	var a database.InviteAccept
	require.NoError(t, json.Unmarshal(raw, &a), string(raw))
	return &a
}

// acCoreUser is core's own record of an account, through the actor-checked admin read
// (the principal is test-built, as markDelivered's is).
func acCoreUser(t *testing.T, e *gpEnv, userID string) *coreauth.User {
	t.Helper()
	admin := e.tap.adminHandle()
	require.NotNil(t, admin, "core handed the module no AuthAdmin")
	u, err := admin.AdminUser(gpAdminCtx(context.Background(), e.ids[gpAdminName]), coreauth.UserID(userID))
	require.NoError(t, err)
	return u
}

// acAcceptedUserID is the id of the account an accept created, by username.
func acAcceptedUserID(t *testing.T, e *gpEnv, username string) string {
	t.Helper()
	return gpUser(t, e, username)
}
