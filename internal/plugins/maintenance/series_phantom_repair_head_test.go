// file: internal/plugins/maintenance/series_phantom_repair_head_test.go
// version: 1.0.0
// guid: 3146e9e5-4735-4bf8-8dc8-a4378e10841d
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) seriesPhantomRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              seriesPhantomRepairOpID,
		Preview:         sdk.PreviewSpec{Params: seriesPhantomRepairParams{}, StartCheck: seriesPhantomStartCheck},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Report / repair phantom series IDs",
		Description:     seriesPhantomRepairHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  seriesPhantomRepairOpID,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runSeriesPhantomRepair,
	}
}

func (p *Plugin) runSeriesPhantomRepair(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params seriesPhantomRepairParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("series-phantom-repair: invalid params: %w", err)
		}
	}
	result, err := p.seriesPhantomRepair(ctx, params, reporter)
	if result != nil {
		if serr := registry.ReporterSetResult(reporter, result); serr != nil {
			// A fake reporter cannot persist; the log lines already carry the
			// counts, so this is informational.
			reporter.Logger().Debug("series-phantom-repair: result not persisted", "err", serr)
		}
	}
	return err
}

// seriesPhantomStartCheck refuses a live start whose mode cannot write: mode
// "report" (the default when mode is left out) ignores dry_run, so a live run
// of it would answer 202 and write nothing. A preview of any mode is fine.
func seriesPhantomStartCheck(params map[string]json.RawMessage, live bool) error {
	if !live {
		return nil
	}
	mode := seriesPhantomModeReport
	if raw, ok := params["mode"]; ok {
		if err := json.Unmarshal(raw, &mode); err != nil {
			return fmt.Errorf("mode must be a string")
		}
		if mode == "" {
			mode = seriesPhantomModeReport
		}
	}
	if mode == seriesPhantomModeReport {
		return fmt.Errorf("a live run of %s needs mode %q or %q in params; mode %q only reports",
			seriesPhantomRepairOpID, seriesPhantomModeNull, seriesPhantomModeRecreate, seriesPhantomModeReport)
	}
	return nil
}

// seriesPhantomRepair is the op body, split from the Run wrapper so tests can
// assert on the result struct instead of scraping log lines. It returns the
// result whenever the census completed, even when the apply then failed.
func (p *Plugin) seriesPhantomRepair(ctx context.Context, params seriesPhantomRepairParams, reporter sdk.Reporter) (*seriesPhantomRepairResult, error) {
	mode, err := seriesPhantomMode(params.Mode)
	if err != nil {
		return nil, err
	}
	// Dry run is the default for BOTH repairs and is not a choice for the report.
	// The two spellings are resolved for every mode, so a body that states them
	// with different values is refused even where the flag is then ignored.
	dryRun, modeErr := opmode.ResolveDryRun(seriesPhantomRepairOpID, params.DryRun, params.DryRunCamel)
	if modeErr != nil {
		return nil, modeErr
	}

	store := p.deps.OpsStore()
	if store == nil {
		return nil, fmt.Errorf("series-phantom-repair: no store")
	}
	env := seriesPhantomRepairEnv{
		t6g7Env: t6g7HeadEnv(reporter, !dryRun),
		Store:   seriesPhantomHeadReads{store},
		Writer:  store,
		ResolveReport: func(explicit string) (string, error) {
			return p.resolveReportPath(explicit, opReportFileName(reporter, "series-phantom-repair"))
		},
		InvalidateSeriesCache: p.deps.InvalidateSeriesCache,
	}
	env.StandDown = t6g7HeadStandDown(p.deps, reporter)
	return seriesPhantomRepairCore(ctx, mode, dryRun, params, env)
}

// seriesPhantomHeadReads is HEAD's reads: the unfiltered count resolves through
// the store's capability (database.SeriesRefCounts), which fails closed.
type seriesPhantomHeadReads struct {
	seriesPhantomHeadBase
}

// seriesPhantomHeadBase is the reads HEAD's store answers directly.
type seriesPhantomHeadBase interface {
	GetAllSeries() ([]database.Series, error)
	GetAllBooksCoreComplete(limit, offset int) ([]database.BookCore, error)
	ListSoftDeletedBooks(limit, offset int, olderThan *time.Time) ([]database.Book, error)
	GetSeriesByName(name string, authorID *int) (*database.Series, error)
	GetBookByID(id string) (*database.Book, error)
	database.MetadataFieldStateReader
}

func (s seriesPhantomHeadReads) GetAllSeriesBookRefCounts() (map[int]int, error) {
	return database.SeriesRefCounts(s.seriesPhantomHeadBase)
}
