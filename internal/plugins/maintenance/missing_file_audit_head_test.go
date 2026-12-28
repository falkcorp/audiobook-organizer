// file: internal/plugins/maintenance/missing_file_audit_head_test.go
// guid: e988f792-2647-42ec-a778-23d0373b3a03

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) missingFileAuditDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.missing-file-audit",
		Timeout: 2 * time.Hour,
		Run:     p.runMissingFileAudit,
	}
}

func (p *Plugin) runMissingFileAudit(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
