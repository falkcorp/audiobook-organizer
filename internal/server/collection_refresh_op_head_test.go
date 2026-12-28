// file: internal/server/collection_refresh_op_head_test.go
// guid: b28e5713-aec7-4071-b667-c00f726a63fb

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterCollectionRefreshOp registers collections.refresh-relative-dynamic.
//
// WHY IT EXISTS. A dynamic collection's members are stored (MaterializedBookIDs)
// because the ABS surface serves them without evaluating a query. A query with a
// relative date (last_played:>-30d) answers differently as the clock moves, so a
// stored answer that nothing refreshes goes stale: an ABS reader would see
// "played in the last 30 days" frozen at the last native read or materialize.
// This op re-evaluates exactly those collections, through the handler's evaluate
// with no viewer, and stores a changed member list. A collection whose query uses
// a per-user field (last_played:>-30d) is not one of them: its members are
// evaluated for each viewer on every read and never stored, so there is nothing to
// refresh and this op has no viewer to evaluate it for.
func (s *Server) RegisterCollectionRefreshOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.collectionRefreshDef())
}

// collectionRefreshParams: dry_run defaults to TRUE (owner rule 2026-09-25: every
// writing op previews unless told otherwise). The preview evaluates every
// relative-date dynamic collection and reports how many would change without
// storing anything; the scheduled task sends dry_run=false.
type collectionRefreshParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

// collectionRefreshDef is HEAD's definition; its rationale is on collectionRefreshNative.
func (s *Server) collectionRefreshDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:          collectionRefreshOpID,
		Preview:     opsregistry.PreviewSpec{Params: collectionRefreshParams{}},
		Liveness:    opsregistry.LivenessManual,
		Plugin:      "collections",
		DisplayName: "Refresh Relative-Date Collections",
		Description: "Re-evaluates every dynamic collection whose query has a relative date (for example date_added:>-7d) so the members the Audiobookshelf surface serves slide with the clock. A collection whose query uses a per-user field (read_status, progress_pct, last_played) is not refreshed: its members are evaluated for each viewer on every read and nothing is stored for it. A collection edited while the run is in flight is skipped and picked up next run. Dry run by default: counts how many would change and stores nothing.",
		// Low: the work is a handful of searches and anything a person started goes first.
		DefaultPriority: opsregistry.PriorityLow,
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		// Nothing to resume from: each run re-evaluates from the stored rows.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: collectionRefreshOpID,
		// Collections are not one of the named write-set resources; the name is
		// informational (the registry does not gate on it).
		Writes:       []opsregistry.Resource{opsregistry.Resource("collections")},
		Permissions:  []auth.Permission{auth.PermCollectionsManage},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run:          s.runCollectionRefreshOp,
	}
}

func (s *Server) runCollectionRefreshOp(ctx context.Context, raw json.RawMessage, reporter opsregistry.Reporter) error {
	var p collectionRefreshParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("%s: decode params: %w", collectionRefreshOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(collectionRefreshOpID, p.DryRun, p.DryRunCamel)
	if err != nil {
		return err
	}
	h := headCollectionRefresh{h: s.collectionHandler()}
	return collectionRefreshCore(ctx, collectionRefreshEnv{t7Env: t7HeadEnv(reporter, !dryRun), Store: h, Writer: h})
}
