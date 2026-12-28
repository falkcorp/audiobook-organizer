// file: internal/server/library_writeback_op_head_test.go
// guid: ce2139a3-8389-4f3a-8b9a-7fc4e28dc7aa

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterBulkWriteBackOp registers the "library.bulk-write-back" v2 OperationDef.
// The HTTP handler handleBulkWriteBack pre-filters books and passes the resulting
// book IDs as params; the Run func executes the actual tag-write work.
func (s *Server) RegisterBulkWriteBackOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bulkWriteBackDef())
}

// summarizeBulkWriteBackQueued reports the size of a queued bulk write-back.
// This op has no OriginalTotal to carry prior work across a resume, so the
// completed half is always zero and the total is simply what is queued.
func summarizeBulkWriteBackQueued(params json.RawMessage) (int, int, string) {
	p, ok := decodeQueuedParams[bulkWriteBackOpParams](params)
	if !ok {
		return 0, 0, ""
	}
	return formatQueuedBookSummary(0, len(p.BookIDs), "write back")
}

// bulkWriteBackDef is HEAD's definition; its rationale is on bulkWriteBackNative.
func (s *Server) bulkWriteBackDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              bulkWriteBackOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Bulk Tag Write-back",
		Description:     "Write metadata from the database back to audio file tags for a set of audiobooks.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		// RESUME AUDIT 2026-09-11 (a): keep ResumeRestart, and back it with a
		// real checkpoint. Until now the only checkpoint on this path was the v1
		// SaveCheckpoint inside runBulkWriteBack, keyed on a ULID minted per
		// attempt and never read back, so every restart rewrote every file from
		// the top of a six-hour run. Run now persists the remaining book ids as a
		// done-set (workers finish out of order, so a count or cursor would skip
		// stragglers) every bulkWriteBackCheckpointEvery books and once more on
		// cancel; resumeRestart overlays it onto params, and MergeQueuedParams
		// unions any newly queued books into that reduced set.
		ResumePolicy:      opsregistry.ResumeRestart,
		ConcurrencyKey:    bulkWriteBackOpID,
		MergeQueuedParams: mergeBulkWriteBackQueuedParams,
		SummarizeQueued:   summarizeBulkWriteBackQueued,
		Permissions:       []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:      []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run:               s.runBulkWriteBackOp,
	}
}

// runBulkWriteBackOp is the Run body of library.bulk-write-back. It is a named
// method rather than a closure so the resume test can drive it with a
// recording reporter and a cancelled context. It is the v2 shell over
// bulkWriteBackCore.
func (s *Server) runBulkWriteBackOp(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
	// No backup opt-out here: runBulkWriteBack applies tagger.WithoutBackup
	// itself (owner decision D69), so every caller of it gets it.
	var p bulkWriteBackOpParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return fmt.Errorf("bulk-write-back: decode params: %w", err)
		}
	}
	return bulkWriteBackCore(ctx, p, bulkWriteBackEnv{
		t7Env:     t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter),
		Writer:    headBulkWriteBackWriter{headT7Activity: headT7Activity{w: s.activityWriter}, s: s},
		StandDown: s.t7HeadMetadataStandDown(reporter),
	})
}
