// file: internal/server/handlers/operations_v2_key_collision_test.go
// version: 1.0.0
// guid: 91d4f6a2-7e08-4b35-a6c1-0f83d2e7b549
// last-edited: 2026-12-04

// Params with two keys that differ only in case are one field to encoding/json
// (the later wins) and two to any reader that sorts the object through a map
// first, so a start's permission check and the run could read opposite
// decisions out of the same bytes. The generic v2 routes refuse such params
// where a caller supplies them, treat stored ones as asking for the move where
// they are judged, and name a definition by its canonical id so a former id
// cannot walk past the rule. The probes are the ones a security review sent.

package handlers_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	databasemocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
)

var collisionProbes = []struct{ name, defID, params string }{
	{"kind twice", "metadata.apply-when-scanned", `{"kind":"apply-candidate","KIND":"write-back","book_id":"b1"}`},
	{"rename twice, tags only as sent", "metadata.apply-when-scanned", `{"kind":"write-back","rename":true,"RENAME":false}`},
	{"batch apply rename twice", "metadata.batch-apply-cached", `{"book_ids":["b1"],"rename":true,"RENAME":false}`},
	{"batch apply rename false twice", "metadata.batch-apply-cached", `{"book_ids":["b1"],"rename":false,"Rename":false}`},
	{"an unrelated def, nested", "library.scan", `{"opts":{"a":1,"A":2}}`},
}

func TestTriggerOperationV2_RefusesCaseVariantParamKeys(t *testing.T) {
	for _, tc := range collisionProbes {
		for _, who := range []struct {
			name    string
			perms   []auth.Permission
			enforce bool
		}{
			{"edit-only caller", tagEditorPerms, true},
			{"organizer", organizerPerms, true},
			{"auth off", nil, false},
		} {
			t.Run(tc.name+"/"+who.name, func(t *testing.T) {
				// no expectations: nothing may reach the registry
				registry := handlersmocks.NewMockOperationsRegistry(t)
				h := handlers.NewOperationsV2Handler(nil, registry, nil, who.enforce)
				c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", `{"def_id":"`+tc.defID+`","params":`+tc.params+`}`, nil)
				if who.enforce {
					withCallerPerms(c, who.perms...)
				}
				h.TriggerOperationV2(c)
				assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
				assert.Contains(t, w.Body.String(), "case")
			})
		}
	}
}

// A start under a former id is judged as the definition it resolves to: the
// stamp and the rename permission apply, however the id was spelled.
func TestTriggerOperationV2_FormerDefIDIsJudgedAsTheCanonicalDef(t *testing.T) {
	policyRenames(t)
	const (
		former    = "metadata.old-batch-apply"
		canonical = "metadata.batch-apply-cached"
	)
	trigger := func(t *testing.T, params string, perms []auth.Permission) (int, any) {
		t.Helper()
		var enqueued any
		registry := handlersmocks.NewMockOperationsRegistry(t)
		registry.EXPECT().Def(former).Return(writeBackDef(canonical), true)
		registry.EXPECT().EnqueueOp(mock.Anything, former, mock.Anything).
			Run(func(_ context.Context, _ string, p any, _ ...opsregistry.EnqueueOption) { enqueued = p }).
			Return("op-1", nil).Maybe()
		h := handlers.NewOperationsV2Handler(nil, registry, nil, true)
		c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2", `{"def_id":"`+former+`","params":`+params+`}`, nil)
		withCallerPerms(c, perms...)
		h.TriggerOperationV2(c)
		return w.Code, enqueued
	}

	code, got := trigger(t, `{"book_ids":["b1"]}`, tagEditorPerms)
	require.Equal(t, http.StatusAccepted, code)
	require.NotNil(t, renameOf(t, got), "an edit-only caller's start under the former id is stamped")
	assert.False(t, *renameOf(t, got))

	code, got = trigger(t, `{"book_ids":["b1"]}`, organizerPerms)
	require.Equal(t, http.StatusAccepted, code)
	require.NotNil(t, renameOf(t, got))
	assert.True(t, *renameOf(t, got))

	code, got = trigger(t, `{"book_ids":["b1"],"rename":true}`, tagEditorPerms)
	assert.Equal(t, http.StatusForbidden, code, "stating the rename under the former id still asks library.organize")
	assert.Nil(t, got)
}

// A new run retried from stored params with two keys that differ only in case
// is refused: the run it would start reads them one way as stored and another
// once the registry's map round trips have sorted them.
func TestRetryOperationV2_RefusesStoredCaseVariantParamKeys(t *testing.T) {
	for _, tc := range collisionProbes {
		for _, perms := range [][]auth.Permission{tagEditorPerms, organizerPerms} {
			t.Run(tc.name, func(t *testing.T) {
				store := databasemocks.NewMockOpsV2Store(t)
				store.EXPECT().GetOperationV2("op-old").Return(&database.OperationV2Row{
					ID: "op-old", DefID: tc.defID, Status: "failed", Params: tc.params,
				}, nil)
				// no registry expectations: nothing may be enqueued or looked up
				registry := handlersmocks.NewMockOperationsRegistry(t)
				h := handlers.NewOperationsV2Handler(store, registry, nil, true)
				c, w := newOpsV2Ctx(http.MethodPost, "/operations/v2/op-old/retry", "", gin.Params{{Key: "id", Value: "op-old"}})
				withCallerPerms(c, perms...)
				h.RetryOperationV2(c)
				assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			})
		}
	}
}

// A run resumed in place (an interrupted retry, a finish) keeps its row, so its
// stored params cannot be refused; the permission rule treats them as asking
// for the move, and only a caller who holds library.organize continues it.
func TestResumeInPlaceOperationV2_StoredCaseVariantKeysNeedOrganize(t *testing.T) {
	for _, tc := range collisionProbes {
		if tc.defID == "library.scan" {
			continue // not a file-moving def: the rule is not its to apply
		}
		for _, finish := range []bool{false, true} {
			name := tc.name + "/retry"
			if finish {
				name = tc.name + "/finish"
			}
			t.Run(name, func(t *testing.T) {
				run := func(perms []auth.Permission, wantCall bool) int {
					store := databasemocks.NewMockOpsV2Store(t)
					store.EXPECT().GetOperationV2("op-old").Return(&database.OperationV2Row{
						ID: "op-old", DefID: tc.defID, Status: "interrupted_ask", Params: tc.params,
					}, nil)
					registry := handlersmocks.NewMockOperationsRegistry(t)
					registry.EXPECT().Def(tc.defID).Return(writeBackDef(tc.defID), true)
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
				assert.Equal(t, http.StatusForbidden, run(tagEditorPerms, false), "an edit-only caller cannot continue it")
				assert.Equal(t, http.StatusAccepted, run(organizerPerms, true), "an organizer can")
			})
		}
	}
}
