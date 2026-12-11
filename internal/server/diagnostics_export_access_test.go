// file: internal/server/diagnostics_export_access_test.go
// version: 1.3.2
// guid: 6a2f8c15-9d43-4e70-b1a8-3c5d7e0f92b4
// last-edited: 2026-12-06

package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// TestRepairsList_LastRunErrorIsReadThroughTheTextRule pins the Repairs
// handler's WithOpAccess wiring: GET /repairs serves a fixer's last run with its
// error text, which a Repairs run can fill with a user's id. An admin
// (users.manage) reads it, and a caller who may use the fixer but not read users'
// data gets the withheld notice. Dropping the wiring would withhold it from the
// admin too, which this test also catches.
// Not parallel: it swaps the process-wide config.
func TestRepairsList_LastRunErrorIsReadThroughTheTextRule(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	store, ok := f.srv.storeForWiring().(*database.PebbleStore)
	require.True(t, ok)
	now := time.Now().UTC()
	msg := "merge failed: user_id=" + secondaryUserID + " could not be moved"
	require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
		ID: "op-last-apply-hush", DefID: repairs.ApplyOpID, Plugin: "repairs", Status: "failed",
		Params: `{"fixer_id":"` + f.defaultFixerID + `"}`, ErrorMessage: &msg, QueuedAt: now, CompletedAt: &now,
	}))
	// The key the lane records a fixer's newest apply under (lastApplyKey).
	require.NoError(t, store.SetSetting("repairs_last_apply_op:"+f.defaultFixerID, "op-last-apply-hush", "string", false))

	lastApplyError := func(token string) string {
		var page struct {
			Fixers []struct {
				ID        string `json:"id"`
				Permitted bool   `json:"permitted"`
				LastApply *struct {
					Error string `json:"error"`
				} `json:"last_apply"`
			} `json:"fixers"`
		}
		w := getAs(f.srv, token, "/api/v1/repairs")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &env), w.Body.String())
		raw := env.Data
		if len(raw) == 0 {
			raw = w.Body.Bytes()
		}
		require.NoError(t, json.Unmarshal(raw, &page), w.Body.String())
		for _, fx := range page.Fixers {
			if fx.ID == f.defaultFixerID {
				require.True(t, fx.Permitted, "the caller may use the fixer")
				require.NotNil(t, fx.LastApply, "its last apply is listed")
				return fx.LastApply.Error
			}
		}
		t.Fatalf("fixer %s not listed: %s", f.defaultFixerID, w.Body.String())
		return ""
	}

	assert.Contains(t, lastApplyError(f.admin), secondaryUserID, "users.manage reads the error whole")
	got := lastApplyError(f.editor)
	assert.NotContains(t, got, secondaryUserID, "an editor may use the fixer, not read users' data")
	assert.Contains(t, got, activity.WithheldUserText)
}

// TestDiagnosticsSections_AScopedKeyNarrowsTheBundle: a bundle is narrowed to
// the run's viewer, which core resolves as the account's current roles capped
// by the start request's snapshot (an API key's scopes). A key scoped to
// settings.manage of the admin's own account does not reach users.manage or a
// fixer that needs more than settings.manage through its account.
// Not parallel: it swaps the process-wide config.
func TestDiagnosticsSections_AScopedKeyNarrowsTheBundle(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	admin, err := f.srv.storeForWiring().GetUserByUsername("admin")
	require.NoError(t, err)
	require.NotNil(t, admin)

	opsJSON, _ := exportFiles(t, f, admin.ID)
	assert.Contains(t, opsJSON, opDefaultApply, "the admin's own session reads every Repairs run")

	opsJSON, _ = exportFiles(t, f, admin.ID, auth.PermSettingsManage)
	assert.NotContains(t, opsJSON, opDefaultApply, "a Repairs run of a fixer the key's scope does not cover is left out")
	assert.Contains(t, opsJSON, opScopedPlan, "one whose fixer needs only settings.manage stays")
}

// TestOperationRow_KeepsAnEmptyActorPermissionSetApartFromNone: the stored op
// row tells a recorded empty set (a request that held nothing) from a row that
// recorded none (written before 2026-10-26), through the store round trip.
func TestOperationRow_KeepsAnEmptyActorPermissionSetApartFromNone(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	store := f.srv.storeForWiring()
	actor := "01JBRUCEWAYNE00000000000A"

	emptyID := seedExportOpWithPerms(t, store, "op-export-empty-set", &actor, []string{})
	row, err := store.GetOperationV2(emptyID)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.NotNil(t, row.ActorPermissions, "a recorded empty set reads back as an empty set, not as none")
	assert.Empty(t, row.ActorPermissions)

	noneID := seedExportOpWithPerms(t, store, "op-export-no-set", &actor, nil)
	row, err = store.GetOperationV2(noneID)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Nil(t, row.ActorPermissions, "a row that recorded no set reads back as none")
}

func seedExportOpWithPerms(t *testing.T, store database.Store, id string, actor *string, perms []string) string {
	t.Helper()
	require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
		ID: id, DefID: "diagnostics.export", Plugin: "diagnostics", Status: "running",
		Params: `{"category":"general"}`, ActorUserID: actor, ActorPermissions: perms, QueuedAt: time.Now().UTC(),
	}))
	return id
}
