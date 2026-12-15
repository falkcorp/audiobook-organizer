// file: internal/books/identity_user_directory_boot_test.go
// guid: 6f1d07a9-61f7-4781-bd07-a2c3f140e101

package books

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// The store's account list under core identity (F4-08 fix-forward, data-loss
// prevention). Core holds three users (and the bootstrap administrator) and one
// of them has listening progress in books' store; books' u: family holds none of
// them. The store every holder reads (the module's, the one the server, the
// merge service and the maintenance jobs are handed) must list core's accounts,
// and the "keep the book if anyone has state" probe must see the progress, or
// every merge and every hard-delete gate proceeds as if nobody had listened to
// anything.
func TestIdentityBoot_StoreUserListIsCoresDirectory(t *testing.T) {
	r, fx := bootFootprint(t)
	seed := seedFootprint(t, r, fx)
	st := r.mod.store.Load()
	require.NotNil(t, st)

	raw, err := st.GetRaw("u:" + seed.target)
	require.NoError(t, err)
	require.Nil(t, raw, "precondition: books' store holds no user row for a core account")

	for name, list := range map[string]func() ([]database.User, error){"ListUsers": st.ListUsers, "ListUsersStrict": st.ListUsersStrict} {
		users, err := list()
		require.NoError(t, err, name)
		ids := map[string]string{}
		for _, u := range users {
			ids[u.ID] = u.Status
		}
		for _, id := range []string{seed.admin, seed.viewer, seed.target} {
			require.Equal(t, "active", ids[id], "%s lists the account %s from core: %v", name, id, ids)
		}
	}

	has, err := merge.BookHasUserProgress(st, "book-gotham-1")
	require.NoError(t, err)
	require.True(t, has, "the user's progress is seen through core's directory")
	probe, err := merge.NewUserStateProbe(st)
	require.NoError(t, err)
	has, err = probe.Has("book-gotham-2")
	require.NoError(t, err)
	require.True(t, has, "the hard-delete probe keeps a book a core user has state on")
}
