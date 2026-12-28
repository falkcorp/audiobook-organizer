// file: internal/plugins/maintenance/kinds_t6_g7_head_test.go
// guid: a3fada5c-0954-4c47-ae91-1d0f5b76373e

package maintenance

import (
	"context"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// t6g7HeadEnv fills the env from HEAD's Reporter.
func t6g7HeadEnv(rep opsregistry.Reporter, live bool) t6g7Env {
	return t6g7Env{
		Live: live,
		Log: func(level slog.Level, msg string, attrs ...slog.Attr) {
			_ = rep.Log(level, msg, attrs...)
		},
		Progress: func(current, total int, msg string) {
			_ = rep.UpdateProgress(current, total, msg)
		},
		Canceled:  rep.IsCanceled,
		Logger:    rep.Logger(),
		OpID:      taskkit.OpID(rep),
		Items:     t6g7HeadItems(rep),
		SetResult: func(v any) error { return headops.ReporterSetResult(rep, v) },
		SetItem:   rep.SetCurrentItem,
		Touch:     func() { taskkit.TouchLiveness(rep) },
		Reporter:  rep,
	}
}

// t6g7HeadHold is HEAD's hold (headops.HoldScanStandDown over the plugin's
// scan controller).
func (p *Plugin) t6g7HeadHold(reporter sdk.Reporter) t6g7HoldFunc {
	return func(ctx context.Context, reason string) (t6g7Held, error) {
		h, err := headops.HoldScanStandDown(ctx, p.deps, reporter, reason)
		if err != nil {
			return t6g7Held{}, err
		}
		return t6g7Held{Ctx: h.Context(), Progress: newOpsAdapter(h.Reporter()), Finish: h.Finish}, nil
	}
}

// t6g7HeadStandDown is HEAD's stand-down (acquireScanStandDownForApply over the
// plugin's scan controller).
func t6g7HeadStandDown(scan ScanController, rep sdk.Reporter) func(ctx context.Context, reason string) (t6g7Hold, error) {
	return func(ctx context.Context, reason string) (t6g7Hold, error) {
		holderID, held, release, err := acquireScanStandDownForApply(ctx, scan, rep, reason)
		if err != nil {
			return t6g7Hold{}, err
		}
		return t6g7Hold{
			Lost:    func() bool { return scanStandDownLostForApply(scan, holderID, held) },
			Release: release,
		}, nil
	}
}
