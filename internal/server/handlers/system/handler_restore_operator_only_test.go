// file: internal/server/handlers/system/handler_restore_operator_only_test.go
// version: 0.1.0
// guid: 6e919aa7-447b-4c77-a667-55bce35398f4
// last-edited: 2026-11-29

package system_test

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreauth "github.com/falkcorp/mediacore/auth"

	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
	"github.com/falkcorp/audiobook-organizer/internal/server/legacyauth"
)

// Under core identity, POST /backup/restore is refused to every caller while no
// owner is set: nothing is staged, nothing restarts, and nothing of the body is
// read first. A HEAD build (no Identity) is never refused here.

// postRestoreAs serves POST /backup/restore through h as a request that runs
// under id (nil: a HEAD server, which binds no Identity).
func postRestoreAs(h *system.Handler, id *legacyauth.Identity, body string) *httpResponse {
	w := run(http.MethodPost, "/backup/restore", "/backup/restore", []byte(body), func(r *gin.Engine) {
		r.POST("/backup/restore", func(c *gin.Context) {
			bindCore(c, id, coreauth.MethodSession, "core:admin")
		}, h.RestoreBackup)
	})
	out := &httpResponse{code: w.Code, body: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &out.json)
	return out
}

// identityWithOwner is an Identity whose owner reader is f.
func identityWithOwner(t *testing.T, f func() bool) *legacyauth.Identity {
	t.Helper()
	id := bridgeIdentity(t, "settings.manage")
	id.OwnerSet = f
	return id
}

func requireOperatorOnly(t *testing.T, what string, r *httpResponse) {
	t.Helper()
	require.Equal(t, http.StatusForbidden, r.code, "%s: %s", what, r.body)
	assert.Equal(t, legacyauth.OperatorOnlyCode, r.json["code"], "%s: %s", what, r.body)
	assert.Equal(t, legacyauth.OperatorOnlyRestoreMessage, r.json["error"], "%s", what)
}

func TestRestoreBackup_RefusedUnderIdentityWhileNoOwnerIsSet(t *testing.T) {
	withDatabasePath(t, filepath.Join(t.TempDir(), "audiobooks.pebble"))
	valid := `{"backup_filename":"gotham.tar.gz","verify":true}`
	for name, body := range map[string]string{
		"a valid restore":             valid,
		"an empty body":               `{}`,
		"a body that does not parse":  `{`,
		"a target path":               `{"backup_filename":"gotham.tar.gz","target_path":"/tmp/arkham"}`,
		"a restore without a version": `{"backup_filename":"gotham.tar.gz"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newTestHandler(t)
			st := &stubStager{}
			h.WithRestoreStager(func() system.RestoreStager { return st })
			diverged := 0
			h.WithANNSnapshotDivergence(func(string) { diverged++ })
			r := postRestoreAs(h, identityWithOwner(t, func() bool { return false }), body)
			requireOperatorOnly(t, name, r)
			assert.Empty(t, st.calls, "a refused restore staged or restarted")
			assert.Zero(t, diverged)
		})
	}
}

func TestRestoreBackup_AnIdentityWithNoOwnerReaderRefuses(t *testing.T) {
	withDatabasePath(t, filepath.Join(t.TempDir(), "audiobooks.pebble"))
	h, _ := newTestHandler(t)
	st := &stubStager{}
	h.WithRestoreStager(func() system.RestoreStager { return st })
	r := postRestoreAs(h, identityWithOwner(t, nil), `{"backup_filename":"gotham.tar.gz","verify":true}`)
	requireOperatorOnly(t, "no owner reader", r)
	assert.Empty(t, st.calls)
}

func TestRestoreBackup_AnOwnerSetAfterTheBootLiftsIt(t *testing.T) {
	withDatabasePath(t, filepath.Join(t.TempDir(), "audiobooks.pebble"))
	h, _ := newTestHandler(t)
	st := &stubStager{}
	h.WithRestoreStager(func() system.RestoreStager { return st })
	var set atomic.Bool
	id := identityWithOwner(t, set.Load)
	body := `{"backup_filename":"gotham.tar.gz","verify":true}`

	requireOperatorOnly(t, "before the owner", postRestoreAs(h, id, body))
	require.Empty(t, st.calls)

	set.Store(true)
	r := postRestoreAs(h, id, body)
	require.Equal(t, http.StatusAccepted, r.code, r.body)
	require.Len(t, st.calls, 2, "stage, then restart")
}

// TestRestoreBackup_AnOwnerClearedRearmsIt: the owner is read on every request in
// both directions. With an owner set a restore is staged; once the owner is
// cleared the next one is refused with the class code and stages nothing; a
// second owner lifts it again. Nothing is cached when the Identity is built.
func TestRestoreBackup_AnOwnerClearedRearmsIt(t *testing.T) {
	withDatabasePath(t, filepath.Join(t.TempDir(), "audiobooks.pebble"))
	h, _ := newTestHandler(t)
	st := &stubStager{}
	h.WithRestoreStager(func() system.RestoreStager { return st })
	var set atomic.Bool
	set.Store(true)
	id := identityWithOwner(t, set.Load)
	body := `{"backup_filename":"gotham.tar.gz","verify":true}`

	r := postRestoreAs(h, id, body)
	require.Equal(t, http.StatusAccepted, r.code, "with an owner set: %s", r.body)
	require.Len(t, st.calls, 2, "stage, then restart")

	set.Store(false)
	requireOperatorOnly(t, "after the owner was cleared", postRestoreAs(h, id, body))
	require.Len(t, st.calls, 2, "a refused restore staged or restarted")

	set.Store(true)
	r = postRestoreAs(h, id, body)
	require.Equal(t, http.StatusAccepted, r.code, "with an owner set again: %s", r.body)
	require.Len(t, st.calls, 4)
}

func TestRestoreBackup_AHeadServerIsNeverRefusedForWantOfAnOwner(t *testing.T) {
	withDatabasePath(t, filepath.Join(t.TempDir(), "audiobooks.pebble"))
	h, _ := newTestHandler(t)
	st := &stubStager{}
	h.WithRestoreStager(func() system.RestoreStager { return st })
	r := postRestoreAs(h, nil, `{"backup_filename":"gotham.tar.gz","verify":true}`)
	require.Equal(t, http.StatusAccepted, r.code, r.body)
	require.Len(t, st.calls, 2)
}
