// file: internal/plugins/maintenance/orphan_book_files_head_test.go
// guid: c01929b9-2a0e-4e7c-b27d-9ab1bb3e05e5

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// orphanBookFilesCleanupDef registers the maintenance.orphan-book-files-cleanup
// OperationDef. It runs nightly during the maintenance window (02:15 daily) so
// it sits between purge-old-logs (02:00 Sun) and purge-deleted (03:00) without
// competing for the same minute. Report-only.
func (p *Plugin) orphanBookFilesCleanupDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.orphan-book-files-cleanup",
		Timeout: 30 * time.Minute,
		Run:     p.runOrphanBookFilesCleanup,
	}
}

func (p *Plugin) runOrphanBookFilesCleanup(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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
