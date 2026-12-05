// file: internal/books/identity_restore_operator_only_boot_test.go
// version: 0.1.0
// guid: 0a7f6c1e-5b0d-4b48-9a56-0d6a7c4ea5b3
// last-edited: 2026-11-29

package books

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage/restorejournal"

	"github.com/falkcorp/audiobook-organizer/internal/backup"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// Restoring a backup through the API on the sign-in build, through the real
// HTTP stack: refused to every caller while no owner is set (the operator
// restores on the server), and the existing owner-only rule once one is. The
// owner is read per request from the Access extension, so the world with an
// owner set is the one that proves the handler is not refused for want of
// reading it.
//
// Every cell restores an archive that exists, taken from the world's own store
// the way a backup is taken, with the kernel's restart request counted instead
// of served: a restore the gate failed to stop would stage in the swap slot and
// ask for the restart (the real one exits the process with 75). The slot and
// the count are therefore evidence of the gate, where a refusal for an archive
// that is not there would hold with or without it.

const opRestorePath = "/api/v1/backup/restore"

// restartCounted wraps the books module so the kernel's restart request, which
// POST /backup/restore makes after it stages, is counted and not served: the
// stager Attach builds reads m.requestRestart, which Register sets from the
// Registrar, so the override runs after it.
type restartCounted struct {
	module.Module
	n *atomic.Int32
}

func (w restartCounted) Register(r *module.Registrar) error {
	if err := w.Module.Register(r); err != nil {
		return err
	}
	m, ok := w.Module.(*booksModule)
	if !ok {
		panic("restartCounted wraps something that is not the books module")
	}
	m.requestRestart = func(string) { w.n.Add(1) }
	return nil
}

// restoreScene is a boot with a restorable archive in its backup directory and a
// count of the restarts the restore asked for.
type restoreScene struct {
	*opWorld
	file     string
	restarts *atomic.Int32
}

func bootRestoreScene(t *testing.T, ownerSet bool) *restoreScene {
	t.Helper()
	n := new(atomic.Int32)
	w := bootWorld(t, ownerSet, true, func(m module.Module) module.Module { return restartCounted{Module: m, n: n} })
	c := config.Snapshot()
	dir := backup.ResolveDir(c.BackupDir, c.DatabasePath)
	info, err := backup.CreateBackupWithCheckpoint(w.r.store, c.DatabasePath, "pebble", backup.BackupConfig{BackupDir: dir, MaxBackups: 5})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, info.Filename))
	require.NoError(t, err, "the archive is not in the backup directory the handler reads")
	_, err = os.Stat(filepath.Join(dir, info.Filename+".sha256"))
	require.NoError(t, err, "the archive has no checksum sidecar, so verify=true could not restore it")
	return &restoreScene{opWorld: w, file: info.Filename, restarts: n}
}

func (s *restoreScene) restore(t *testing.T, as func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	return opReq(t, s.r, http.MethodPost, opRestorePath, map[string]any{"backup_filename": s.file, "verify": true}, as)
}

// requireNothingStaged: no restore is in the swap slot and none asked for the
// restart.
func (s *restoreScene) requireNothingStaged(t *testing.T, what string) {
	t.Helper()
	slot, err := restorejournal.ReadSlot(vfs.Default, stateDirOf(t))
	require.NoError(t, err)
	require.False(t, slot.Busy(), "%s: a refused restore left a staged restore: %+v", what, slot)
	require.Zero(t, s.restarts.Load(), "%s: a refused restore asked for the restart", what)
}

// requireStaged: the restore was accepted, is in the swap slot, and asked for
// the restart once.
func (s *restoreScene) requireStaged(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusAccepted, rec.Code, "%s: %s", what, rec.Body.String())
	require.NotContains(t, rec.Body.String(), operatorOnly, what)
	slot, err := restorejournal.ReadSlot(vfs.Default, stateDirOf(t))
	require.NoError(t, err)
	require.True(t, slot.Busy(), "%s: the accepted restore is not in the swap slot", what)
	require.EqualValues(t, 1, s.restarts.Load(), "%s: the accepted restore did not ask for the restart", what)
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

// TestRestoreOperatorOnlyBoot_CoreArchiveRoutesAreNotMounted: core's own
// backup routes (import, restore and revert of an archive) are not registered by
// this build, so no second path to the same operation exists. A route that is
// mounted later must carry the same refusal: core/internal/backuphttp refuses
// an apply unless Deps.OwnerSet reports an owner (or the mount opts out), and
// the core archtest TestArchtest_BackuphttpRegisterCallers fails a mount that
// decides neither. This cell fails when one appears, until the mount passes the
// kernel's owner reader and the cell is updated to drive the route.
func TestRestoreOperatorOnlyBoot_CoreArchiveRoutesAreNotMounted(t *testing.T) {
	w := bootUnownedWorld(t)
	for ri := range w.r.app.Routes() {
		if strings.HasPrefix(ri.Pattern, "/api/core/v1/backups") || strings.HasPrefix(ri.Pattern, "/api/core/v1/restore") {
			t.Errorf("%s %s is registered: mount core/internal/backuphttp with Deps.OwnerSet (the kernel's owner reader), then update this cell", ri.Method, ri.Pattern)
		}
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
		require.EqualValues(t, 1, s.restarts.Load(), "%s: a refused restore asked for the restart", name)
	}
}
