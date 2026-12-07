// file: internal/plugins/maintenance/booksig_recovery_audit_head_test.go
// version: 1.0.0
// guid: ff7c2afe-0fa4-47ce-847a-2263d12fd6b1
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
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

func (p *Plugin) bookSigRecoveryAuditDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              t6g2BookSigRecoveryAuditID,
		Preview:         sdk.PreviewSpec{Params: bookSigRecoveryAuditParams{}},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2BookSigRecoveryAuditTitle,
		Description:     t6g2BookSigRecoveryAuditHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  t6g2BookSigRecoveryAuditID,
		Cancellable:     true,
		Isolate:         false,
		Timeout:         60 * time.Minute,
		Schedule:        nil,
		// Apply mode (dryRun=false) writes recovered fields back, so this op
		// needs both read and write capabilities; the dry-run path itself
		// never writes.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runBookSigRecoveryAudit,
	}
}

func (p *Plugin) runBookSigRecoveryAudit(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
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
