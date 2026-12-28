// file: internal/server/openlibrary_ops_head_test.go
// guid: 44f00d4e-8aac-4ec0-bf82-63308750073a

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterOLDownloadOp registers the "openlibrary.download" v2 OperationDef.
func (s *Server) RegisterOLDownloadOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.olDownloadDef())
}

// RegisterOLImportOp registers the "openlibrary.import" v2 OperationDef.
func (s *Server) RegisterOLImportOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.olImportDef())
}

// olDownloadDef is HEAD's definition; its rationale is on olDownloadNative.
func (s *Server) olDownloadDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      olDownloadOpID,
		Timeout: 8 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p olDownloadOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("openlibrary.download: decode params: %w", err)
				}
			}
			env := olDownloadEnv{t7Env: t7HeadEnv(reporter, true)}
			if s.olService != nil {
				env.Writer = headOLDownloadWriter{tracker: s.olService.Tracker}
			}
			return olDownloadCore(p, env)
		},
	}
}

// olImportDef is HEAD's definition; its rationale is on olImportNative.
func (s *Server) olImportDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      olImportOpID,
		Timeout: 12 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p olImportOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("openlibrary.import: decode params: %w", err)
				}
			}
			env := olImportEnv{t7Env: t7HeadEnv(reporter, true)}
			if s.olService != nil {
				env.Writer = headOLImportWriter{svc: s.olService}
			}
			return olImportCore(ctx, p, env)
		},
	}
}
