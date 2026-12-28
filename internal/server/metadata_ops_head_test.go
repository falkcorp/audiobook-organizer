// file: internal/server/metadata_ops_head_test.go
// guid: 34f59ea8-46fa-407d-9e31-f2c8f521887b

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"log/slog"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterBulkMetadataFetchOp registers the "library.bulk-metadata-fetch" v2
// OperationDef so that POST /api/v1/operations/v2 with def_id "bulk_metadata_fetch"
// shows in the bell, is resumable, and can be cancelled.
func (s *Server) RegisterBulkMetadataFetchOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bulkMetadataFetchDef(reg))
}

// registryProgressAdapter bridges registry.Reporter → operations.ProgressReporter
// so runBulkMetadataFetchAll can be called from a v2 op Run function without changes.
//
// TODO(ADR-003 Phase 2): registryProgressAdapter cannot move to internal/server/handlers
// because it has methods and is used across 20+ *_ops.go files in internal/server.
// Extract it to internal/operations/registry or a dedicated adapter package in Phase 2.
type registryProgressAdapter struct{ r opsregistry.Reporter }

func (a registryProgressAdapter) UpdateProgress(current, total int, message string) error {
	return a.r.UpdateProgress(current, total, message)
}

func (a registryProgressAdapter) Log(level, message string, details *string) error {
	l := slog.LevelInfo
	switch level {
	case "warn", "warning":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	case "debug":
		l = slog.LevelDebug
	}
	var attrs []slog.Attr
	if details != nil {
		attrs = append(attrs, slog.String("details", *details))
	}
	return a.r.Log(l, message, attrs...)
}

func (a registryProgressAdapter) IsCanceled() bool { return a.r.IsCanceled() }

// LogAttrs implements operations.AttrReporter so structured attributes (a
// scan's per-file failure path and reason, for one) reach the v2 op log as
// attrs instead of being flattened into a "details" string.
func (a registryProgressAdapter) LogAttrs(level slog.Level, message string, attrs ...slog.Attr) error {
	return a.r.Log(level, message, attrs...)
}

// bulkMetadataFetchDef is HEAD's definition; its rationale is on bulkMetadataFetchNative.
func (s *Server) bulkMetadataFetchDef(reg *opsregistry.Registry) opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              bulkMetadataFetchOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Bulk Metadata Fetch",
		Description:     "Fetch and cache external metadata for a set of audiobooks. Nothing is written to book records — results appear in the per-book review UI.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		ResumePolicy:    opsregistry.ResumeRestart,
		ConcurrencyKey:  bulkMetadataFetchOpID,
		// A selection with a per-user filter (read_status, progress_pct, last_played)
		// is judged by the rows of the user who enqueued the run (opActor). The
		// ConcurrencyKey dedupe folds a byte-identical request into the active run,
		// so without this user B's identical selection would be handed user A's run
		// and judged by A's rows. Same mechanism as the diagnostics export.
		DedupeSameActorOnly: true,
		Permissions:         []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:        []opsregistry.Capability{opsregistry.CapNetworkGeneric, opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p bulkMetadataFetchV2Params
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("bulk_metadata_fetch: decode params: %w", err)
				}
			}
			h := registryBulkFetch{headBulkFetch: headBulkFetch{s: s}, reg: reg}
			return bulkMetadataFetchCore(ctx, p, bulkMetadataFetchEnv{
				t7Env:     t7HeadEnv(reporter, true),
				Store:     h,
				Writer:    h,
				StandDown: s.t7HeadMetadataStandDown(reporter),
			})
		},
	}
}

// options replays the identity onto a successor op, so a chain keeps acting for
// the user who started it. Empty for an op that had no actor.
func (a opActorIdentity) options() []opsregistry.EnqueueOption {
	if a.userID == "" {
		return nil
	}
	opts := []opsregistry.EnqueueOption{opsregistry.WithActor(a.userID)}
	if a.authMethod != "" {
		opts = append(opts, headops.WithActorAuthMethod(a.authMethod))
	}
	if a.permissions != nil {
		opts = append(opts, headops.WithActorPermissions(a.permissions))
	}
	return opts
}

// registryBulkFetch is headBulkFetch with the registry its continuation is
// queued on.
type registryBulkFetch struct {
	headBulkFetch
	reg *opsregistry.Registry
}

func (h registryBulkFetch) EnqueueContinuation(ctx context.Context, next bulkMetadataFetchV2Params, actor opActorIdentity) (string, error) {
	return h.reg.EnqueueOp(ctx, bulkMetadataFetchOpID, next, actor.options()...)
}
