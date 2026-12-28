// file: internal/plugins/maintenance/author_strip_merge_head_test.go
// guid: bff414c5-89a7-4427-8824-04d286986149

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
)

func (p *Plugin) authorStripMergeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.author-strip-merge",
		Preview: previewtest.PreviewSpec{Params: authorStripMergeParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runAuthorStripMerge,
	}
}

func (p *Plugin) runAuthorStripMerge(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
