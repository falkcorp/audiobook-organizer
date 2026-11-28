// file: internal/maintenance/jobs/chapter_groups_crash_test.go
// version: 0.1.0
// guid: 5e1b7d02-8c3f-4a96-b0d4-72f9a1c6e385
// last-edited: 2026-11-28

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// chCrashStore panics inside the crashAt-th MoveBookFilesToBook call, the way a
// process kill lands in the middle of a group's merge: nothing after the call
// runs, and no deferred recover in production code can save the run's Result.
type chCrashStore struct {
	*database.PebbleStore
	moves   int
	crashAt int
}

type chHardCrash struct{}

func (c *chCrashStore) MoveBookFilesToBook(fileIDs []string, fromBookID, toBookID string) error {
	c.moves++
	if c.moves == c.crashAt {
		panic(chHardCrash{})
	}
	return c.PebbleStore.MoveBookFilesToBook(fileIDs, fromBookID, toBookID)
}

// TestMergeChapterGroups_CrashKeepsEachGroupsPreMergeOrderOnItsJournal: the
// run is killed in the middle of the second group's merge, after the first
// group committed. The run's Result never reached SetResult and the per-group
// op_result row is gone, so the journals are the only record: the committed
// group's journal and the half-done group's Pending journal each still hold the
// play order computed before their merge, in chapter order.
func TestMergeChapterGroups_CrashKeepsEachGroupsPreMergeOrderOnItsJournal(t *testing.T) {
	rs := ddRealStore(t)
	tale := chSeedGroup(t, rs, "/lib/A/Tale", "Tale", 3, 300)
	saga := chSeedGroup(t, rs, "/lib/B/Saga", "Saga", 2, 300)
	wantByPrimary := map[string][]string{}
	for _, group := range [][]*database.Book{tale, saga} {
		var order []string
		for _, b := range group {
			fs, err := rs.GetBookFiles(b.ID)
			if err != nil || len(fs) != 1 {
				t.Fatalf("book %s: %d files (%v)", b.ID, len(fs), err)
			}
			order = append(order, fs[0].ID)
		}
		wantByPrimary[group[0].ID] = order
	}

	preview, err := chRunRaw(t, &mergeChapterGroupsJob{}, rs, `{"dry_run":true}`, true)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	params := chReviewedParams(t, preview)

	// Moves: the first group takes (n-1) moves, the second group's first move
	// is the one that dies. Whichever group applies first, the third move is
	// in the second group (the groups hold 2 and 1 sources).
	store := &chCrashStore{PebbleStore: rs, crashAt: 3}
	var saved any
	ctx := maintenance.WithOperationID(context.Background(), "op-chapter-crash")
	ctx = maintenance.WithRawParams(ctx, json.RawMessage(params))
	ctx = maintenance.WithResultSetter(ctx, func(v any) error { saved = v; return nil })
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("the run was not killed: the crash point never fired (moves=%d)", store.moves)
			} else if _, ok := r.(chHardCrash); !ok {
				panic(r)
			}
		}()
		_ = (&mergeChapterGroupsJob{}).Run(ctx, store, ddJobReporter{}, false)
	}()
	if saved != nil {
		t.Fatalf("the run's Result was saved before the kill: the cell no longer proves the journal is the only record")
	}

	journals, err := merge.NewService(rs).ListCombineJournals(0)
	if err != nil {
		t.Fatalf("ListCombineJournals: %v", err)
	}
	if len(journals) != 2 {
		t.Fatalf("journals = %d, want 2 (one committed group, one killed mid-merge)", len(journals))
	}
	var applied, pending int
	for _, j := range journals {
		want, ok := wantByPrimary[j.SurvivorID]
		if !ok {
			t.Fatalf("journal %s survivor %s is not a group primary", j.ID, j.SurvivorID)
		}
		if !slices.Equal(j.PlannedPlayOrder, want) {
			t.Errorf("journal %s (%s) planned_play_order = %v, want the pre-merge chapter order %v", j.ID, j.Status, j.PlannedPlayOrder, want)
		}
		switch j.Status {
		case merge.CombineJournalApplied:
			applied++
		case merge.CombineJournalPending:
			pending++
		}
	}
	if applied != 1 || pending != 1 {
		t.Fatalf("journals applied=%d pending=%d, want 1 and 1", applied, pending)
	}
	if rows, err := rs.GetOperationResults("op-chapter-crash"); err != nil || len(rows) != 0 {
		t.Fatalf("op_result rows = %d (%v), want none", len(rows), err)
	}
}

// chRefusingOpResultStore is a store whose books claim on op_result: is
// retired, as under the tasks flip: CreateOperationResult is refused. It counts
// the attempts.
type chRefusingOpResultStore struct {
	*database.PebbleStore
	creates int
}

func (c *chRefusingOpResultStore) CreateOperationResult(*database.OperationResult) error {
	c.creates++
	return errors.New("claim retired: op_result:")
}

// TestMergeChapterGroups_WritesNoOpResultRowSoTheFlipReportsNoAuditError: on a
// store that refuses the op_result: family (the tasks flip's retired claim) a
// merged group is still "merged" with no error entry, and the job never tries
// the write. Before the row moved, every merged group carried an "audit record
// not written" error after its merge had committed.
func TestMergeChapterGroups_WritesNoOpResultRowSoTheFlipReportsNoAuditError(t *testing.T) {
	rs := ddRealStore(t)
	chSeedGroup(t, rs, "/lib/A/Tale", "Tale", 3, 300)
	store := &chRefusingOpResultStore{PebbleStore: rs}
	preview, err := chRunRaw(t, &mergeChapterGroupsJob{}, store, `{"dry_run":true}`, true)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	res := chRun(t, &mergeChapterGroupsJob{}, store, chReviewedParams(t, preview), false)
	if len(res.Groups) != 1 || res.Groups[0].Status != "merged" || len(res.Groups[0].Errors) != 0 {
		t.Fatalf("want one merged group with no error entry, got %+v", res.Groups)
	}
	if store.creates != 0 {
		t.Fatalf("the job attempted %d op_result writes, want 0", store.creates)
	}
}
