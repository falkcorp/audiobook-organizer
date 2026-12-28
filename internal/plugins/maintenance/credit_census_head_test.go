// file: internal/plugins/maintenance/credit_census_head_test.go
// guid: 8516ee8c-23ac-485e-83b7-b72c1e30f333

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) creditCensusDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.credit-census",
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Author/narrator credit census",
		Description: "READ ONLY — changes nothing. Counts every way the flat author/narrator fields " +
			"(Book.AuthorID, the Book.Author snapshot, the Narrator column, NarratorsJSON) disagree with the " +
			"book_authors / book_narrators credit lists: AuthorID with an empty join, AuthorID not primary or " +
			"not in the join, unnormalized positions, combined-name records, a stale snapshot, narrator column " +
			"vs junction drift, NarratorsJSON drift, dangling or tombstoned ids, and books with no author. " +
			"Every class lists all its book ids in GET /operations/:id/result. Gate for the credits backfill.",
		// ResumeRequeue: a read-only census is cheap to re-run, and its memory is
		// bounded to id lists, so a fresh run is the simplest correct resume.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.credit-census",
		Reads:           []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead},
		Run:             p.runCreditCensus,
	}
}

// runCreditCensus is the v2 shell of maintenance.credit-census.
func (p *Plugin) runCreditCensus(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	ops := p.deps.OpsStore()
	if ops == nil {
		return fmt.Errorf("database not initialized")
	}
	var store creditCensusStore = ops
	res, err := runCreditCensusScan(ctx, store, reporter, runtime.NumCPU())
	if res != nil {
		if serr := registry.ReporterSetResult(reporter, res); serr != nil {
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
func runCreditCensusScan(ctx context.Context, store creditCensusStore, reporter sdk.Reporter, concurrency int) (*creditCensusResult, error) {
	env := creditCensusEnv{
		Log:      func(level slog.Level, msg string, attrs ...slog.Attr) { _ = reporter.Log(level, msg, attrs...) },
		Progress: func(done, total int, msg string) { _ = reporter.UpdateProgress(done, total, msg) },
		Items:    t6g3HeadItems(ctx, reporter, concurrency),
	}
	return t6g3CreditCensusCore(ctx, store, env)
}
