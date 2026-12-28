// file: internal/server/batch_apply_refusal_reset_op_head_test.go
// guid: e8b61075-893d-42ad-b525-5034cf82c39b
//
// metadata.batch-apply-refusals-reset forgets the structural refusals that
// metadata.batch-apply-cached remembers (batch_apply_refusal.go), so the next
// batch evaluates those books again.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"

	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// resetApplyRefusals counts, and unless dryRun deletes, the refusal records of
// bookIDs (all of them when empty). It returns how many records matched.
func resetApplyRefusals(ctx context.Context, kv database.RawKVStore, bookIDs []string, dryRun bool) (int, error) {
	return resetApplyRefusalsVia(ctx, kv, kv, bookIDs, dryRun)
}

// RegisterBatchApplyRefusalsResetOp registers metadata.batch-apply-refusals-reset.
// It is a sibling op rather than a param of metadata.batch-apply-cached because
// that op's params travel through MergeQueuedParams and the checkpoint overlay,
// where a "reset" key would survive a resume and change what a restarted batch
// does.
func (s *Server) RegisterBatchApplyRefusalsResetOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.batchApplyRefusalsResetDef())
}

// batchApplyRefusalsResetParams is the params of the reset op.
type batchApplyRefusalsResetParams struct {
	// DryRun / DryRunCamel are the two spellings of the mode; omitted is a
	// preview (opmode.ResolveDryRun).
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
	// BookIDs limits the reset to these books. Empty forgets every record.
	BookIDs []string `json:"book_ids,omitempty"`
}

// batchApplyRefusalsResetDef is HEAD's definition; its rationale is on batchApplyRefusalsResetNative.
func (s *Server) batchApplyRefusalsResetDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      batchApplyRefusalsResetOpID,
		Timeout: 30 * time.Minute,
		Preview: previewtest.PreviewSpec{Params: batchApplyRefusalsResetParams{}},
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			var p batchApplyRefusalsResetParams
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &p); err != nil {
					return fmt.Errorf("%s: invalid params: %w", batchApplyRefusalsResetOpID, err)
				}
			}
			dryRun, err := opmode.ResolveDryRun(batchApplyRefusalsResetOpID, p.DryRun, p.DryRunCamel)
			if err != nil {
				return err
			}
			env := batchApplyRefusalsResetEnv{t7Env: t7HeadEnv(reporter, !dryRun)}
			if kv := s.storeForWiring(); kv != nil {
				env.Store = kv
				env.Writer = headBatchApplyRefusalsResetWriter{kv: kv}
			}
			return batchApplyRefusalsResetCore(ctx, batchApplyRefusalsResetNativeParams{BookIDs: p.BookIDs}, env)
		},
	}
}
