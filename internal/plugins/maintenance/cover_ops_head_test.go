// file: internal/plugins/maintenance/cover_ops_head_test.go
// guid: c00c29ba-1926-4a23-832f-8b084e4fe0ce

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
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

func (p *Plugin) folderCoverBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.folder-cover-backfill",
		Preview:     sdk.PreviewSpec{Params: coverOpParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Fill missing covers from the library",
		Description: "For books with no cover, uses the cover of another entry of the same book, else the picture inside the audio file, else the best cover image in the book's own folder " +
			"(.jpg/.jpeg/.png/.bmp/.webp/.gif, any case; named cover/folder/front/album/artwork first, then the largest; " +
			"images under 200 px or named back/spine/disc/etc. are skipped; BMP is stored as JPEG). Never replaces a cover or touches a locked one, and in a folder shared by several books " +
			"only an image named after the book's own file is used. " +
			"Default dry-run previews; set dry_run=false to apply (refused while a library scan runs).",
		// ResumeRequeue: it never replaces a cover, so books covered before the restart are
		// skipped on a re-run.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.folder-cover-backfill",
		Writes:          []sdk.Resource{sdk.ResBooks},
		Cancellable:     true,
		Timeout:         120 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runFolderCoverBackfill,
	}
}

// runFolderCoverBackfill is the v2 shell of maintenance.folder-cover-backfill.
//
// HEAD's registry keeps no result of its own, so the fills are only in the log.
func (p *Plugin) runFolderCoverBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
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

func (p *Plugin) coverTextReadDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.cover-text-read",
		Preview:     sdk.PreviewSpec{Params: coverOpParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Read cover text (vision)",
		Description: "A vision model on the AI pool reads the text on every cover image each book has (its local cover, " +
			"its embedded cover, its folder cover): title, subtitle, authors, narrators, series and number, publisher and " +
			"any other printed text. The text is STORED per image and shown on the book page; no book metadata is changed. " +
			"Needs ai_endpoints_routing on and a pool row ticked for llm.cover_art_vision with the vision feature. " +
			"Resumable: images already read with the current prompt are skipped (force=true re-reads). " +
			"Default dry-run counts the images; set dry_run=false to read them.",
		// ResumeRequeue: images already read with the current prompt are skipped, so a
		// re-run pays only for the rest (force=true re-reads every image).
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.cover-text-read",
		Cancellable:     true,
		Timeout:         24 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runCoverTextRead,
	}
}

// runCoverTextRead is the v2 shell of maintenance.cover-text-read.
func (p *Plugin) runCoverTextRead(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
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
		Touch:    func() { registry.TouchLiveness(reporter) },
	})
}
