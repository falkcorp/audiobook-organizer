// file: internal/plugins/maintenance/combine_journal_check_head_test.go
// guid: 0e806f67-98ca-4afe-a054-619bc653b213

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// runCombineJournalCheck is the v2 shell of maintenance.combine-journal-check.
// The two refusals before the check are HEAD's engine preconditions: no
// database, and a store that cannot read raw keys.
func (p *Plugin) runCombineJournalCheck(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	if _, ok := database.AsCapability[combineJournalKV](store); !ok {
		return fmt.Errorf("%s: store is %T, which cannot read combine journals", combineJournalCheckID, store)
	}
	_, err := combineJournalCheckCore(ctx, combineJournalCheckEnv{p.t6g3HeadBase(ctx, reporter, true)})
	return err
}
