// file: internal/server/metadata_fetch_dedupe_test.go
// version: 1.0.0
// guid: 6c1e9a47-2d05-4b83-a9f6-1e7b3d5c0a28
// last-edited: 2026-11-28

package server

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// TestBulkMetadataFetchKind_FoldsOnlyIntoTheSameActorAndGrants pins that the native
// kind the tasks flip registers for bulk metadata fetch keeps HEAD's
// DedupeSameActorOnly. The executor compares that flag against the actor AND the
// permission set the run was started under (core/internal/executor
// TestFold_SameActorOnlyComparesThePermissionSet), so a same-actor start after a
// grant change gets a run of its own, as HEAD's sameActorAndPermissions gave it.
func TestBulkMetadataFetchKind_FoldsOnlyIntoTheSameActorAndGrants(t *testing.T) {
	s := &Server{}
	c := t7Common(s.bulkMetadataFetchDef(nil), func(tasks.Kind) *tasks.Schedule { return nil })
	if !c.Dedupe.SameActorOnly {
		t.Fatal("the bulk metadata fetch kind lost Dedupe.SameActorOnly: a start by another account or after a grant change could be folded into the first account's run")
	}
	if c.Dedupe.AnyParams || c.Dedupe.Merge != nil {
		t.Errorf("the kind folds across params (%+v); HEAD folded identical params only", c.Dedupe)
	}
}
