// file: internal/books/live_restore_test.go
// guid: 2f8c5a17-6e3b-4d94-b1a0-7c9e4d28f53b

package books

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/backup"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	"github.com/falkcorp/mediacore/app"
	corebackup "github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// liveRestoreEnv carries the serving child's inputs (TestLiveRestoreStagesAndExits75).
const liveRestoreEnv = "BOOKS_TEST_LIVE_RESTORE"

// liveRestoreArgs is what the parent hands the serving child.
type liveRestoreArgs struct {
	Test, State, Path, Root, File, ArchiveID, Served string
}

// TestLiveRestoreStagesAndExits75 (05-backup §5B.3.4; 06 §6.5.2 "Restart
// request"; R1-25 Goal item 3; F8-04a), end to end over ABO on disk: a serving
// ABO answers core's POST /api/core/v1/backups/{id}/restore (restart: true)
// with 202 and restart_required, and the process then exits 75 on its own, with the store it served left in place
// and the restore staged in the one slot under this binary's ID, the live
// install ID and the archive's checksum; the HNSW clean-stop marker of the
// store being replaced is gone. The next boot applies the swap before the
// store opens: the restored store holds the archive's settings, the slot is
// empty and the journal records the swap, never a rejection.
//
// The exit is os.Exit from the kernel's restart path, so the serving half
// runs in a child test process.
func TestLiveRestoreStagesAndExits75(t *testing.T) {
	if raw := os.Getenv(liveRestoreEnv); raw != "" {
		var a liveRestoreArgs
		require.NoError(t, json.Unmarshal([]byte(raw), &a))
		if a.Test == t.Name() {
			liveRestoreChild(t, a)
			return
		}
	}
	h := newOfflineABO(t)
	info, err := legacybackup.CreateBackup(h.path, "pebble", legacybackup.BackupConfig{BackupDir: backup.ResolveDir("", h.path), MaxBackups: 5})
	require.NoError(t, err)
	elsewhere := filepath.Join(t.TempDir(), "arkham")
	h.setStoredRoot(elsewhere)
	require.Equal(t, elsewhere, h.storedRoot())
	require.NoError(t, os.MkdirAll(filepath.Dir(h.marker), 0o700))
	require.NoError(t, os.WriteFile(h.marker, nil, 0o600))

	archiveID := string(corebackup.LegacyArchiveID(info.Filename, info.Checksum))
	a := liveRestoreArgs{Test: t.Name(), State: h.state, Path: h.path, Root: elsewhere, File: info.Filename,
		ArchiveID: archiveID, Served: filepath.Join(t.TempDir(), "served")}
	raw, err := json.Marshal(a)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), liveRestoreEnv+"="+string(raw))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.True(t, errors.As(err, &exit), "the serving child did not exit with a status (err %v):\n%s", err, out)
	require.Equal(t, 75, exit.ExitCode(), "the serving child's exit status:\n%s", out)
	served, err := os.ReadFile(a.Served)
	require.NoError(t, err, "the child never answered the restore:\n%s", out)
	servedID, ok := strings.CutPrefix(string(served), "202 ")
	require.True(t, ok, "the restore's answer: %s\n%s", served, out)
	require.Equal(t, archiveID, servedID, "the restore staged another archive")

	st := h.slot()
	require.True(t, st.Busy(), "nothing staged after the restore's restart")
	require.ErrorIs(t, st.Err(), restorejournal.ErrSwapPending)
	assert.Contains(t, st.Err().Error(), restorejournal.TokenRestorePending)
	var in restorejournal.Intent
	b, err := os.ReadFile(restorejournal.PendingPath(h.state))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, &in))
	build, err := app.BinaryID(app.Options{Version: telemetry.Version()})
	require.NoError(t, err)
	id := in.ID
	assert.Equal(t, restorejournal.KindArchive, in.Kind)
	assert.Equal(t, archiveID, in.ArchiveID)
	assert.NotEmpty(t, in.Staging, "the intent names no staging directory (core's identity boot reads it)")
	assert.NotEmpty(t, in.ManifestSHA256, "the intent names no manifest hash (core's identity boot reads it)")
	assert.Equal(t, build, in.StagedByBuild)
	assert.NotEmpty(t, in.InstallID)
	assert.Nil(t, in.Evidence, "the online stager gathers no restore evidence: a record that carries none is read as owed")
	assert.Equal(t, []restorejournal.Target{{From: filepath.Join(restorejournal.StagingDir(h.path, id), "db"), To: h.path}}, in.Targets)
	assert.False(t, exists(h.marker), "the HNSW clean-stop marker of the replaced store survived the stage")
	// The offline open refuses while the restore is staged.
	_, err = app.OpenOffline(t.Context(), h.opts, true, h.mod)
	require.ErrorIs(t, err, restorejournal.ErrSwapPending)

	h.boot()
	require.Equal(t, h.root, h.storedRoot(), "the boot after the restart did not apply the archive")
	require.False(t, h.slot().Busy(), "slot after the applying boot = %+v", h.slot())
	var steps []string
	for _, r := range journalOf(t, h.state, id) {
		steps = append(steps, r.Step)
		if r.Step == "marker_written" && r.HooksOwed {
			assert.Nil(t, r.Evidence, "an online-staged restore's marker_written{HooksOwed} carries evidence nobody gathered")
		}
	}
	assert.Contains(t, steps, "swapped", "journal %v", steps)
	assert.NotContains(t, steps, "rejected", "journal %v", steps)
}

// liveRestoreChild serves ABO over the parent's store with sign-in required and
// an owner set (the API restore is refused to every caller while no owner is
// set, so the owner is part of the scene), signs in as the first administrator
// (core's bootstrap token, then core's login), gives the owner's Access sign-in
// the admin role, posts the restore as the owner, records the answer and waits
// for the kernel's restart to exit the process. Returning, or a failure, means
// no restart came. A restore is core:backup.restore, which only a signed-in
// session holds: an anonymous post is refused before the restore is staged.
func liveRestoreChild(t *testing.T, a liveRestoreArgs) {
	edit := func(c *config.Config) {
		c.DatabasePath = a.Path
		libroot.SetDirForTest(a.Root)
		c.EnableAuth = true
	}
	disk := func(o *app.Options) { o.StorageFS = storage.FS{} }
	// The parent's offline boot left auth off by naming it in the environment
	// (composedOptions), which the child inherits: name it on here, as an
	// operator turning sign-in on does.
	t.Setenv("ABO_CORE_AUTH_MODE", "required")
	// The owner is Access-verified (a test verifier stands in for Cloudflare's
	// keys) and the only address the allow-list admits.
	t.Setenv("ABS_OIDC_REDIRECT_URIS", "")
	t.Setenv(accessEnvKey, accessOwner)
	t.Setenv("ABO_BOOKS_IDENTITY_OWNER_EMAIL", accessOwner)
	bind := func(c *composed) { require.NoError(t, c.mod.idw.verifier.Bind(newAccessAssertions())) }
	r := runComposedIn(t, a.State, edit, nil, disk, bind)
	user, pass := redeemBootstrap(t, r.composed)
	admin := loginCoreAdmin(t, r, user, pass)
	// The owner signs in through Access, then the administrator gives that
	// account the admin role (core:backup.restore).
	me := httptest.NewRequest(http.MethodGet, "/api/core/v1/me", nil)
	me.RemoteAddr = "192.0.2.11:41000"
	me.Header.Set(cfaccess.CFAccessHeader, "owner")
	meRec := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(meRec, me)
	require.Equal(t, http.StatusOK, meRec.Code, meRec.Body.String())
	var who struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(meRec.Body.Bytes(), &who), meRec.Body.String())
	ownerID := cmp.Or(who.User.ID, who.ID)
	require.NotEmpty(t, ownerID, meRec.Body.String())
	grant := httptest.NewRequest(http.MethodPut, "/api/core/v1/users/"+ownerID+"/roles", strings.NewReader(`{"roles":["admin"]}`))
	grant.Header.Set("Content-Type", "application/json")
	grant.RemoteAddr = "192.0.2.12:41000"
	grant.AddCookie(admin.cookie)
	grantRec := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(grantRec, grant)
	require.Equal(t, http.StatusOK, grantRec.Code, grantRec.Body.String())

	// A legacy archive predates provenance, so its restore is a foreign one
	// (core:admin on top of the owner); restart asks the kernel to apply it.
	req := httptest.NewRequest(http.MethodPost, "/api/core/v1/backups/"+url.PathEscape(a.ArchiveID)+"/restore",
		strings.NewReader(`{"foreign":true,"restart":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:41000"
	req.Header.Set(cfaccess.CFAccessHeader, "owner")
	w := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(w, req)
	var resp struct {
		Pending struct {
			ArchiveID string `json:"archive_id"`
		} `json:"pending"`
		RestartRequired bool `json:"restart_required"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	answer := fmt.Sprintf("%d %s", w.Code, resp.Pending.ArchiveID)
	if w.Code != http.StatusAccepted || !resp.RestartRequired {
		answer = fmt.Sprintf("%d %s", w.Code, w.Body.String())
	}
	require.NoError(t, os.WriteFile(a.Served, []byte(answer), 0o600))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	select {
	case <-time.After(90 * time.Second):
		t.Fatal("the service did not restart after staging the restore")
	case err := <-r.ran:
		t.Fatalf("Run returned without exiting the process: %v", err)
	}
}
