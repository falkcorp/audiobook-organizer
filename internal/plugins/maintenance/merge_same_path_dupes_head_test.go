// file: internal/plugins/maintenance/merge_same_path_dupes_head_test.go
// guid: fbc9b70e-65c2-4502-bc1e-83c54da21c2b

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) mergeSamePathDupesDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.merge-same-path-dupes",
		Preview:     sdk.PreviewSpec{Params: mergeSamePathParams{}},
		DisplayName: "Merge duplicate books that share one audio file",
		Description: "Merges book records that point at the EXACT same audio file, when the stored " +
			"file hash matches across them, keeping the metadata-bearing record as primary. Uses the " +
			"safe merge path (soft-delete losers, reassign external IDs). Same-file only, never " +
			"same-directory. Default dry-run; pass {\"apply\": true} to merge.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.merge-same-path-dupes",
		// Declared write-set (dispatcher Gate 3b): never runs beside another op
		// that rewrites book_file rows, e.g. maintenance.fs-regroup-xml, which
		// looks a path up and then creates a row for it.
		Writes: []sdk.Resource{sdk.ResBookFiles},
		// ResumeRestart with a checkpoint (run_cap.go). Re-running is safe per
		// group — a collapsed group no longer has two live records, so it is not
		// selected again — but max (a sample, default 200) took the NEXT max
		// groups on a plain re-run, for up to twice the approved sample, and the
		// per-group report (the only full record of which losers were
		// soft-deleted) was overwritten. A resume takes what max has left and
		// appends to the interrupted attempt's report. The native kind derives
		// ResumeContinue from this (t6g5Resume).
		ResumePolicy: sdk.ResumeRestart,
		Liveness:     sdk.LivenessRunItems,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runMergeSamePathDupes(ctx, raw, reporter)
		},
	}
}

// runMergeSamePathDupes is the v2 shell: HEAD's strict params decode and its
// "database not initialized" check, then the shared core.
func (p *Plugin) runMergeSamePathDupes(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	resume, rawParams, err := headRunCap(rawParams, reporter)
	if err != nil {
		return fmt.Errorf("merge-same-path-dupes: %w", err)
	}
	var params mergeSamePathParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("merge-same-path-dupes: decode params: %w", err)
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := mergeSamePathDupesEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Items: t6g5HeadItems(reporter), Resume: resume}
	_, err = runMergeSamePathDupesCore(ctx, params, env)
	return err
}
