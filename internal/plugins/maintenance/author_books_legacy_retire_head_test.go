// file: internal/plugins/maintenance/author_books_legacy_retire_head_test.go
// version: 1.0.0
// guid: 883280e5-1d4d-43b3-a974-c3b2242d494d
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorBooksLegacyRetireDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              authorBooksLegacyRetireID,
		Preview:         sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     t6g2AuthorBooksLegacyRetireTitle,
		Description:     t6g2AuthorBooksLegacyRetireHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  authorBooksLegacyRetireID,
		Writes:          []sdk.Resource{sdk.ResAuthors},
		Reads:           []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Cancellable:     true,
		Timeout:         60 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorBooksLegacyRetire,
	}
}

func (p *Plugin) runAuthorBooksLegacyRetire(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params opmode.DryRunParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", authorBooksLegacyRetireID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(authorBooksLegacyRetireID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_, err = runAuthorBooksLegacyRetireCore(ctx, dryRun, headT6G2Wire(headT6G2Env(p, reporter), p, store))
	return err
}
