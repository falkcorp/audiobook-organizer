// file: internal/books/offline_identity_agree_test.go
// version: 0.1.0
// guid: 5d0f2c7e-3a41-4b8e-9c16-7e2a4f8d1b63
// last-edited: 2026-11-28

package books

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOfflineOptions_DeclaresTheIdentityBootServeDeclares: serve and every
// offline command decide the identity declaration from the same place
// (declareIdentity under identityOn), so the two cannot disagree again. F4-08:
// OfflineOptions never set IdentityBoot, and on a flipped store users
// reset-password and storage journal-queue refused with ErrIdentityNotDeclared,
// the operator's way back in for a last admin a restore restricted.
//
// It compares the two option sets field by field for what the declaration owns,
// and checks the other side of the design: nothing only serve reads is built
// for a process that opens a store and exits.
func TestOfflineOptions_DeclaresTheIdentityBootServeDeclares(t *testing.T) {
	_, serve, _ := composedOptions(t, false, "", nil, nil)
	off, err := OfflineOptions(BootInputs{}, false)
	require.NoError(t, err)

	require.True(t, identityOn(), "the flip is on; this test is about the on side")
	require.True(t, serve.IdentityBoot, "serve does not declare the identity boot")
	require.Equal(t, serve.IdentityBoot, off.IdentityBoot,
		"serve and the offline commands disagree on the identity declaration: users reset-password and storage journal-queue would refuse as not declared")

	// The one config pin the declaration carries is the same value at the same layer.
	require.Equal(t, serve.ConfigFlags[cookieNameKey], off.ConfigFlags[cookieNameKey],
		"the offline commands read core.auth.session.cookie_name differently from serve")
	require.Equal(t, sessionCookieName, off.ConfigFlags[cookieNameKey])

	// What only the serve boot reads is not built offline: stage 13's atoms, the
	// Access extension and its resolver, and the bootstrap/OIDC/invite options.
	require.Nil(t, off.ResolveAtom, "the offline options build serve's atom table")
	require.Nil(t, off.AccountResolver, "the offline options build serve's account resolver")
	require.Empty(t, off.Authenticators, "the offline options build serve's Access extension")
	require.Zero(t, off.Auth, "the offline options carry serve's auth options")
	require.NotZero(t, serve.Auth, "serve's auth options are empty; the offline comparison above proves nothing")
}
