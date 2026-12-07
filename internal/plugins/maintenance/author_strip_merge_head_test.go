// file: internal/plugins/maintenance/author_strip_merge_head_test.go
// version: 1.0.0
// guid: bff414c5-89a7-4427-8824-04d286986149
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorStripMergeDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.author-strip-merge",
		Preview:     sdk.PreviewSpec{Params: authorStripMergeParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Strip author numbering and merge",
		Description: authorStripMergeHelp,
		// ResumeDrop, not Requeue: this deletes rows, and a half-finished run
		// that silently resumes after a restart is harder to reason about than
		// one that stops and is re-triggered. Re-running is cheap and idempotent.
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-strip-merge",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         60 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorStripMerge,
	}
}

func (p *Plugin) runAuthorStripMerge(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params authorStripMergeParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	env := authorStripMergeEnv{
		t6g1Env: t6g1HeadEnv(reporter, params.Apply),
		Store:   t6g1HeadStore{store},
		Writer:  t6g1HeadWriter{store},
		// The owner-manual check's readers; tags come from their own accessor
		// (OpsStore does not carry them).
		ManualOnly: applygate.ManualOnlyReaders{Files: store, Series: store, Authors: store, Tags: p.deps.BookTagReader()},
	}
	return authorStripMergeCore(ctx, params, env)
}
