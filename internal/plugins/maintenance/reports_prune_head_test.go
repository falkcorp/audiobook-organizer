// file: internal/plugins/maintenance/reports_prune_head_test.go
// guid: c48f5d65-13bd-46a3-94da-72214c10d849

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

// reportsPruneDef removes old per-run TSV reports from {RootDir}/.reports.
//
// WHY. backfill-file-hashes writes one report per run named for its op id (about
// 100 MB for a full-library run) and the other report ops write one per run;
// nothing removed them, so the directory grew without bound on the library
// volume.
//
// RETENTION. Per op kind, the newest keep_per_kind (3) reports are kept, and
// anything younger than max_age_days (14) is kept. A file goes only when it is
// both outside the newest N of its kind and older than the age.
//
// SAFETY. Only regular files (Lstat; a symlink is never followed or removed)
// whose name is "<known kind>-<id>.tsv"; never a name containing ".pending";
// never a file whose id is a queued or running operation; never a path outside
// the cleaned {RootDir}/.reports. An unreadable queue or an unusable root
// refuses the run.
func (p *Plugin) reportsPruneDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      ReportsPruneDefID,
		Preview: previewtest.PreviewSpec{Params: ReportsPruneParams{}},
		Timeout: time.Hour,
		Run:     p.runReportsPrune,
	}
}

func (p *Plugin) runReportsPrune(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params ReportsPruneParams
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("reports-prune: invalid params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(ReportsPruneDefID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := reportsPruneEnv{t6g7Env: t6g7HeadEnv(reporter, !dryRun), RootDir: p.deps.RootDir}
	if d, ok := p.deps.(reportsPruneDeps); ok && d.q != nil {
		env.LiveRunIDs = d.q.liveRunIDs
	}
	_, err = reportsPruneCore(ctx, params.KeepPerKind, params.MaxAgeDays, dryRun, env)
	return err
}
