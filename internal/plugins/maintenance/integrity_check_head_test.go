// file: internal/plugins/maintenance/integrity_check_head_test.go
// guid: caad8633-4809-4d12-940f-9874b6f06bbc

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// integrityCheckDef registers the maintenance.file-integrity-check
// OperationDef. It runs nightly during the maintenance window (02:30 daily),
// between orphan-book-files-cleanup (02:15) and purge-deleted (03:00), without
// competing for the same minute.
func (p *Plugin) integrityCheckDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.file-integrity-check",
		Timeout: 30 * time.Minute,
		Run:     p.runIntegrityCheck,
	}
}

// runIntegrityCheck is the v2 shell around runIntegrityCheckCore (rule R2 item 2).
func (p *Plugin) runIntegrityCheck(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := p.runIntegrityCheckCore(ctx, struct{}{}, integrityCheckEnv{
		t6g4Base: t6g4HeadBase(reporter, true, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}
