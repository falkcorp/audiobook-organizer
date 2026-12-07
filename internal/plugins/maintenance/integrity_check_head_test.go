// file: internal/plugins/maintenance/integrity_check_head_test.go
// version: 1.0.0
// guid: caad8633-4809-4d12-940f-9874b6f06bbc
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// integrityCheckDef registers the maintenance.file-integrity-check
// OperationDef. It runs nightly during the maintenance window (02:30 daily),
// between orphan-book-files-cleanup (02:15) and purge-deleted (03:00), without
// competing for the same minute.
func (p *Plugin) integrityCheckDef() sdk.OperationDef {
	sched := "30 2 * * *" // 02:30 daily — nightly maintenance window
	return sdk.OperationDef{
		ID:              "maintenance.file-integrity-check",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "File integrity check",
		Description:     "Flags book_file rows where file_hash differs from original_file_hash with no AO tag-write on record (post_metadata_hash empty) — a candidate for external modification or bit-rot. Report-only; takes no action.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "maintenance.file-integrity-check",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead},
		// Explicit so the def does not rely on the empty-means-settings.manage
		// default (08-X2); the scheduler now enqueues it nightly.
		Permissions: []auth.Permission{auth.PermSettingsManage},
		Run:         p.runIntegrityCheck,
	}
}

// runIntegrityCheck is the v2 shell around runIntegrityCheckCore (rule R2 item 2).
func (p *Plugin) runIntegrityCheck(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err := p.runIntegrityCheckCore(ctx, struct{}{}, integrityCheckEnv{
		t6g4Base: t6g4HeadBase(reporter, true, headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}
