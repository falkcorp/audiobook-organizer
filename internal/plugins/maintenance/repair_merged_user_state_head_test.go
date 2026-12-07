// file: internal/plugins/maintenance/repair_merged_user_state_head_test.go
// version: 1.0.0
// guid: 8e40a41f-4ae4-4004-9228-dbb7f2cee8c4
// last-edited: 2026-12-07

// Moves user state stranded under merged-away books onto their survivors.
//
// WHY THIS EXISTS. When books are merged, every piece of a listener's state --
// position, finished flag, progress %, last played, the hide-from-continue-
// listening flag, bookmarks -- must end up on the surviving book (owner
// requirement 2026-09-26). Until then the merge follow was best-effort: a
// failure left the rows under the merged-away id, GET progress on the
// survivor answered 404, and nothing brought them back. The follow now leaves
// a durable pending-repair record on failure (internal/merge/pending_repair.go);
// this op completes those records and also finds rows stranded before the fix.
//
// maintenance.repair-merged-user-state is PREVIEW BY DEFAULT ({} writes
// nothing). It completes the pending records, scans every user's ubs/upos
// rows and bookmarks, resolves each dead book to its live survivor (sync
// redirect chain, then merged_into_book_id) and, with apply=true, moves the
// state under the merge conflict rule. There is deliberately no scheduled
// variant: a scheduled op always runs with {}, which must be a preview (owner
// rule 2026-09-25, testdata/write_op_modes.golden), so pending records are
// completed automatically by a server ticker (merge.PendingRepairLoop, started
// in server_lifecycle.go) and at the start of every merge of the same books.
//
// Trigger: POST /api/v1/operations/v2 with
//
//	{"def_id":"maintenance.repair-merged-user-state","params":{}}              preview
//	{"def_id":"maintenance.repair-merged-user-state","params":{"apply":true}}  move
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) repairMergedUserStateDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              merge.UserStateRepairOpID,
		Preview:         sdk.PreviewSpec{Params: repairMergedUserStateParams{}},
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: 30 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Repair user state stranded by merges",
		Description:     repairMergedUserStateHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  merge.UserStateRepairOpID,
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runRepairMergedUserState,
	}
}

func (p *Plugin) runRepairMergedUserState(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params repairMergedUserStateParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	return p.repairMergedUserState(ctx, params, reporter)
}

func (p *Plugin) repairMergedUserState(ctx context.Context, params repairMergedUserStateParams, reporter sdk.Reporter) error {
	env := repairMergedUserStateEnv{t6g6Env: t6g6HeadEnv(reporter, params.Apply)}
	// A nil store leaves the env's halves nil (a typed-nil adapter would hide it),
	// so the core's "no store" check still fires.
	if store := p.deps.MergeUserStateStore(); store != nil {
		h := t6g6HeadUserState{UserStateRepairStore: store}
		env.Store, env.Writer = h, h
	}
	_, err := repairMergedUserStateCore(ctx, params, env)
	return err
}

// t6g6HeadUserState is HEAD's store for the pass: the plugin's one
// merge.UserStateRepairStore, which is both halves. Its capability getters are
// the merge package's own probes, which look through a store decorator.
type t6g6HeadUserState struct{ merge.UserStateRepairStore }

func (h t6g6HeadUserState) UserStateSyncReads() (t6g6SyncReads, bool) {
	s := database.AsSyncIdentityStore(h.UserStateRepairStore)
	return s, s != nil
}

func (h t6g6HeadUserState) UserStateBookmarkReads() (t6g6BookmarkReads, bool) {
	s := database.AsBookmarkStore(h.UserStateRepairStore)
	return s, s != nil
}

func (h t6g6HeadUserState) UserStateSyncWrites() (t6g6SyncWrites, bool) {
	s := database.AsSyncIdentityStore(h.UserStateRepairStore)
	return s, s != nil
}

func (h t6g6HeadUserState) UserStateBookmarkWrites() (t6g6BookmarkWrites, bool) {
	s := database.AsBookmarkCopier(h.UserStateRepairStore)
	return s, s != nil
}

func (h t6g6HeadUserState) UserStateTimestampWriter() (database.UserPositionTimestampWriter, bool) {
	return database.AsCapability[database.UserPositionTimestampWriter](h.UserStateRepairStore)
}
