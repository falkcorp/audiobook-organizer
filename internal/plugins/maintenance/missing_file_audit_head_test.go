// file: internal/plugins/maintenance/missing_file_audit_head_test.go
// guid: e988f792-2647-42ec-a778-23d0373b3a03

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) missingFileAuditDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.missing-file-audit",
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Missing file audit",
		Description: "Stats every book_file row's path and reports which point at bytes that are " +
			"no longer on disk — the cause of 'file not found' on download. Reports totals, a " +
			"per-book breakdown (fully broken / partially broken / intact) and a breakdown of " +
			"missing paths by tree. REPORT-ONLY: takes no action and modifies nothing. Pass " +
			"path_prefix to restrict the sweep to one tree.",
		// ResumeRequeue: read-only, so a re-run is just the stat sweep again.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.missing-file-audit",
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// 🔴 READ ONLY. The op cannot write even if a future edit tried to: it never
		// requests CapLibraryWrite. That is the guarantee that makes it safe to run
		// against production at any time, including mid-scan.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runMissingFileAudit,
	}
}

func (p *Plugin) runMissingFileAudit(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	// Decode first: a bad body must fail the op before the store is touched.
	var params missingFileAuditParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("missing-file-audit: parse params: %w", err)
	}

	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}

	env := missingFileAuditEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, false), Items: t6g5HeadItems(reporter)}
	_, err := runMissingFileAuditCore(ctx, params, env)
	return err
}
