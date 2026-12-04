// file: internal/server/file_move_start_permission_test.go
// version: 1.0.0
// guid: e4a91c37-0d58-4b2f-96c1-83f7b5d20a6e
// last-edited: 2026-12-04

package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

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
	for _, id := range []string{batchSaveOpID, bulkWriteBackOpID, applyWhenScannedOpID} {
		c := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(id)))
		require.NotEmpty(t, c.Perms.OwnerRouteOnly, "%s must not be startable through the generic task route", id)
	}
	// The organize twin already requires library.organize on its own.
	c := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(organizeWhenScannedOpID)))
	require.Empty(t, c.Perms.OwnerRouteOnly)
}
