// file: internal/plugins/maintenance/orphan_book_files_head_test.go
// version: 1.0.0
// guid: c01929b9-2a0e-4e7c-b27d-9ab1bb3e05e5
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

// orphanBookFilesCleanupDef registers the maintenance.orphan-book-files-cleanup
// OperationDef. It runs nightly during the maintenance window (02:15 daily) so
// it sits between purge-old-logs (02:00 Sun) and purge-deleted (03:00) without
// competing for the same minute. Report-only.
func (p *Plugin) orphanBookFilesCleanupDef() sdk.OperationDef {
	sched := "15 2 * * *" // 02:15 daily — nightly maintenance window
	return sdk.OperationDef{
		ID:              "maintenance.orphan-book-files-cleanup",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Orphan book_file scan",
		Description:     orphanBookFilesCleanupHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "maintenance.orphan-book-files-cleanup",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead},
		// Explicit so the def does not rely on the empty-means-settings.manage
		// default (08-X2); the scheduler now enqueues it nightly.
		Permissions: []auth.Permission{auth.PermSettingsManage},
		Run:         p.runOrphanBookFilesCleanup,
	}
}

func (p *Plugin) runOrphanBookFilesCleanup(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params OrphanBookFilesCleanupParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	// The delete refusal comes before the store is fetched, as at HEAD.
	if params.Delete {
		return errOrphanDeleteRemoved
	}
	env := orphanBookFilesCleanupEnv{t6g6Env: t6g6HeadEnv(reporter, false)}
	// A nil OpsStore leaves env.Store nil (a typed-nil adapter would hide it), so
	// the core's "database not initialized" check still fires.
	if store := p.deps.OpsStore(); store != nil {
		env.Store = t6g6HeadStore{OpsStore: store}
	}
	return orphanBookFilesCleanupCore(ctx, params, env)
}
