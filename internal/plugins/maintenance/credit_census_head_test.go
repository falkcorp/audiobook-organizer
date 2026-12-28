// file: internal/plugins/maintenance/credit_census_head_test.go
// guid: 8516ee8c-23ac-485e-83b7-b72c1e30f333

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

func (p *Plugin) creditCensusDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.credit-census",
		Timeout: 2 * time.Hour,
		Run:     p.runCreditCensus,
	}
}

// runCreditCensus is the v2 shell of maintenance.credit-census.
func (p *Plugin) runCreditCensus(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	ops := p.deps.OpsStore()
	if ops == nil {
		return fmt.Errorf("database not initialized")
	}
	var store creditCensusStore = ops
	res, err := runCreditCensusScan(ctx, store, reporter, runtime.NumCPU())
	if res != nil {
		if serr := headops.ReporterSetResult(reporter, res); serr != nil {
			if err == nil {
				return fmt.Errorf("store credit census result: %w", serr)
			}
			_ = reporter.Log(slog.LevelError, "credit-census: result not stored", slog.String("error", serr.Error()))
		}
	}
	return err
}

// runCreditCensusScan is the census over any reader and reporter, at the given
// worker count. It returns a result whenever it got as far as listing books,
// including on cancel or read failure (Complete=false), so the caller can
// persist what was counted.
func runCreditCensusScan(ctx context.Context, store creditCensusStore, reporter taskkit.Reporter, concurrency int) (*creditCensusResult, error) {
	env := creditCensusEnv{
		Log:      func(level slog.Level, msg string, attrs ...slog.Attr) { _ = reporter.Log(level, msg, attrs...) },
		Progress: func(done, total int, msg string) { _ = reporter.UpdateProgress(done, total, msg) },
		Items:    t6g3HeadItems(ctx, reporter, concurrency),
	}
	return t6g3CreditCensusCore(ctx, store, env)
}
