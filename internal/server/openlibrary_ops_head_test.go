// file: internal/server/openlibrary_ops_head_test.go
// guid: 44f00d4e-8aac-4ec0-bf82-63308750073a

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterOLDownloadOp registers the "openlibrary.download" v2 OperationDef.
func (s *Server) RegisterOLDownloadOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.olDownloadDef())
}

// RegisterOLImportOp registers the "openlibrary.import" v2 OperationDef.
func (s *Server) RegisterOLImportOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.olImportDef())
}

// olDownloadDef is HEAD's definition; its rationale is on olDownloadNative.
func (s *Server) olDownloadDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              olDownloadOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "openlibrary",
		DisplayName:     "OpenLibrary Dump Download",
		Description:     "Download OpenLibrary data dump files (editions, authors, works).",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         8 * time.Hour,
		// ResumeRequeue: a re-run overwrites the same target file and the downloader resumes
		// the bytes with a Range request.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: olDownloadOpID,
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		Capabilities:   []opsregistry.Capability{opsregistry.CapNetworkOpenLibrary, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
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
func (s *Server) olImportDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              olImportOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "openlibrary",
		DisplayName:     "OpenLibrary Dump Import",
		Description:     "Import OpenLibrary data dump files into the local search store.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         12 * time.Hour,
		// ResumeRequeue: ImportDump skips lines already processed and upserts, so a re-run
		// continues the import.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: olImportOpID,
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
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
