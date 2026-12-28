// file: internal/plugins/maintenance/clear_apply_rename_failures_head_test.go
// guid: db6e4153-3781-44ab-919d-f45e4e493592

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

type clearApplyRenameFailuresParams struct {
	// Apply must be explicitly true to clear. Default false = report only.
	Apply bool `json:"apply"`
	// BookIDs scopes the clear to specific books. Empty means every recorded
	// failure. Scoping matters: the common reason to run this is that ONE
	// classification looked wrong, and clearing the whole set would put every
	// genuinely-blocked book back into the retry loop the records exist to
	// break.
	BookIDs []string `json:"book_ids,omitempty"`
}

func (p *Plugin) clearApplyRenameFailuresDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.clear-apply-rename-failures",
		Preview:         sdk.PreviewSpec{Params: clearApplyRenameFailuresParams{}},
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: 10 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Clear apply rename-failure records",
		Description:     "Clears the durable rename-failure records the metadata apply pipeline writes for books whose rename was blocked by an unresolvable path collision. Those records make the apply skip a known-broken book instead of re-attempting it on every run, and they clear themselves when the blocking file changes or goes away — so run this only to undo a misclassification. Dry-run by default; apply=true blanks the records. Optional book_ids scopes it. Touches no files and no book_file rows.",
		// ResumeRequeue: it blanks records and skips ones already blank, so a re-run is idempotent.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.clear-apply-rename-failures",
		Cancellable:     true,
		Timeout:         10 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runClearApplyRenameFailures,
	}
}

// runClearApplyRenameFailures is the v2 shell of
// maintenance.clear-apply-rename-failures.
func (p *Plugin) runClearApplyRenameFailures(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params clearApplyRenameFailuresParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("clear-apply-rename-failures: no store")
	}
	env := clearApplyRenameFailuresEnv{p.t6g3HeadBase(ctx, reporter, params.Apply)}
	res, err := runClearApplyRenameFailuresCore(ctx, clearApplyRenameFailuresScope{BookIDs: params.BookIDs}, env)
	if err != nil {
		return err
	}
	// Persist the full row list on the operation record, the same way
	// reconcile.go and dedup_ops.go do, so a dry run's decisions are readable
	// afterwards rather than living only in the log.
	//
	// This wrote via store.UpdateOperationResultData(ctxOpID(ctx), ...), which
	// resolves a v1 `operation:` row that no live op has, so it always returned
	// "operation not found". Here the error was only logged, so the failure was
	// invisible: every run reported success while the result data it promises
	// was never stored. Now it goes to the run's own v2 row.
	if err := opsregistry.ReporterSetResult(reporter, res); err != nil {
		env.Log(slog.LevelWarn, fmt.Sprintf("could not persist result data: %v", err))
	}
	return nil
}
