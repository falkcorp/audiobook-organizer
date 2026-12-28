// file: internal/plugins/maintenance/orphan_book_files_repoint_plan_head_test.go
// guid: ba6e439b-1075-44e2-8f31-8b52a0660e94

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func (p *Plugin) orphanBookFilesRepointPlanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.orphan-book-files-repoint-plan",
		Timeout: 30 * time.Minute,
		Run:     p.runOrphanBookFilesRepointPlan,
	}
}

func (p *Plugin) runOrphanBookFilesRepointPlan(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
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
