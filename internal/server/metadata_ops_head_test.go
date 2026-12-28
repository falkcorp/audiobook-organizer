// file: internal/server/metadata_ops_head_test.go
// guid: 34f59ea8-46fa-407d-9e31-f2c8f521887b

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"log/slog"
	"time"
)

// RegisterBulkMetadataFetchOp registers the "library.bulk-metadata-fetch" v2
// OperationDef so that POST /api/v1/operations/v2 with def_id "bulk_metadata_fetch"
// shows in the bell, is resumable, and can be cancelled.
func (s *Server) RegisterBulkMetadataFetchOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.bulkMetadataFetchDef())
}

// registryProgressAdapter bridges registry.Reporter → operations.ProgressReporter
// so runBulkMetadataFetchAll can be called from a v2 op Run function without changes.
//
// TODO(ADR-003 Phase 2): registryProgressAdapter cannot move to internal/server/handlers
// because it has methods and is used across 20+ *_ops.go files in internal/server.
// Extract it to internal/operations/registry or a dedicated adapter package in Phase 2.
type registryProgressAdapter struct{ r taskkit.Reporter }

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
func (s *Server) bulkMetadataFetchDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      bulkMetadataFetchOpID,
		Timeout: 6 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p bulkMetadataFetchV2Params
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("bulk_metadata_fetch: decode params: %w", err)
				}
			}
			h := noContinuationFetch{headBulkFetch{s: s}}
			actor, _ := reporter.(interface{ ActorUserID() string })
			var userID string
			if actor != nil {
				userID = actor.ActorUserID()
			}
			return bulkMetadataFetchCore(ctx, p, bulkMetadataFetchEnv{
				t7Env:       t7HeadEnv(reporter, true),
				Store:       h,
				Writer:      h,
				StandDown:   s.t7HeadMetadataStandDown(reporter),
				ActorUserID: userID,
			})
		},
	}
}

// noContinuationFetch is headBulkFetch in a run that queues no next link: the
// native kind's own is a child run (TestBooksT7Writer_ContinuationIsAChildOfTheSameKind).
type noContinuationFetch struct{ headBulkFetch }

func (noContinuationFetch) EnqueueContinuation(context.Context, bulkMetadataFetchV2Params) (string, error) {
	return "", errors.New("this run shell queues no continuation")
}
