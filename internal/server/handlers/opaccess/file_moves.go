// file: internal/server/handlers/opaccess/file_moves.go
// version: 1.0.0
// guid: 3b7d51c8-9e24-4a60-8f1d-c25a6e0b94f7
// last-edited: 2026-12-04

package opaccess

import (
	"bytes"
	"encoding/json"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// The write-back definitions that move or rename files when their params say
// so, under a route or definition permission of library.edit_metadata
// ("Does NOT grant file-mutation rights", auth/permissions.go). The HEAD ids and
// the native kind names (internal/server/kinds_t7.go t7KindFor) are both listed
// because the v2 routes, ops v3 and the native task API each name one of them.
// internal/server pins these against the defs and the param structs.
const (
	BatchSaveDefID          = "metadata.batch-save"
	BulkWriteBackDefID      = "library.bulk-write-back"
	BatchSaveNativeKind     = "books." + BatchSaveDefID
	BulkWriteBackNativeKind = "books." + BulkWriteBackDefID

	// ApplyWhenScannedDefID is the op a single-book write-back is handed to when
	// the library scan holds the book (QueuedApply, kind "write-back", with its
	// rename flag). It declares library.edit_metadata too, and the generic start
	// routes take params for it.
	ApplyWhenScannedDefID      = "metadata.apply-when-scanned"
	ApplyWhenScannedNativeKind = "books." + ApplyWhenScannedDefID

	// BatchApplyCachedDefID is the cached-candidate bulk apply. Its file work
	// renames the applied books' files when auto_rename_on_apply says so, so a
	// start is a rename request unless its params withhold it.
	BatchApplyCachedDefID      = "metadata.batch-apply-cached"
	BatchApplyCachedNativeKind = "books." + BatchApplyCachedDefID

	// The apply-when-scanned kinds (QueuedApply.Kind) whose run is a metadata
	// apply and so reaches the apply pipeline, whose file work renames.
	QueuedKindApplyCandidate    = "apply-candidate"
	QueuedKindOpResultCandidate = "op-result-candidate"
)

// FileMoveStartPermissions is what a start of defID with params needs beyond
// the definition's own permissions because the run would move or rename files:
// library.organize for a metadata.batch-save with organize, a
// library.bulk-write-back with rename, a metadata.apply-when-scanned with
// rename, and for the definitions whose run is a metadata apply
// (metadata.batch-apply-cached, and metadata.apply-when-scanned of an apply
// kind) when the library renames applied files (auto_rename_on_apply) and the
// params do not withhold it. It returns nil for any other definition and for
// params that ask for tag writes only.
//
// An apply's rename is a policy of the library, so a caller who may write tags
// but not organize can still start one by saying so: rename:false in the params
// is "tags only", and the run honours it (metafetch.WithRename). The v1 routes
// decide that for the caller; a start through a generic route says it itself,
// and one that leaves it unset or true asks library.organize while the policy
// renames. rename:true asks for it regardless of the policy, because the policy
// can change before the run does.
//
// This is the one rule every caller-driven start asks: the v1 metadata routes
// (batch-write-back, bulk-write-back, and the single write-back's
// own rename), the generic v2 trigger, retry and finish
// routes, the ops v3 start route and the native task API's start and decide
// routes. A scheduled or maintenance-window run enqueues from a context with no
// principal and is not asked (see OperationsV2Handler.defPermissionsHeld for why
// the check is not in EnqueueOp).
//
// Params are decoded into a struct, as the run itself decodes them, so the
// same key spellings (encoding/json matches field names case-insensitively)
// reach both. Params that cannot be read are treated as asking for the move:
// the run would not read them either, but a start that cannot say what it will
// do does not get the benefit of the doubt.
func FileMoveStartPermissions(defID string, params []byte) []auth.Permission {
	var moves bool
	switch defID {
	case BatchSaveDefID, BatchSaveNativeKind:
		var p struct {
			Organize bool `json:"organize"`
		}
		moves = !decodeParams(params, &p) || p.Organize
	case BulkWriteBackDefID, BulkWriteBackNativeKind:
		var p struct {
			Rename bool `json:"rename"`
		}
		moves = !decodeParams(params, &p) || p.Rename
	case BatchApplyCachedDefID, BatchApplyCachedNativeKind:
		var p struct {
			Rename *bool `json:"rename"`
		}
		moves = !decodeParams(params, &p) || applyRenames(p.Rename)
	case ApplyWhenScannedDefID, ApplyWhenScannedNativeKind:
		// rename set on any kind is a request for the move: no kind but
		// "write-back" reads it as a rename-only step today, and a start that
		// sets it is asking. An apply kind's file work renames by policy
		// unless the params withhold it.
		var p struct {
			Kind   string `json:"kind"`
			Rename *bool  `json:"rename"`
		}
		if !decodeParams(params, &p) {
			moves = true
			break
		}
		moves = p.Rename != nil && *p.Rename
		if p.Kind == QueuedKindApplyCandidate || p.Kind == QueuedKindOpResultCandidate {
			moves = applyRenames(p.Rename)
		}
	default:
		return nil
	}
	if !moves {
		return nil
	}
	return []auth.Permission{auth.PermLibraryOrganize}
}

// applyRenames reports whether an apply start with the given rename param is a
// request for the rename: explicitly asked, or left to the library's policy
// while the policy renames.
func applyRenames(rename *bool) bool {
	if rename != nil {
		return *rename
	}
	return metafetch.AutoRenamePolicy()
}

// decodeParams decodes params into into and reports whether they were readable.
// Absent params (empty or JSON null) are readable and leave into at its zero
// value, as they do in the run.
func decodeParams(params []byte, into any) bool {
	params = bytes.TrimSpace(params)
	if len(params) == 0 || bytes.Equal(params, []byte("null")) {
		return true
	}
	return json.Unmarshal(params, into) == nil
}
