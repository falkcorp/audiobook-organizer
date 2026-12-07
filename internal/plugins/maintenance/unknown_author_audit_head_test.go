// file: internal/plugins/maintenance/unknown_author_audit_head_test.go
// version: 1.0.0
// guid: ed9f1b33-f26b-4273-846a-0cb99eb27061
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) unknownAuthorAuditDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.unknown-author-audit",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Unknown Author path census",
		Description:     unknownAuthorAuditHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.unknown-author-audit",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		// 🔴 READ ONLY. No CapLibraryWrite is ever requested.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runUnknownAuthorAudit,
	}
}

func (p *Plugin) runUnknownAuthorAudit(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params unknownAuthorAuditParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}

	env := unknownAuthorAuditEnv{t6g7Env: t6g7HeadEnv(reporter, false), Store: store}
	report, err := unknownAuthorAuditCore(ctx, params, env)
	if err != nil {
		return err
	}
	unknownAuthorAuditLog(env.t6g7Env, report)
	return nil
}
