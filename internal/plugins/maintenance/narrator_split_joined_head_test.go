// file: internal/plugins/maintenance/narrator_split_joined_head_test.go
// guid: a5e105e8-e7f4-46f7-92b9-b8007bdc24c3

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) splitJoinedNarratorsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.split-joined-narrators",
		Preview:     sdk.PreviewSpec{Params: splitJoinedNarratorsParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Split joined narrators",
		Description: "Finds narrator entries that are a whole cast in one name (\"A, B & C\"), relinks every " +
			"book crediting one to the individual people, and deletes the joined entry once nothing links " +
			"it. \"Surname, Given\" names are left whole. DRY-RUN BY DEFAULT: pass apply=true to write. " +
			"limit caps books rewritten per run. Holds the scan stand-down on apply. Idempotent.",
		// ResumeRestart with a checkpoint (run_cap.go): the writes are
		// idempotent (CreateNarrator gets or creates by name, each book is
		// re-read and skipped when nothing changes), but a rewritten book leaves
		// BooksLinkingNarrators, so a plain re-run took the NEXT limit books,
		// for up to twice the approved count. A resume takes what limit has
		// left. The native kind derives ResumeContinue from this (t6g5Resume).
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.split-joined-narrators",
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runSplitJoinedNarrators,
	}
}

func (p *Plugin) runSplitJoinedNarrators(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	resume, rawParams, err := headRunCap(rawParams, reporter)
	if err != nil {
		return err
	}
	var params splitJoinedNarratorsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	report, err := p.splitJoinedNarratorsResumed(ctx, params, reporter, resume)
	// Persist the report even when the run failed: a partial apply's counts
	// and the dry run's per-book preview are what the owner reviews, and until
	// 2026-09-23 this discarded them, so GET /operations/:id/result had
	// nothing and the preview existed only in memory.
	if serr := registry.ReporterSetResult(reporter, report); serr != nil {
		reporter.Logger().Warn("split-joined-narrators: report not persisted", "err", serr)
	}
	return err
}

// splitJoinedNarratorsResumed is the v2 shell: HEAD's "database not
// initialized" check, then the shared core. resume is what an interrupted
// earlier attempt of the run spent of Limit (zero for a fresh run).
func (p *Plugin) splitJoinedNarratorsResumed(ctx context.Context, params splitJoinedNarratorsParams, reporter sdk.Reporter, resume runcap.Resume) (splitJoinedReport, error) {
	if p.deps.OpsStore() == nil {
		return splitJoinedReport{}, fmt.Errorf("database not initialized")
	}
	env := splitJoinedNarratorsEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Lease: p.t6g5HeadLease(reporter), Resume: resume}
	return splitJoinedNarratorsCore(ctx, params, env)
}
