// file: internal/plugins/maintenance/cover_ops_head_test.go
// guid: c00c29ba-1926-4a23-832f-8b084e4fe0ce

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

func parseCoverOpParams(opID string, raw json.RawMessage) (coverOpParams, bool, error) {
	var p coverOpParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return p, true, fmt.Errorf("invalid params: %w", err)
		}
	}
	dry, err := opmode.ResolveDryRun(opID, p.DryRunSnake, p.DryRun)
	if err != nil {
		return p, true, err
	}
	p.BookIDs = append(p.BookIDs, p.BookIDsSnake...)
	return p, dry, nil
}

// runFolderCoverBackfill is the v2 shell of maintenance.folder-cover-backfill.
//
// HEAD's registry keeps no result of its own, so the fills are only in the log.
func (p *Plugin) runFolderCoverBackfill(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	params, dryRun, err := parseCoverOpParams(folderCoverBackfillOpID, raw)
	if err != nil {
		return err
	}
	if p.deps.OpsStore() == nil {
		return errT6g3NoStore
	}
	_, err = folderCoverBackfillCore(ctx, params, folderCoverBackfillEnv{
		t6g3Base: p.t6g3HeadBase(ctx, reporter, !dryRun),
		ItemsFor: func(workers int) t6g3ItemsFunc { return t6g3HeadItems(ctx, reporter, workers) },
	})
	return err
}

func (p *Plugin) coverTextReadDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.cover-text-read",
		Preview: previewtest.PreviewSpec{Params: coverOpParams{}},
		Timeout: 24 * time.Hour,
		Run:     p.runCoverTextRead,
	}
}

// runCoverTextRead is the v2 shell of maintenance.cover-text-read.
func (p *Plugin) runCoverTextRead(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	params, dryRun, err := parseCoverOpParams(coverTextReadOpID, raw)
	if err != nil {
		return err
	}
	if p.deps.OpsStore() == nil {
		return errT6g3NoStore
	}
	return coverTextReadCore(ctx, params, coverTextReadEnv{
		t6g3Base: p.t6g3HeadBase(ctx, reporter, !dryRun),
		Reader:   newCoverTextReader(),
		ItemsFor: func(workers int) t6g3ItemsFunc { return t6g3HeadItems(ctx, reporter, workers) },
		Touch:    func() { taskkit.TouchLiveness(reporter) },
	})
}
