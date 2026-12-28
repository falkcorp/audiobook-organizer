// file: internal/server/batch_save_op_head_test.go
// guid: faefd30c-9b18-4620-97e5-36787cceb01e

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterBatchSaveToFilesOp registers the "metadata.batch-save" v2 OperationDef.
func (s *Server) RegisterBatchSaveToFilesOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.batchSaveDef())
}

// summarizeBatchSaveQueued reports the size of a queued batch save. Like
// bulk-write-back and unlike batch-apply-cached these params carry no
// OriginalTotal, so there is no prior-attempt half to report.
func summarizeBatchSaveQueued(params json.RawMessage) (int, int, string) {
	p, ok := decodeQueuedParams[batchSaveOpParams](params)
	if !ok {
		return 0, 0, ""
	}
	return formatQueuedBookSummary(0, len(p.BookIDs), "save")
}

// batchSaveDef is HEAD's definition; its rationale is on batchSaveNative.
func (s *Server) batchSaveDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      batchSaveOpID,
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p batchSaveOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("batch-save: decode params: %w", err)
				}
			}
			return batchSaveCore(ctx, p, batchSaveEnv{
				t7Env:     t7HeadEnv(reporter, true),
				Writer:    headBatchSave{s: s},
				StandDown: s.t7HeadMetadataStandDown(reporter),
				LockBook:  s.lockApplyBook,
			})
		},
	}
}
