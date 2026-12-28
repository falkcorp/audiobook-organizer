// file: internal/plugins/maintenance/mark_missing_files_head_test.go
// guid: f489cdb7-e4b5-474b-8669-b6b94a4fc280

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) markMissingFilesDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.mark-missing-files",
		Preview:     sdk.PreviewSpec{Params: markMissingParams{}},
		DisplayName: "Mark missing book files (reconcile the Missing flag)",
		Description: "Stats every book_file row and reconciles its stored Missing flag with disk: sets " +
			"Missing=true where the bytes are gone, clears it where they are present again. This is what " +
			"makes the dashboard's Broken Files counter true (it reads the flag, not a live stat). WRITES " +
			"only the Missing boolean — never moves or deletes anything. Default dry-run; pass {\"apply\": " +
			"true} to write. On apply it cooperatively stands the library scanner down for the write phase " +
			"(PR #3080) and re-stats each row before writing, so a concurrent scan can no longer clobber the write.",
		DefaultPriority: sdk.PriorityLow,
		// Its OWN ConcurrencyKey, like every other maintenance op. It deliberately
		// does NOT share "library.scan"'s key and declares no Writes: library.scan
		// declares no Writes either, so a Writes conflict-set would gate against
		// nothing (Gate 3b is Writes∩Writes). The scan/apply interlock is the runtime
		// scan stand-down — see the SCAN INTERLOCK note at the top of this file.
		ConcurrencyKey: "maintenance.mark-missing-files",
		// ResumeRequeue, matching the other missing-file ops: an apply interrupted by a
		// restart re-runs from the start. That is safe — a boolean reconcile that
		// re-stats before each write, so a reconciled row is simply not flipped again.
		ResumePolicy: sdk.ResumeRequeue,
		Liveness:     sdk.LivenessRunItems,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		// Declared explicitly, not left to the default: this op WRITES the Missing flag
		// on every book_file row. The retired job it replaced
		// (maintenance.fix-book-file-paths, 04-P14d) was gated on settings.manage, and
		// the generic operations endpoint already holds a def with no Permissions to
		// settings.manage (defPermissionsHeld), so declaring it changes no effective
		// access; it just states the gate on the def itself.
		Permissions: []auth.Permission{auth.PermSettingsManage},
		// 4h, the retired job's budget (maintenance.DefaultPolicy). The undeclared
		// default is 120 minutes, which is a regression for the job's callers: the
		// stat sweep covers every book_file row of a ~726k-row library over a NAS,
		// and an apply then re-stats and rewrites each flipped book.
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runMarkMissingFiles(ctx, raw, reporter)
		},
	}
}

// runMarkMissingFiles is the v2 shell: HEAD's strict params decode and its
// "database not initialized" check, then the shared core.
func (p *Plugin) runMarkMissingFiles(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params markMissingParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("mark-missing-files: decode params: %w", err)
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := markMissingFilesEnv{
		t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply),
		Items:    t6g5HeadItems(reporter),
		Lease:    p.t6g5HeadLease(reporter),
	}
	_, err := runMarkMissingFilesCore(ctx, params, env)
	return err
}
