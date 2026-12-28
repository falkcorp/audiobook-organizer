// file: internal/plugins/maintenance/booksig_recovery_audit_head_test.go
// guid: ff7c2afe-0fa4-47ce-847a-2263d12fd6b1

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

// bookSigRecoveryAuditParams controls the audit/restore. DryRun defaults to
// true (safe default); callers must explicitly pass dryRun=false to write.
type bookSigRecoveryAuditParams struct {
	// DryRun defaults to TRUE when omitted (opmode.ResolveDryRun): a request
	// that states no mode is a preview. dry_run is accepted as an alias, and
	// sending both with different values is refused rather than guessed.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
}

func (p *Plugin) bookSigRecoveryAuditDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      t6g2BookSigRecoveryAuditID,
		Preview: previewtest.PreviewSpec{Params: bookSigRecoveryAuditParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runBookSigRecoveryAudit,
	}
}

func (p *Plugin) runBookSigRecoveryAudit(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params bookSigRecoveryAuditParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(t6g2BookSigRecoveryAuditID, params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}
	env := headT6G2Wire(headT6G2Env(p, reporter), p, p.deps.OpsStore())
	_, err = runBookSigRecoveryAuditCore(ctx, dryRun, env)
	return err
}
