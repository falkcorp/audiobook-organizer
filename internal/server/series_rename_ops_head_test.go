// file: internal/server/series_rename_ops_head_test.go
// guid: 838fd003-5056-4d9f-bad2-d6523fd015b7

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterSeriesRenameOp registers the "entities.series-rename" v2 OperationDef.
func (s *Server) RegisterSeriesRenameOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.seriesRenameDef())
}

// seriesRenameDef is HEAD's definition; its rationale is on seriesRenameNative.
func (s *Server) seriesRenameDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              seriesRenameOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "entities",
		DisplayName:     "Series Rename",
		Description:     "Rename a series. Undoable from the operation's revert.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     false,
		Timeout:         5 * time.Minute,
		// Interactive: a person clicked this and a single write is all it does, so it
		// does not wait out the post-restart startup warmup (see NoWarmupWait).
		NoWarmupWait: true,
		// ResumeRequeue: the journal row is written before the rename, so a re-run
		// after a crash between the two adds a second, identical row under the same
		// op id, and reverting both restores the same name (idempotent). A re-run
		// after the rename sees name == target and is a no-op.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: seriesRenameOpID,
		// Writes: the dispatcher's write-set gate keeps this op from starting
		// while another series writer (dedup.series-merge, series-normalize)
		// runs. The compare-and-set in runSeriesRename is what keeps the
		// journal correct; this just makes the retry path rare.
		Writes:       []opsregistry.Resource{opsregistry.ResSeries},
		Permissions:  []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p seriesRenameOpParams
			if err := json.Unmarshal(rawParams, &p); err != nil {
				return fmt.Errorf("series-rename: decode params: %w", err)
			}
			h := headSeriesRename{seriesRenameStore: s.storeForWiring(), s: s}
			return seriesRenameCore(p, seriesRenameEnv{t7Env: t7HeadEnv(reporter, true), Store: h, Writer: h})
		},
	}
}
