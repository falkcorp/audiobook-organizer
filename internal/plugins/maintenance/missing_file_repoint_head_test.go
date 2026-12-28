// file: internal/plugins/maintenance/missing_file_repoint_head_test.go
// guid: f33525d8-9044-4a5b-95f3-d41623b6363d

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) missingFileRepointDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.missing-file-repoint",
		Preview:     sdk.PreviewSpec{Params: missingFileRepointParams{}},
		DisplayName: "Repoint missing book files to their real path",
		Description: "Rewrites book_file.FilePath for rows whose recorded path is gone but whose bytes " +
			"exist on disk under the flattened/padded name. NEVER deletes a row. Default dry-run; " +
			"pass {\"apply\": true} to write. Refuses any row whose target is ambiguous or already " +
			"claimed by another row.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.missing-file-repoint",
		// Declared write-set (dispatcher Gate 3b): never runs beside another op
		// that rewrites book_file rows, e.g. maintenance.fs-regroup-xml, which
		// looks a path up and then creates a row for it.
		Writes: []sdk.Resource{sdk.ResBookFiles},
		// ResumeRequeue, matching missing-file-audit and missing-file-repair: an apply
		// interrupted by a restart re-runs from the start. That is cheap and safe (a
		// repointed row is no longer missing, so it is simply not selected again, and
		// its target is claimed so no second row can take it).
		ResumePolicy: sdk.ResumeRequeue,
		// LivenessRunItems: both work phases go through registry.RunItems, which
		// stamps progress per item. No ProgressTimeout, matching missing-file-audit
		// and missing-file-repair -- they share this op's exact prologue
		// (GetAllBookFilesCore over every row before the first tick) and the audit
		// has completed against the real 532,296-row library, so the silent window
		// fits inside the 5m default. Note the watchdog accrues stuck-time from
		// StartedAt when an op has never reported (R-2), so that prologue is NOT
		// free: if this op ever grows heavier pre-RunItems work, it needs an
		// explicit ProgressTimeout or it will be canceled as "never_reported".
		Liveness: sdk.LivenessRunItems,
		// CapLibraryWrite: this op mutates book_file rows (FilePath only).
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		// Declared explicitly, not left to the default: the retired
		// repair-missing-files job (04-P14e) was gated on settings.manage, and the
		// generic operations endpoint already holds a def with no Permissions to
		// settings.manage (defPermissionsHeld), so declaring it changes no effective
		// access; it just states the gate on the def itself.
		Permissions: []auth.Permission{auth.PermSettingsManage},
		// 4h, the retired job's budget (maintenance.DefaultPolicy). The undeclared
		// default is 120 minutes, which would be a regression for the job's callers on
		// a full-library pass over a NAS. LivenessRunItems is a stall watchdog, not a
		// run-length bound, so it does not substitute for this.
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runMissingFileRepoint(ctx, raw, reporter)
		},
	}
}

// runMissingFileRepoint is the v2 shell: HEAD's strict params decode and its
// "database not initialized" check, then the shared core.
func (p *Plugin) runMissingFileRepoint(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params missingFileRepointParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("missing-file-repoint: decode params: %w", err)
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := missingFileRepointEnv{
		t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply),
		Items:    t6g5HeadItems(reporter),
		Lease:    p.t6g5HeadLease(reporter),
	}
	_, err := runMissingFileRepointCore(ctx, params, env)
	return err
}
