// file: internal/server/handlers/operations_v2_file_move_test.go
// version: 1.0.0
// guid: 0b6f3a92-d814-4c57-a3e0-7f19c85b2d46
// last-edited: 2026-12-04

// The generic v2 start routes judge a start of the write-back ops against what
// its params ask for. The ops declare library.edit_metadata only; moving or
// renaming files takes library.organize too (opaccess.FileMoveStartPermissions).
// In every refusal case the registry mock has no EnqueueOp expectation, so
// reaching the enqueue fails the test.

package handlers_test

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	databasemocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
)

// writeBackDefs are the three defs as the server registers them: each declares
// library.edit_metadata and nothing more.
var writeBackDefs = map[string]string{
	"metadata.batch-save":         `{"book_ids":["b1","b2"],"organize":true}`,
	"library.bulk-write-back":     `{"book_ids":["b1","b2"],"rename":true}`,
	"metadata.apply-when-scanned": `{"kind":"write-back","book_id":"b1","rename":true}`,
}

func writeBackDef(id string) opsregistry.OperationDef {
	return opsregistry.OperationDef{ID: id, Permissions: []auth.Permission{auth.PermLibraryEditMetadata}}
}

var (
	tagEditorPerms = []auth.Permission{auth.PermLibraryView, auth.PermScanTrigger, auth.PermLibraryEditMetadata}
	organizerPerms = append(append([]auth.Permission{}, tagEditorPerms...), auth.PermLibraryOrganize)
)

func triggerWriteBack(t *testing.T, defID, params string, perms []auth.Permission, wantEnqueue bool) *startResult {
	t.Helper()
	registry := handlersmocks.NewMockOperationsRegistry(t)
	registry.EXPECT().Def(defID).Return(writeBackDef(defID), true)
	if wantEnqueue {
		registry.EXPECT().EnqueueOp(mock.Anything, defID, mock.Anything).Return("op-1", nil)
	}
	h := handlers.NewOperationsV2Handler(nil, registry, nil, true)
	body := `{"def_id":"` + defID + `","params":` + params + `}`
	c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", body, nil)
	withCallerPerms(c, perms...)
	h.TriggerOperationV2(c)
	return &startResult{code: w.Code, body: w.Body.String()}
}

type startResult struct {
	code int
	body string
}

func TestTriggerOperationV2_WriteBackThatMovesFilesNeedsOrganize(t *testing.T) {
	for defID, params := range writeBackDefs {
		t.Run(defID, func(t *testing.T) {
			r := triggerWriteBack(t, defID, params, tagEditorPerms, false)
			assert.Equal(t, http.StatusForbidden, r.code, r.body)
			assert.Contains(t, r.body, "permission denied: library.organize")

			r = triggerWriteBack(t, defID, params, organizerPerms, true)
			assert.Equal(t, http.StatusAccepted, r.code, r.body)
		})
	}
}

// The seeded editor-of-tags still starts the same ops when the params ask for
// tag writes only.
func TestTriggerOperationV2_WriteBackTagsOnlyNeedsNoOrganize(t *testing.T) {
	for defID, params := range map[string]string{
		"metadata.batch-save":         `{"book_ids":["b1"],"organize":false,"force":true}`,
		"library.bulk-write-back":     `{"book_ids":["b1"]}`,
		"metadata.apply-when-scanned": `{"kind":"write-back","book_id":"b1"}`,
	} {
		t.Run(defID, func(t *testing.T) {
			r := triggerWriteBack(t, defID, params, tagEditorPerms, true)
			assert.Equal(t, http.StatusAccepted, r.code, r.body)
		})
	}
}

// encoding/json matches keys case-insensitively, so the run honors these
// spellings; the check must see them too.
func TestTriggerOperationV2_WriteBackKeySpellingDoesNotEvadeTheCheck(t *testing.T) {
	for defID, params := range map[string]string{
		"metadata.batch-save":     `{"book_ids":["b1"],"Organize":true}`,
		"library.bulk-write-back": `{"book_ids":["b1"],"RENAME":true}`,
	} {
		t.Run(defID, func(t *testing.T) {
			r := triggerWriteBack(t, defID, params, tagEditorPerms, false)
			assert.Equal(t, http.StatusForbidden, r.code, r.body)
		})
	}
}

// Params the run could not read are not given the benefit of the doubt.
func TestTriggerOperationV2_WriteBackUnreadableParamsFailClosed(t *testing.T) {
	r := triggerWriteBack(t, "metadata.batch-save", `{"organize":"yes"}`, tagEditorPerms, false)
	assert.Equal(t, http.StatusForbidden, r.code, r.body)
}

// Seeded roles, read from the seed: for every role that can edit metadata, the
// organize start is allowed exactly when the role holds library.organize, so no
// seeded role gains or loses the ability to move files from before.
func TestTriggerOperationV2_SeededRolesStartOrganizeExactlyWhenTheyHoldIt(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir() + "/db")
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	_, _, err = auth.SeedRoles(store)
	require.NoError(t, err)
	roles, err := store.ListRoles()
	require.NoError(t, err)

	var holders, nonHolders int
	for _, role := range roles {
		holds := func(p auth.Permission) bool {
			for _, q := range role.Permissions {
				if q == p {
					return true
				}
			}
			return false
		}
		if !holds(auth.PermLibraryEditMetadata) {
			continue // the def itself is refused: not this rule's business
		}
		want := holds(auth.PermLibraryOrganize)
		r := triggerWriteBack(t, "metadata.batch-save", writeBackDefs["metadata.batch-save"], role.Permissions, want)
		if want {
			holders++
			assert.Equal(t, http.StatusAccepted, r.code, "role %s: %s", role.Name, r.body)
		} else {
			nonHolders++
			assert.Equal(t, http.StatusForbidden, r.code, "role %s: %s", role.Name, r.body)
		}
	}
	assert.GreaterOrEqual(t, holders, 2, "admin and editor hold both permissions")
	_ = nonHolders // no seeded role edits metadata without organize today
}

// A retry replays the old run's params, so an edit-only caller cannot start the
// organize an admin queued earlier.
func TestRetryOperationV2_ReplayedOrganizeParamsNeedOrganize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		perms  []auth.Permission
		status int
	}{
		{"tags only", tagEditorPerms, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := databasemocks.NewMockOpsV2Store(t)
			store.EXPECT().GetOperationV2("op-old").Return(&database.OperationV2Row{
				ID: "op-old", DefID: "metadata.batch-save", Status: "failed",
				Params: writeBackDefs["metadata.batch-save"],
			}, nil)
			registry := handlersmocks.NewMockOperationsRegistry(t)
			registry.EXPECT().Def("metadata.batch-save").Return(writeBackDef("metadata.batch-save"), true)
			h := handlers.NewOperationsV2Handler(store, registry, nil, true)
			c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2/op-old/retry", "", gin.Params{{Key: "id", Value: "op-old"}})
			withCallerPerms(c, tc.perms...)
			h.RetryOperationV2(c)
			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "permission denied: library.organize")
			registry.AssertNotCalled(t, "EnqueueOp", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

// Finish re-queues the old run with its params: the same refusal, and the same
// run goes ahead for a caller who holds the permission.
func TestFinishOperationV2_ReplayedOrganizeParamsNeedOrganize(t *testing.T) {
	row := &database.OperationV2Row{
		ID: "op-old", DefID: "library.bulk-write-back", Status: "interrupted_ask",
		Params: writeBackDefs["library.bulk-write-back"],
	}
	run := func(t *testing.T, perms []auth.Permission, wantFinish bool) int {
		store := databasemocks.NewMockOpsV2Store(t)
		store.EXPECT().GetOperationV2("op-old").Return(row, nil)
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def("library.bulk-write-back").Return(writeBackDef("library.bulk-write-back"), true)
		if wantFinish {
			registry.EXPECT().FinishWithoutResuming(mock.Anything, "op-old", mock.Anything).Return(nil).Once()
		}
		h := handlers.NewOperationsV2Handler(store, registry, nil, true)
		c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2/op-old/finish", "", finishParams("op-old"))
		withCallerPerms(c, perms...)
		h.FinishOperationV2(c)
		return w.Code
	}
	assert.Equal(t, http.StatusForbidden, run(t, tagEditorPerms, false))
	assert.Equal(t, http.StatusAccepted, run(t, organizerPerms, true))
}

// Under core identity (what prod runs) the permission is judged through the
// principal, not HEAD's permission set; the auth-disabled principal is open.
func TestTriggerOperationV2_WriteBackMoveIsJudgedThroughTheBridge(t *testing.T) {
	const defID = "metadata.batch-save"
	editScope := bridgeScope(string(auth.PermLibraryEditMetadata))
	organizeScope := bridgeScope(string(auth.PermLibraryOrganize))
	run := func(t *testing.T, method coreauth.Method, scopes []rbac.Permission, headPerms []auth.Permission, params string, wantOK bool) {
		t.Helper()
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def(defID).Return(writeBackDef(defID), true)
		if wantOK {
			registry.EXPECT().EnqueueOp(mock.Anything, defID, mock.Anything).Return("op-1", nil)
		}
		h := handlers.NewOperationsV2Handler(nil, registry, nil, false)
		c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", `{"def_id":"`+defID+`","params":`+params+`}`, nil)
		if len(headPerms) > 0 {
			withCallerPerms(c, headPerms...)
		}
		bindCore(c, bridgeIdentity(t, string(auth.PermLibraryEditMetadata), string(auth.PermLibraryOrganize)), method, scopes...)
		h.TriggerOperationV2(c)
		if wantOK {
			require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
		} else {
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		}
	}
	organizeParams := writeBackDefs[defID]
	run(t, coreauth.MethodSession, []rbac.Permission{editScope}, nil, organizeParams, false)
	run(t, coreauth.MethodSession, []rbac.Permission{editScope, organizeScope}, nil, organizeParams, true)
	run(t, coreauth.MethodSession, []rbac.Permission{editScope}, nil, `{"book_ids":["b1"]}`, true)
	// HEAD's permission set is not read under core identity.
	run(t, coreauth.MethodSession, []rbac.Permission{editScope}, organizerPerms, organizeParams, false)
	run(t, coreauth.MethodAuthDisabled, nil, nil, organizeParams, true)
}
