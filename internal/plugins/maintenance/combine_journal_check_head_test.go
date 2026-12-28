// file: internal/plugins/maintenance/combine_journal_check_head_test.go
// guid: 0e806f67-98ca-4afe-a054-619bc653b213

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) combineJournalCheckDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          combineJournalCheckID,
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Combine journal readability check",
		Description: "Lists the combine-journal rows that cannot be decoded, with their store keys. " +
			"The purge refuses while any exist, because such a row may be an undo that still needs a " +
			"trashed book and cannot say which. Fails (naming the keys) when any is found. REPORT-ONLY: " +
			"modifies nothing; fix or remove the rows by hand, then purge again.",
		// ResumeRequeue: report-only, so a re-run after a restart is safe.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  combineJournalCheckID,
		Cancellable:     false,
		Timeout:         10 * time.Minute,
		// READ ONLY: never requests CapLibraryWrite.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead},
		Run:          p.runCombineJournalCheck,
	}
}

// runCombineJournalCheck is the v2 shell of maintenance.combine-journal-check.
// The two refusals before the check are HEAD's engine preconditions: no
// database, and a store that cannot read raw keys.
func (p *Plugin) runCombineJournalCheck(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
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
