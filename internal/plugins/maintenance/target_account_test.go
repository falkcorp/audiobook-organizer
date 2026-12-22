// file: internal/plugins/maintenance/target_account_test.go
// guid: 1661033f-cc36-4317-8d4f-fb83f8cbf919

package maintenance

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// The accounts of a migrated install live in core, and books' own user rows are
// gone. The two listening-state imports must find their target there, and only a
// person who can sign in may be one.
func TestImportFixers_TargetAccountIsCores(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	stale, err := st.CreateUser("stale", "stale@example.invalid", "argon2id", "x", []string{"user"}, "active")
	require.NoError(t, err)
	var directoryErr error
	st.SetUserDirectory(func() ([]database.User, error) {
		return []database.User{
			{ID: "_system", Username: "_system", Status: "system"},
			{ID: "core-listener", Username: "listener", Status: "active"},
			{ID: "core-disabled", Username: "gone", Status: "disabled"},
		}, directoryErr
	})
	users := NewUserReadStateStore(st)
	ml := newMasterListImportFixer(&Plugin{deps: fakeDeps{store: st}})

	parse := map[string]func(user string) error{
		"audible read status": func(user string) error {
			raw, _ := json.Marshal(map[string]any{"target_user_id": user, "export": map[string]any{"items": []map[string]any{{"asin": "B000000001"}}}})
			_, err := parseARSParams(raw, users)
			return err
		},
		"master list": func(user string) error {
			raw, _ := json.Marshal(map[string]any{"target_user_id": user, "list_id": "list-1"})
			_, err := parseMLParams(raw, users)
			return err
		},
	}
	for name, check := range parse {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, check("core-listener"), "an active account core holds")
			for why, id := range map[string]string{
				"unknown": "nobody", "the system account": "_system", "disabled": "core-disabled",
				"only a retired books row": stale.ID,
			} {
				require.ErrorContains(t, check(id), "is not an active user", why)
			}
		})
	}
	t.Run("master list re-check before the write", func(t *testing.T) {
		deps := fakeDeps{store: st}
		require.NoError(t, ml.recheckUserVia(deps, "core-listener"))
		for _, id := range []string{"nobody", "_system", "core-disabled", stale.ID} {
			require.ErrorIs(t, ml.recheckUserVia(deps, id), repairs.ErrChangedSincePlan, id)
		}
	})
	t.Run("an unreadable account list is an error, not a missing user", func(t *testing.T) {
		directoryErr = errors.New("core store is down")
		for name, check := range parse {
			require.ErrorIs(t, check("core-listener"), directoryErr, name)
		}
		err := ml.recheckUserVia(fakeDeps{store: st}, "core-listener")
		require.ErrorIs(t, err, directoryErr)
		require.NotErrorIs(t, err, repairs.ErrChangedSincePlan)
	})
}
