// file: internal/plugins/maintenance/series_denumber_op_head_test.go
// version: 1.0.0
// guid: d804b600-d1a4-4e27-99f0-647046b88b0e
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) seriesDenumberDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.series-denumber",
		Preview:     sdk.PreviewSpec{Params: SeriesDenumberParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Merge series that carry a book number in their name",
		Description: seriesDenumberHelp,
		// ResumeRestart with a checkpoint (run_cap.go). A from-zero restart
		// recomputes the plan from the current series table, and the
		// already-merged series are gone from it, so the merges themselves do
		// not repeat. What broke a plain restart (RESUME AUDIT 2026-09-11 (b),
		// when this was made ResumeDrop) is fixed by the checkpoint: Limit caps
		// the APPLY set over every attempt, so a canary of 10 interrupted after
		// 4 applies 6 more on resume, not the NEXT 10; and a resumed attempt
		// appends its report and its .applied outcomes to the first attempt's,
		// so the audit trail of the series that attempt merged is kept.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.series-denumber",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		ProgressTimeout: 30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		// Writes: the apply moves books between series and creates and deletes
		// series rows. The dispatcher's write-set gate keeps ops whose declared
		// writes intersect from running together (an op that declares none is
		// invisible to it in both directions), so this is what keeps
		// dedup.series-prune, series-normalize, series-merge, series-rename and
		// repairs.apply, the ops that declare ResSeries, off the same rows while it
		// runs. It does NOT cover maintenance.cleanup-series or any other
		// maintenance job: those register with no Writes
		// (internal/server/maintenance_job_op.go), so the gate cannot see them in
		// either direction. cleanup-series guards its own side: its book writes
		// (the unlink and the re-home) are compare-and-set on the series being
		// cleaned, so a book this op has just moved is skipped, not undone, and its
		// series delete is the store's check-and-delete (DeleteSeriesIfUnreferenced),
		// so a series this op has just linked a book into is kept, not deleted. The
		// two can still reach the same series from reads taken at different times,
		// and the gate cannot hold one back for the other (see the todo.d fragment
		// on maintenance job ops), so do not run both at once. The set is static
		// per definition, so a dry run holds it too (as credits-backfill's does); it
		// is read-only and short.
		Writes: []sdk.Resource{sdk.ResBooks, sdk.ResSeries},
		Run:    p.runSeriesDenumber,
	}
}

// seriesDenumberHead is HEAD's store for both sides: the plugin's OpsStore, with
// the capability methods resolved through the decorator chain
// (database.AsCapability) as HEAD always resolved them.
type seriesDenumberHead struct{ OpsStore }

func (s seriesDenumberHead) GetAllSeriesBookRefCounts() (map[int]int, error) {
	return database.SeriesRefCounts(s.OpsStore)
}

func (s seriesDenumberHead) GetSeriesBookRefCount(seriesID int) (int, error) {
	c, ok := database.AsCapability[database.SeriesBookRefCounter](s.OpsStore)
	if !ok {
		return 0, fmt.Errorf("store %T cannot count one series' references", s.OpsStore)
	}
	return c.GetSeriesBookRefCount(seriesID)
}

// MembershipReady is nil when the store can load bulk series membership. HEAD's
// database.SeriesMembershipAllVersions checks it before it looks at the ids, so a
// store that could never answer fails closed even when nothing is requested;
// seriesDenumberMembership asks for it first, ahead of its empty-ids shortcut.
func (s seriesDenumberHead) MembershipReady() error {
	if database.AsSeriesMembershipStore(s.OpsStore) == nil {
		return fmt.Errorf("store cannot load bulk series membership (got %T); refusing to run a series merge without it", s.OpsStore)
	}
	return nil
}

func (s seriesDenumberHead) GetBooksBySeriesIDsAllVersions(ids []int) (map[int][]database.BookCore, error) {
	if err := s.MembershipReady(); err != nil {
		return nil, err
	}
	return database.AsSeriesMembershipStore(s.OpsStore).GetBooksBySeriesIDsAllVersions(ids)
}

func (s seriesDenumberHead) SeriesApplyReady() error {
	return seriesDenumberStoreReady(s.OpsStore)
}

func (s seriesDenumberHead) DeleteSeriesIfUnreferenced(id int, expectName string, expectAuthorID *int) (bool, error) {
	d, ok := database.AsCapability[database.SeriesUnreferencedDeleter](s.OpsStore)
	if !ok {
		return false, fmt.Errorf("store %T cannot delete a series only if nothing references it", s.OpsStore)
	}
	return d.DeleteSeriesIfUnreferenced(id, expectName, expectAuthorID)
}

// runSeriesDenumber is HEAD's shell over seriesDenumberCore.
func (p *Plugin) runSeriesDenumber(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	resume, raw, err := headRunCap(raw, reporter)
	if err != nil {
		return err
	}
	var params SeriesDenumberParams
	if err := decodeStrictParams(raw, &params); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	if err := params.validate(); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	head := seriesDenumberHead{store}
	env := seriesDenumberEnv{
		t6g7Env: t6g7HeadEnv(reporter, params.Apply),
		Reads:   head,
		ResolveReport: func(explicit string) (string, error) {
			return p.resolveReportPath(explicit, opReportFileName(reporter, "series-denumber"))
		},
		InvalidateSeriesCache: p.deps.InvalidateSeriesCache,
		Resume:                resume,
	}
	if params.Apply {
		env.Writer = head
		env.StandDown = func(ctx context.Context, _ string) (t6g7Hold, error) {
			return standDownForApply(ctx, p.deps, reporter)
		}
	}
	return seriesDenumberCore(ctx, params, env)
}

// standDownForApply stands the scanner down for an apply and returns the gate the
// apply renews. It fails closed: a nil scan controller, or one that cannot take
// the gate, refuses the apply. The shared helper (acquireScanStandDownForApply)
// answers held=false with no error for a nil controller so that ops with no
// interlock run on; this one writes series rows library-wide and does not.
func standDownForApply(ctx context.Context, scan ScanController, reporter sdk.Reporter) (t6g7Hold, error) {
	holderID, held, release, err := acquireScanStandDownForApply(ctx, scan, reporter, "series-denumber apply")
	if err != nil {
		return t6g7Hold{}, fmt.Errorf("series-denumber: refusing to apply: acquire scan stand-down: %w", err)
	}
	if !held {
		release()
		return t6g7Hold{}, errors.New("series-denumber: refusing to apply: the scanner could not be stood down (no scan controller), so a running scan could rewrite the books underneath the writes")
	}
	return t6g7Hold{
		Lost:    func() bool { return scanStandDownLostForApply(scan, holderID, held) },
		Release: release,
	}, nil
}
