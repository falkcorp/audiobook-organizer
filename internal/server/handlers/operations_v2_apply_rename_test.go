// file: internal/server/handlers/operations_v2_apply_rename_test.go
// guid: 5e81c2d7-3b46-4f90-a1d8-72c6f0e93b15

// The generic v2 routes start an apply (metadata.batch-apply-cached, and
// metadata.apply-when-scanned of an apply kind) on a caller's behalf. Whether
// that run may rename files is decided by the caller's permission at the start
// and recorded in the run's params; the library's auto_rename_on_apply setting
// is read only by the run, after the decision. Every test here runs with the
// setting ON and a caller who holds library.edit_metadata but not
// library.organize, and sends no rename param.

package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	databasemocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
)

// applyStarts are the two apply defs with the params a caller sends when it
// says nothing about renaming.
var applyStarts = map[string]string{
	"metadata.batch-apply-cached": `{"book_ids":["b1","b2"]}`,
	"metadata.apply-when-scanned": `{"kind":"apply-candidate","book_id":"b1"}`,
}

func policyRenames(t *testing.T) {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = true })
}

// renameOf reads the rename decision out of what reached EnqueueOp.
func renameOf(t *testing.T, params any) *bool {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	var p struct {
		Rename *bool `json:"rename"`
	}
	require.NoError(t, json.Unmarshal(raw, &p), string(raw))
	return p.Rename
}

// triggerApply starts defID through the v2 trigger and returns the status and
// the params the registry was handed (nil when nothing was enqueued).
func triggerApply(t *testing.T, defID, params string, perms []auth.Permission) (int, any) {
	t.Helper()
	code, enqueued, _ := triggerApplyBody(t, defID, params, perms)
	return code, enqueued
}

// triggerApplyBody is triggerApply with the response body.
func triggerApplyBody(t *testing.T, defID, params string, perms []auth.Permission) (int, any, string) {
	t.Helper()
	var enqueued any
	registry := handlersmocks.NewMockOperationsRegistry(t)
	registry.EXPECT().Def(defID).Return(writeBackDef(defID), true)
	registry.EXPECT().EnqueueOp(mock.Anything, defID, mock.Anything).
		Run(func(_ context.Context, _ string, p any, _ ...opsregistry.EnqueueOption) { enqueued = p }).
		Return("op-1", nil).Maybe()
	h := handlers.NewOperationsV2Handler(nil, registry, nil, true)
	c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", `{"def_id":"`+defID+`","params":`+params+`}`, nil)
	withCallerPerms(c, perms...)
	h.TriggerOperationV2(c)
	return w.Code, enqueued, w.Body.String()
}

// A start with no rename param is stamped with the caller's decision, so the
// run cannot rename for a caller who may not, however the setting reads later.
func TestTriggerOperationV2_ApplyWithoutRenameIsStampedWithTheCallersDecision(t *testing.T) {
	policyRenames(t)
	for defID, params := range applyStarts {
		t.Run(defID, func(t *testing.T) {
			code, got := triggerApply(t, defID, params, tagEditorPerms)
			require.Equal(t, http.StatusAccepted, code)
			r := renameOf(t, got)
			require.NotNil(t, r, "the run carries a decision")
			assert.False(t, *r, "an edit-only caller's apply must be tags only")

			code, got = triggerApply(t, defID, params, organizerPerms)
			require.Equal(t, http.StatusAccepted, code)
			r = renameOf(t, got)
			require.NotNil(t, r)
			assert.True(t, *r, "a library.organize holder may rename; the setting then decides")
		})
	}
}

// What else the params said survives the stamp.
func TestTriggerOperationV2_StampKeepsTheOtherParams(t *testing.T) {
	policyRenames(t)
	code, got := triggerApply(t, "metadata.batch-apply-cached", `{"book_ids":["b1","b2"],"force":true}`, tagEditorPerms)
	require.Equal(t, http.StatusAccepted, code)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	var p struct {
		BookIDs []string `json:"book_ids"`
		Force   bool     `json:"force"`
	}
	require.NoError(t, json.Unmarshal(raw, &p))
	assert.Equal(t, []string{"b1", "b2"}, p.BookIDs)
	assert.True(t, p.Force)
}

// A caller cannot state a decision it does not hold; one that withholds the
// rename itself keeps it withheld, even with the permission.
func TestTriggerOperationV2_ApplyExplicitRename(t *testing.T) {
	policyRenames(t)
	for defID := range applyStarts {
		t.Run(defID, func(t *testing.T) {
			body := func(rename string) string {
				if defID == "metadata.apply-when-scanned" {
					return `{"kind":"op-result-candidate","book_id":"b1","rename":` + rename + `}`
				}
				return `{"book_ids":["b1"],"rename":` + rename + `}`
			}
			code, got := triggerApply(t, defID, body("true"), tagEditorPerms)
			assert.Equal(t, http.StatusForbidden, code)
			assert.Nil(t, got, "nothing was enqueued")

			code, got = triggerApply(t, defID, body("false"), tagEditorPerms)
			require.Equal(t, http.StatusAccepted, code)
			require.NotNil(t, renameOf(t, got))
			assert.False(t, *renameOf(t, got))

			code, got = triggerApply(t, defID, body("false"), organizerPerms)
			require.Equal(t, http.StatusAccepted, code)
			require.NotNil(t, renameOf(t, got))
			assert.False(t, *renameOf(t, got), "an explicit withhold is not widened by the caller's permission")
		})
	}
}

// A retry that starts a new run of a row with no decision (the scheduler's, or
// one from before decisions were recorded) stamps the retrying caller's; a row
// carrying another caller's decision keeps it, and is asked of this caller.
func TestRetryOperationV2_ApplyRowWithoutDecisionIsStampedForTheRetryingCaller(t *testing.T) {
	policyRenames(t)
	retry := func(t *testing.T, defID, params string, perms []auth.Permission) (int, any) {
		t.Helper()
		var enqueued any
		store := databasemocks.NewMockOpsV2Store(t)
		store.EXPECT().GetOperationV2("op-old").Return(&database.OperationV2Row{
			ID: "op-old", DefID: defID, Status: "failed", Params: params,
		}, nil)
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def(defID).Return(writeBackDef(defID), true)
		registry.EXPECT().EnqueueOp(mock.Anything, defID, mock.Anything).
			Run(func(_ context.Context, _ string, p any, _ ...opsregistry.EnqueueOption) { enqueued = p }).
			Return("", nil).Maybe()
		h := handlers.NewOperationsV2Handler(store, registry, nil, true)
		c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2/op-old/retry", "", gin.Params{{Key: "id", Value: "op-old"}})
		withCallerPerms(c, perms...)
		h.RetryOperationV2(c)
		return w.Code, enqueued
	}
	for defID, params := range applyStarts {
		t.Run(defID, func(t *testing.T) {
			code, got := retry(t, defID, params, tagEditorPerms)
			require.Equal(t, http.StatusAccepted, code)
			require.NotNil(t, renameOf(t, got))
			assert.False(t, *renameOf(t, got), "the new run is tags only for an edit-only caller")

			code, got = retry(t, defID, params, organizerPerms)
			require.Equal(t, http.StatusAccepted, code)
			require.NotNil(t, renameOf(t, got))
			assert.True(t, *renameOf(t, got))
		})
	}

	// an organizer's stored decision cannot be replayed by an edit-only caller
	code, got := retry(t, "metadata.batch-apply-cached", `{"book_ids":["b1"],"rename":true}`, tagEditorPerms)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Nil(t, got)
}

// An interrupted run is resumed in place with the params it already has, which
// cannot be stamped: a run stored with no decision needs library.organize to be
// resumed by a caller, and one stored with a withheld decision does not.
func TestRetryAndFinishOperationV2_ResumeInPlaceAsksTheStoredDecision(t *testing.T) {
	policyRenames(t)
	const defID = "metadata.batch-apply-cached"
	resume := func(t *testing.T, status, params string, perms []auth.Permission, finish, wantCall bool) int {
		t.Helper()
		store := databasemocks.NewMockOpsV2Store(t)
		store.EXPECT().GetOperationV2("op-old").Return(&database.OperationV2Row{
			ID: "op-old", DefID: defID, Status: status, Params: params,
		}, nil)
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def(defID).Return(writeBackDef(defID), true)
		if wantCall && finish {
			registry.EXPECT().FinishWithoutResuming(mock.Anything, "op-old", mock.Anything).Return(nil).Once()
		}
		if wantCall && !finish {
			registry.EXPECT().RetryInterrupted(mock.Anything, "op-old", mock.Anything, mock.Anything).Return(nil).Maybe()
			registry.EXPECT().RetryInterrupted(mock.Anything, "op-old", mock.Anything).Return(nil).Maybe()
		}
		h := handlers.NewOperationsV2Handler(store, registry, nil, true)
		path := "/operations/v2/op-old/retry"
		if finish {
			path = "/operations/v2/op-old/finish"
		}
		c, w := newOpsV2Ctx(http.MethodPost, path, "", finishParams("op-old"))
		withCallerPerms(c, perms...)
		if finish {
			h.FinishOperationV2(c)
		} else {
			h.RetryOperationV2(c)
		}
		return w.Code
	}
	unstated := `{"book_ids":["b1"]}`
	withheld := `{"book_ids":["b1"],"rename":false}`

	assert.Equal(t, http.StatusForbidden, resume(t, "interrupted_ask", unstated, tagEditorPerms, true, false), "finish, no stored decision")
	assert.Equal(t, http.StatusAccepted, resume(t, "interrupted_ask", unstated, organizerPerms, true, true))
	assert.Equal(t, http.StatusAccepted, resume(t, "interrupted_ask", withheld, tagEditorPerms, true, true), "finish, stored withhold")

	assert.Equal(t, http.StatusForbidden, resume(t, "interrupted_ask", unstated, tagEditorPerms, false, false), "retry in place, no stored decision")
	assert.Equal(t, http.StatusAccepted, resume(t, "interrupted_ask", unstated, organizerPerms, false, true))
	assert.Equal(t, http.StatusAccepted, resume(t, "interrupted_ask", withheld, tagEditorPerms, false, true), "retry in place, stored withhold")
}

// With permission enforcement off (auth disabled) every permission is held, so
// the stamp says the caller may rename and the setting decides, as before.
func TestTriggerOperationV2_ApplyStampUnderAuthOffAllowsTheRename(t *testing.T) {
	policyRenames(t)
	var enqueued any
	registry := handlersmocks.NewMockOperationsRegistry(t)
	registry.EXPECT().Def("metadata.batch-apply-cached").Return(writeBackDef("metadata.batch-apply-cached"), true).Maybe()
	registry.EXPECT().EnqueueOp(mock.Anything, "metadata.batch-apply-cached", mock.Anything).
		Run(func(_ context.Context, _ string, p any, _ ...opsregistry.EnqueueOption) { enqueued = p }).
		Return("op-1", nil)
	h := handlers.NewOperationsV2Handler(nil, registry, nil, false)
	c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", `{"def_id":"metadata.batch-apply-cached","params":{"book_ids":["b1"]}}`, nil)
	h.TriggerOperationV2(c)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	r := renameOf(t, enqueued)
	require.NotNil(t, r)
	assert.True(t, *r)
}

// skippedOf reads the v1-shaped rename_skipped fields out of a 202 body.
func skippedOf(t *testing.T, body string) (bool, string) {
	t.Helper()
	var out struct {
		RenameSkipped       bool   `json:"rename_skipped"`
		RenameSkippedReason string `json:"rename_skipped_reason"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &out), body)
	return out.RenameSkipped, out.RenameSkippedReason
}

func setPolicy(t *testing.T, on bool) {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = on })
}

// A caller whose stamped decision withholds a rename the setting would have done
// is told so on the 202, as the v1 routes tell it (rename_skipped). No flag when
// the caller may rename, when the setting would not have renamed anyway, or when
// the caller withheld the rename itself.
func TestTriggerOperationV2_ApplyReportsAWithheldRename(t *testing.T) {
	for defID, params := range applyStarts {
		t.Run(defID, func(t *testing.T) {
			setPolicy(t, true)
			code, _, body := triggerApplyBody(t, defID, params, tagEditorPerms)
			require.Equal(t, http.StatusAccepted, code)
			skipped, reason := skippedOf(t, body)
			assert.True(t, skipped, body)
			assert.Equal(t, "permission denied: library.organize", reason)

			_, _, body = triggerApplyBody(t, defID, params, organizerPerms)
			skipped, _ = skippedOf(t, body)
			assert.False(t, skipped, "an organizer is not told its rename was skipped: %s", body)

			setPolicy(t, false)
			_, _, body = triggerApplyBody(t, defID, params, tagEditorPerms)
			skipped, _ = skippedOf(t, body)
			assert.False(t, skipped, "the setting would not have renamed: %s", body)

			setPolicy(t, true)
			stated := `{"book_ids":["b1"],"rename":false}`
			if defID == "metadata.apply-when-scanned" {
				stated = `{"kind":"apply-candidate","book_id":"b1","rename":false}`
			}
			_, _, body = triggerApplyBody(t, defID, stated, tagEditorPerms)
			skipped, _ = skippedOf(t, body)
			assert.False(t, skipped, "the caller withheld the rename itself: %s", body)
		})
	}
}

func TestRetryOperationV2_ApplyReportsAWithheldRename(t *testing.T) {
	retryBody := func(t *testing.T, defID, params string, perms []auth.Permission) string {
		t.Helper()
		store := databasemocks.NewMockOpsV2Store(t)
		store.EXPECT().GetOperationV2("op-old").Return(&database.OperationV2Row{
			ID: "op-old", DefID: defID, Status: "failed", Params: params,
		}, nil)
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def(defID).Return(writeBackDef(defID), true)
		registry.EXPECT().EnqueueOp(mock.Anything, defID, mock.Anything).Return("", nil)
		h := handlers.NewOperationsV2Handler(store, registry, nil, true)
		c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2/op-old/retry", "", gin.Params{{Key: "id", Value: "op-old"}})
		withCallerPerms(c, perms...)
		h.RetryOperationV2(c)
		require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
		// the retry route answers in the standard {"data": ...} envelope
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &env), w.Body.String())
		return string(env.Data)
	}
	for defID, params := range applyStarts {
		t.Run(defID, func(t *testing.T) {
			setPolicy(t, true)
			skipped, reason := skippedOf(t, retryBody(t, defID, params, tagEditorPerms))
			assert.True(t, skipped)
			assert.Equal(t, "permission denied: library.organize", reason)
			skipped, _ = skippedOf(t, retryBody(t, defID, params, organizerPerms))
			assert.False(t, skipped)
			setPolicy(t, false)
			skipped, _ = skippedOf(t, retryBody(t, defID, params, tagEditorPerms))
			assert.False(t, skipped)
		})
	}
}

// One request carrying a row-origin pin beside other books is a bulk apply
// wearing a row pin: the trigger refuses it before anything is enqueued. The
// op's queued-run merge joins separate single-book row clicks, so the route,
// not the run, holds this line.
func TestTriggerOperationV2_RefusesARowPinBesideOtherBooks(t *testing.T) {
	row := `{"origin":"row","content_hash":"h"}`
	code, got, body := triggerApplyBody(t, "metadata.batch-apply-cached",
		`{"book_ids":["b1","b2"],"pins":{"b1":`+row+`}}`, organizerPerms)
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Nil(t, got, "nothing is enqueued")
	assert.Contains(t, body, "only valid for a single-book apply")

	code, got = triggerApply(t, "metadata.batch-apply-cached", `{"book_ids":["b1"],"pins":{"b1":`+row+`}}`, organizerPerms)
	assert.Equal(t, http.StatusAccepted, code)
	assert.NotNil(t, got)
}
