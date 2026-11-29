// file: internal/books/identity_restore_operator_only_boot_test.go
// version: 0.1.0
// guid: 0a7f6c1e-5b0d-4b48-9a56-0d6a7c4ea5b3
// last-edited: 2026-11-29

package books

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// Restoring a backup through the API on the sign-in build, through the real
// HTTP stack: refused to every caller while no owner is set (the operator
// restores on the server), and the existing owner-only rule once one is. The
// owner is read per request from the Access extension, so the world with an
// owner set is the one that proves the handler is not refused for want of
// reading it.

const (
	opRestorePath = "/api/v1/backup/restore"
	opRestoreBody = `{"backup_filename":"gotham.tar.gz","verify":true}`
)

func restoreAs(t *testing.T, w *opWorld, as func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return opReq(t, w.r, http.MethodPost, opRestorePath, map[string]any{"backup_filename": "gotham.tar.gz", "verify": true}, as)
}

// TestRestoreOperatorOnlyBoot_NoOwnerEveryCallerIsRefused: every kind of admin
// who can sign in (password, Access-verified, an unverified match of the owner
// address) and an API key.
func TestRestoreOperatorOnlyBoot_NoOwnerEveryCallerIsRefused(t *testing.T) {
	w := bootUnownedWorld(t)
	for name, as := range map[string]func(*http.Request){
		"password session admin": w.session,
		"Access-verified admin":  w.accessAdmin,
		"admin who set the owner's address themselves (unverified)": w.unverifiedMatch,
	} {
		rec := restoreAs(t, w, as)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, rec.Body.String())
		require.Contains(t, rec.Body.String(), operatorOnly, "%s: %s", name, rec.Body.String())
		require.Contains(t, rec.Body.String(), "restore-offline", "%s: the refusal does not say where to restore", name)
		slot, err := restorejournal.ReadSlot(vfs.Default, stateDirOf(t))
		require.NoError(t, err)
		require.False(t, slot.Busy(), "%s: a refused restore left a staged restore: %+v", name, slot)
	}
	// An API key is refused by the interactive guard, before the handler: this
	// cell holds either way and is not evidence of the gate.
	rec := restoreAs(t, w, w.apiKey)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "interactive_required")
}

// TestRestoreOperatorOnlyBoot_CoreArchiveRoutesAreNotMounted: core's own
// backup routes (import, restore and revert of an archive) are not registered by
// this build, so no second path to the same operation exists. A route that is
// mounted later must carry the same refusal (core/internal/backuphttp gates it
// with Deps.OperatorOnlyUntilOwnerSet and Deps.OwnerSet); this cell fails when
// one appears, until the mount passes both and the cell is updated.
func TestRestoreOperatorOnlyBoot_CoreArchiveRoutesAreNotMounted(t *testing.T) {
	w := bootUnownedWorld(t)
	for ri := range w.r.app.Routes() {
		if strings.HasPrefix(ri.Pattern, "/api/core/v1/backups") || strings.HasPrefix(ri.Pattern, "/api/core/v1/restore") {
			t.Errorf("%s %s is registered: mount core/internal/backuphttp with OperatorOnlyUntilOwnerSet and OwnerSet, then update this cell", ri.Method, ri.Pattern)
		}
	}
}

// TestRestoreOperatorOnlyBoot_OwnerSetKeepsTheOwnerOnlyRule: with an owner, the
// operator-only refusal is gone: a non-owner admin is told owner_required, the
// owner reaches the handler (past authorization and the operator-only gate).
func TestRestoreOperatorOnlyBoot_OwnerSetKeepsTheOwnerOnlyRule(t *testing.T) {
	w := bootOwnerWorld(t)
	rec := restoreAs(t, w, w.session)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "owner_required")
	require.NotContains(t, rec.Body.String(), operatorOnly)

	rec = restoreAs(t, w, w.owner)
	require.NotContains(t, rec.Body.String(), operatorOnly, "the owner was refused as operator-only: %d %s", rec.Code, rec.Body.String())
	require.NotEqual(t, http.StatusForbidden, rec.Code, "the owner did not reach the handler: %s", rec.Body.String())
	require.NotEqual(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
}
