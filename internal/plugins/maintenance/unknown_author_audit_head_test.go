// file: internal/plugins/maintenance/unknown_author_audit_head_test.go
// guid: ed9f1b33-f26b-4273-846a-0cb99eb27061

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) unknownAuthorAuditDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.unknown-author-audit",
		Timeout: 30 * time.Minute,
		Run:     p.runUnknownAuthorAudit,
	}
}

func (p *Plugin) runUnknownAuthorAudit(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
