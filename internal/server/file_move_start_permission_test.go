// file: internal/server/file_move_start_permission_test.go
// version: 1.1.0
// guid: e4a91c37-0d58-4b2f-96c1-83f7b5d20a6e
// last-edited: 2026-12-04

package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
)

// opaccess.FileMoveStartPermissions names the definitions and the param keys by
// literal because the package cannot import this one. These pin each literal
// to the thing it stands for, so a rename of a def id, a native kind or a param
// tag fails here instead of silently turning the rule off.
func TestFileMoveStartPermissions_NamesMatchTheDefs(t *testing.T) {
	require.Equal(t, batchSaveOpID, opaccess.BatchSaveDefID)
	require.Equal(t, bulkWriteBackOpID, opaccess.BulkWriteBackDefID)
	require.Equal(t, applyWhenScannedOpID, opaccess.ApplyWhenScannedDefID)
	require.Equal(t, string(t7KindFor(batchSaveOpID)), opaccess.BatchSaveNativeKind)
	require.Equal(t, string(t7KindFor(bulkWriteBackOpID)), opaccess.BulkWriteBackNativeKind)
	require.Equal(t, string(t7KindFor(applyWhenScannedOpID)), opaccess.ApplyWhenScannedNativeKind)
	require.Equal(t, batchApplyCachedOpID, opaccess.BatchApplyCachedDefID)
	require.Equal(t, string(t7KindFor(batchApplyCachedOpID)), opaccess.BatchApplyCachedNativeKind)
	// The queued apply kinds the rule reads as policy renames.
	require.Equal(t, metadatahandler.QueuedApplyCandidate, opaccess.QueuedKindApplyCandidate)
	require.Equal(t, metadatahandler.QueuedOpResultCandidate, opaccess.QueuedKindOpResultCandidate)
}

// The run's own param structs, marshalled the way EnqueueOp does, are read by
// the rule: asking for the move needs library.organize and tag writes do not.
func TestFileMoveStartPermissions_ReadsTheRunsOwnParams(t *testing.T) {
	yes, no := true, false
	organize := []auth.Permission{auth.PermLibraryOrganize}
	marshal := func(v any) []byte {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return b
	}

	require.Equal(t, organize, opaccess.FileMoveStartPermissions(batchSaveOpID, marshal(batchSaveOpParams{BookIDs: []string{"b1"}, Organize: true})))
	require.Empty(t, opaccess.FileMoveStartPermissions(batchSaveOpID, marshal(batchSaveOpParams{BookIDs: []string{"b1"}, Force: true})))

	require.Equal(t, organize, opaccess.FileMoveStartPermissions(bulkWriteBackOpID, marshal(bulkWriteBackOpParams{BookIDs: []string{"b1"}, Rename: true})))
	require.Empty(t, opaccess.FileMoveStartPermissions(bulkWriteBackOpID, marshal(bulkWriteBackOpParams{BookIDs: []string{"b1"}})))

	require.Equal(t, organize, opaccess.FileMoveStartPermissions(applyWhenScannedOpID,
		marshal(applyWhenScannedParams{QueuedApply: metadatahandler.QueuedApply{Kind: metadatahandler.QueuedWriteBack, BookID: "b1", Rename: &yes}})))
	require.Empty(t, opaccess.FileMoveStartPermissions(applyWhenScannedOpID,
		marshal(applyWhenScannedParams{QueuedApply: metadatahandler.QueuedApply{Kind: metadatahandler.QueuedWriteBack, BookID: "b1", Rename: &no}})))
}

// The premise of the case-variant refusals in the rule: the run honors a key
// spelled differently, so a check that looked the exact key up would let it by.
func TestFileMoveStartPermissions_RunsReadKeysCaseInsensitively(t *testing.T) {
	var save batchSaveOpParams
	require.NoError(t, json.Unmarshal([]byte(`{"Organize":true}`), &save))
	require.True(t, save.Organize, "the run reads Organize as organize")
	require.NotEmpty(t, opaccess.FileMoveStartPermissions(batchSaveOpID, []byte(`{"Organize":true}`)))

	var bulk bulkWriteBackOpParams
	require.NoError(t, json.Unmarshal([]byte(`{"RENAME":true}`), &bulk))
	require.True(t, bulk.Rename, "the run reads RENAME as rename")
	require.NotEmpty(t, opaccess.FileMoveStartPermissions(bulkWriteBackOpID, []byte(`{"RENAME":true}`)))
}

// The native task API judges Perms.Start alone, which for these kinds is the
// edit_metadata scopes, and has no hook for params; so the three kinds whose
// params can ask for a move are started through the routes that judge them.
func TestFileMoveKinds_NativeStartIsOwnerRouteOnly(t *testing.T) {
	defs := t7ServerDefs(t, t7TestDeps(t))
	for _, id := range []string{batchSaveOpID, bulkWriteBackOpID, applyWhenScannedOpID, batchApplyCachedOpID} {
		c := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(id)))
		require.NotEmpty(t, c.Perms.OwnerRouteOnly, "%s must not be startable through the generic task route", id)
	}
	// The organize twin already requires library.organize on its own.
	c := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(organizeWhenScannedOpID)))
	require.Empty(t, c.Perms.OwnerRouteOnly)
}

// grantedScopes is a caller holding exactly these scopes.
type grantedScopes map[rbac.Permission]bool

func (g grantedScopes) satisfies(r rbac.Requirement) bool {
	if r.IsZero() {
		return true
	}
	for _, p := range r.Permissions() {
		if !g[p] {
			return false
		}
	}
	return true
}

// The task API's decide route (resume, finish) judges the caller against the
// run's STORED params through Perms.ParamRequirement, so a caller holding only
// the Start scopes (books:edit) cannot continue a run that moves files; one who
// also holds books:organize can. Each native kind that can ask for a move
// declares it, and the answer is the shared rule's (opaccess), through the same
// scope table the start uses.
func TestFileMoveKinds_NativeDecideIsJudgedAgainstStoredParams(t *testing.T) {
	defs := t7ServerDefs(t, t7TestDeps(t))
	editsOnly := grantedScopes{"books:edit": true, "books:view": true, "core:tasks.view": true}
	organizes := grantedScopes{"books:edit": true, "books:view": true, "core:tasks.view": true, "books:organize": true}

	for _, tc := range []struct {
		id     string
		moving string
		tags   string
	}{
		{batchSaveOpID, `{"book_ids":["b1"],"organize":true}`, `{"book_ids":["b1"],"force":true}`},
		{bulkWriteBackOpID, `{"book_ids":["b1"],"rename":true}`, `{"book_ids":["b1"],"rename":false}`},
		{applyWhenScannedOpID, `{"kind":"write-back","book_id":"b1","rename":true}`, `{"kind":"write-back","book_id":"b1","rename":false}`},
		{batchApplyCachedOpID, `{"book_ids":["b1"],"rename":true}`, `{"book_ids":["b1"],"rename":false}`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			hook := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(tc.id))).Perms.ParamRequirement
			require.NotNil(t, hook, "%s must judge a decision against the run's params", tc.id)

			moving := hook(json.RawMessage(tc.moving))
			require.False(t, moving.IsZero(), "a run that moves files asks for something more")
			require.False(t, editsOnly.satisfies(moving), "a caller holding only the edit scopes must not continue it")
			require.True(t, organizes.satisfies(moving), "a caller holding library.organize must")

			require.True(t, hook(json.RawMessage(tc.tags)).IsZero(), "a tags-only run asks for nothing more")
			unreadable := hook(json.RawMessage(`{"rename":"yes","organize":"yes"`))
			require.False(t, unreadable.IsZero(), "params the run could not read fail closed")
			require.False(t, editsOnly.satisfies(unreadable))
		})
	}

	// Stored params that hold two keys differing only in case read one way as
	// stored and another once a map has sorted them (a resume's merge), so the
	// hook cannot tell what the run will do: every such row asks for more, and
	// an edit-only caller cannot continue it. A security review's probes.
	for _, tc := range []struct{ id, params string }{
		{applyWhenScannedOpID, `{"kind":"apply-candidate","KIND":"write-back","book_id":"b1"}`},
		{applyWhenScannedOpID, `{"kind":"write-back","rename":true,"RENAME":false}`},
		{batchApplyCachedOpID, `{"book_ids":["b1"],"rename":true,"RENAME":false}`},
		{bulkWriteBackOpID, `{"book_ids":["b1"],"rename":false,"Rename":false}`},
		{batchSaveOpID, `{"book_ids":["b1"],"organize":false,"ORGANIZE":false}`},
	} {
		hook := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(tc.id))).Perms.ParamRequirement
		req := hook(json.RawMessage(tc.params))
		require.False(t, req.IsZero(), "%s: colliding stored params %s must ask for more", tc.id, tc.params)
		require.False(t, editsOnly.satisfies(req), "%s: an edit-only caller must not continue %s", tc.id, tc.params)
		require.True(t, organizes.satisfies(req), "%s: an organizer can", tc.id)
	}

	// The organize twin requires library.organize on its own, and needs no hook.
	c := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(organizeWhenScannedOpID)))
	require.Nil(t, c.Perms.ParamRequirement)
}
