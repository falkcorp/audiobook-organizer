// file: internal/plugins/maintenance/orphan_book_files_repoint_plan_head_test.go
// version: 1.0.0
// guid: ba6e439b-1075-44e2-8f31-8b52a0660e94
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) orphanBookFilesRepointPlanDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.orphan-book-files-repoint-plan",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Orphan book_file repoint plan (dry run)",
		Description:     orphanBookFilesRepointPlanHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.orphan-book-files-repoint-plan",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead},
		Run:             p.runOrphanBookFilesRepointPlan,
	}
}

func (p *Plugin) runOrphanBookFilesRepointPlan(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	ops := p.deps.OpsStore()
	if ops == nil {
		return fmt.Errorf("database not initialized")
	}
	planStore, ok := any(ops).(orphanRepointPlanStore)
	if !ok {
		return fmt.Errorf("store %T lacks the lookups the repoint plan needs", ops)
	}
	env := orphanBookFilesRepointPlanEnv{
		t6g6Env: t6g6HeadEnv(reporter, false),
		Store:   t6g6HeadOrphanRepointPlanStore{t6g6HeadStore: t6g6HeadStore{OpsStore: ops}, plan: planStore},
	}
	// HEAD's planner runs its own errgroup, not the registry's RunItems.
	env.Items = t6g6ErrgroupItems
	_, err := orphanBookFilesRepointPlanCore(ctx, env)
	return err
}

// t6g6HeadOrphanRepointPlanStore is HEAD's store for the plan: the ops
// store for the scan, and the asserted view of the same store for the lookups
// OpsStore does not carry.
type t6g6HeadOrphanRepointPlanStore struct {
	t6g6HeadStore
	plan orphanRepointPlanStore
}

func (s t6g6HeadOrphanRepointPlanStore) GetBookByID(id string) (*database.Book, error) {
	return s.plan.GetBookByID(id)
}
func (s t6g6HeadOrphanRepointPlanStore) BookFilesAtPath(path string) ([]database.BookFile, error) {
	return s.plan.BookFilesAtPath(path)
}
func (s t6g6HeadOrphanRepointPlanStore) LiveBookIDsAtPath(path string) ([]string, error) {
	return s.plan.LiveBookIDsAtPath(path)
}
func (s t6g6HeadOrphanRepointPlanStore) BookAtPathIndexBuilt() (bool, error) {
	return s.plan.BookAtPathIndexBuilt()
}
func (s t6g6HeadOrphanRepointPlanStore) GetBookTombstone(id string) (*database.Book, error) {
	return s.plan.GetBookTombstone(id)
}
func (s t6g6HeadOrphanRepointPlanStore) GetBooksByVersionGroup(groupID string) ([]database.Book, error) {
	return s.plan.GetBooksByVersionGroup(groupID)
}
