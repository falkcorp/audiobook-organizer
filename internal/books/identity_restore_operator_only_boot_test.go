// file: internal/books/identity_restore_operator_only_boot_test.go
// version: 0.1.0
// guid: 0a7f6c1e-5b0d-4b48-9a56-0d6a7c4ea5b3
// last-edited: 2026-11-29

package books

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	corebackup "github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage/restorejournal"

	"github.com/falkcorp/audiobook-organizer/internal/backup"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
)

// Restoring a backup through the API on the sign-in build, through the real
// HTTP stack: refused to every caller while no owner is set (the operator
// restores on the server), and the existing owner-only rule once one is. The
// owner is read per request from the Access extension, so the world with an
// owner set is the one that proves the handler is not refused for want of
// reading it.
//
// Since the backup flip (F8-04a) the route is core's, POST
// /api/core/v1/backups/{id}/restore (core/internal/backuphttp), mounted with
// the kernel's owner reader (Deps.OwnerSet). Every cell restores an archive
// that exists, taken from the world's own store the way HEAD took a backup (a
// legacy-abo/0 archive, so a foreign restore), without asking for the restart
// (restart: false; the real one exits the process with 75): a restore the gate
// failed to stop would stage in the swap slot. The slot is therefore evidence
// of the gate, where a refusal for an archive that is not there would hold
// with or without it.

// restoreScene is a boot with a restorable archive in its backup directory.
type restoreScene struct {
	*opWorld
	archiveID string
}

func bootRestoreScene(t *testing.T, ownerSet bool) *restoreScene {
	t.Helper()
	w := bootWorld(t, ownerSet, true, func(m module.Module) module.Module { return m })
	c := config.Snapshot()
	dir := backup.ResolveDir(c.BackupDir, c.DatabasePath)
	info, err := legacybackup.CreateBackupWithCheckpoint(w.r.store, c.DatabasePath, "pebble", legacybackup.BackupConfig{BackupDir: dir, MaxBackups: 5})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, info.Filename))
	require.NoError(t, err, "the archive is not in the backup directory the handler reads")
	_, err = os.Stat(filepath.Join(dir, info.Filename+".sha256"))
	require.NoError(t, err, "the archive has no checksum sidecar, so verify=true could not restore it")
	return &restoreScene{opWorld: w, archiveID: string(corebackup.LegacyArchiveID(info.Filename, info.Checksum))}
}

func (s *restoreScene) restore(t *testing.T, as func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return opReq(t, s.r, http.MethodPost, "/api/core/v1/backups/"+url.PathEscape(s.archiveID)+"/restore",
		map[string]any{"foreign": true, "restart": false}, as)
}

// requireNothingStaged: no restore is in the swap slot.
func (s *restoreScene) requireNothingStaged(t *testing.T, what string) {
	t.Helper()
	slot, err := restorejournal.ReadSlot(vfs.Default, stateDirOf(t))
	require.NoError(t, err)
	require.False(t, slot.Busy(), "%s: a refused restore left a staged restore: %+v", what, slot)
}

// requireStaged: the restore was accepted, is in the swap slot, and the answer
// says the restart applies it.
func (s *restoreScene) requireStaged(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusAccepted, rec.Code, "%s: %s", what, rec.Body.String())
	require.NotContains(t, rec.Body.String(), operatorOnly, what)
	require.Contains(t, rec.Body.String(), `"restart_required":true`, what)
	slot, err := restorejournal.ReadSlot(vfs.Default, stateDirOf(t))
	require.NoError(t, err)
	require.True(t, slot.Busy(), "%s: the accepted restore is not in the swap slot", what)
}

// TestRestoreOperatorOnlyBoot_NoOwnerEveryCallerIsRefused: every kind of admin
// who can sign in (password, Access-verified, an unverified match of the owner
// address) and an API key.
func TestRestoreOperatorOnlyBoot_NoOwnerEveryCallerIsRefused(t *testing.T) {
	s := bootRestoreScene(t, false)
	for name, as := range map[string]func(*http.Request){
		"password session admin": s.session,
		"Access-verified admin":  s.accessAdmin,
		"admin who set the owner's address themselves (unverified)": s.unverifiedMatch,
	} {
		rec := s.restore(t, as)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, rec.Body.String())
		require.Contains(t, rec.Body.String(), operatorOnly, "%s: %s", name, rec.Body.String())
		require.Contains(t, rec.Body.String(), "restore-offline", "%s: the refusal does not say where to restore", name)
		s.requireNothingStaged(t, name)
	}
	// An API key is refused by the interactive guard, before the handler: this
	// cell holds either way and is not evidence of the gate.
	rec := s.restore(t, s.apiKey)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "interactive_required")
	s.requireNothingStaged(t, "api key")
}

// TestRestoreOperatorOnlyBoot_CoreArchiveRoutesAreTheOnlyPath: core's backup
// routes (import, restore and revert of an archive) are mounted by this build
// with the kernel's owner reader, so the cells above drive them, and HEAD's gin
// restore is gone, so no second path to the same operation exists.
func TestRestoreOperatorOnlyBoot_CoreArchiveRoutesAreTheOnlyPath(t *testing.T) {
	w := bootUnownedWorld(t)
	var core []string
	for ri := range w.r.app.Routes() {
		if strings.HasPrefix(ri.Pattern, "/api/v1/backup") {
			t.Errorf("%s %s is registered: HEAD's backup routes are core's since F8-04a", ri.Method, ri.Pattern)
		}
		if strings.HasPrefix(ri.Pattern, "/api/core/v1/backups") {
			core = append(core, ri.Method+" "+ri.Pattern)
		}
	}
	for _, want := range []string{"POST /api/core/v1/backups/{id}/restore", "POST /api/core/v1/backups/import", "GET /api/core/v1/backups"} {
		require.Contains(t, core, want, "core's backup routes are not mounted")
	}
}

// TestRestoreOperatorOnlyBoot_OwnerSetKeepsTheOwnerOnlyRule: with an owner, the
// operator-only refusal is gone: a non-owner admin is told owner_required, the
// owner's restore is staged and asks for the restart.
func TestRestoreOperatorOnlyBoot_OwnerSetKeepsTheOwnerOnlyRule(t *testing.T) {
	s := bootRestoreScene(t, true)
	rec := s.restore(t, s.session)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "owner_required")
	require.NotContains(t, rec.Body.String(), operatorOnly)
	s.requireNothingStaged(t, "non-owner admin")

	s.requireStaged(t, "the owner", s.restore(t, s.owner))
}

// There is no boot cell for an owner that appears after boot in a world that
// had none: owner_email is owner-only, so with no owner the settings routes
// refuse it (the operator layers are the only way to set it), and config.Mutate,
// which writes through the same core store, left the gate on when a cell tried
// it. The operator layers (environment, file, flag) are read at boot. The lift
// is covered where the reader can be driven: TestOperatorOnly_AnOwnerLiftsItAtCallTime
// (core's routes) and TestRestoreBackup_AnOwnerSetAfterTheBootLiftsIt (the legacy
// handler); the cell below drives the same per-request read through the real
// Access extension, in the other direction.

// TestRestoreOperatorOnlyBoot_AnOwnerClearedRearmsIt: the other direction. With an
// owner the owner's restore is staged; the owner then clears owner_email through
// HEAD's settings route (which core's owner rule allows the owner, #5122), and
// the next restore, from the former owner and from an admin alike, is refused as
// operator-only and stages nothing more.
func TestRestoreOperatorOnlyBoot_AnOwnerClearedRearmsIt(t *testing.T) {
	s := bootRestoreScene(t, true)
	s.requireStaged(t, "the owner while an owner is set", s.restore(t, s.owner))

	rec := s.legacyPut(t, s.owner, map[string]any{"owner_email": ""})
	require.Equal(t, http.StatusOK, rec.Code, "the owner clears owner_email: %s", rec.Body.String())
	require.False(t, ownerRequiredNow(), "owner_email is still set after the owner cleared it")

	for name, as := range map[string]func(*http.Request){
		"the former owner": s.owner,
		"a session admin":  s.session,
	} {
		rec := s.restore(t, as)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, rec.Body.String())
		require.Contains(t, rec.Body.String(), operatorOnly, "%s after the owner was cleared: %s", name, rec.Body.String())
	}
}
