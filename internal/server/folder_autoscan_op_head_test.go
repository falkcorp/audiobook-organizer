// file: internal/server/folder_autoscan_op_head_test.go
// guid: 43d14468-4cdf-4f94-8051-9efe76db920f

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterFolderAutoScanOp registers the "library.folder-auto-scan" OperationDef.
func (s *Server) RegisterFolderAutoScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.folderAutoScanDef())
}

// folderAutoScanDef is HEAD's definition; its rationale is on folderAutoScanNative.
func (s *Server) folderAutoScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              folderAutoScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Folder Auto-Scan",
		Description:     "Find the audiobook files in a newly added import path folder and queue them for background processing (metadata, organize and dedup run there).",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: discovery upserts the folder's pending rows by folder, so
		// a repeated run queues nothing twice, and the queued batches are their own
		// runs that a restart does not touch.
		ResumePolicy: opsregistry.ResumeRequeue,
		// No ConcurrencyKey: scans of two different folders may discover side by
		// side. Native dispatch still serializes them with other scans through the
		// kind's Subjects (the scan claim they share with library.scan).
		ConcurrencyKey: "",
		Permissions:    []auth.Permission{auth.PermScanTrigger},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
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
