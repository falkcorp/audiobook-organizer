// file: internal/server/handlers/opaccess/file_moves.go
// guid: 3b7d51c8-9e24-4a60-8f1d-c25a6e0b94f7

package opaccess

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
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
// kind) unless the params withhold it with rename:false. It returns nil for any
// other definition and for params that ask for tag writes only.
//
// An apply's rename is a policy of the library, and what a caller may do about
// it is decided by the caller's permission, once, when the run is started: the
// run's rename param is that decision (metafetch.WithRename), rename:false is
// "tags only" and the run honours it, rename:true is "this caller may rename"
// and the library's policy then decides at run time. A start that carries no
// decision is therefore a request for the move, and asks library.organize,
// whatever the policy says now: the policy can change between the start and the
// run, so reading it here would let an unstamped run rename for a caller who
// could not. The routes that start a run on a caller's behalf record the
// decision first (StampApplyRename); the ones that resume a stored run cannot
// (a decide, an in-place retry, a finish), so they are asked what the stored
// params say, and a run stored without a decision needs library.organize to be
// resumed by a caller. Only a run enqueued with no principal (the scheduler,
// maintenance) carries no decision on purpose.
//
// This is the one rule every caller-driven start asks: the v1 metadata routes
// (batch-write-back, bulk-write-back, and the single write-back's
// own rename), the generic v2 trigger, retry and finish
// routes, the ops v3 start route and the native task API's start and decide
// routes. A scheduled or maintenance-window run enqueues from a context with no
// principal and is not asked (see OperationsV2Handler.defPermissionsHeld for why
// the check is not in EnqueueOp).
//
// defID is the definition's canonical ID, the one the registry registered it
// under, and never a former ID (registry FormerIDs) a caller may still send:
// the switch below does not resolve aliases, so a route resolves the id it was
// given (the definition it looked up carries it) before asking. The native task
// API asks with a native kind name, which has no aliases.
//
// Params are decoded into a struct, as the run itself decodes them, so the same
// key spellings (encoding/json matches field names case-insensitively) reach
// both. That is true only of the bytes as stored: a reader that first
// re-serializes the object through a map (ops v3's mode resolution, the
// registry's checkpoint merge on resume) sorts its keys, and then two keys that
// differ only in case, which a struct decode resolves by taking the later one,
// resolve the other way. So params with any two such keys, at any depth, are
// treated as asking for the move (opsregistry.CheckKeyCollisions), and the
// routes that take params from a caller refuse them with a 400 before they get
// here. Params that cannot be read are treated the same way: the run would not
// read them either, but a start that cannot say what it will do does not get
// the benefit of the doubt.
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
	if !moves && opsregistry.CheckKeyCollisions(params) != nil {
		moves = true
	}
	if !moves {
		return nil
	}
	return []auth.Permission{auth.PermLibraryOrganize}
}

// applyRenames reports whether an apply start with the given rename param is a
// request for the rename: anything but an explicit rename:false. A start that
// states nothing has not decided, and the library's policy is not read here, for
// the reason on FileMoveStartPermissions.
func applyRenames(rename *bool) bool {
	return rename == nil || *rename
}

// StampApplyRename records the caller's rename decision in the params of an
// apply start that carries none: rename:true when the caller may organize,
// rename:false when not. The run honours it (metafetch.WithRename), so a caller
// who may only write tags gets a tags-only run however the library's
// auto_rename_on_apply setting reads when the run gets to the files, and a
// caller who may organize gets the setting's own answer, as the v1 routes give.
//
// It applies to the definitions whose run is a metadata apply:
// metadata.batch-apply-cached, and metadata.apply-when-scanned of an apply kind.
// A decision already in the params is left alone, so a retry keeps the first
// caller's, and FileMoveStartPermissions asks the retrying caller for it.
// Params that cannot be read, are not an object, or hold two keys that differ
// only in case (opsregistry.CheckKeyCollisions: no spelling of the decision can
// be trusted to be the one the run reads) are returned as they came: the rule
// then treats them as asking for the move.
//
// Every route that enqueues a run for a caller from params it was handed (the
// generic v2 trigger and retry, ops v3 start) calls this before it asks
// FileMoveStartPermissions and before it enqueues. A run enqueued with no
// principal is not stamped, and follows the setting.
func StampApplyRename(defID string, params []byte, mayOrganize bool) []byte {
	switch defID {
	case BatchApplyCachedDefID, BatchApplyCachedNativeKind:
	case ApplyWhenScannedDefID, ApplyWhenScannedNativeKind:
		var p struct {
			Kind string `json:"kind"`
		}
		if !decodeParams(params, &p) ||
			(p.Kind != QueuedKindApplyCandidate && p.Kind != QueuedKindOpResultCandidate) {
			return params
		}
	default:
		return params
	}

	if opsregistry.CheckKeyCollisions(params) != nil {
		return params
	}
	fields := map[string]json.RawMessage{}
	if t := bytes.TrimSpace(params); len(t) != 0 && !bytes.Equal(t, []byte("null")) {
		if json.Unmarshal(t, &fields) != nil {
			return params
		}
	}
	// encoding/json matches the field name case-insensitively, so any spelling
	// of the key that holds a value is a decision. Spellings that hold null
	// state none and are replaced.
	for k, v := range fields {
		if !strings.EqualFold(k, "rename") {
			continue
		}
		if !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return params
		}
	}
	for k := range fields {
		if strings.EqualFold(k, "rename") {
			delete(fields, k)
		}
	}
	fields["rename"] = json.RawMessage(strconv.FormatBool(mayOrganize))
	out, err := json.Marshal(fields)
	if err != nil {
		return params
	}
	return out
}

// RenameSkippedReason is the reason a response gives when a start's rename was
// withheld for a caller who may not organize; the v1 routes' rename_skipped_reason.
const RenameSkippedReason = "permission denied: " + string(auth.PermLibraryOrganize)

// RenameWithheld reports whether stamping the params of a start (in, and
// stamped as StampApplyRename returned them) withheld a rename the library's
// auto_rename_on_apply setting would otherwise have done: the caller may not
// organize, the stamp recorded that, and the setting renames. The start
// routes answer with rename_skipped when it is true, as the v1 routes do, so a
// caller who asked for nothing is still told its files will not be renamed. A
// caller that stated rename:false itself is not told (it already knows), and
// the rule above never reads the setting: this is for the response only.
func RenameWithheld(in, stamped []byte, mayOrganize bool) bool {
	return !mayOrganize && !bytes.Equal(in, stamped) && metafetch.AutoRenamePolicy()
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

// StoredParamsRefusal is the registry's ResumeParamsGuard for the file-moving
// definitions: an automatic resume (the boot sweep, a scan stand-down's release)
// has no caller to ask, and re-serializes the stored params through a map when
// it merges the checkpoint, so it must not replay params that hold two keys
// differing only in case (opsregistry.CheckKeyCollisions), which that merge
// resolves the other way from the struct decode the permission check and the
// run use. It returns nil for any definition this package does not govern and
// for params without such a pair, and otherwise an error whose message is the
// reason the run is failed. defID is the canonical id, as FileMoveStartPermissions
// takes it.
func StoredParamsRefusal(defID string, params []byte) error {
	if !MovesFiles(defID) {
		return nil
	}
	if err := opsregistry.CheckKeyCollisions(params); err != nil {
		return fmt.Errorf("params with case-variant duplicate keys; restart it (%w)", err)
	}
	return nil
}

// MovesFiles reports whether defID (a canonical id or a native kind name) is a
// definition whose params can ask for a move or rename, the ones
// FileMoveStartPermissions judges.
func MovesFiles(defID string) bool {
	switch defID {
	case BatchSaveDefID, BatchSaveNativeKind,
		BulkWriteBackDefID, BulkWriteBackNativeKind,
		BatchApplyCachedDefID, BatchApplyCachedNativeKind,
		ApplyWhenScannedDefID, ApplyWhenScannedNativeKind:
		return true
	}
	return false
}

// RowPinnedBulkRefusal is the refusal of a batch-apply-cached start whose one
// request carries a row-origin pin beside other books: a row pin is one
// reviewer's approval of one book and lifts gates on the strength of that one
// look, so a request that names other books with it is a bulk apply wearing a
// row pin. Every route that starts the apply from params it was handed (the
// v1 route, the generic v2 trigger, ops v3 start) refuses it before it
// enqueues. The op's own Run cannot: its queued-run merge joins separate
// single-book row clicks into one run on purpose. nil for any other def and
// for a shape the def's own decode will refuse.
func RowPinnedBulkRefusal(defID string, params []byte) error {
	if defID != BatchApplyCachedDefID && defID != BatchApplyCachedNativeKind {
		return nil
	}
	var p struct {
		BookIDs []string                          `json:"book_ids"`
		Pins    map[string]metafetch.CandidatePin `json:"pins"`
	}
	if !decodeParams(params, &p) || len(p.BookIDs) <= 1 {
		return nil
	}
	if id, bad := metafetch.RowPinnedBook(p.Pins); bad {
		return fmt.Errorf("a row-origin pin (book %s) is only valid for a single-book apply; got %d books", id, len(p.BookIDs))
	}
	return nil
}
