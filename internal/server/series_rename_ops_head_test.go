// file: internal/server/series_rename_ops_head_test.go
// guid: 838fd003-5056-4d9f-bad2-d6523fd015b7

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterSeriesRenameOp registers the "entities.series-rename" v2 OperationDef.
func (s *Server) RegisterSeriesRenameOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.seriesRenameDef())
}

// seriesRenameDef is HEAD's definition; its rationale is on seriesRenameNative.
func (s *Server) seriesRenameDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      seriesRenameOpID,
		Timeout: 5 * time.Minute,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p seriesRenameOpParams
			if err := json.Unmarshal(rawParams, &p); err != nil {
				return fmt.Errorf("series-rename: decode params: %w", err)
			}
			h := headSeriesRename{seriesRenameStore: s.storeForWiring(), s: s}
			return seriesRenameCore(p, seriesRenameEnv{t7Env: t7HeadEnv(reporter, true), Store: h, Writer: h})
		},
	}
}
