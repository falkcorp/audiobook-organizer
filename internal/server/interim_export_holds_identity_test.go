// file: internal/server/interim_export_holds_identity_test.go
// version: 0.1.0
// guid: 3b7e9c52-6a14-4d8f-b0e3-92c5a1f7d468
// last-edited: 2026-11-28

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
)

// exportHolds resolves the live set by identity mode. Under core identity the
// account is core's (books' user rows are drained by M3, and drainedWorld's
// store holds none), so the books resolver would narrow every export to nothing
// and the run would finish "successfully" with an empty bundle. These cells run
// the export's authority over drainedWorld's core accounts.

// (a) An active actor gets the live core-role atoms intersected with the
// snapshot: never the books rows (there are none), and never more than either
// side holds.
func TestExportHolds_CoreIdentityActiveActorGetsLiveRolesCappedBySnapshot(t *testing.T) {
	w := drainedWorld(t)
	atoms := testInterimAtoms()
	all := scopesOf(atoms)
	held := func(actorID string, snapshot []string) func(auth.Permission) bool {
		t.Helper()
		h, err := w.core.exportHolds(context.Background(), "run-gotham", tasks.Actor{UserID: actorID, AuthMethod: "session"}, snapshot, atoms)
		require.NoError(t, err)
		return h
	}

	admin := held(gordonID, all)
	assert.True(t, admin(auth.PermUsersManage), "an admin's export lost users.manage: the live set was read from books' drained rows")
	assert.True(t, admin(auth.PermLibraryView), "an admin's export lost library.view")
	assert.False(t, admin(auth.PermSettingsManage), "the snapshot holds settings.manage but the account's roles do not")

	viewer := held(robinID, all)
	assert.True(t, viewer(auth.PermLibraryView))
	assert.False(t, viewer(auth.PermUsersManage), "a viewer's export held users.manage")

	narrow := held(gordonID, scopesOf(atoms, "core:users.manage"))
	assert.False(t, narrow(auth.PermUsersManage), "the export held more than the start request's snapshot")
	assert.True(t, narrow(auth.PermLibraryView))

	// The stamped method is the person's own session or it is not: an
	// interactive-only atom needs the former. (No table row is interactive-only
	// here, so this pins that the live set is still read for a token run.)
	token, err := w.core.exportHolds(context.Background(), "run-gotham", tasks.Actor{UserID: gordonID, AuthMethod: "token"}, all, atoms)
	require.NoError(t, err)
	assert.True(t, token(auth.PermUsersManage))
}

// (b) An actor core does not hold as active, or does not hold at all, fails the
// run with its reason; it is never an empty-holds success. Through the export
// itself as well, which must hand the error back unchanged.
func TestExportHolds_CoreIdentityActorNotStandingFailsTheRun(t *testing.T) {
	w := drainedWorld(t)
	atoms := testInterimAtoms()
	all := scopesOf(atoms)
	for name, id := range map[string]string{
		"disabled": selinaID,
		"pending":  barbaraID,
		"missing":  "01JGHOST00000000000000000D",
	} {
		h, err := w.core.exportHolds(context.Background(), "run-gotham", tasks.Actor{UserID: id, AuthMethod: "session"}, all, atoms)
		assert.ErrorIsf(t, err, errExportActorNotStanding, "%s actor: the run was not failed with its reason", name)
		assert.Nilf(t, h, "%s actor: a permission check came back with the refusal", name)

		rc := newInterimRC(t, diagnostics.ExportKind, tasks.ModeLive, tasks.Actor{UserID: id, AuthMethod: "session"}, "run-gotham")
		_, err = NewInterimBackends(func() *Server { return w.core }, testInterimAtoms).Export.Export(rc,
			viaJSON(t, diagnostics.ExportParams{ActorID: id, Perms: all}))
		assert.ErrorIsf(t, err, errExportActorNotStanding, "%s actor: the export finished or failed for another reason", name)
	}

	// No actor id at all (a row queued with no account) is its own reason.
	h, err := w.core.exportHolds(context.Background(), "run-gotham", tasks.Actor{AuthMethod: "session"}, all, atoms)
	assert.ErrorIs(t, err, errNoExportActor)
	assert.Nil(t, h)
}

// (c) A failed read of core's accounts is returned as it is: not "holds
// nothing", and not "does not stand".
func TestExportHolds_CoreIdentityReadFailureIsReturned(t *testing.T) {
	w := drainedWorld(t)
	atoms := testInterimAtoms()
	h, err := w.core.exportHolds(context.Background(), "run-gotham", tasks.Actor{UserID: ivyID, AuthMethod: "session"}, scopesOf(atoms), atoms)
	require.Error(t, err, "a failed read of the actor's account did not fail the run")
	assert.ErrorIs(t, err, errCoreRead)
	assert.NotErrorIs(t, err, errExportActorNotStanding)
	assert.Contains(t, err.Error(), "run-gotham", "the failure does not name the run")
	assert.Nil(t, h)
}

// Under core identity an export is built for an account, as opActorHolds
// requires: a run stamped auth_disabled, or with no actor, is errNoExportActor,
// never the snapshot alone. Gordon stands and Selina does not, so the cells tell
// "refused for the stamp" from "refused for the account". Off core identity the
// stamped-method branch is unchanged (TestExportHolds_AuthOffIsKeyedOnTheStampedMethod).
func TestExportHolds_CoreIdentityAuthOffRunHasNoAccountToBuildFor(t *testing.T) {
	w := drainedWorld(t)
	atoms := testInterimAtoms()
	all := scopesOf(atoms)
	for name, id := range map[string]string{"standing": gordonID, "disabled": selinaID, "none": ""} {
		h, err := w.core.exportHolds(context.Background(), "run-gotham", tasks.Actor{UserID: id, AuthMethod: "auth_disabled"}, all, atoms)
		assert.ErrorIsf(t, err, errNoExportActor, "%s actor: an auth-off run under core identity was not refused for having no account", name)
		assert.NotErrorIsf(t, err, errExportActorNotStanding, "%s actor: refused for the account's standing, not the stamp", name)
		assert.Nilf(t, h, "%s actor: a permission check came back with the refusal", name)
	}

	// Through the export: with a named actor the run reaches exportHolds and is
	// refused there.
	rc := newInterimRC(t, diagnostics.ExportKind, tasks.ModeLive, tasks.Actor{UserID: gordonID, AuthMethod: "auth_disabled"}, "run-gotham")
	_, err := NewInterimBackends(func() *Server { return w.core }, testInterimAtoms).Export.Export(rc,
		viaJSON(t, diagnostics.ExportParams{ActorID: gordonID, Perms: all}))
	assert.ErrorIs(t, err, errNoExportActor, "an auth-off export under core identity was built")

	// With no actor at all the export is refused one step earlier, by the
	// actor-mismatch check every run passes (exportBundle), not by exportHolds.
	rc = newInterimRC(t, diagnostics.ExportKind, tasks.ModeLive, tasks.Actor{AuthMethod: "auth_disabled"}, "run-gotham")
	_, err = NewInterimBackends(func() *Server { return w.core }, testInterimAtoms).Export.Export(rc,
		viaJSON(t, diagnostics.ExportParams{Perms: all}))
	assert.ErrorIs(t, err, diagnostics.ErrActorMismatch)
}

// (d) Off core identity the live set is still books' roles: the same call on a
// server with no identity reads the books account, and does not reach core's
// resolver (which would refuse such a server with errNoCoreUserView).
func TestExportHolds_BooksIdentityReadsBooksRoles(t *testing.T) {
	w := newSiteWorld(t, true, true, string(auth.PermLibraryView), string(auth.PermUsersManage))
	_, _, err := auth.SeedRoles(w.store)
	require.NoError(t, err)
	atoms := testInterimAtoms()
	h, err := w.head.exportHolds(context.Background(), "run-gotham", tasks.Actor{UserID: w.bruce.ID, AuthMethod: "session"}, scopesOf(atoms), atoms)
	require.NoError(t, err)
	assert.True(t, h(auth.PermLibraryView), "a books viewer lost library.view")
	assert.False(t, h(auth.PermUsersManage), "a books viewer held users.manage")
}
