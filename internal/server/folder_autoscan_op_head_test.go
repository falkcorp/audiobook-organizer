// file: internal/server/folder_autoscan_op_head_test.go
// guid: 43d14468-4cdf-4f94-8051-9efe76db920f

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterFolderAutoScanOp registers the "library.folder-auto-scan" OperationDef.
func (s *Server) RegisterFolderAutoScanOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.folderAutoScanDef())
}

// folderAutoScanDef is HEAD's definition; its rationale is on folderAutoScanNative.
func (s *Server) folderAutoScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      folderAutoScanOpID,
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p folderAutoScanOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("folder.autoscan: decode params: %w", err)
				}
			}
			h := headFolderAutoScan{headT7Activity: headT7Activity{w: s.activityWriter}, s: s}
			_, err := folderAutoScanCore(ctx, p, folderAutoScanEnv{t7Env: t7HeadEnv(reporter, true), Writer: h})
			return err
		},
	}
}
