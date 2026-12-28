// file: internal/server/batch_apply_op_head_test.go
// guid: c2753038-c53f-4799-8869-3d88992de82b

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterBatchApplyFromCacheOp registers the "metadata.batch-apply-cached" op.
//
// Why this exists at all: BatchApplyFromCache used to do the whole batch inline
// in the gin request goroutine. It was already parallel (errgroup at
// batchApplyConcurrency) and already pushed the file work to the I/O pool, so
// the problem was never a missing worker pool — it was the REQUEST DURATION. A
// 250-book apply measured 2m0s on production. Go's HTTP server does not kill a
// handler when the client disconnects, and ApplyMetadataCandidate takes no
// context, so the browser timed out, the UI reported "session expired, nothing
// was applied", and the server kept applying for another minute. The user was
// told the opposite of what happened.
//
// As an op it gets the three things the inline version could not have: a real
// ctx that cancels, a progress stream the UI can poll, and the registry
// watchdog. The handler now returns an op id in milliseconds.
func (s *Server) RegisterBatchApplyFromCacheOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.batchApplyDef())
}

// summarizeBatchApplyQueued reports the size of a queued batch apply, so a run
// waiting behind its own ConcurrencyKey says how many books it covers instead
// of only "Waiting to start…".
//
// It matters most for exactly this op. mergeBatchApplyQueuedParams keeps
// unioning newly approved books into the row while it waits, so the number both
// starts invisible and then grows; and the op's own Run reports
// UpdateProgress(priorDone, originalTotal) only once it starts, which for a
// four-hour serialized job can be a long time after the user asked.
//
// The counts deliberately match what Run reports on its first tick, so the
// numbers do not jump when the op finally starts.
func summarizeBatchApplyQueued(params json.RawMessage) (int, int, string) {
	p, ok := decodeQueuedParams[batchApplyOpParams](params)
	if !ok {
		return 0, 0, ""
	}
	return formatQueuedBookSummary(p.completed(), len(p.BookIDs), "apply")
}

// batchApplyMinCheckpointInterval arms the registry watchdog's uncheckpointed
// strike path, which is gated on ResumePolicy == ResumeRestart AND a nonzero
// MinCheckpointInterval (registry/watchdog.go). Leaving it zero would mean a
// hung run is never struck — the silent half of declaring a resume policy.
//
// Sized from the WORST case, not the average: PerItemTimeout is 3 minutes and
// WriteBackWorkers can be configured down to 1, so batchApplyCheckpointEvery
// books can legitimately take 30 minutes with no checkpoint in between. A
// tighter value would strike healthy long-running batches, which is how the
// strike path came to fire spuriously for every ResumeRestart job before it was
// sharpened.
const batchApplyMinCheckpointInterval = 45 * time.Minute

// batchApplyDef is HEAD's definition; its rationale is on batchApplyNative.
func (s *Server) batchApplyDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              batchApplyCachedOpID,
		Liveness:        opsregistry.LivenessRunItems,
		Plugin:          "metadata",
		DisplayName:     "Apply Metadata",
		Description:     "Apply the highest-scored cached metadata candidate to each of a set of books, optionally writing tags back into the audio files.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		ResumePolicy:    opsregistry.ResumeRestart,
		// Non-zero is REQUIRED alongside ResumeRestart, not optional decoration
		// — see the constant.
		MinCheckpointInterval: batchApplyMinCheckpointInterval,
		ConcurrencyKey:        batchApplyCachedOpID,
		MergeQueuedParams:     mergeBatchApplyQueuedParams,
		// A merged run applies every request under the first one's actor:
		// another user's pins (row pins lift gates) must never ride on it.
		DedupeSameActorOnly: true,
		SummarizeQueued:     summarizeBatchApplyQueued,
		Permissions:         []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:        []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p batchApplyOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("batch-apply-cached: decode params: %w", err)
				}
			}
			return batchApplyCore(ctx, p, batchApplyEnv{
				t7Env:     t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter),
				Writer:    headBatchApply{s: s},
				StandDown: s.t7HeadMetadataStandDown(reporter),
			})
		},
	}
}
