// file: internal/server/library_writeback_op_head_test.go
// guid: ce2139a3-8389-4f3a-8b9a-7fc4e28dc7aa

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterBulkWriteBackOp registers the "library.bulk-write-back" v2 OperationDef.
// The HTTP handler handleBulkWriteBack pre-filters books and passes the resulting
// book IDs as params; the Run func executes the actual tag-write work.
func (s *Server) RegisterBulkWriteBackOp(reg *headops.Registry) error {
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
func (s *Server) bulkWriteBackDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      bulkWriteBackOpID,
		Timeout: 6 * time.Hour,
		Run:     s.runBulkWriteBackOp,
	}
}

// runBulkWriteBackOp is the Run body of library.bulk-write-back. It is a named
// method rather than a closure so the resume test can drive it with a
// recording reporter and a cancelled context. It is the v2 shell over
// bulkWriteBackCore.
func (s *Server) runBulkWriteBackOp(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
