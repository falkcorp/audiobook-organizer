// file: internal/plugins/maintenance/version_group_primary_repair_head_test.go
// version: 1.0.0
// guid: 5c3781b4-49b4-46b1-9b60-e02379c1b8a5
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) versionGroupPrimaryRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID: "maintenance.version-group-primary-repair",
		// AnyFamilyWrites: Run writes when apply OR dry_run==false says so
		// (vgPrimaryRepairParams.resolveWrite), not only when both do.
		Preview:         sdk.PreviewSpec{Params: vgPrimaryRepairParams{}, AnyFamilyWrites: true},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Version-group primary repair",
		Description:     vgPrimaryRepairHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.version-group-primary-repair",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runVersionGroupPrimaryRepair,
	}
}

// parseVGPrimaryRepairParams is Run's decode, named so the preview
// behaviour test decodes /api/v3/ops's params exactly as a run does.
func parseVGPrimaryRepairParams(rawParams json.RawMessage) (vgPrimaryRepairParams, error) {
	var params vgPrimaryRepairParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return params, fmt.Errorf("parse params: %w", err)
		}
	}
	return params, nil
}

func (p *Plugin) runVersionGroupPrimaryRepair(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	params, err := parseVGPrimaryRepairParams(rawParams)
	if err != nil {
		return err
	}
	prober, perr := versionprimary.FFprobeChapterCounter()
	if perr != nil {
		_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
			"version-group-primary-repair: ffprobe unavailable (%v); chapter counts come from the chapter table", perr))
		prober = nil
	}
	report, err := p.versionGroupPrimaryRepair(ctx, p.deps, params, config.Snapshot().RootDir, prober, reporter)
	if report != nil {
		if serr := registry.ReporterSetResult(reporter, report); serr != nil {
			reporter.Logger().Warn("version-group-primary-repair: report not persisted", "err", serr)
		}
	}
	return err
}

func (p *Plugin) versionGroupPrimaryRepair(ctx context.Context, st vgPrimaryStores, params vgPrimaryRepairParams, rootDir string,
	prober versionprimary.ChapterProber, reporter sdk.Reporter) (*vgRepairReport, error) {
	return versionGroupPrimaryRepairIn(ctx, st, params, rootDir, prober,
		func(live bool) t6g7Env { return t6g7HeadEnv(reporter, live) }, p.vgPrimaryHeadStandDown(reporter))
}

// vgPrimaryHeadStandDown is HEAD's stand-down for an apply: the scan is paused
// through the stand-down and a scan that will not park yet is waited out
// (repairs.AcquireStandDownWaiting), not refused.
func (p *Plugin) vgPrimaryHeadStandDown(rep sdk.Reporter) func(ctx context.Context, reason string) (t6g7Hold, error) {
	return func(ctx context.Context, reason string) (t6g7Hold, error) {
		opID := registry.ReporterOpID(rep)
		release, held, err := repairs.AcquireStandDownWaiting(ctx, p.deps, opID, reason, rep, p.standDownWait)
		if err != nil {
			return t6g7Hold{}, err
		}
		return t6g7Hold{
			Lost:    func() bool { return scanStandDownLostForApply(p.deps, opID, held) },
			Release: release,
		}, nil
	}
}
